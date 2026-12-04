// Package endpointproof puts two OpenAI-compatible endpoints someone already
// runs (their current setup and a candidate) through InferCrane's proof: the
// campaign's paired measurement and judge, its guards, its answer check, and
// its divergence reading, called on URLs instead of on servers InferCrane
// started. The result is a document that says what was measured, what the
// verdict is, and what this kind of proof could not control, signed with the
// caller's own key.
//
// Nothing here talks to a control plane. The statistics are the campaign's
// own functions (optimizationcampaign.JudgeRecordedWindow, WidenForMachines,
// WindowGuards) and the answer rules are qualitycheck's, so a verdict here is
// read by exactly the rules a campaign uses.
package endpointproof

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/infercrane/infercrane/internal/benchmark"
	"github.com/infercrane/infercrane/internal/optimizationcampaign"
	"github.com/infercrane/infercrane/internal/qualitycheck"
	"github.com/infercrane/infercrane/internal/qualityevidence"
	"github.com/infercrane/infercrane/internal/releaseguard"
)

// SchemaVersion names the document this package writes.
const SchemaVersion = "infercrane.dev/endpoint-proof/v1"

// AttestationSelfMeasured says who measured and who signed: InferCrane's code
// on the caller's machine, against servers the caller started, signed with the
// caller's key. It attests the document's integrity, not an independent
// measurement.
const AttestationSelfMeasured = "self_measured"

// Verdicts, read as the proof gate reads them: unknown never passes, and a
// measured regression outranks unknown.
const (
	VerdictPass    = "PASS"
	VerdictWatch   = "WATCH"
	VerdictBlock   = "BLOCK"
	VerdictUnknown = "UNKNOWN"
)

// Answer rules.
const (
	RuleAgreement = "agreement"
	RuleTask      = "task"
	RuleTaskHeld  = "task_held_within_1_point"
)

// Bounds on what a caller may ask for.
const (
	MinPairs, MaxPairs           = 2, 8
	DefaultPairs                 = 4
	MaxConcurrency               = 1024
	MaxRequests                  = 100000
	MaxTokens                    = 32768
	minWarmupRequests            = 16
	maxWarmupRequests            = 256
	machineDifferenceFloor       = 0.0075
	probeTimeout                 = 10 * time.Second
	probeBodyLimit         int64 = 1 << 20
)

// Metrics a proof compares, and whether higher is better. They are the
// campaign judge's metric names.
var metrics = map[string]bool{
	"output_token_throughput":  true,
	"request_throughput":       true,
	"ttft_p95_ms":              false,
	"tpot_p95_ms":              false,
	"latency_p95_ms":           false,
	"goodput":                  true,
	"useful_output_throughput": true,
}

// Objectives lists the metric names an objective may be, for usage text.
func Objectives() []string {
	return []string{"output_token_throughput", "request_throughput", "ttft_p95_ms", "tpot_p95_ms", "latency_p95_ms", "goodput", "useful_output_throughput"}
}

// Endpoint is one OpenAI-compatible server the caller runs. APIKey is sent to
// that server only and never written into the document.
type Endpoint struct {
	URL    string
	Model  string
	APIKey string
}

// Load is the closed-loop load every run sends. Pairs is how many candidate
// runs the window holds; the baseline runs one more, around each of them.
type Load struct {
	Requests     int     `json:"requests"`
	Concurrency  int     `json:"concurrency"`
	InputTokens  int     `json:"input_tokens"`
	OutputTokens int     `json:"output_tokens"`
	Streaming    bool    `json:"streaming"`
	Pairs        int     `json:"pairs"`
	TTFTLimitMS  float64 `json:"ttft_limit_ms,omitempty"`
	TPOTLimitMS  float64 `json:"tpot_limit_ms,omitempty"`
	Tokenizer    string  `json:"tokenizer,omitempty"`
}

// Rules are fixed before anything is measured. The document records them and
// their digest, so a reader can see the verdict was not read by rules chosen
// after the numbers were in.
type Rules struct {
	Objective      string `json:"objective"`
	ChangesAnswers bool   `json:"changes_answers"`
	Divergence     bool   `json:"divergence"`
	RequireCopy    bool   `json:"require_copy"`
	CheckSpeed     bool   `json:"check_speed"`
	CheckAnswers   bool   `json:"check_answers"`
}

// Plan is everything a proof needs. Copy is a second server of the baseline
// setup; with it the window measures how far two servers of one setup differ.
type Plan struct {
	Baseline  Endpoint
	Candidate Endpoint
	Copy      *Endpoint
	Load      Load
	Rules     Rules
	EvalSet   qualitycheck.EvalSet
	// EvalSetSource names where the eval set came from: "built-in" or the
	// file's base name.
	EvalSetSource string
	// Rerun is the command that measures the same plan again, without keys.
	Rerun string
}

// LoadFunc runs one AIPerf invocation. benchmark.Run in production.
type LoadFunc func(context.Context, benchmark.Config) (benchmark.Result, error)

