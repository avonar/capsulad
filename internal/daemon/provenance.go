package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	frameworkv1 "capsulad/gen/go/capsulad/framework/v1"
	"capsulad/internal/firstparty"
	"capsulad/internal/manifest"
	"capsulad/internal/provenance"
	"capsulad/internal/registry"
	"capsulad/internal/uichanges"
)

// Online provenance policy. Installed-package evidence is optional and never
// changes launch or service access. The one install-time gate is the explicit
// consent prompt for a native package with no actual GitHub evidence and no
// verified official attestation; the same engine answers explicit refreshes.
const (
	// provenanceConcurrency bounds hashing and remote lookups across every
	// caller, including apps that can read the framework RPC.
	provenanceConcurrency = 2
	// provenanceRequestTimeout bounds one complete check (local hashing plus
	// the verifier round trip). It is shorter than the CLI (25 s) and explicit
	// Web command (20 s) deadlines, so an internal timeout can be reported as
	// an unavailable outcome rather than surfacing as a caller timeout.
	provenanceRequestTimeout = 12 * time.Second
	// maxExecutableBytes bounds a hashed native executable. Package limits
	// already cap a package at 64 MiB unpacked; this leaves core headroom.
	maxExecutableBytes = 256 << 20
)

type provCacheEntry struct {
	app *registry.App
	// done is closed when the entry holds a completed result. While a refresh
	// is in flight, previous keeps the last completed answer available to
	// cache-only readers instead of making them observe a pending state.
	done     chan struct{}
	result   *frameworkv1.BinaryProvenanceResult
	previous *frameworkv1.BinaryProvenanceResult
	// committed reports that result is the verdict this check produced for
	// the installed identity, not a previous answer restored after an
	// abandoned check. Explicit waiters announce only a committed result.
	committed bool
}

// runningExecutablePath returns the path to open for the running core image.
// On Linux /proc/self/exe resolves to the inode the process executes, so a
// later on-disk replacement of capsulad cannot be mistaken for the running
// core. Other hosts (the simulator) fall back to os.Executable.
func runningExecutablePath() (string, error) {
	if runtime.GOOS == "linux" {
		if _, err := os.Stat("/proc/self/exe"); err == nil {
			return "/proc/self/exe", nil
		}
	}
	return os.Executable()
}

func unverifiedProvenance(appID, detail string) *frameworkv1.BinaryProvenanceResult {
	return &frameworkv1.BinaryProvenanceResult{
		AppId: appID, Status: frameworkv1.ProvenanceStatus_PROVENANCE_UNVERIFIED, Detail: detail,
	}
}

func terminalProvenance(s frameworkv1.ProvenanceStatus) bool {
	switch s {
	case frameworkv1.ProvenanceStatus_PROVENANCE_VERIFIED,
		frameworkv1.ProvenanceStatus_PROVENANCE_NOT_PROVIDED,
		frameworkv1.ProvenanceStatus_PROVENANCE_VERIFICATION_FAILED,
		frameworkv1.ProvenanceStatus_PROVENANCE_UNSUPPORTED_RUNTIME:
		return true
	}
	return false
}

func cloneProvenance(r *frameworkv1.BinaryProvenanceResult) *frameworkv1.BinaryProvenanceResult {
	if r == nil {
		return nil
	}
	return &frameworkv1.BinaryProvenanceResult{
		AppId:                r.GetAppId(),
		Status:               r.GetStatus(),
		Detail:               r.GetDetail(),
		SubjectSha256Hex:     r.GetSubjectSha256Hex(),
		VerifiedRepository:   r.GetVerifiedRepository(),
		VerifiedRepositoryId: r.GetVerifiedRepositoryId(),
		VerifiedWorkflow:     r.GetVerifiedWorkflow(),
		VerifiedCommitSha:    r.GetVerifiedCommitSha(),
		VerifiedAtUnixMs:     r.GetVerifiedAtUnixMs(),
		TrustedRootCurrent:   r.GetTrustedRootCurrent(),
	}
}

// joinedResult returns the verdict a caller that waited on ent may announce,
// or nil when that check committed none. A previous answer restored after an
// abandoned check is not this check's verdict. The caller holds provMu.
func joinedResult(ent *provCacheEntry) *frameworkv1.BinaryProvenanceResult {
	if ent == nil || !ent.committed {
		return nil
	}
	return cloneProvenance(ent.result)
}

