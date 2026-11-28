// Package dataset describes an evaluation or training set without holding
// any of its text. A manifest names where the set lives in the customer's
// account, what it may be used for, its licence, who wrote it, and when it
// expires. The checks here are the rules of the Data area design
// (docs/architecture/data-area.mdx): a set is the customer's own content,
// with the owner's licence and an expiry; a capture always has consent and
// at most 30 days; and an evaluation set is never trained on. Open datasets
// need reviewed licences and are not registered yet.
package dataset

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/infercrane/infercrane/internal/modelcheck"
	"github.com/infercrane/infercrane/internal/modelimport"
)

// SchemaV1 is the manifest schema this package reads.
const SchemaV1 = "infercrane.dev/dataset/v1"

// MaxManifestBytes bounds a manifest. A manifest holds names, counts,
// digests, a licence, and times, never text.
const MaxManifestBytes = 64 << 10

// Kind is what a set holds.
type Kind string

const (
	// KindCapture is prompts sampled from an endpoint after an operator
	// turned capture on.
	KindCapture Kind = "capture"
	// KindPrompts is prompts the current model answers for training, or
	// held-out prompts for a check.
	KindPrompts Kind = "prompt_set"
	// KindPairs is prompts with the answers to learn.
	KindPairs Kind = "pairs_set"
	// KindGraded is prompts with the answers that count as right.
	KindGraded Kind = "graded_eval_set"
	// KindTask is items with one gold number or letter.
	KindTask Kind = "task_set"
)

// Source is where a set came from.
type Source string

const (
	SourceCapture Source = "traffic_capture"
	SourceFile    Source = "customer_file"
)

// Use is what a set may be read for.
type Use string

const (
	UseTraining   Use = "training"
	UseEvaluation Use = "evaluation"
)

// Location kinds.
const (
	// LocationVolume is a PersistentVolumeClaim in the customer's cluster:
	// pvc://NAMESPACE/CLAIM/PATH.
	LocationVolume = "customer-volume"
	// LocationBucket is the customer's s3:// or gs:// bucket.
	LocationBucket = "customer-bucket"
	// LocationAgentLocal is a set kept beside an InferCrane agent,
	// local:NAME, as the agent's local eval sets are.
	LocationAgentLocal = "agent-local"
	// LocationHuggingFace is the customer's OWNER/NAME repository pinned to a
	// 40-character commit.
	LocationHuggingFace = "hugging-face"
)

// CustomerOwned is the licence of content the customer owns.
const CustomerOwned = "LicenseRef-Customer-Owned"

// Who wrote a set's text.
const (
	WrittenByPeople  = "people"
	WrittenByModels  = "models"
	WrittenByMixed   = "mixed"
	WrittenByUnknown = "unknown"
)

// TermsClosedAPI marks text written by a closed API's model, whose terms
// usually restrict training another model on it.
const TermsClosedAPI = "closed-api"

// Retention limits: from the creation time a manifest states, and from its
// registration with the control plane (CheckRegistration).
const (
	MaxCaptureRetention = 30 * 24 * time.Hour
	MaxKeptRetention    = 365 * 24 * time.Hour
)

// MaxRecords bounds a set's record count.
const MaxRecords = 10_000_000

// MaxLocationBytes bounds a location.
const MaxLocationBytes = 512

// MaxClockSkew is how far a manifest's creation time may run ahead of the
// control plane's clock.
const MaxClockSkew = 5 * time.Minute

var (
	namePattern     = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9._-]{0,62}[a-z0-9])?$`)
	versionPattern  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	commitPattern   = regexp.MustCompile(`^[0-9a-f]{40}$`)
	volumePattern   = regexp.MustCompile(`^pvc://[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?/[a-z0-9](?:[a-z0-9.-]{0,251}[a-z0-9])?(?:/[A-Za-z0-9._-]+)*$`)
	localPattern    = regexp.MustCompile(`^local:[a-z0-9][a-z0-9._-]{0,62}$`)
	modelPattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/:-]{0,127}$`)
	spdxPattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.+-]{0,63}$`)
	captureIDFormat = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
)

