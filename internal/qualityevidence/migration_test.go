package qualityevidence

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/passport"
)

func TestMigrationVerdictIsSignedAndTamperEvident(t *testing.T) {
	_, key, err := passport.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	verdict := MigrationVerdict{Schema: MigrationVerdictSchema, CampaignID: "c", Endpoint: "support-bot", BindingID: "b", CandidateDeployment: "qwen-opt", CandidateRevisionID: "rev", ReferenceEvidenceDigest: "sha256:" + strings.Repeat("a", 64), CandidateEvidenceDigest: "sha256:" + strings.Repeat("b", 64), Suite: "s", SuiteVersion: "1", Evaluator: "infercrane-graded", EvaluatorVersion: "1", MarginPercent: 5, Verdict: "PASS", Code: "quality_within_policy", CandidateScore: 0.97, EvaluatedAt: time.Now().UTC().Truncate(time.Second)}
	envelope, err := passport.Sign(verdict, key)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeMigrationVerdict(envelope)
	if err != nil || decoded.Verdict != "PASS" || decoded.CandidateRevisionID != "rev" {
		t.Fatalf("decoded=%+v err=%v", decoded, err)
	}
	tampered := envelope
	tampered.PayloadJSON = strings.Replace(envelope.PayloadJSON, `"PASS"`, `"BLOCK"`, 1)
	if _, err = DecodeMigrationVerdict(tampered); err == nil {
		t.Fatal("a tampered verdict verified")
	}
	for name, edit := range map[string]func(*MigrationVerdict){
		"schema":  func(v *MigrationVerdict) { v.Schema = "other" },
		"verdict": func(v *MigrationVerdict) { v.Verdict = "MAYBE" },
		"digest":  func(v *MigrationVerdict) { v.ReferenceEvidenceDigest = "nope" },
		"margin":  func(v *MigrationVerdict) { v.MarginPercent = 0 },
		"binding": func(v *MigrationVerdict) { v.BindingID = "" },
		"baseline deployment without its revision": func(v *MigrationVerdict) { v.BaselineDeploymentID = "dep-big" },
		"baseline revision without its deployment": func(v *MigrationVerdict) { v.BaselineRevisionID = "rev-big" },
	} {
		invalid := verdict
		edit(&invalid)
		signed, _ := passport.Sign(invalid, key)
		if _, err = DecodeMigrationVerdict(signed); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
}

// A verdict against an open model names the baseline revision that answered;
// a verdict signed before those fields existed still verifies, with neither.
func TestMigrationVerdictPinsAnOpenModelBaseline(t *testing.T) {
	_, key, err := passport.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	base := MigrationVerdict{Schema: MigrationVerdictSchema, CampaignID: "c", Endpoint: "support-bot", BindingID: "b", CandidateDeployment: "qwen-opt", CandidateRevisionID: "rev", ReferenceEvidenceDigest: "sha256:" + strings.Repeat("a", 64), CandidateEvidenceDigest: "sha256:" + strings.Repeat("b", 64), Suite: "s", SuiteVersion: "1", Evaluator: "infercrane-graded", EvaluatorVersion: "1", MarginPercent: 5, Verdict: "PASS", Code: "quality_within_policy", CandidateScore: 0.97, EvaluatedAt: time.Now().UTC().Truncate(time.Second)}
	pinned := base
	pinned.BaselineDeploymentID, pinned.BaselineRevisionID = "dep-big", "rev-big"
	envelope, err := passport.Sign(pinned, key)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeMigrationVerdict(envelope)
	if err != nil || decoded.BaselineDeploymentID != "dep-big" || decoded.BaselineRevisionID != "rev-big" {
		t.Fatalf("decoded=%+v err=%v", decoded, err)
	}
	if tampered := strings.Replace(envelope.PayloadJSON, `"rev-big"`, `"rev-new"`, 1); tampered == envelope.PayloadJSON {
		t.Fatal("the pin is not in the signed payload")
	}
	// The JSON a verdict had before the pin existed, signed as it was then.
	earlier := `{"schema":"infercrane.dev/migration-quality-verdict/v1","campaign_id":"c","endpoint":"support-bot","binding_id":"b","candidate_deployment":"qwen-opt","candidate_revision_id":"rev","reference_evidence_digest":"sha256:` + strings.Repeat("a", 64) + `","candidate_evidence_digest":"sha256:` + strings.Repeat("b", 64) + `","suite":"s","suite_version":"1","evaluator":"infercrane-graded","evaluator_version":"1","margin_percent":5,"verdict":"PASS","code":"quality_within_policy","candidate_score":0.97,"evaluated_at":"2026-11-27T10:00:00Z"}`
	signed, err := passport.Sign(json.RawMessage(earlier), key)
	if err != nil {
		t.Fatal(err)
	}
	if decoded, err = DecodeMigrationVerdict(signed); err != nil || decoded.BaselineDeploymentID != "" || decoded.BindingID != "b" {
		t.Fatalf("an earlier verdict: %+v err=%v", decoded, err)
	}
	if body, _ := passport.Sign(base, key); strings.Contains(body.PayloadJSON, "baseline_") {
		t.Fatalf("a closed-API verdict writes baseline fields: %s", body.PayloadJSON)
	}
}
