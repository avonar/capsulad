package daemon

import (
	"context"

	"google.golang.org/grpc/status"
	"time"

	frameworkv1 "capsulad/gen/go/capsulad/framework/v1"
	"capsulad/internal/artifact"
	"capsulad/internal/provenance"
	"capsulad/internal/registry"
	"capsulad/internal/uichanges"
)

// acquireProvenance takes one bounded hashing/remote slot for an install-time
// check. Focused Daemon literals have no semaphore; production daemons do.
func (d *Daemon) acquireProvenance(ctx context.Context) (func(), error) {
	if d.provSem == nil {
		return func() {}, nil
	}
	select {
	case d.provSem <- struct{}{}:
		return func() { <-d.provSem }, nil
	case <-ctx.Done():
		return nil, status.FromContextError(ctx.Err()).Err()
	}
}

func receiptResult(r provenance.Receipt) *frameworkv1.BinaryProvenanceResult {
	st := frameworkv1.ProvenanceStatus_PROVENANCE_UNVERIFIED
	switch r.Status {
	case provenance.InstallVerified:
		st = frameworkv1.ProvenanceStatus_PROVENANCE_VERIFIED
	case provenance.InstallNotProvided:
		st = frameworkv1.ProvenanceStatus_PROVENANCE_NOT_PROVIDED
	case provenance.InstallVerificationFailed:
		st = frameworkv1.ProvenanceStatus_PROVENANCE_VERIFICATION_FAILED
	}
	detail := r.Detail
	if r.Status == provenance.InstallNotConfigured {
		// Receipts written before the verifier became built in carry the old
		// "not configured" wording; it no longer describes anything the user
		// can change.
		detail = "this installation was not checked online; select Verify to check now"
	}
	return &frameworkv1.BinaryProvenanceResult{AppId: r.AppID, Status: st, Detail: detail, SubjectSha256Hex: r.SubjectSHA256, VerifiedRepository: r.VerifiedRepository, VerifiedRepositoryId: r.VerifiedRepositoryID, VerifiedWorkflow: r.VerifiedWorkflow, VerifiedCommitSha: r.VerifiedCommitSHA, VerifiedAtUnixMs: uint64(r.VerifiedAtUnixMS), TrustedRootCurrent: r.TrustedRootCurrent}
}
func (d *Daemon) recordInstallProvenance(app *registry.App, out provenance.InstallOutcome) {
	r := out.InstallReceipt(app.ID(), app.Manifest.Version)
	if d.provReceipts != nil {
		if err := d.provReceipts.Put(r); err != nil {
			d.logs.Warnf("provenance", "", "write receipt: %v", err)
		}
	}
	ent := &provCacheEntry{app: app, done: make(chan struct{}), result: receiptResult(r)}
	close(ent.done)
	d.provMu.Lock()
	d.provCache[app.ID()] = ent
	d.provMu.Unlock()
}
func (d *Daemon) rebindProvenanceCache(changed string) {
	d.provMu.Lock()
	defer d.provMu.Unlock()
	for id, ent := range d.provCache {
		app, ok := d.reg.Get(id)
		if !ok || id == changed {
			delete(d.provCache, id)
			continue
		}
		select {
		case <-ent.done:
			if ent.result != nil && ent.app.Dir == app.Dir && ent.app.Manifest.Version == app.Manifest.Version {
				ent.app = app
			} else {
				delete(d.provCache, id)
			}
		default:
			delete(d.provCache, id)
		}
	}
}
func (d *Daemon) restoreInstallProvenance() {
	if d.provReceipts == nil {
		return
	}
	published := false
	for _, r := range d.provReceipts.All() {
		if d.ctx.Err() != nil {
			return
		}
		d.pkgMu.Lock()
		app, ok := d.reg.Get(r.AppID)
		if !ok || app.Manifest.Version != r.Version || app.Dir == "" {
			d.pkgMu.Unlock()
			continue
		}
		d.pkgMu.Unlock()
		select {
		case d.provSem <- struct{}{}:
		case <-d.ctx.Done():
			return
		}
		ctx, cancel := context.WithTimeout(d.ctx, 60*time.Second)
		digest, err := artifact.DigestContext(ctx, app.Dir)
		cancel()
		<-d.provSem
		if err != nil || digest != r.Digest {
			continue
		}
		if r.Status == provenance.InstallVerified &&
			(d.prov == nil || r.VerifierFingerprint == "" || r.VerifierFingerprint != d.prov.Fingerprint() ||
				r.SignerFingerprint == "" || r.SignerFingerprint != d.prov.SignerFingerprint()) {
			r.Status = provenance.InstallUnavailable
			r.Detail = "the saved verification used a different verifier or signing policy"
			r.VerifiedRepository = ""
			r.VerifiedRepositoryID = ""
			r.VerifiedWorkflow = ""
			r.VerifiedCommitSHA = ""
			r.VerifiedAtUnixMS = 0
			r.TrustedRootCurrent = false
		}
		d.pkgMu.Lock()
		current, ok := d.reg.Get(r.AppID)
		if ok && current == app {
			d.provMu.Lock()
			if d.provCache[r.AppID] == nil {
				ent := &provCacheEntry{app: app, done: make(chan struct{}), result: receiptResult(r)}
				close(ent.done)
				d.provCache[r.AppID] = ent
				published = true
			}
			d.provMu.Unlock()
		}
		d.pkgMu.Unlock()
	}
	if published && d.uiChanges != nil && d.ctx.Err() == nil {
		d.uiChanges.Publish(uichanges.Apps)
	}
}