// binaryProvenance answers one GetBinaryProvenance call. refresh=true always
// performs a new bounded check, including when a terminal verdict is cached, so
// newly published evidence can be picked up after an explicit user/CLI check.
// refresh=false answers from the identity-bound cache only and never touches
// the network; while another caller is checking it returns immediately instead
// of waiting. Cache entries are valid only for the exact *App the registry
// currently exposes, so a replacement cannot resurrect a result computed for
// different bytes.
func (d *Daemon) binaryProvenance(ctx context.Context, appID string, refresh bool) (*frameworkv1.BinaryProvenanceResult, error) {
	// The identity/cache read is serialized with package swaps too: an install
	// renames the new tree into place before its rescan publishes new pointers,
	// so an unsynchronized read could pair the old pointer with the new bytes.
	// Everything under the lock is in-memory; no hashing or network runs here.
	d.pkgMu.Lock()
	app, ok := d.reg.Get(appID)
	if !ok {
		d.pkgMu.Unlock()
		return nil, status.Error(codes.NotFound, "application is not installed")
	}
	if ctx.Err() != nil {
		d.pkgMu.Unlock()
		return nil, status.FromContextError(ctx.Err()).Err()
	}

	var previous *frameworkv1.BinaryProvenanceResult
	d.provMu.Lock()
	ent := d.provCache[appID]
	if ent != nil && ent.app != app {
		delete(d.provCache, appID)
		ent = nil
	}
	if ent != nil {
		select {
		case <-ent.done:
			previous = cloneProvenance(ent.result)
			if !refresh {
				d.provMu.Unlock()
				d.pkgMu.Unlock()
				return previous, nil
			}
			// Fall through to a refresh that keeps this answer visible.
		default:
			// A check for this exact identity is already running. Cache-only
			// readers get the last completed answer immediately (or an explicit
			// pending state if there never was one); they never wait.
			if !refresh {
				var res *frameworkv1.BinaryProvenanceResult
				if ent.previous != nil {
					res = cloneProvenance(ent.previous)
				} else {
					res = unverifiedProvenance(appID, "a provenance check is already running; no result yet")
				}
				d.provMu.Unlock()
				d.pkgMu.Unlock()
				return res, nil
			}
			ch := ent.done
			d.provMu.Unlock()
			d.pkgMu.Unlock()
			select {
			case <-ch:
				// Return the outcome of the check this caller actually joined,
				// never a later cache entry: a replacement install can publish
				// its own receipt while this caller is blocked here.
				d.provMu.Lock()
				res := joinedResult(ent)
				d.provMu.Unlock()
				if res != nil {
					return res, nil
				}
				return nil, status.Error(codes.Aborted, "the provenance check you waited for did not produce a verdict; check again")
			case <-ctx.Done():
				return nil, status.FromContextError(ctx.Err()).Err()
			}
		}
	}
	if !refresh {
		d.provMu.Unlock()
		d.pkgMu.Unlock()
		return unverifiedProvenance(appID, "provenance has not been checked yet; select Verify in app details or run an explicit check"), nil
	}
	if d.prov == nil {
		if err := ctx.Err(); err != nil {
			d.provMu.Unlock()
			d.pkgMu.Unlock()
			return nil, status.FromContextError(err).Err()
		}
		// This build has no online verifier. Commit the defensive verdict so the
		// cache-only refresh that follows an explicit check shows the reason
		// instead of the "not checked yet" placeholder.
		res := unverifiedProvenance(appID, "online provenance verification is unavailable in this build")
		fresh := &provCacheEntry{app: app, done: make(chan struct{}), result: res}
		close(fresh.done)
		d.provCache[appID] = fresh
		d.provMu.Unlock()
		d.pkgMu.Unlock()
		if (previous == nil || !provenanceEqual(previous, res)) && d.uiChanges != nil {
			d.uiChanges.Publish(uichanges.Apps)
		}
		return cloneProvenance(res), nil
	}
	ent = &provCacheEntry{app: app, done: make(chan struct{}), previous: previous}
	d.provCache[appID] = ent
	d.provMu.Unlock()
	d.pkgMu.Unlock()

	comp := d.computeProvenance(ctx, app)
	var res *frameworkv1.BinaryProvenanceResult
	var outcome *provenance.InstallOutcome
	if comp != nil {
		res, outcome = comp.result, comp.outcome
	}

	// The final identity check and cache commit are serialized with package
	// swaps. A registry install renames the new tree into place and only then
	// rescans, so without this lock a check could commit evidence for bytes
	// that were already replaced at the same path. No package hashing or
	// remote I/O runs under the lock; only the small local atomic receipt
	// write below intentionally runs here so it stays ordered with the
	// published verdict.
	d.pkgMu.Lock()
	callerCanceled := ctx.Err() != nil
	current, installed := d.reg.Get(appID)
	replaced := !installed || current != app
	if res == nil && !callerCanceled && !replaced {
		// The daemon's own budget expired while the caller is still waiting.
		// This is a completed unavailability outcome: cache it so app-detail
		// snapshots do not fall back to "not checked" and peer tabs stop
		// showing an older Verified result.
		res = unverifiedProvenance(appID, "the provenance check timed out; this is not a verification failure")
	}
	d.provMu.Lock()
	published := false
	if d.provCache[appID] == ent {
		switch {
		case callerCanceled:
			// An abandoned explicit check commits no verdict. Keep the previous
			// completed answer (if any) visible to every reader.
			if ent.previous != nil && !replaced {
				ent.result = ent.previous
				ent.previous = nil
			} else {
				delete(d.provCache, appID)
			}
		case res == nil || replaced:
			delete(d.provCache, appID)
		default:
			ent.result = res
			ent.previous = nil
			ent.committed = true
			published = true
			// Persist in the same critical section that publishes the new
			// completed verdict. Two explicit refreshes cannot then write
			// receipts in an order that disagrees with the visible cache.
			if d.provReceipts != nil && outcome != nil && outcome.Digest != "" {
				if err := d.provReceipts.Put(outcome.InstallReceipt(app.ID(), app.Manifest.Version)); err != nil {
					d.logs.Warnf("provenance", "", "write receipt: %v", err)
				}
			}
		}
	}
	close(ent.done)
	d.provMu.Unlock()
	d.pkgMu.Unlock()

	if callerCanceled {
		return nil, status.FromContextError(ctx.Err()).Err()
	}
	if replaced {
		return nil, status.Error(codes.Aborted, "the application was replaced while its provenance was being checked; check again")
	}
	if res == nil {
		return nil, status.Error(codes.Aborted, "the provenance check did not complete; check again")
	}
	if !published {
		return nil, status.Error(codes.Aborted, "the provenance result was superseded by a newer check; check again")
	}
	// Tell other open app-detail sessions when an explicit check changed the
	// cached answer, including a verified result becoming unverified.
	if (previous == nil || !provenanceEqual(previous, res)) && d.uiChanges != nil {
		d.uiChanges.Publish(uichanges.Apps)
	}
	return cloneProvenance(res), nil
}