// Deps are the outside world a proof touches, so tests can replace it.
type Deps struct {
	Load       LoadFunc
	Completer  qualitycheck.Completer
	Scorer     qualitycheck.ForcedScorer
	HTTP       *http.Client
	AIPerf     string
	RunTimeout time.Duration
	// SeedBase is the first AIPerf seed; every invocation takes the next, so
	// no server is sent one prompt set twice.
	SeedBase int64
	Now      func() time.Time
	// Version is the CLI version that measured.
	Version  string
	Progress func(string)
}

// Setup is one endpoint as the document records it: the address with any
// credentials, query, and fragment removed, and what the server said about
// itself. What a server says is recorded as said, never as verified.
type Setup struct {
	Role         string   `json:"role"`
	Endpoint     string   `json:"endpoint"`
	Model        string   `json:"model"`
	ServedModels []string `json:"served_models_as_reported,omitempty"`
	EngineSays   string   `json:"engine_version_as_reported,omitempty"`
	ProbeNotes   []string `json:"probe_notes,omitempty"`
}

// Window is one paired window: baseline runs around candidate (or copy) runs.
type Window struct {
	Runs       []optimizationcampaign.RunSummary                `json:"runs"`
	Comparison map[string]optimizationcampaign.MetricComparison `json:"comparison,omitempty"`
	Void       string                                           `json:"void,omitempty"`
}

// Speed is the measured part of the proof.
type Speed struct {
	Tool        string `json:"tool"`
	ToolVersion string `json:"tool_version"`
	Window      Window `json:"window"`
	// CopyWindow is the baseline against a second server of itself. Its
	// change is a machine difference.
	CopyWindow *Window `json:"copy_window,omitempty"`
	// MachineDifference is the allowance for two servers used in every
	// decision, and AllowanceSource where it came from: "floor" (the judge's
	// fixed 0.75%) or "copy".
	MachineDifference float64                          `json:"machine_difference"`
	AllowanceSource   string                           `json:"allowance_source"`
	Objective         string                           `json:"objective"`
	Decision          string                           `json:"decision"`
	Guards            *optimizationcampaign.GuardCheck `json:"guards,omitempty"`
	LimitsMissed      []string                         `json:"limits_missed,omitempty"`
}

// Answers is the answer check, as scores and digests: no prompt or answer
// text.
type Answers struct {
	EvalSet       string                          `json:"eval_set"`
	EvalSetSource string                          `json:"eval_set_source"`
	EvalSetDigest string                          `json:"eval_set_digest"`
	Items         int                             `json:"items"`
	Rule          string                          `json:"rule"`
	Eval          *releaseguard.QualityEval       `json:"eval,omitempty"`
	Task          *qualitycheck.TaskComparison    `json:"task,omitempty"`
	ToolCalls     *qualityevidence.ToolCallScores `json:"tool_calls,omitempty"`
	ResultDigest  string                          `json:"result_digest,omitempty"`
	Failure       string                          `json:"failure,omitempty"`
	// ReasoningOnly counts answers that were reasoning with no text although
	// the server was asked to turn reasoning off. With any, the answers were
	// not compared and the verdict is UNKNOWN.
	ReasoningOnly *qualitycheck.ReasoningOnly `json:"reasoning_only,omitempty"`
	// Divergence is evidence only: it passes and blocks nothing.
	Divergence        *qualityevidence.Divergence `json:"divergence,omitempty"`
	DivergenceUnknown string                      `json:"divergence_unknown,omitempty"`
}

// Report is the signed content. ReportDigest must stay the last field: the
// digest is the SHA-256 of the compact JSON with that member emptied.
type Report struct {
	SchemaVersion string    `json:"schema_version"`
	Attestation   string    `json:"attestation"`
	MeasuredBy    string    `json:"measured_by"`
	MeasuredAt    time.Time `json:"measured_at"`
	Rules         Rules     `json:"rules"`
	RulesDigest   string    `json:"rules_digest"`
	Load          Load      `json:"load"`
	Baseline      Setup     `json:"baseline"`
	Candidate     Setup     `json:"candidate"`
	Copy          *Setup    `json:"copy,omitempty"`
	Speed         *Speed    `json:"speed,omitempty"`
	Answers       *Answers  `json:"answers,omitempty"`
	Verdict       string    `json:"verdict"`
	Reasons       []string  `json:"reasons"`
	NotControlled []string  `json:"not_controlled"`
	Rerun         string    `json:"rerun"`
	ReportDigest  string    `json:"report_digest"`
}

