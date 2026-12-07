// Package provenancetest supplies in-process ECDSA P-384 response-signing
// fixtures for daemon, CLI and provenance client tests. It deliberately does
// not import the provenance package so same-package provenance tests can use it
// without an import cycle. Production code never imports this package.
package provenancetest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
)

// signatureHeader mirrors the provenance wire header. The client verifies it,
// so a divergence fails every fixture test.
const signatureHeader = "X-Capsulad-Provenance-Signature"

// GenerateKey returns a fresh P-384 key usable as a verifier response signer.
func GenerateKey() (*ecdsa.PrivateKey, error) {
	return ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
}

// Sign returns the unpadded base64url ASN.1 DER signature of SHA-384 over body.
func Sign(key *ecdsa.PrivateKey, body []byte) (string, error) {
	if key == nil {
		return "", errors.New("provenancetest: nil signing key")
	}
	digest := sha512.Sum384(body)
	signature, err := ecdsa.SignASN1(rand.Reader, key, digest[:])
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(signature), nil
}

// WriteSignedBody writes body with the provenance signature header. It is the
// primitive used when a test needs full control over the exact bytes.
func WriteSignedBody(w http.ResponseWriter, key *ecdsa.PrivateKey, status int, body []byte) error {
	signature, err := Sign(key, body)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set(signatureHeader, signature)
	w.WriteHeader(status)
	_, err = w.Write(body)
	return err
}

// WriteSignedJSON adds nonce to fields when nonEmpty (unless the caller already
// set a nonce), marshals it, and writes it with a valid signature.
func WriteSignedJSON(w http.ResponseWriter, key *ecdsa.PrivateKey, nonce string, status int, fields map[string]any) error {
	body := make(map[string]any, len(fields)+1)
	for k, v := range fields {
		body[k] = v
	}
	if nonce != "" {
		if _, set := body["nonce"]; !set {
			body["nonce"] = nonce
		}
	}
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	return WriteSignedBody(w, key, status, data)
}