// provenanceEqual compares the user-visible evidence, ignoring the verification
// timestamp so a re-check of unchanged evidence does not wake every session.
func provenanceEqual(a, b *frameworkv1.BinaryProvenanceResult) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.GetStatus() == b.GetStatus() &&
		a.GetDetail() == b.GetDetail() &&
		a.GetSubjectSha256Hex() == b.GetSubjectSha256Hex() &&
		a.GetVerifiedRepository() == b.GetVerifiedRepository() &&
		a.GetVerifiedRepositoryId() == b.GetVerifiedRepositoryId() &&
		a.GetVerifiedWorkflow() == b.GetVerifiedWorkflow() &&
		a.GetVerifiedCommitSha() == b.GetVerifiedCommitSha() &&
		a.GetTrustedRootCurrent() == b.GetTrustedRootCurrent()
}

// pruneProvenanceCache drops results for apps the registry no longer exposes
// or whose tree was replaced. The caller holds d.pkgMu during a package
// mutation; the lock order is pkgMu -> provMu.
func (d *Daemon) pruneProvenanceCache() {
	d.provMu.Lock()
	defer d.provMu.Unlock()
	for id, ent := range d.provCache {
		app, ok := d.reg.Get(id)
		if !ok || app != ent.app {
			delete(d.provCache, id)
		}
	}
}

// computeProvenance performs one bounded check. It holds no registry or
// lifecycle lock across hashing or remote I/O.
type provenanceComputation struct {
	result  *frameworkv1.BinaryProvenanceResult
	outcome *provenance.InstallOutcome
}

