//go:build provenance

package provenance

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"

	protobundle "github.com/sigstore/protobuf-specs/gen/pb-go/bundle/v1"
	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/verify"
	"google.golang.org/protobuf/encoding/protojson"
)

// verifierAvailable reports that this build links the Sigstore verifier. The
// verifier (sigstore-go with its Rekor, TUF and OpenAPI dependencies) adds
// about 7 MB to the linux/arm64 daemon, so it is opt-in: build with
// -tags provenance (make PROVENANCE=1).
const verifierAvailable = true

// verifyBundle is the cryptographic core, separated so tests can verify a real
// Sigstore fixture without possessing its subject artifact.
func verifyBundle(bundlePath, trustedRootPath, repository, expectedWorkflow, algorithm string, digest []byte) (verifyOutcome, error) {
	line, err := firstJSONLine(bundlePath)
	if err != nil {
		return verifyOutcome{}, err
	}
	var pb protobundle.Bundle
	if err := protojson.Unmarshal([]byte(line), &pb); err != nil {
		return verifyOutcome{}, fmt.Errorf("parse attestation bundle: %w", err)
	}
	b, err := bundle.NewBundle(&pb)
	if err != nil {
		return verifyOutcome{}, fmt.Errorf("invalid Sigstore bundle: %w", err)
	}
	trusted, err := root.NewTrustedRootFromPath(trustedRootPath)
	if err != nil {
		return verifyOutcome{}, fmt.Errorf("trusted root: %w", err)
	}
	verifier, err := verify.NewSignedEntityVerifier(trusted,
		verify.WithTransparencyLog(1),
		verify.WithObserverTimestamps(1),
		verify.WithSignedCertificateTimestamps(1),
	)
	if err != nil {
		return verifyOutcome{}, fmt.Errorf("verifier: %w", err)
	}
	repo := regexp.QuoteMeta(repository)
	san := "^https://github\\.com/" + repo + "/"
	if expectedWorkflow != "" {
		san += regexp.QuoteMeta(expectedWorkflow) + "@refs/.+$"
	} else {
		san += ".+$"
	}
	identity, err := verify.NewShortCertificateIdentity("https://token.actions.githubusercontent.com", "", "", san)
	if err != nil {
		return verifyOutcome{}, fmt.Errorf("identity policy: %w", err)
	}
	policy := verify.NewPolicy(
		verify.WithArtifactDigest(algorithm, digest),
		verify.WithCertificateIdentity(identity),
	)
	result, err := verifier.Verify(b, policy)
	if err != nil {
		return verifyOutcome{}, fmt.Errorf("verification failed: %w", err)
	}
	out := verifyOutcome{}
	if result.Signature != nil && result.Signature.Certificate != nil {
		out.SAN = result.Signature.Certificate.SubjectAlternativeName
		out.Issuer = result.Signature.Certificate.CertificateIssuer
	}
	out.Repository, out.Workflow = parseGitHubSAN(out.SAN)
	if result.Statement != nil && result.Statement.Predicate != nil {
		var predicate map[string]any
		raw, err := protojson.Marshal(result.Statement.Predicate)
		if err == nil {
			_ = json.Unmarshal(raw, &predicate)
			out.CommitSHA = extractCommit(predicate)
		}
	}
	return out, nil
}

func parseGitHubSAN(san string) (repo, workflow string) {
	const prefix = "https://github.com/"
	if !strings.HasPrefix(san, prefix) {
		return "", ""
	}
	rest := strings.TrimPrefix(san, prefix)
	parts := strings.SplitN(rest, "/", 3)
	if len(parts) < 2 {
		return "", ""
	}
	repo = parts[0] + "/" + parts[1]
	if len(parts) == 3 {
		wf := parts[2]
		if i := strings.Index(wf, "@refs/"); i >= 0 {
			wf = wf[:i]
		}
		workflow = wf
	}
	return repo, workflow
}

func extractCommit(predicate map[string]any) string {
	// SLSA v0.2: invocation.environment.GITHUB_SHA
	if inv, ok := predicate["invocation"].(map[string]any); ok {
		if env, ok := inv["environment"].(map[string]any); ok {
			if sha, ok := env["GITHUB_SHA"].(string); ok {
				return sha
			}
		}
		if src, ok := inv["configSource"].(map[string]any); ok {
			if d, ok := src["digest"].(map[string]any); ok {
				for _, key := range []string{"sha1", "sha256"} {
					if v, ok := d[key].(string); ok {
						return v
					}
				}
			}
		}
	}
	// SLSA v1: buildDefinition.externalParameters.workflow.ref / resolvedDependencies
	if bd, ok := predicate["buildDefinition"].(map[string]any); ok {
		if ext, ok := bd["externalParameters"].(map[string]any); ok {
			if wf, ok := ext["workflow"].(map[string]any); ok {
				if ref, ok := wf["ref"].(string); ok {
					return ref
				}
			}
		}
	}
	return ""
}

func firstJSONLine(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read attestation bundle: %w", err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, "{") {
			return "", fmt.Errorf("attestation bundle line is not a JSON object")
		}
		return line, nil
	}
	return "", fmt.Errorf("attestation bundle is empty")
}
