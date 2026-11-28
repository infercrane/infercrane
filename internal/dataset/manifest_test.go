package dataset

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/licensereview"
)

var created = time.Date(2026, 11, 26, 9, 0, 0, 0, time.UTC)

const digest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"

func capturedPrompts() Manifest {
	return Manifest{
		Schema: SchemaV1, Name: "support-chat-prompts", Version: "2026-11-26",
		Kind: KindPrompts, Source: SourceCapture, Uses: []Use{UseTraining},
		Location:      Location{Kind: LocationBucket, URI: "s3://acme-ml/infercrane/support-chat/2026-11-26"},
		ContentDigest: digest, Records: 9000, Bytes: 18 << 20,
		License:    License{SPDX: CustomerOwned},
		Authorship: Authorship{WrittenBy: WrittenByPeople},
		Consent:    &Consent{Endpoint: "support-chat", CaptureID: "cap-01", TurnedOnAt: created.Add(-25 * 24 * time.Hour), SampleRate: 0.01},
		CreatedAt:  created, ExpiresAt: created.Add(90 * 24 * time.Hour),
		DerivedFrom: []string{"sha256:2222222222222222222222222222222222222222222222222222222222222222"},
	}
}

func openGSM8K() Manifest {
	return Manifest{
		Schema: SchemaV1, Name: "gsm8k-train-3000", Version: "seed-20261126",
		Kind: KindPrompts, Source: SourceOpen, Uses: []Use{UseTraining},
		Location:      Location{Kind: LocationVolume, URI: "pvc://inference/datasets/gsm8k/train-3000"},
		Origin:        &Location{Kind: LocationHuggingFace, URI: "openai/gsm8k", Revision: "740312add88f781978c0658806c59bc2815b9866"},
		ContentDigest: digest, Records: 3000, Bytes: 1 << 20,
		License:    License{SPDX: "MIT", Source: "https://huggingface.co/datasets/openai/gsm8k", ReadOn: "2026-11-26"},
		Authorship: Authorship{WrittenBy: WrittenByPeople},
		CreatedAt:  created,
	}
}

