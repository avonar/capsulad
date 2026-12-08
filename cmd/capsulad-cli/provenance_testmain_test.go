package main

import (
	"os"
	"testing"

	"capsulad/internal/provenance"
)

// CLI tests never contact the online verifier by default; a test that needs a
// fixture verifier installs provenanceClientForTest itself.
func TestMain(m *testing.M) {
	provenanceClientForTest = func() (*provenance.Client, error) { return nil, nil }
	os.Exit(m.Run())
}
