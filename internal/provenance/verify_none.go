//go:build !provenance

package provenance

import "errors"

// verifierAvailable is false in the default build: the Sigstore verifier is
// compiled in only with -tags provenance (make PROVENANCE=1). Verify then
// reports declared evidence as PROVENANCE_UNVERIFIED with a detail naming the
// build; it never reports a package as verified.
const verifierAvailable = false

var errNoVerifier = errors.New("this capsulad build has no Sigstore verifier")

// verifyBundle is never reached in this build (Verify checks
// verifierAvailable first); it fails closed if it ever is.
func verifyBundle(_, _, _, _, _ string, _ []byte) (verifyOutcome, error) {
	return verifyOutcome{}, errNoVerifier
}