func TestValidManifests(t *testing.T) {
	agentLocal := capturedPrompts()
	agentLocal.Kind, agentLocal.Source, agentLocal.Uses, agentLocal.Consent = KindGraded, SourceFile, []Use{UseEvaluation}, nil
	agentLocal.Location = Location{Kind: LocationAgentLocal, URI: "local:support-graded"}

	capture := capturedPrompts()
	capture.Kind, capture.ExpiresAt, capture.DerivedFrom = KindCapture, created.Add(14*24*time.Hour), nil
	capture.Location = Location{Kind: LocationVolume, URI: "pvc://inference/captures/support-chat"}

	closedAPIAllowed := capturedPrompts()
	closedAPIAllowed.Kind, closedAPIAllowed.Source, closedAPIAllowed.Consent = KindPairs, SourceFile, nil
	closedAPIAllowed.Authorship = Authorship{WrittenBy: WrittenByMixed, Generators: []Generator{{Model: "gpt-4.1-mini", Terms: TermsClosedAPI, TrainingAllowed: true}}}

	shareAlikeForEvaluation := openGSM8K()
	shareAlikeForEvaluation.Uses, shareAlikeForEvaluation.Kind = []Use{UseEvaluation}, KindPrompts
	shareAlikeForEvaluation.License.SPDX = "CC-BY-SA-3.0"

	closedAPIOpenForEvaluation := openGSM8K()
	closedAPIOpenForEvaluation.Uses = []Use{UseEvaluation}
	closedAPIOpenForEvaluation.Authorship = Authorship{WrittenBy: WrittenByModels, Generators: []Generator{{Model: "gpt-3.5-turbo", Terms: TermsClosedAPI}}}

	openModelWritten := openGSM8K()
	openModelWritten.Authorship = Authorship{WrittenBy: WrittenByModels, Generators: []Generator{{Model: "Qwen/Qwen3-8B", Terms: "Apache-2.0"}}}

	for name, manifest := range map[string]Manifest{
		"captured prompts for training":        capturedPrompts(),
		"graded set beside the agent":          agentLocal,
		"capture within 30 days":               capture,
		"closed API text the customer allowed": closedAPIAllowed,
		"open dataset for training":            openGSM8K(),
		"share-alike set for evaluation":       shareAlikeForEvaluation,
		"open closed-API text for evaluation":  closedAPIOpenForEvaluation,
		"open text written by an open model":   openModelWritten,
	} {
		if err := manifest.Validate(licensereview.Default()); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestRefusedManifests(t *testing.T) {
	cases := map[string]struct {
		edit func(*Manifest)
		base func() Manifest
		want string
	}{
		"evaluation set trained on": {base: capturedPrompts, want: "never trained on", edit: func(m *Manifest) {
			m.Kind = KindGraded
		}},
		"task set trained on": {base: openGSM8K, want: "never trained on", edit: func(m *Manifest) {
			m.Kind, m.Uses = KindTask, []Use{UseEvaluation, UseTraining}
		}},
		"repeated use": {base: capturedPrompts, want: "repeated use", edit: func(m *Manifest) {
			m.Uses = []Use{UseTraining, UseTraining}
		}},
		"customer content without expiry": {base: capturedPrompts, want: "needs an expiry", edit: func(m *Manifest) {
			m.ExpiresAt = time.Time{}
		}},
		"customer content under another licence": {base: capturedPrompts, want: CustomerOwned, edit: func(m *Manifest) {
			m.License = License{SPDX: "MIT"}
		}},
		"capture kept 31 days": {base: capturedPrompts, want: "at most 30 days", edit: func(m *Manifest) {
			m.Kind, m.ExpiresAt = KindCapture, created.Add(31*24*time.Hour)
		}},
		"kept set past a year": {base: capturedPrompts, want: "at most 365 days", edit: func(m *Manifest) {
			m.ExpiresAt = created.Add(366 * 24 * time.Hour)
		}},
		"captured set without consent": {base: capturedPrompts, want: "names its capture", edit: func(m *Manifest) {
			m.Consent = nil
		}},
		"consent after the set": {base: capturedPrompts, want: "before the set was made", edit: func(m *Manifest) {
			m.Consent.TurnedOnAt = created.Add(time.Hour)
		}},
		"sample rate zero": {base: capturedPrompts, want: "sample rate", edit: func(m *Manifest) {
			m.Consent.SampleRate = 0
		}},
		"closed API text without the customer's decision": {base: capturedPrompts, want: "agreement allows it", edit: func(m *Manifest) {
			m.Authorship = Authorship{WrittenBy: WrittenByModels, Generators: []Generator{{Model: "claude-sonnet", Terms: TermsClosedAPI}}}
		}},
		"file named a capture": {base: capturedPrompts, want: "not a capture", edit: func(m *Manifest) {
			m.Source = SourceFile
		}},
		"open dataset not pinned": {base: openGSM8K, want: "40-character commit", edit: func(m *Manifest) {
			m.Origin.Revision = "main"
		}},
		"open dataset without origin": {base: openGSM8K, want: "origin", edit: func(m *Manifest) {
			m.Origin = nil
		}},
		"open dataset licence read from http": {base: openGSM8K, want: "https URL", edit: func(m *Manifest) {
			m.License.Source = "http://huggingface.co/datasets/openai/gsm8k"
		}},
		"open dataset without read date": {base: openGSM8K, want: "date it was read", edit: func(m *Manifest) {
			m.License.ReadOn = "26 Nov"
		}},
		"non-commercial licence": {base: openGSM8K, want: "not reviewed for dataset-evaluation", edit: func(m *Manifest) {
			m.Uses, m.License.SPDX = []Use{UseEvaluation}, "CC-BY-NC-4.0"
		}},
		"share-alike licence for training": {base: openGSM8K, want: "not reviewed for dataset-training", edit: func(m *Manifest) {
			m.License.SPDX = "CC-BY-SA-4.0"
		}},
		"unknown licence": {base: openGSM8K, want: "not reviewed for", edit: func(m *Manifest) {
			m.License.SPDX = "other"
		}},
		"open dataset by unknown authors for training": {base: openGSM8K, want: "authors are unknown", edit: func(m *Manifest) {
			m.Authorship = Authorship{WrittenBy: WrittenByUnknown}
		}},
		"open closed-API text for training": {base: openGSM8K, want: "evaluation only", edit: func(m *Manifest) {
			m.Authorship = Authorship{WrittenBy: WrittenByModels, Generators: []Generator{{Model: "gpt-4", Terms: TermsClosedAPI}}}
		}},
		"open dataset claiming the customer's decision": {base: openGSM8K, want: "never recorded for an open dataset", edit: func(m *Manifest) {
			m.Uses = []Use{UseEvaluation}
			m.Authorship = Authorship{WrittenBy: WrittenByModels, Generators: []Generator{{Model: "gpt-4", Terms: TermsClosedAPI, TrainingAllowed: true}}}
		}},
		"models without generators": {base: openGSM8K, want: "generating models", edit: func(m *Manifest) {
			m.Authorship = Authorship{WrittenBy: WrittenByModels}
		}},
		"training_allowed on open terms": {base: capturedPrompts, want: "closed API's terms only", edit: func(m *Manifest) {
			m.Authorship = Authorship{WrittenBy: WrittenByModels, Generators: []Generator{{Model: "Qwen/Qwen3-8B", Terms: "Apache-2.0", TrainingAllowed: true}}}
		}},
		"customer content with an origin": {base: capturedPrompts, want: "only an open dataset", edit: func(m *Manifest) {
			m.Origin = &Location{Kind: LocationHuggingFace, URI: "openai/gsm8k", Revision: "740312add88f781978c0658806c59bc2815b9866"}
		}},
		"bucket outside s3 or gs": {base: capturedPrompts, want: "s3:// or gs://", edit: func(m *Manifest) {
			m.Location.URI = "https://acme-ml.s3.amazonaws.com/prompts"
		}},
		"volume path escapes": {base: capturedPrompts, want: "pvc://", edit: func(m *Manifest) {
			m.Location = Location{Kind: LocationVolume, URI: "pvc://inference/prompts/../secrets"}
		}},
		"revision on a bucket": {base: capturedPrompts, want: "only a Hugging Face location", edit: func(m *Manifest) {
			m.Location.Revision = "740312add88f781978c0658806c59bc2815b9866"
		}},
		"unknown location kind": {base: capturedPrompts, want: "location kind", edit: func(m *Manifest) {
			m.Location = Location{Kind: "infercrane-hosted", URI: "sets/support"}
		}},
		"parent named by text": {base: capturedPrompts, want: "sha256 digest", edit: func(m *Manifest) {
			m.DerivedFrom = []string{"support-chat-capture"}
		}},
		"no records": {base: capturedPrompts, want: "content digest", edit: func(m *Manifest) {
			m.Records = 0
		}},
		"expires before created": {base: openGSM8K, want: "expires before", edit: func(m *Manifest) {
			m.ExpiresAt = created.Add(-time.Hour)
		}},
		"unknown source": {base: capturedPrompts, want: "source must be", edit: func(m *Manifest) {
			m.Source = "scraped"
		}},
		"unknown kind": {base: capturedPrompts, want: "unknown kind", edit: func(m *Manifest) {
			m.Kind = "web_crawl"
		}},
		"wrong schema": {base: capturedPrompts, want: "schema", edit: func(m *Manifest) {
			m.Schema = "infercrane.dev/dataset/v0"
		}},
		"upper-case name": {base: capturedPrompts, want: "lowercase name", edit: func(m *Manifest) {
			m.Name = "Support Chat"
		}},
	}
	for name, test := range cases {
		manifest := test.base()
		test.edit(&manifest)
		err := manifest.Validate(licensereview.Default())
		if err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: got %v, want an error containing %q", name, err, test.want)
		}
	}
}

func TestDecodeManifestHoldsNoText(t *testing.T) {
	raw, err := json.Marshal(capturedPrompts())
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeManifest(raw, licensereview.Default())
	if err != nil {
		t.Fatalf("round trip: %v", err)
	}
	if decoded.Name != "support-chat-prompts" || decoded.Consent == nil || !decoded.ExpiresAt.Equal(capturedPrompts().ExpiresAt) {
		t.Fatalf("round trip lost fields: %+v", decoded)
	}

	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	fields["sample_prompts"] = []string{"My invoice shows two charges."}
	withText, _ := json.Marshal(fields)
	if _, err := DecodeManifest(withText, licensereview.Default()); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("a manifest carrying text must be refused, got %v", err)
	}

	if _, err := DecodeManifest(append(append([]byte(nil), raw...), raw...), licensereview.Default()); err == nil {
		t.Fatal("two manifests in one body must be refused")
	}
	if _, err := DecodeManifest(make([]byte, MaxManifestBytes+1), licensereview.Default()); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("an oversized manifest must be refused, got %v", err)
	}

	open, _ := json.Marshal(openGSM8K())
	if strings.Contains(string(open), "expires_at") {
		t.Fatalf("an open dataset without expiry must not write a zero expiry: %s", open)
	}
}