func (d *Daemon) computeProvenance(ctx context.Context, app *registry.App) *provenanceComputation {
	timeout := d.provTimeout
	if timeout <= 0 {
		timeout = provenanceRequestTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	select {
	case d.provSem <- struct{}{}:
		defer func() { <-d.provSem }()
	case <-ctx.Done():
		return nil
	default:
		return &provenanceComputation{result: unverifiedProvenance(app.ID(), "the provenance verifier is busy; try again")}
	}

	m := app.Manifest
	if m.Entrypoint.Runtime == manifest.RuntimeBuiltin {
		return &provenanceComputation{result: d.checkCoreProvenance(ctx, app.ID())}
	}
	return d.checkPackageProvenance(ctx, app)
}

func (d *Daemon) checkCoreProvenance(ctx context.Context, appID string) *frameworkv1.BinaryProvenanceResult {
	if d.coreExecutable == "" {
		return unverifiedProvenance(appID, "the running core executable is unavailable")
	}
	digest, err := hashFileContext(ctx, d.coreExecutable, maxExecutableBytes)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return unverifiedProvenance(appID, "could not read the running core executable: "+err.Error())
	}
	res, err := d.prov.Verify(ctx, provenance.Request{Kind: provenance.KindFirstPartyCore, SHA256: digest})
	out := d.provenanceResult(appID, digest, res, err)
	if out.GetStatus() == frameworkv1.ProvenanceStatus_PROVENANCE_VERIFIED && firstPartyMismatch(res, firstparty.CoreWorkflow) {
		malformedVerified(out, "the verifier returned metadata inconsistent with the official core release workflow")
	}
	return out
}

// firstPartyMismatch reports a verified response that does not name the
// official release repository, workflow and tag ref. The verifier derives
// these from signed evidence, never from the request.
func firstPartyMismatch(res provenance.Result, workflow string) bool {
	return !strings.EqualFold(res.Repository, firstparty.Repository) ||
		res.RepositoryID != firstparty.RepositoryID ||
		res.Workflow != workflow ||
		!strings.HasPrefix(res.WorkflowRef, "refs/tags/")
}

// malformedVerified clears identity fields before reporting UNVERIFIED, so a
// mismatched remote answer never leaves a trusted identity on screen.
func malformedVerified(out *frameworkv1.BinaryProvenanceResult, detail string) {
	out.Status = frameworkv1.ProvenanceStatus_PROVENANCE_UNVERIFIED
	out.Detail = detail
	out.VerifiedRepository = ""
	out.VerifiedRepositoryId = ""
	out.VerifiedWorkflow = ""
	out.VerifiedCommitSha = ""
	out.VerifiedAtUnixMs = 0
	out.TrustedRootCurrent = false
}

// checkPackageProvenance evaluates an installed external package with the
// same engine the install path uses, so a refresh and an install cannot apply
// different evidence policy.
func (d *Daemon) checkPackageProvenance(ctx context.Context, app *registry.App) *provenanceComputation {
	out, err := provenance.CheckPackageDir(ctx, d.prov, app.Dir, app.Manifest)
	if err != nil {
		if ctx.Err() != nil {
			// The caller may still be waiting (internal timeout) or may have
			// gone away; binaryProvenance decides which. Keeping the computed
			// digest lets a completed timeout observation persist honestly
			// without hashing the package a second time.
			out.Status = provenance.InstallUnavailable
			out.Detail = "the provenance check timed out; this is not a verification failure"
			if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
				out.Detail = "the provenance check was cancelled"
			}
			return &provenanceComputation{outcome: &out}
		}
		if app.Manifest.GitHubAttestation != nil {
			// An installed package with a declaration that cannot be read is a
			// completed failed verdict, not a missing attestation. Staging
			// callers receive the read error instead so nothing can install
			// without a canonical digest.
			out.Status = provenance.InstallVerificationFailed
			out.Detail = "the installed package could not be read for provenance"
			return &provenanceComputation{result: installOutcomeResult(out), outcome: &out}
		}
		return &provenanceComputation{result: unverifiedProvenance(app.ID(), "could not read the installed package: "+err.Error())}
	}
	return &provenanceComputation{result: installOutcomeResult(out), outcome: &out}
}

