package daemon

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	frameworkv1 "capsulad/gen/go/capsulad/framework/v1"
	"capsulad/internal/manifest"
	"capsulad/internal/registry"
)

// provenanceConcurrency bounds the install-time hashing and remote lookups
// across every caller, including the offline CLI install path.
const provenanceConcurrency = 2

// provCacheEntry binds one completed install-time provenance record to the
// exact registry identity it was computed for. Reads never hash a package or
// contact the verifier: an entry is written by a package install or by the
// startup receipt restore, and a registry replacement invalidates it.
type provCacheEntry struct {
	app    *registry.App
	result *frameworkv1.BinaryProvenanceResult
}

func unverifiedProvenance(appID, detail string) *frameworkv1.BinaryProvenanceResult {
	return &frameworkv1.BinaryProvenanceResult{
		AppId: appID, Status: frameworkv1.ProvenanceStatus_PROVENANCE_UNVERIFIED, Detail: detail,
	}
}

func builtinProvenance(appID string) *frameworkv1.BinaryProvenanceResult {
	return &frameworkv1.BinaryProvenanceResult{
		AppId:  appID,
		Status: frameworkv1.ProvenanceStatus_PROVENANCE_BUILT_IN,
		Detail: "compiled into capsulad; covered by the running core binary rather than a package install record",
	}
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

// binaryProvenance answers one GetBinaryProvenance call from the install-time
// record only. Provenance is verified once, while a package is staged, and the
// verdict is persisted; this read never rechecks an installed app and never
// contacts the verifier.
func (d *Daemon) binaryProvenance(ctx context.Context, appID string) (*frameworkv1.BinaryProvenanceResult, error) {
	// The identity/cache read is serialized with package swaps too: an install
	// renames the new tree into place before its rescan publishes new pointers.
	// Everything under the lock is in-memory.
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
	if app.Manifest.Entrypoint.Runtime == manifest.RuntimeBuiltin {
		d.pkgMu.Unlock()
		return builtinProvenance(appID), nil
	}

	d.provMu.Lock()
	ent := d.provCache[appID]
	if ent != nil && ent.app != app {
		delete(d.provCache, appID)
		ent = nil
	}
	var res *frameworkv1.BinaryProvenanceResult
	if ent != nil {
		res = cloneProvenance(ent.result)
	}
	d.provMu.Unlock()
	d.pkgMu.Unlock()

	if res == nil {
		return unverifiedProvenance(appID, "no install provenance record; reinstall the app to record build evidence"), nil
	}
	return res, nil
}