func TestLocationsAndLicenceURLsCannotCarryText(t *testing.T) {
	reviewed := licensereview.Default()
	atLimit := capturedPrompts()
	atLimit.Location.URI = "s3://acme-ml/" + strings.Repeat("a", MaxLocationBytes-len("s3://acme-ml/"))
	if err := atLimit.Validate(reviewed); err != nil {
		t.Fatalf("a bucket path of %d characters: %v", MaxLocationBytes, err)
	}
	over := capturedPrompts()
	over.Location.URI = atLimit.Location.URI + "b"
	if err := over.Validate(reviewed); err == nil || !strings.Contains(err.Error(), "at most 512 characters") {
		t.Fatalf("a bucket path over the limit: %v", err)
	}
	for name, source := range map[string]string{
		"user":        "https://reader:secret@huggingface.co/datasets/openai/gsm8k",
		"query":       "https://huggingface.co/datasets/openai/gsm8k?note=My+invoice+shows+two+charges",
		"empty query": "https://huggingface.co/datasets/openai/gsm8k?",
		"too long":    "https://huggingface.co/" + strings.Repeat("x", MaxLocationBytes),
	} {
		manifest := openGSM8K()
		manifest.License.Source = source
		if err := manifest.Validate(reviewed); err == nil || !strings.Contains(err.Error(), "without a user or a query") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestRegistrationCountsRetentionFromTheControlPlanesClock(t *testing.T) {
	now := created.Add(2 * time.Hour)
	kept := capturedPrompts()
	capture := capturedPrompts()
	capture.Kind, capture.ExpiresAt, capture.DerivedFrom = KindCapture, created.Add(30*24*time.Hour), nil
	if err := kept.CheckRegistration(now); err != nil {
		t.Fatal(err)
	}
	if err := capture.CheckRegistration(now); err != nil {
		t.Fatal(err)
	}
	future := capturedPrompts()
	future.CreatedAt, future.ExpiresAt = now.Add(10*time.Minute), now.Add(20*24*time.Hour)
	expired := capturedPrompts()
	expired.CreatedAt, expired.ExpiresAt = now.Add(-400*24*time.Hour), now.Add(-40*24*time.Hour)
	ahead := capture
	ahead.CreatedAt, ahead.ExpiresAt = now.Add(4*time.Minute), now.Add(4*time.Minute+30*24*time.Hour)
	for name, test := range map[string]struct {
		manifest Manifest
		want     string
	}{
		"made after now":                       {future, "made after the control plane's time"},
		"already expired":                      {expired, "already expired"},
		"a capture 30 days from a clock ahead": {ahead, "at most 30 days from its registration"},
	} {
		if err := test.manifest.CheckRegistration(now); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	open := openGSM8K()
	if err := open.CheckRegistration(now); err != nil {
		t.Fatalf("an open dataset has no customer retention: %v", err)
	}
}

func TestARebuiltManifestHasTheSameIdentity(t *testing.T) {
	first := capturedPrompts()
	rebuilt := capturedPrompts()
	rebuilt.CreatedAt, rebuilt.ExpiresAt = created.Add(time.Hour), created.Add(60*24*time.Hour)
	moved := capturedPrompts()
	moved.Location.URI += "-v2"
	identity := func(m Manifest) string {
		value, err := m.Identity()
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	if identity(first) != identity(rebuilt) || identity(first) == identity(moved) || !strings.HasPrefix(identity(first), "sha256:") {
		t.Fatalf("identities: %s %s %s", identity(first), identity(rebuilt), identity(moved))
	}
	if first.CreatedAt.IsZero() {
		t.Fatal("Identity must not change the manifest it reads")
	}
}