func installOutcomeResult(out provenance.InstallOutcome) *frameworkv1.BinaryProvenanceResult {
	res := &frameworkv1.BinaryProvenanceResult{AppId: out.AppID, SubjectSha256Hex: out.SubjectSHA256, Detail: out.Detail}
	switch out.Status {
	case provenance.InstallVerified:
		res.Status = frameworkv1.ProvenanceStatus_PROVENANCE_VERIFIED
		res.VerifiedRepository = out.VerifiedRepository
		res.VerifiedRepositoryId = out.VerifiedRepositoryID
		res.VerifiedWorkflow = out.VerifiedWorkflow
		res.VerifiedCommitSha = out.VerifiedCommitSHA
		if out.VerifiedAtUnixMS > 0 {
			res.VerifiedAtUnixMs = uint64(out.VerifiedAtUnixMS)
		}
		res.TrustedRootCurrent = out.TrustedRootCurrent
	case provenance.InstallNotProvided:
		res.Status = frameworkv1.ProvenanceStatus_PROVENANCE_NOT_PROVIDED
	case provenance.InstallVerificationFailed:
		res.Status = frameworkv1.ProvenanceStatus_PROVENANCE_VERIFICATION_FAILED
	default:
		res.Status = frameworkv1.ProvenanceStatus_PROVENANCE_UNVERIFIED
		if out.Detail == "" {
			res.Detail = "the provenance verifier is unavailable; this is not a verification failure"
		}
	}
	return res
}

// provenanceResult maps the verifier outcome onto the framework status
// vocabulary. Transport failures and malformed responses are unavailability,
// never a negative verdict about the artifact.
func (d *Daemon) provenanceResult(appID, subjectSHA string, res provenance.Result, err error) *frameworkv1.BinaryProvenanceResult {
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil
		}
		status := frameworkv1.ProvenanceStatus_PROVENANCE_UNVERIFIED
		detail := "the provenance verifier is unavailable; this is not a verification failure: " + err.Error()
		if errors.Is(err, provenance.ErrInvalidRequest) {
			status = frameworkv1.ProvenanceStatus_PROVENANCE_VERIFICATION_FAILED
			detail = "the declared provenance evidence is invalid: " + err.Error()
		}
		return &frameworkv1.BinaryProvenanceResult{AppId: appID, Status: status, Detail: detail, SubjectSha256Hex: subjectSHA}
	}
	out := &frameworkv1.BinaryProvenanceResult{AppId: appID, SubjectSha256Hex: subjectSHA}
	switch res.Status {
	case provenance.StatusVerified:
		out.Status = frameworkv1.ProvenanceStatus_PROVENANCE_VERIFIED
		out.Detail = res.Detail
		out.VerifiedRepository = res.Repository
		out.VerifiedRepositoryId = res.RepositoryID
		out.VerifiedWorkflow = res.Workflow
		if res.WorkflowRef != "" {
			out.VerifiedWorkflow = res.Workflow + "@" + res.WorkflowRef
		}
		out.VerifiedCommitSha = res.CommitSHA
		if res.VerifiedAtUnixMS > 0 {
			out.VerifiedAtUnixMs = uint64(res.VerifiedAtUnixMS)
		}
		out.TrustedRootCurrent = res.TrustedRootCurrent != nil && *res.TrustedRootCurrent
		if out.Detail == "" {
			out.Detail = "published build attestation matches the installed bytes"
		}
	case provenance.StatusNotFound:
		out.Status = frameworkv1.ProvenanceStatus_PROVENANCE_NOT_PROVIDED
		out.Detail = res.Detail
		if out.Detail == "" {
			out.Detail = "no published build attestation matches the installed bytes"
		}
	case provenance.StatusVerificationFailed:
		out.Status = frameworkv1.ProvenanceStatus_PROVENANCE_VERIFICATION_FAILED
		out.Detail = res.Detail
		if out.Detail == "" {
			out.Detail = "the attached evidence did not verify"
		}
	default: // unavailable
		out.Status = frameworkv1.ProvenanceStatus_PROVENANCE_UNVERIFIED
		out.Detail = "the provenance verifier is unavailable; this is not a verification failure"
		if res.Detail != "" {
			out.Detail += ": " + res.Detail
		}
	}
	return out
}

func hashFileContext(ctx context.Context, name string, max int64) (string, error) {
	f, err := os.Open(name)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, 64<<10)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, readErr := f.Read(buf)
		if n > 0 {
			total += int64(n)
			if total > max {
				return "", fmt.Errorf("file exceeds the %d-byte hash limit", max)
			}
			if _, err := h.Write(buf[:n]); err != nil {
				return "", err
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return "", readErr
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
