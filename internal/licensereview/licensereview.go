// Package licensereview holds the licences InferCrane has reviewed, as data:
// what each one was reviewed for (serving model weights, training on a
// model's answers, training or evaluating on a dataset) and the obligations
// its text records, in plain words. Code never judges a licence. It looks up
// the recorded review, shows the obligations next to a verdict, and asks for
// the customer's own record where an obligation names one. A licence that is
// not in the registry is not reviewed, and nothing that needs it is admitted.
//
// The built-in registry (reviewed-licenses.json) changes only by review in
// the repository. Its model-weights entries match the checkpoint catalog's
// approved licences (checkpointcatalog/policy.json); a test keeps them equal.
package licensereview

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

// SchemaV1 is the registry schema this package reads.
const SchemaV1 = "infercrane.dev/reviewed-licenses/v1"

// MaxRegistryBytes bounds a registry.
const MaxRegistryBytes = 256 << 10

// Use is what a licence was reviewed for.
type Use string

const (
	// UseModelWeights is serving weights, or an adapter, under the licence:
	// a base model or a trained artifact.
	UseModelWeights Use = "model-weights"
	// UseTeacherOutputs is training another model on answers a model under
	// the licence wrote.
	UseTeacherOutputs Use = "teacher-outputs"
	// UseDatasetTraining is training on a dataset under the licence.
	UseDatasetTraining Use = "dataset-training"
	// UseDatasetEvaluation is evaluating on a dataset under the licence.
	UseDatasetEvaluation Use = "dataset-evaluation"
)

var uses = []Use{UseModelWeights, UseTeacherOutputs, UseDatasetTraining, UseDatasetEvaluation}

// When an obligation applies, as its licence text says.
const (
	WhenAlways              = "always"
	WhenServing             = "serving"
	WhenHostingAsAService   = "hosting-as-a-service"
	WhenDistribution        = "distribution"
	WhenNamingDerivatives   = "naming-derivatives"
	WhenAboveUsageThreshold = "above-usage-threshold"
)

var whens = []string{WhenAlways, WhenServing, WhenHostingAsAService, WhenDistribution, WhenNamingDerivatives, WhenAboveUsageThreshold}

var (
	idPattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.+-]{0,63}$`)
	tokenPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}[a-z0-9]$`)
)

// Obligation is one duty a licence's text records. Record, when set, names
// the customer's own record the obligation needs before a model under the
// licence serves a canary, for example that they hold the licensor's
// agreement for hosting as a service, or that it does not apply to them.
type Obligation struct {
	ID     string `json:"id"`
	When   string `json:"when"`
	Text   string `json:"text"`
	Record string `json:"record,omitempty"`
}

// License is one reviewed licence.
type License struct {
	ID          string       `json:"id"`
	Name        string       `json:"name"`
	TextURL     string       `json:"text_url"`
	ReadOn      string       `json:"read_on"`
	ReviewedFor []Use        `json:"reviewed_for"`
	Obligations []Obligation `json:"obligations,omitempty"`
}

// Registry is the set of reviewed licences.
type Registry struct {
	SchemaVersion string    `json:"schema_version"`
	ReviewedAt    string    `json:"reviewed_at"`
	Licenses      []License `json:"licenses"`
}

//go:embed reviewed-licenses.json
var builtIn []byte

// Default is the registry reviewed in the repository.
func Default() Registry {
	registry, err := Decode(builtIn)
	if err != nil {
		panic("the built-in reviewed licences are invalid: " + err.Error())
	}
	return registry
}

// Decode reads a registry, refusing unknown fields, trailing data, and
// anything larger than MaxRegistryBytes, then validates it.
func Decode(raw []byte) (Registry, error) {
	if len(raw) > MaxRegistryBytes {
		return Registry{}, fmt.Errorf("reviewed licences exceed %d bytes", MaxRegistryBytes)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var registry Registry
	if err := decoder.Decode(&registry); err != nil {
		return Registry{}, fmt.Errorf("reviewed licences: %w", err)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return Registry{}, errors.New("reviewed licences must be a single JSON object")
	}
	return registry, registry.Validate()
}

// Validate checks every entry: an identifier, the URL and date its text was
// read, what it was reviewed for, and obligations in plain words.
func (r Registry) Validate() error {
	if r.SchemaVersion != SchemaV1 {
		return fmt.Errorf("reviewed licences schema must be %q", SchemaV1)
	}
	if _, err := time.Parse(time.DateOnly, r.ReviewedAt); err != nil {
		return errors.New("reviewed licences name the date of their review")
	}
	if len(r.Licenses) == 0 || len(r.Licenses) > 256 {
		return errors.New("reviewed licences hold 1 to 256 licences")
	}
	for index, license := range r.Licenses {
		if slices.ContainsFunc(r.Licenses[:index], func(earlier License) bool { return strings.EqualFold(earlier.ID, license.ID) }) {
			return fmt.Errorf("licence %s is reviewed twice", license.ID)
		}
		if err := license.validate(); err != nil {
			return fmt.Errorf("licence %s: %w", license.ID, err)
		}
	}
	return nil
}

func (l License) validate() error {
	if !idPattern.MatchString(l.ID) || strings.TrimSpace(l.Name) == "" || len(l.Name) > 128 {
		return errors.New("a reviewed licence needs an SPDX or LicenseRef identifier and a name")
	}
	if address, err := url.Parse(l.TextURL); err != nil || address.Scheme != "https" || address.Host == "" || len(l.TextURL) > 512 {
		return errors.New("a reviewed licence names the https URL its text was read from")
	}
	if _, err := time.Parse(time.DateOnly, l.ReadOn); err != nil {
		return errors.New("a reviewed licence names the date its text was read")
	}
	if len(l.ReviewedFor) == 0 {
		return errors.New("a reviewed licence says what it was reviewed for")
	}
	for index, use := range l.ReviewedFor {
		if !slices.Contains(uses, use) || slices.Contains(l.ReviewedFor[:index], use) {
			return fmt.Errorf("unknown or repeated use %q", use)
		}
	}
	if len(l.Obligations) > 32 {
		return errors.New("at most 32 obligations")
	}
	for index, obligation := range l.Obligations {
		switch {
		case !tokenPattern.MatchString(obligation.ID) || slices.ContainsFunc(l.Obligations[:index], func(earlier Obligation) bool { return earlier.ID == obligation.ID }):
			return fmt.Errorf("obligation %q needs a distinct lowercase id", obligation.ID)
		case !slices.Contains(whens, obligation.When):
			return fmt.Errorf("obligation %s applies %s", obligation.ID, strings.Join(whens, ", "))
		case strings.TrimSpace(obligation.Text) == "" || len(obligation.Text) > 512:
			return fmt.Errorf("obligation %s says what it asks in at most 512 characters", obligation.ID)
		case obligation.Record != "" && !tokenPattern.MatchString(obligation.Record):
			return fmt.Errorf("obligation %s names its record as a lowercase id", obligation.ID)
		}
	}
	return nil
}

// Allows returns the reviewed licence when it was reviewed for use. An
// identifier is matched exactly, ignoring case.
func (r Registry) Allows(id string, use Use) (License, bool) {
	for _, license := range r.Licenses {
		if strings.EqualFold(license.ID, id) && slices.Contains(license.ReviewedFor, use) {
			return license, true
		}
	}
	return License{}, false
}

// Reviewed lists the identifiers reviewed for use, for messages.
func (r Registry) Reviewed(use Use) []string {
	var ids []string
	for _, license := range r.Licenses {
		if slices.Contains(license.ReviewedFor, use) {
			ids = append(ids, license.ID)
		}
	}
	return ids
}