// Check validates a plan before anything is sent.
func (p Plan) Check() error {
	if !p.Rules.CheckSpeed && !p.Rules.CheckAnswers {
		return errors.New("nothing to measure: speed and answers are both skipped")
	}
	if _, ok := metrics[p.Rules.Objective]; !ok {
		return fmt.Errorf("objective %q is not one of %s", p.Rules.Objective, strings.Join(Objectives(), ", "))
	}
	endpoints := []struct {
		role     string
		endpoint *Endpoint
	}{{"baseline", &p.Baseline}, {"candidate", &p.Candidate}, {"copy", p.Copy}}
	servers := map[string]string{}
	for _, entry := range endpoints {
		if entry.endpoint == nil {
			continue
		}
		if strings.TrimSpace(entry.endpoint.Model) == "" {
			return fmt.Errorf("the %s needs a model name", entry.role)
		}
		server, err := serverKey(entry.endpoint.URL)
		if err != nil {
			return fmt.Errorf("%s: %w", entry.role, err)
		}
		if other, taken := servers[server]; taken {
			return fmt.Errorf("the %s and the %s are the same server (%s): each setup must run on its own server", other, entry.role, server)
		}
		servers[server] = entry.role
	}
	if p.Copy != nil && p.Copy.Model != p.Baseline.Model {
		return errors.New("the copy must serve the baseline's model: it is a second server of the baseline setup")
	}
	if p.Rules.RequireCopy && p.Copy == nil && p.Rules.CheckSpeed {
		return errors.New("--require-copy needs --copy URL, a second server of the baseline setup")
	}
	if p.Rules.CheckSpeed {
		l := p.Load
		if l.Pairs < MinPairs || l.Pairs > MaxPairs {
			return fmt.Errorf("pairs must be between %d and %d", MinPairs, MaxPairs)
		}
		if l.Concurrency < 1 || l.Concurrency > MaxConcurrency || l.Requests < 1 || l.Requests > MaxRequests {
			return fmt.Errorf("concurrency must be 1 to %d and requests 1 to %d", MaxConcurrency, MaxRequests)
		}
		if l.Requests < l.Concurrency {
			return errors.New("each run needs at least as many requests as its concurrency")
		}
		if l.InputTokens < 1 || l.InputTokens > MaxTokens || l.OutputTokens < 1 || l.OutputTokens > MaxTokens {
			return fmt.Errorf("input and output tokens must be 1 to %d", MaxTokens)
		}
		if l.TTFTLimitMS < 0 || l.TPOTLimitMS < 0 {
			return errors.New("limits cannot be negative")
		}
	}
	if p.Rules.CheckAnswers {
		if len(p.EvalSet.Prompts) == 0 {
			return errors.New("the answer check needs an eval set")
		}
		if p.EvalSet.Graded() && !p.EvalSet.Task() {
			return fmt.Errorf("a set graded by %s is read by a migration Proof; use a task set (grading answer_line) or a set without expected answers", p.EvalSet.Grading)
		}
		if p.Rules.ChangesAnswers && !p.EvalSet.Task() {
			return errors.New("--changes-answers needs a task set (grading answer_line): agreement with the baseline cannot show answers held within 1 point")
		}
	}
	return nil
}

// BaseURL turns what a caller typed into the base URL both AIPerf and the
// answer check expect: no trailing slash and no trailing /v1.
func BaseURL(raw string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return "", fmt.Errorf("%q is not an http or https URL", raw)
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", fmt.Errorf("%q carries credentials, a query, or a fragment; pass keys with --api-key-env", raw)
	}
	path := strings.TrimSuffix(strings.TrimSuffix(parsed.Path, "/"), "/v1")
	return parsed.Scheme + "://" + parsed.Host + strings.TrimSuffix(path, "/"), nil
}

// serverKey names the server a URL reaches by host and port, with the
// loopback names folded together, so two spellings of one server are caught.
func serverKey(raw string) (string, error) {
	base, err := BaseURL(raw)
	if err != nil {
		return "", err
	}
	parsed, _ := url.Parse(base)
	host, port := strings.ToLower(parsed.Hostname()), parsed.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[parsed.Scheme]
	}
	if host == "localhost" || host == "::1" || strings.HasPrefix(host, "127.") || host == "0.0.0.0" {
		host = "loopback"
	}
	return host + ":" + port, nil
}

// NotControlled is what a proof on brought endpoints cannot control. Every
// document carries it, with what the run observed.
func notControlled(plan Plan, speed *Speed) []string {
	out := []string{
		"Each setup on its own server: declared by you. The URLs differ, but one URL can front a shared server or several replicas.",
		"Hardware: not observed. The GPU, its count, and its driver behind each URL are unknown.",
		"What the new setup changes: declared by you. Engine flags, image, and weights behind each URL were not read; only what each server reported about itself is recorded.",
		"Fresh servers: not measured. A gain counts in an InferCrane run only when fresh servers show it again; this proof measured each server once.",
		"Other traffic: not excluded. Runs whose baseline drifted more than 15% are void, but smaller interference from other traffic is not ruled out.",
		"Latency: measured from this machine, so it includes the network path to each server.",
		"Cost: not measured. No price or GPU count was recorded, so no cost or saving is stated.",
	}
	if plan.Rules.CheckSpeed && (speed == nil || speed.AllowanceSource != "copy") {
		out = append(out, "Machine difference: not measured. Without a copy of the baseline, the judge allows the fixed 0.75% between two servers; servers of one setup have differed by 3% to 15% with short prompts at high load, so the allowance may be too small.")
	}
	if plan.Rules.CheckAnswers {
		out = append(out, "Answers: checked on the eval set you chose, and only on it.")
	}
	return out
}
