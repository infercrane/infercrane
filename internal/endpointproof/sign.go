package endpointproof

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/infercrane/infercrane/internal/passport"
)

// UnsignedNoKey is why a document carries no signature: no key was given.
const UnsignedNoKey = "no_signing_key"

// Document is the report and its signature, or why it has none.
type Document struct {
	Report         Report                    `json:"report"`
	Signature      *passport.DigestSignature `json:"signature"`
	UnsignedReason string                    `json:"unsigned_reason,omitempty"`
}

// Seal sets the report's content digest and, with a key, signs it.
func Seal(report Report, key ed25519.PrivateKey) (Document, error) {
	report.ReportDigest = ""
	body, err := json.Marshal(report)
	if err != nil {
		return Document{}, fmt.Errorf("encode proof: %w", err)
	}
	digest, _, err := passport.TrailingDigest(body, "report_digest")
	if err != nil {
		return Document{}, err
	}
	report.ReportDigest = digest
	document := Document{Report: report}
	if len(key) == 0 {
		document.UnsignedReason = UnsignedNoKey
		return document, nil
	}
	signature, err := passport.SignDigest(digest, key)
	if err != nil {
		return Document{}, fmt.Errorf("sign proof: %w", err)
	}
	document.Signature = &signature
	return document, nil
}

// Verified is what Verify established about a saved document.
type Verified struct {
	Digest  string `json:"digest"`
	KeyID   string `json:"key_id"`
	Verdict string `json:"verdict"`
	Pinned  bool   `json:"pinned"`
}

var errNotSaved = errors.New("not a saved endpoint proof: expected the JSON infercrane proof compare --out writes")

// Verify checks a saved document: its schema, the digest recomputed from its
// own bytes, the Ed25519 signature over that digest, and, with trusted set,
// that the trusted key signed it. Whitespace does not matter; any other change
// does.
func Verify(saved []byte, trusted ed25519.PublicKey) (Verified, error) {
	var document struct {
		Report         json.RawMessage           `json:"report"`
		Signature      *passport.DigestSignature `json:"signature"`
		UnsignedReason string                    `json:"unsigned_reason"`
	}
	decoder := json.NewDecoder(bytes.NewReader(saved))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&document); err != nil || len(document.Report) == 0 {
		return Verified{}, errNotSaved
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return Verified{}, errNotSaved
	}
	var head struct {
		SchemaVersion string `json:"schema_version"`
		Verdict       string `json:"verdict"`
	}
	if err := json.Unmarshal(document.Report, &head); err != nil {
		return Verified{}, fmt.Errorf("read proof: %w", err)
	}
	if head.SchemaVersion != SchemaVersion {
		return Verified{}, fmt.Errorf("unsupported proof schema %q: this CLI verifies %s", head.SchemaVersion, SchemaVersion)
	}
	computed, stated, err := passport.TrailingDigest(document.Report, "report_digest")
	if err != nil {
		return Verified{}, err
	}
	if computed != stated {
		return Verified{}, fmt.Errorf("the proof was changed: its content digest is %s, not the %s it states", computed, stated)
	}
	if document.Signature == nil {
		return Verified{}, errors.New("the proof is not signed: it was saved without --key")
	}
	if document.Signature.Digest != computed {
		return Verified{}, fmt.Errorf("the signature is for proof %s, not this proof (%s)", document.Signature.Digest, computed)
	}
	if err = passport.VerifyDigest(*document.Signature); err != nil {
		return Verified{}, fmt.Errorf("the signature is not valid: %w", err)
	}
	verified := Verified{Digest: computed, KeyID: document.Signature.KeyID, Verdict: head.Verdict}
	if len(trusted) > 0 {
		if passport.KeyID(trusted) != document.Signature.KeyID {
			return Verified{}, fmt.Errorf("signed by key %s, not the key you trust (%s)", document.Signature.KeyID, passport.KeyID(trusted))
		}
		signer, _ := passport.DecodePublicKey(document.Signature.PublicKey)
		if !signer.Equal(trusted) {
			return Verified{}, errors.New("signed by a different key with the same key ID as the key you trust")
		}
		verified.Pinned = true
	}
	return verified, nil
}