// Location is where a set's bytes are.
type Location struct {
	Kind     string `json:"kind"`
	URI      string `json:"uri"`
	Revision string `json:"revision,omitempty"`
}

// License is a set's licence: CustomerOwned for the customer's own content.
type License struct {
	SPDX string `json:"spdx"`
}

// Generator is a model that wrote some of a set's text, and that model's
// terms: an SPDX identifier, or TermsClosedAPI. TrainingAllowed records the
// customer's own decision that their agreement allows training on a closed
// API's text.
type Generator struct {
	Model           string `json:"model"`
	Terms           string `json:"terms"`
	TrainingAllowed bool   `json:"training_allowed,omitempty"`
}

// Authorship is who wrote a set's text.
type Authorship struct {
	WrittenBy  string      `json:"written_by"`
	Generators []Generator `json:"generators,omitempty"`
}

// Consent records the capture a set came from.
type Consent struct {
	Endpoint   string    `json:"endpoint"`
	CaptureID  string    `json:"capture_id"`
	TurnedOnAt time.Time `json:"turned_on_at"`
	SampleRate float64   `json:"sample_rate"`
}

// Manifest describes one set. It never holds text.
type Manifest struct {
	Schema        string     `json:"schema"`
	Name          string     `json:"name"`
	Version       string     `json:"version"`
	Kind          Kind       `json:"kind"`
	Source        Source     `json:"source"`
	Uses          []Use      `json:"uses"`
	Location      Location   `json:"location"`
	ContentDigest string     `json:"content_digest"`
	Records       int        `json:"records"`
	Bytes         int64      `json:"bytes"`
	License       License    `json:"license"`
	Authorship    Authorship `json:"authorship"`
	Consent       *Consent   `json:"consent,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
	ExpiresAt     time.Time  `json:"expires_at,omitzero"`
	DerivedFrom   []string   `json:"derived_from,omitempty"`
}

// DecodeManifest reads one manifest, refusing unknown fields, trailing data,
// and anything larger than MaxManifestBytes, then validates it.
func DecodeManifest(raw []byte) (Manifest, error) {
	if len(raw) > MaxManifestBytes {
		return Manifest{}, fmt.Errorf("dataset manifest exceeds %d bytes", MaxManifestBytes)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var manifest Manifest
	if err := decoder.Decode(&manifest); err != nil {
		return Manifest{}, fmt.Errorf("dataset manifest: %w", err)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return Manifest{}, errors.New("dataset manifest must be a single JSON object")
	}
	return manifest, manifest.Validate()
}

// Validate checks a manifest against the Data area's rules.
func (m Manifest) Validate() error {
	if m.Schema != SchemaV1 {
		return fmt.Errorf("dataset manifest schema must be %q", SchemaV1)
	}
	if !namePattern.MatchString(m.Name) || !versionPattern.MatchString(m.Version) {
		return errors.New("dataset needs a lowercase name of 1 to 64 characters and a version")
	}
	if !modelimport.ValidDigest(m.ContentDigest) || m.Records < 1 || m.Records > MaxRecords || m.Bytes < 1 || m.CreatedAt.IsZero() {
		return fmt.Errorf("dataset %s needs a sha256 content digest, 1 to %d records, its size, and its creation time", m.Name, MaxRecords)
	}
	if len(m.DerivedFrom) > 16 {
		return fmt.Errorf("dataset %s names more than 16 parent sets", m.Name)
	}
	for _, parent := range m.DerivedFrom {
		if !modelimport.ValidDigest(parent) {
			return fmt.Errorf("dataset %s names a parent set by something other than its sha256 digest", m.Name)
		}
	}
	if err := m.validateUses(); err != nil {
		return err
	}
	if err := m.Location.validate(); err != nil {
		return fmt.Errorf("dataset %s: %w", m.Name, err)
	}
	if err := m.Authorship.validate(); err != nil {
		return fmt.Errorf("dataset %s: %w", m.Name, err)
	}
	if !m.ExpiresAt.IsZero() && !m.ExpiresAt.After(m.CreatedAt) {
		return fmt.Errorf("dataset %s expires before it was created", m.Name)
	}
	if m.Source != SourceCapture && m.Source != SourceFile {
		return fmt.Errorf("dataset %s: source must be %q or %q; open datasets are not registered yet", m.Name, SourceCapture, SourceFile)
	}
	return m.validateCustomerContent()
}

// Identity is the sha256 of the manifest without its creation and expiry
// times. A set rebuilt from the same files has the same identity, so the
// control plane returns its first registration instead of refusing it.
func (m Manifest) Identity() (string, error) {
	m.CreatedAt, m.ExpiresAt = time.Time{}, time.Time{}
	body, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(body)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// CheckRegistration checks a manifest's dates against the control plane's
// clock when it is registered: retention counts from now, never from the
// creation time the manifest states. It was made no later than now, it has
// not expired, and the customer's content expires within its limit from now.
func (m Manifest) CheckRegistration(now time.Time) error {
	if m.CreatedAt.After(now.Add(MaxClockSkew)) {
		return fmt.Errorf("dataset %s was made after the control plane's time; check the clock where it was built", m.Name)
	}
	if !m.ExpiresAt.IsZero() && !m.ExpiresAt.After(now) {
		return fmt.Errorf("dataset %s has already expired", m.Name)
	}
	// A manifest made a few seconds before registration, on a clock a little
	// ahead, still gets its full limit.
	if limit := m.retentionLimit(); m.ExpiresAt.Sub(now) > limit+MaxClockSkew {
		return fmt.Errorf("dataset %s: a %s may be kept at most %d days from its registration, by the control plane's clock", m.Name, m.Kind, int(limit.Hours()/24))
	}
	return nil
}

func (m Manifest) retentionLimit() time.Duration {
	if m.Kind == KindCapture {
		return MaxCaptureRetention
	}
	return MaxKeptRetention
}

func (m Manifest) validateUses() error {
	if !slices.Contains([]Kind{KindCapture, KindPrompts, KindPairs, KindGraded, KindTask}, m.Kind) {
		return fmt.Errorf("dataset %s has an unknown kind %q", m.Name, m.Kind)
	}
	if len(m.Uses) == 0 || len(m.Uses) > 2 {
		return fmt.Errorf("dataset %s must name its uses: training, evaluation, or both", m.Name)
	}
	for index, use := range m.Uses {
		if use != UseTraining && use != UseEvaluation || slices.Contains(m.Uses[:index], use) {
			return fmt.Errorf("dataset %s names an unknown or repeated use %q", m.Name, use)
		}
	}
	if (m.Kind == KindGraded || m.Kind == KindTask) && m.trains() {
		return fmt.Errorf("dataset %s is an evaluation set; a set that proves a model is never trained on", m.Name)
	}
	return nil
}

func (m Manifest) trains() bool { return slices.Contains(m.Uses, UseTraining) }

// validateCustomerContent: the customer's own text stays in their account,
// carries their licence, and expires.
func (m Manifest) validateCustomerContent() error {
	if m.License != (License{SPDX: CustomerOwned}) {
		return fmt.Errorf("dataset %s: the customer's content carries the licence %s and nothing else", m.Name, CustomerOwned)
	}
	if m.ExpiresAt.IsZero() {
		return fmt.Errorf("dataset %s: the customer's content needs an expiry", m.Name)
	}
	if limit := m.retentionLimit(); m.ExpiresAt.Sub(m.CreatedAt) > limit {
		return fmt.Errorf("dataset %s: a %s may be kept at most %d days", m.Name, m.Kind, int(limit.Hours()/24))
	}
	if m.trains() {
		for _, generator := range m.Authorship.Generators {
			if generator.Terms == TermsClosedAPI && !generator.TrainingAllowed {
				return fmt.Errorf("dataset %s: text written by %s trains only when you record that your agreement allows it", m.Name, generator.Model)
			}
		}
	}
	if m.Source == SourceFile {
		if m.Kind == KindCapture || m.Consent != nil {
			return fmt.Errorf("dataset %s: a file you own is not a capture and carries no capture consent", m.Name)
		}
		return nil
	}
	if m.Consent == nil {
		return fmt.Errorf("dataset %s: a set from captured traffic names its capture", m.Name)
	}
	return m.Consent.validate(m.CreatedAt)
}

func (c Consent) validate(created time.Time) error {
	switch {
	case !namePattern.MatchString(c.Endpoint) || !captureIDFormat.MatchString(c.CaptureID):
		return errors.New("capture consent names the endpoint and the capture")
	case c.TurnedOnAt.IsZero() || c.TurnedOnAt.After(created):
		return errors.New("capture consent must have been given before the set was made")
	case !(c.SampleRate > 0 && c.SampleRate <= 1):
		return errors.New("capture consent's sample rate is above 0 and at most 1")
	}
	return nil
}

func (l Location) validate() error {
	if l.Revision != "" && l.Kind != LocationHuggingFace {
		return errors.New("only a Hugging Face location has a revision")
	}
	switch l.Kind {
	case LocationVolume:
		if len(l.URI) <= MaxLocationBytes && volumePattern.MatchString(l.URI) && !slices.ContainsFunc(strings.Split(l.URI, "/"), func(part string) bool { return part == "." || part == ".." }) {
			return nil
		}
		return errors.New("a volume location is pvc://NAMESPACE/CLAIM/PATH")
	case LocationBucket:
		if _, ok := modelimport.Source(l.URI); ok && len(l.URI) <= MaxLocationBytes {
			return nil
		}
		return fmt.Errorf("a bucket location is an s3:// or gs:// path of at most %d characters", MaxLocationBytes)
	case LocationAgentLocal:
		if localPattern.MatchString(l.URI) {
			return nil
		}
		return errors.New("an agent-local location is local:NAME")
	case LocationHuggingFace:
		if modelcheck.ValidRepository(l.URI) && commitPattern.MatchString(l.Revision) {
			return nil
		}
		return errors.New("a Hugging Face location is OWNER/NAME pinned to a 40-character commit")
	default:
		return fmt.Errorf("location kind must be %s, %s, %s, or %s", LocationVolume, LocationBucket, LocationAgentLocal, LocationHuggingFace)
	}
}

func (a Authorship) validate() error {
	if !slices.Contains([]string{WrittenByPeople, WrittenByModels, WrittenByMixed, WrittenByUnknown}, a.WrittenBy) {
		return fmt.Errorf("authorship is %s, %s, %s, or %s", WrittenByPeople, WrittenByModels, WrittenByMixed, WrittenByUnknown)
	}
	wantsGenerators := a.WrittenBy == WrittenByModels || a.WrittenBy == WrittenByMixed
	if wantsGenerators != (len(a.Generators) > 0) || len(a.Generators) > 16 {
		return errors.New("text written by models names 1 to 16 generating models; other text names none")
	}
	for _, generator := range a.Generators {
		if !modelPattern.MatchString(generator.Model) || generator.Terms != TermsClosedAPI && !spdxPattern.MatchString(generator.Terms) {
			return errors.New("a generating model names itself and its terms: an SPDX identifier or closed-api")
		}
		if generator.TrainingAllowed && generator.Terms != TermsClosedAPI {
			return errors.New("training_allowed records a decision about a closed API's terms only")
		}
	}
	return nil
}
