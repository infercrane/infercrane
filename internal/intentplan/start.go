package intentplan

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/infercrane/infercrane/internal/curatedrecipe"
	"github.com/infercrane/infercrane/internal/modelcheck"
	"github.com/infercrane/infercrane/internal/optimizationcapability"
	"github.com/infercrane/infercrane/internal/optimizationreport"
	"github.com/infercrane/infercrane/internal/provideridentity"
	"github.com/infercrane/infercrane/internal/support"
)

// StartSchemaVersion versions the Start answer.
const StartSchemaVersion = "infercrane.start/v1"

// Workload kinds a Start request names.
const (
	WorkloadChat  = "chat"
	WorkloadAgent = "agent"
	WorkloadRAG   = "rag"
	WorkloadBatch = "batch"
)

// Fit states.
const (
	FitFits       = "fits"
	FitDoesNotFit = "does_not_fit"
	FitOver       = "over"
	FitMisses     = "misses"
	FitUnknown    = "unknown"
)

// Cost states: a current price observation, a figure derived from a
// receipt's measured speed and a current price, a price at InferCrane's rate
// that is not shown, or unknown.
const (
	CostCurrent  = "current"
	CostDerived  = "derived"
	CostNotShown = "not_shown"
	CostUnknown  = "unknown"
)

// HoursPerMonth turns an hourly price into a monthly one: 365 days of 24 hours
// over 12 months.
const HoursPerMonth = 730

const startBoundary = "A suggested setup is a starting point. The Proof on your own traffic confirms or refuses it."

// Workload is what a team says about its traffic before it has served a
// model: the kind of traffic, its peak, typical lengths, and a latency
// target.
type Workload struct {
	Kind                   string         `json:"kind,omitempty"`
	PeakConcurrentRequests int            `json:"peak_concurrent_requests"`
	InputTokens            int            `json:"input_tokens"`
	OutputTokens           int            `json:"output_tokens"`
	LatencyTarget          *LatencyTarget `json:"latency_target,omitempty"`
}

// LatencyTarget is a p95 time to first token, a p95 time between output
// tokens, or both.
type LatencyTarget struct {
	TTFTP95MS int `json:"ttft_p95_ms,omitempty"`
	TPOTP95MS int `json:"tpot_p95_ms,omitempty"`
}

// StartAnswer is one suggested starting setup and up to two alternatives for
// the workload, each figure with its source, or unknown with a reason.
type StartAnswer struct {
	SchemaVersion string        `json:"schema_version"`
	Workload      StartWorkload `json:"workload"`
	Suggested     *Setup        `json:"suggested"`
	Alternatives  []Setup       `json:"alternatives"`
	NotSuggested  []Exclusion   `json:"not_suggested"`
	ClosedModel   *ClosedModel  `json:"closed_model"`
	// Reason says why nothing is suggested, when nothing is.
	Reason   string `json:"reason,omitempty"`
	Boundary string `json:"boundary"`
}

// StartWorkload is the request's workload with defaults applied, and which.
type StartWorkload struct {
	Kind                   string         `json:"kind"`
	PeakConcurrentRequests int            `json:"peak_concurrent_requests"`
	InputTokens            int            `json:"input_tokens"`
	OutputTokens           int            `json:"output_tokens"`
	LatencyTarget          *LatencyTarget `json:"latency_target,omitempty"`
	MonthlyBudgetUSD       *float64       `json:"monthly_budget_usd,omitempty"`
	DefaultsApplied        []string       `json:"defaults_applied"`
}

// Setup is one starting setup sized for the workload.
type Setup struct {
	ID              string                    `json:"id"`
	Model           SetupModel                `json:"model"`
	Engine          SetupEngine               `json:"engine"`
	GPU             string                    `json:"gpu"`
	GPUCount        int                       `json:"gpu_count"`
	Replicas        int                       `json:"replicas"`
	ReplicasReason  string                    `json:"replicas_reason"`
	Provider        string                    `json:"provider"`
	Region          string                    `json:"region"`
	Source          curatedrecipe.SetupSource `json:"source"`
	Fit             SetupFit                  `json:"fit"`
	Cost            SetupCost                 `json:"cost"`
	DeploymentDraft *DeploymentDraft          `json:"deployment_draft"`
	Missing         []SetupMissing            `json:"missing"`
	Limitations     []string                  `json:"limitations"`
}

// SetupModel is the model a setup serves, pinned, with its license.
type SetupModel struct {
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
	Publisher   string `json:"publisher"`
	Repository  string `json:"repository"`
	Revision    string `json:"revision"`
	License     string `json:"license"`
	LicenseURL  string `json:"license_url"`
	LicenseNote string `json:"license_note"`
}

// SetupEngine is the engine release, its pinned image, and the command's
// extra arguments and environment.
type SetupEngine struct {
	Runtime string            `json:"runtime"`
	Version string            `json:"version"`
	Image   string            `json:"image"`
	Args    []string          `json:"args"`
	Env     map[string]string `json:"env"`
}

// SetupFit says whether the setup holds the workload in memory, fits the
// budget, and meets the latency target.
type SetupFit struct {
	Memory  MemoryFit  `json:"memory"`
	Budget  BudgetFit  `json:"budget"`
	Latency LatencyFit `json:"latency"`
}

// MemoryFit is InferCrane's model check of one replica at the workload.
type MemoryFit struct {
	State         string   `json:"state"`
	ContextTokens int      `json:"context_tokens"`
	Concurrency   int      `json:"concurrency"`
	RequiredGiB   *float64 `json:"required_gib,omitempty"`
	GPUMemoryGiB  *float64 `json:"gpu_memory_gib,omitempty"`
	Reason        string   `json:"reason"`
	Source        string   `json:"source"`
}

// BudgetFit compares the monthly cost with the monthly budget.
type BudgetFit struct {
	State  string `json:"state"`
	Reason string `json:"reason"`
}

// LatencyFit compares the latency target with a receipt's measured latency
// at a load no lighter than the workload's peak.
type LatencyFit struct {
	State           string      `json:"state"`
	Reason          string      `json:"reason"`
	MeasuredAt      *MeasuredAt `json:"measured_at,omitempty"`
	TTFTP95MS       *float64    `json:"ttft_p95_ms,omitempty"`
	InterTokenP95MS *float64    `json:"inter_token_p95_ms,omitempty"`
	Source          string      `json:"source,omitempty"`
	// Scope says what the measured figure stands on: one GPU type, one run,
	// and the run's prompts.
	Scope string `json:"scope,omitempty"`
}

// MeasuredAt names the receipt cell a figure comes from.
type MeasuredAt struct {
	Cell         string `json:"cell"`
	Concurrency  int    `json:"concurrency"`
	InputTokens  int    `json:"input_tokens"`
	OutputTokens int    `json:"output_tokens"`
}

// SetupCost is the cost per month and per million output tokens.
type SetupCost struct {
	PerMonth               MonthlyCost `json:"per_month"`
	PerMillionOutputTokens TokenCost   `json:"per_million_output_tokens"`
}

// MonthlyCost is a current provider price for the setup's replicas over a
// month of HoursPerMonth hours.
type MonthlyCost struct {
	State      string     `json:"state"`
	USD        *float64   `json:"usd,omitempty"`
	HourlyUSD  *float64   `json:"hourly_usd,omitempty"`
	Hours      int        `json:"hours"`
	Replicas   int        `json:"replicas"`
	Provider   string     `json:"provider,omitempty"`
	Region     string     `json:"region,omitempty"`
	Source     string     `json:"source,omitempty"`
	ObservedAt *time.Time `json:"observed_at,omitempty"`
	ValidUntil *time.Time `json:"valid_until,omitempty"`
	Reason     string     `json:"reason"`
}

// TokenCost is the price of a million output tokens at a receipt's measured
// speed: the hourly price over the tokens one replica served in an hour.
type TokenCost struct {
	State                         string      `json:"state"`
	USD                           *float64    `json:"usd,omitempty"`
	MeasuredOutputTokensPerSecond *float64    `json:"measured_output_tokens_per_second,omitempty"`
	MeasuredAt                    *MeasuredAt `json:"measured_at,omitempty"`
	Source                        string      `json:"source,omitempty"`
	// Bound is "at_most": the figure is an upper bound at the workload's
	// peak, never an estimate of the expected cost.
	Bound  string `json:"bound,omitempty"`
	Scope  string `json:"scope,omitempty"`
	Reason string `json:"reason"`
}

// SetupMissing says why a setup has no deployment draft yet.
type SetupMissing struct {
	Field  string `json:"field"`
	Reason string `json:"reason"`
}

// Exclusion is a starting setup that was not suggested, and why.
type Exclusion struct {
	ID     string `json:"id"`
	Reason string `json:"reason"`
}

// ClosedModel answers "I use a closed model today": InferCrane does not guess
// an open equivalent; the migration Proof decides.
type ClosedModel struct {
	Named          string `json:"named"`
	OpenEquivalent string `json:"open_equivalent"`
	NextStep       string `json:"next_step"`
	Reason         string `json:"reason"`
	DocsPath       string `json:"docs_path"`
}

// startRequested reports a request that asks for a starting setup.
func startRequested(request Request) bool {
	return request.Workload != nil || request.CurrentClosedModel != "" || request.MonthlyBudgetUSD != nil
}

func validateStart(request Request) error {
	if request.MonthlyBudgetUSD != nil {
		budget := *request.MonthlyBudgetUSD
		if math.IsNaN(budget) || math.IsInf(budget, 0) || budget <= 0 || budget > 10_000_000 {
			return errors.Join(ErrInvalidRequest, errors.New("monthly_budget_usd must be more than 0 and at most 10,000,000"))
		}
	}
	if len(request.CurrentClosedModel) > 128 || strings.IndexFunc(request.CurrentClosedModel, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
		return errors.Join(ErrInvalidRequest, errors.New("current_closed_model must be at most 128 printable characters"))
	}
	workload := request.Workload
	if workload == nil {
		return nil
	}
	switch workload.Kind {
	case "", WorkloadChat, WorkloadAgent, WorkloadRAG, WorkloadBatch:
	default:
		return errors.Join(ErrInvalidRequest, errors.New("workload.kind must be chat, agent, rag, or batch"))
	}
	if workload.PeakConcurrentRequests < 1 || workload.PeakConcurrentRequests > modelcheck.MaxConcurrency {
		return errors.Join(ErrInvalidRequest, fmt.Errorf("workload.peak_concurrent_requests must be between 1 and %d", modelcheck.MaxConcurrency))
	}
	if workload.InputTokens < 1 || workload.OutputTokens < 1 || workload.InputTokens+workload.OutputTokens > modelcheck.MaxContextTokens {
		return errors.Join(ErrInvalidRequest, fmt.Errorf("workload.input_tokens and workload.output_tokens must be at least 1 and add up to at most %d", modelcheck.MaxContextTokens))
	}
	if target := workload.LatencyTarget; target != nil {
		if target.TTFTP95MS == 0 && target.TPOTP95MS == 0 || target.TTFTP95MS < 0 || target.TTFTP95MS > 600_000 || target.TPOTP95MS < 0 || target.TPOTP95MS > 60_000 {
			return errors.Join(ErrInvalidRequest, errors.New("workload.latency_target needs ttft_p95_ms (1 to 600,000) or tpot_p95_ms (1 to 60,000)"))
		}
	}
	return nil
}

// startWorkload applies defaults to a Start request's workload and says
// which.
func startWorkload(request Request) StartWorkload {
	out := StartWorkload{Kind: WorkloadChat, PeakConcurrentRequests: modelcheck.DefaultConcurrency, InputTokens: 1024, OutputTokens: 256, MonthlyBudgetUSD: request.MonthlyBudgetUSD, DefaultsApplied: []string{}}
	workload := request.Workload
	if workload == nil {
		out.DefaultsApplied = append(out.DefaultsApplied, "kind", "peak_concurrent_requests", "input_tokens", "output_tokens")
		return out
	}
	if workload.Kind == "" {
		out.DefaultsApplied = append(out.DefaultsApplied, "kind")
	} else {
		out.Kind = workload.Kind
	}
	out.PeakConcurrentRequests, out.InputTokens, out.OutputTokens = workload.PeakConcurrentRequests, workload.InputTokens, workload.OutputTokens
	if workload.LatencyTarget != nil {
		target := *workload.LatencyTarget
		out.LatencyTarget = &target
	}
	return out
}

type startCandidate struct {
	setup    curatedrecipe.Starting
	sized    Setup
	replicas int
	planned  Plan
}

// planStart answers a Start request. It sizes every starting setup that
// matches the requested model and GPU, keeps those that hold the workload in
// memory, and orders them: priced before unpriced, then within budget, then
// meeting the latency target, then measured before documented, then by known
// monthly cost, then popularity. The first is suggested and the next two, from other models
// when no model was named, are alternatives. The suggested setup also
// becomes the plan's configuration, so its deployment draft is the plan's.
func (p Planner) planStart(result Plan, request Request) (Plan, error) {
	workload := startWorkload(request)
	answer := StartAnswer{SchemaVersion: StartSchemaVersion, Workload: workload, Alternatives: []Setup{}, NotSuggested: []Exclusion{}, Boundary: startBoundary}
	if request.CurrentClosedModel != "" {
		answer.ClosedModel = &ClosedModel{
			Named: request.CurrentClosedModel, OpenEquivalent: FitUnknown, NextStep: "migration_proof",
			Reason:   "InferCrane does not guess which open model matches a closed one. Start from a suggested setup; the migration Proof runs it on a copy of your traffic and decides.",
			DocsPath: "/features/migration",
		}
	}
	result.Warnings = append(result.Warnings, startBoundary)
	registries, err := modelcheck.Registries()
	if err != nil {
		return Plan{}, fmt.Errorf("read runtime model registries: %w", err)
	}
	candidates := []startCandidate{}
	matchedModel := request.Model == ""
	for _, setup := range curatedrecipe.StartingSetups() {
		if request.Model != "" && !setupMatchesModel(setup, request.Model) {
			continue
		}
		matchedModel = true
		if request.GPU != "" && !strings.EqualFold(setup.Profile.GPUHint, request.GPU) && !provideridentity.MatchesGPU("", setup.Profile.GPUHint, request.GPU) {
			continue
		}
		if workload.Kind == WorkloadAgent && !hasString(setup.Entry.Capabilities, "tool-calling") {
			answer.NotSuggested = append(answer.NotSuggested, Exclusion{ID: setup.ID(), Reason: setup.Entry.DisplayName + " can't call tools, and agent traffic needs them."})
			continue
		}
		sized, replicas, fits := p.sizeSetup(setup, workload, registries)
		if !fits {
			answer.NotSuggested = append(answer.NotSuggested, Exclusion{ID: setup.ID(), Reason: sized.Fit.Memory.Reason})
			continue
		}
		candidates = append(candidates, startCandidate{setup: setup, sized: sized, replicas: replicas})
	}
	// Price, budget, and drafts depend on the provider, which complete()
	// chooses as it does for any plan.
	for index := range candidates {
		candidate := &candidates[index]
		planned, err := p.complete(p.startResult(result, candidate.setup), request, p.startTarget(*candidate))
		if err != nil {
			return Plan{}, err
		}
		candidate.planned = planned
		p.priceSetup(&candidate.sized, planned, workload)
	}
	sort.SliceStable(candidates, func(i, j int) bool { return startLess(candidates[i].sized, candidates[j].sized) })
	chosen := chooseStart(candidates, request.Model == "")
	if len(chosen) == 0 {
		switch {
		case !matchedModel:
			answer.Reason = "InferCrane has no starting setup for " + request.Model + " yet. The plan uses its reviewed configuration instead."
		case request.GPU != "" && len(answer.NotSuggested) == 0:
			answer.Reason = "No starting setup runs on " + request.GPU + "."
		default:
			answer.Reason = "No starting setup has the memory for this workload. Lower the peak or the request lengths, or choose a GPU with more memory."
		}
		result.Start = &answer
		if request.Model != "" && !matchedModel {
			return result, nil
		}
		result.Missing = append(result.Missing, MissingChoice{Field: "model", Prompt: "Which model do you want to start from?", Reason: answer.Reason, Options: startModelOptions(), Remediation: "Choose a model with a starting setup, or change the workload."})
		result.Choices = append(result.Choices, Choice{Field: "model", Label: "Model", Editable: true, Required: true, Options: startModelOptions()})
		result.Architecture = baseArchitecture(nil)
		return result, nil
	}
	planned := Plan{}
	for index, candidate := range chosen {
		completed := candidate.planned
		candidate.sized.Provider, candidate.sized.Region = "", ""
		if completed.Configuration != nil {
			candidate.sized.Provider, candidate.sized.Region = completed.Configuration.Provider, completed.Configuration.Region
		}
		candidate.sized.DeploymentDraft = completed.DeploymentDraft
		for _, missing := range completed.Missing {
			candidate.sized.Missing = append(candidate.sized.Missing, SetupMissing{Field: missing.Field, Reason: missing.Reason})
		}
		if index == 0 {
			planned = completed
			answer.Suggested = &candidate.sized
		} else {
			answer.Alternatives = append(answer.Alternatives, candidate.sized)
		}
	}
	for _, candidate := range candidates {
		if !chosenID(chosen, candidate.setup.ID()) {
			answer.NotSuggested = append(answer.NotSuggested, Exclusion{ID: candidate.setup.ID(), Reason: "Fits this workload too. Other setups are listed first because they fit your budget or latency target, have been measured, or cost less."})
		}
	}
	planned.Start = &answer
	return planned, nil
}

func chosenID(chosen []startCandidate, id string) bool {
	for _, candidate := range chosen {
		if candidate.setup.ID() == id {
			return true
		}
	}
	return false
}

// startResult is a fresh plan for one setup, keeping the request's
// interpretation and warnings.
func (p Planner) startResult(base Plan, setup curatedrecipe.Starting) Plan {
	result := base
	result.Choices = make([]Choice, 0, 8)
	result.Missing = make([]MissingChoice, 0, 4)
	result.Warnings = append([]string(nil), base.Warnings...)
	entry := setup.Entry
	result.Model = &Model{Review: ReviewReviewed, Name: entry.Name, DisplayName: entry.DisplayName, Repository: entry.Model, Revision: entry.Revision, Runtime: setup.Profile.Runtime, Tasks: append([]string(nil), entry.Tasks...), Gated: entry.Gated, EvidenceClass: setup.Profile.EvidenceClass, EvidenceSummary: setup.Profile.QualificationScope}
	return result
}

// startTarget completes a plan for a starting setup like a reviewed profile,
// with the setup's pinned commit and the replicas its memory fit needs.
func (p Planner) startTarget(candidate startCandidate) planTarget {
	entry, profile := candidate.setup.Entry, candidate.setup.Profile
	profile.MinReplicas, profile.MaxReplicas = candidate.replicas, candidate.replicas
	return planTarget{
		entry: entry, profile: profile, gpu: profile.GPUHint, gpuCount: profile.GPUCount, review: ReviewReviewed,
		modelOption: Option{Value: entry.Name, Label: entry.DisplayName, State: "reviewed"},
		gpuOptions:  []Option{{Value: profile.GPUHint, Label: profile.GPUHint, State: profile.EvidenceClass}},
		evidence:    "starting setup: " + strings.ToLower(profile.Starting.Source.Label[:1]) + profile.Starting.Source.Label[1:],
	}
}

func setupMatchesModel(setup curatedrecipe.Starting, model string) bool {
	wanted := normalizeIdentity(model)
	return wanted == normalizeIdentity(setup.Entry.Name) || wanted == normalizeIdentity(setup.Entry.Model) || wanted == normalizeIdentity(setup.Entry.DisplayName)
}

func hasString(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}

func startModelOptions() []Option {
	seen := map[string]bool{}
	options := []Option{}
	for _, setup := range curatedrecipe.StartingSetups() {
		if !seen[setup.Entry.Name] {
			seen[setup.Entry.Name] = true
			options = append(options, Option{Value: setup.Entry.Name, Label: setup.Entry.DisplayName, State: "reviewed"})
		}
	}
	return options
}

// sizeSetup runs InferCrane's model check on one replica of the setup at the
// workload's lengths and peak. When one replica does not hold the peak's KV
// cache, it finds how many requests one replica holds and how many replicas
// hold the peak. Throughput is never inferred from memory.
func (p Planner) sizeSetup(setup curatedrecipe.Starting, workload StartWorkload, registries modelcheck.RegistrySnapshot) (Setup, int, bool) {
	profile := setup.Profile
	image := ""
	if pinned, ok := support.PinnedImage(profile.Runtime, profile.RuntimeVersion, provideridentity.PlatformCUDA); ok {
		image = pinned.Image
	}
	sized := Setup{
		ID:     setup.ID(),
		Model:  SetupModel{Name: setup.Entry.Name, DisplayName: setup.Entry.DisplayName, Publisher: setup.Entry.Publisher, Repository: setup.Entry.Model, Revision: setup.Entry.Revision, License: setup.Entry.License, LicenseURL: setup.Entry.LicenseURL, LicenseNote: profile.Starting.LicenseNote},
		Engine: SetupEngine{Runtime: profile.Runtime, Version: profile.RuntimeVersion, Image: image, Args: append([]string{}, profile.RuntimeArgs...), Env: map[string]string{}},
		GPU:    profile.GPUHint, GPUCount: profile.GPUCount, Replicas: 1,
		Source:      profile.Starting.Source,
		Missing:     []SetupMissing{},
		Limitations: append([]string{}, profile.Limitations...),
	}
	sized.Source.Differences = append([]string{}, profile.Starting.Source.Differences...)
	for name, value := range profile.RuntimeEnv {
		sized.Engine.Env[name] = value
	}
	contextTokens := max(workload.InputTokens+workload.OutputTokens, modelcheck.MinContextTokens)
	fit := MemoryFit{State: FitUnknown, ContextTokens: contextTokens, Concurrency: workload.PeakConcurrentRequests, Source: "InferCrane's model check of the weights and config.json at the pinned commit"}
	if usable, known := provideridentity.AcceleratorUsableMemoryMiB(profile.GPUHint); known {
		gib := math.Round(float64(usable)*float64(profile.GPUCount)/1024*10) / 10
		fit.GPUMemoryGiB = &gib
	}
	sized.Fit = SetupFit{Memory: fit, Budget: BudgetFit{State: FitUnknown, Reason: "No current monthly cost, so the budget fit is unknown."}, Latency: latencyFit(setup, workload)}
	if value, set := optimizationcapability.ContextLength(profile.RuntimeArgs); set && contextTokensOver(value, contextTokens) {
		limit, _ := strconv.Atoi(value)
		sized.Fit.Memory.State = FitDoesNotFit
		sized.Fit.Memory.Reason = fmt.Sprintf("This setup accepts at most %s tokens per request (--max-model-len %d), and your requests need about %s.", count(limit), limit, count(contextTokens))
		return sized, 0, false
	}
	model, recorded := modelcheck.ReviewedModel(setup.Entry.Model, setup.Entry.Revision)
	usable, known := provideridentity.AcceleratorUsableMemoryMiB(profile.GPUHint)
	memory, memoryKnown := provideridentity.AcceleratorMemoryGiB(profile.GPUHint)
	if !recorded || !known || !memoryKnown {
		sized.Fit.Memory.Reason = "InferCrane has no recorded size for this model version, or no memory figure for this GPU, so whether it fits is unknown."
		return sized, 1, true
	}
	gpus := []modelcheck.GPU{{Name: profile.GPUHint, MemoryGiB: memory, UsableMiB: usable}}
	evaluate := func(concurrency int) modelcheck.Report {
		return modelcheck.Evaluate(model, modelcheck.EvaluateOptions{ContextTokens: contextTokens, Concurrency: concurrency, GPUs: gpus, Registries: registries, Now: time.Now().UTC()})
	}
	holds := func(report modelcheck.Report) bool {
		return report.Memory.State == modelcheck.Fits && report.Memory.GPUCount != nil && *report.Memory.GPUCount <= profile.GPUCount
	}
	peak := workload.PeakConcurrentRequests
	report := evaluate(peak)
	if report.Memory.State == modelcheck.Unknown {
		sized.Fit.Memory.Reason = "InferCrane could not size this setup: " + report.Memory.Reason
		return sized, 1, true
	}
	gpuLabel := gpuCountLabel(profile.GPUCount, profile.GPUHint)
	if holds(report) {
		sized.Fit.Memory.State = FitFits
		sized.Fit.Memory.RequiredGiB = requiredGiB(report)
		sized.Fit.Memory.Reason = fmt.Sprintf("By InferCrane's estimate, the model and %s requests of about %s tokens fit in the memory of %s.", count(peak), count(contextTokens), gpuLabel)
		sized.ReplicasReason = "One copy of the model has room for your peak in GPU memory. The Proof measures whether it answers fast enough."
		return sized, 1, true
	}
	if one := evaluate(1); !holds(one) {
		sized.Fit.Memory.State = FitDoesNotFit
		sized.Fit.Memory.Reason = fmt.Sprintf("By InferCrane's estimate, even one request of about %s tokens does not fit in the memory of %s next to the model.", count(contextTokens), gpuLabel)
		return sized, 0, false
	}
	low, high := 1, peak
	for low < high {
		middle := (low + high + 1) / 2
		if holds(evaluate(middle)) {
			low = middle
		} else {
			high = middle - 1
		}
	}
	replicas := (peak + low - 1) / low
	sized.Replicas = replicas
	sized.Fit.Memory.State = FitFits
	sized.Fit.Memory.Concurrency = low
	sized.Fit.Memory.RequiredGiB = requiredGiB(evaluate(low))
	sized.Fit.Memory.Reason = fmt.Sprintf("By InferCrane's estimate, one copy of the model on %s has memory for %s requests of about %s tokens, so %s copies hold your peak of %s.", gpuLabel, count(low), count(contextTokens), count(replicas), count(peak))
	sized.ReplicasReason = fmt.Sprintf("%s copies of the model have room for your peak in GPU memory. The Proof measures whether they answer fast enough.", count(replicas))
	// Each copy serves its share of the peak, so measured latency is read
	// against that share.
	sized.Fit.Latency = latencyFit(setup, shareOf(workload, replicas))
	if sized.Fit.Latency.Scope != "" {
		sized.Fit.Latency.Scope += fmt.Sprintf(" Assumes your peak spreads evenly over the %s copies, about %s requests at once each.", count(replicas), count(shareOf(workload, replicas).PeakConcurrentRequests))
	}
	return sized, replicas, true
}

func gpuCountLabel(count int, gpu string) string {
	if count > 1 {
		return fmt.Sprintf("%d × %s", count, gpu)
	}
	return "one " + gpu
}

func requiredGiB(report modelcheck.Report) *float64 {
	if len(report.Memory.Layouts) == 0 {
		return nil
	}
	gib := math.Round(float64(report.Memory.Layouts[0].PerGPURequiredBytes)*float64(report.Memory.Layouts[0].GPUCount)/(1<<30)*10) / 10
	return &gib
}

// contextTokensOver reports a context bound in the engine arguments that is
// shorter than the workload needs.
func contextTokensOver(value string, contextTokens int) bool {
	limit, err := strconv.Atoi(value)
	return err == nil && limit > 0 && contextTokens > limit
}

// latencyFit compares the target with a receipt's measured latency, using
// only sound bounds: latency grows with load and with request length. A cell
// measured at no less load and no shorter lengths than the workload that met
// the target says the workload meets it; a cell at no more load and no longer
// lengths that missed it says the workload misses it. Anything else is
// unknown.
func latencyFit(setup curatedrecipe.Starting, workload StartWorkload) LatencyFit {
	if workload.LatencyTarget == nil {
		return LatencyFit{State: FitUnknown, Reason: "No latency target was given."}
	}
	target := workload.LatencyTarget
	// within reports whether every targeted figure was measured and inside
	// the target, and whether any measured one was outside it.
	within := func(point curatedrecipe.MeasuredPoint) (bool, bool) {
		inside, outside := true, false
		check := func(goal int, measured *float64) {
			if goal == 0 {
				return
			}
			if measured == nil {
				inside = false
				return
			}
			if *measured > float64(goal) {
				inside, outside = false, true
			}
		}
		check(target.TTFTP95MS, point.TTFTP95MS)
		check(target.TPOTP95MS, point.InterTokenP95MS)
		return inside, outside
	}
	var meets, misses *curatedrecipe.MeasuredPoint
	for index := range setup.Profile.Starting.Measured {
		point := &setup.Profile.Starting.Measured[index]
		inside, outside := within(*point)
		heavier := point.Concurrency >= workload.PeakConcurrentRequests && point.InputTokens >= workload.InputTokens && point.OutputTokens >= workload.OutputTokens
		lighter := point.Concurrency <= workload.PeakConcurrentRequests && point.InputTokens <= workload.InputTokens && point.OutputTokens <= workload.OutputTokens
		if heavier && inside && (meets == nil || point.Concurrency < meets.Concurrency) {
			meets = point
		}
		if lighter && outside && (misses == nil || point.Concurrency > misses.Concurrency) {
			misses = point
		}
	}
	checks := func(point curatedrecipe.MeasuredPoint) string {
		parts := []string{}
		if target.TTFTP95MS > 0 && point.TTFTP95MS != nil {
			parts = append(parts, fmt.Sprintf("p95 time to first token %s ms against your %s ms", count(int(math.Round(*point.TTFTP95MS))), count(target.TTFTP95MS)))
		}
		if target.TPOTP95MS > 0 && point.InterTokenP95MS != nil {
			parts = append(parts, fmt.Sprintf("p95 time between tokens %.1f ms against your %s ms", *point.InterTokenP95MS, count(target.TPOTP95MS)))
		}
		return strings.Join(parts, "; ")
	}
	source, scope := setup.Profile.Starting.Source.EvidenceURL, measuredScope(setup)
	switch {
	case meets != nil:
		return LatencyFit{State: FitFits, MeasuredAt: measuredAt(*meets), TTFTP95MS: meets.TTFTP95MS, InterTokenP95MS: meets.InterTokenP95MS, Source: source, Scope: scope,
			Reason: "Measured inside your target in InferCrane's run at " + describeCell(*meets) + ", a load at least as heavy as yours: " + checks(*meets) + ". The Proof confirms it on your traffic."}
	case misses != nil:
		return LatencyFit{State: FitMisses, MeasuredAt: measuredAt(*misses), TTFTP95MS: misses.TTFTP95MS, InterTokenP95MS: misses.InterTokenP95MS, Source: source, Scope: scope,
			Reason: "Measured outside your target in InferCrane's run at " + describeCell(*misses) + ", a load no heavier than yours: " + checks(*misses) + ". The Proof measures it on your traffic."}
	case len(setup.Profile.Starting.Measured) == 0:
		return LatencyFit{State: FitUnknown, Reason: "InferCrane has not measured this setup's latency. The Proof measures it on your traffic."}
	default:
		nearest := nearestCell(setup, workload)
		return LatencyFit{State: FitUnknown, Source: source, Scope: scope,
			Reason: "No run of InferCrane's bounds your latency: none at least as heavy as your workload met the target, and none no heavier missed it. The nearest was " + describeCell(*nearest) + ". The Proof measures it on your traffic."}
	}
}

// shareOf is the workload one of replicas copies serves when the peak spreads
// evenly over them.
func shareOf(workload StartWorkload, replicas int) StartWorkload {
	if replicas > 1 {
		workload.PeakConcurrentRequests = (workload.PeakConcurrentRequests + replicas - 1) / replicas
	}
	return workload
}

// nearestCell is the measured cell closest to the workload in load and
// lengths, by the sum of absolute log ratios.
func nearestCell(setup curatedrecipe.Starting, workload StartWorkload) *curatedrecipe.MeasuredPoint {
	var nearest *curatedrecipe.MeasuredPoint
	distance := func(point curatedrecipe.MeasuredPoint) float64 {
		return shapeDistance(point, workload) + math.Abs(math.Log(float64(point.Concurrency)/float64(workload.PeakConcurrentRequests)))
	}
	for index := range setup.Profile.Starting.Measured {
		point := &setup.Profile.Starting.Measured[index]
		if nearest == nil || distance(*point) < distance(*nearest) {
			nearest = point
		}
	}
	return nearest
}

// measuredScope says what a receipt's figure stands on.
func measuredScope(setup curatedrecipe.Starting) string {
	return fmt.Sprintf("One run on one %s per server, measured %s on InferCrane's prompts, not yours; each figure is the median of the run's servers.", setup.Profile.GPUHint, setup.Profile.Starting.Source.Date)
}

// describeCell names a measured cell for a reason.
func describeCell(point curatedrecipe.MeasuredPoint) string {
	return fmt.Sprintf("%s requests at once, about %s tokens in and %s out (%s)", count(point.Concurrency), count(point.InputTokens), count(point.OutputTokens), point.Cell)
}

func measuredAt(point curatedrecipe.MeasuredPoint) *MeasuredAt {
	return &MeasuredAt{Cell: point.Cell, Concurrency: point.Concurrency, InputTokens: point.InputTokens, OutputTokens: point.OutputTokens}
}

// shapeDistance compares lengths by the sum of absolute log ratios, so 1k to
// 2k counts the same as 8k to 16k.
func shapeDistance(point curatedrecipe.MeasuredPoint, workload StartWorkload) float64 {
	return math.Abs(math.Log(float64(point.InputTokens)/float64(workload.InputTokens))) + math.Abs(math.Log(float64(point.OutputTokens)/float64(workload.OutputTokens)))
}

// priceSetup fills the monthly cost, the budget fit, and the cost per million
// output tokens from the price the plan selected.
func (p Planner) priceSetup(sized *Setup, planned Plan, workload StartWorkload) {
	sized.Cost.PerMonth = MonthlyCost{State: CostUnknown, Hours: HoursPerMonth, Replicas: sized.Replicas}
	sized.Cost.PerMillionOutputTokens = TokenCost{State: CostUnknown}
	if planned.Configuration != nil {
		sized.Provider, sized.Region = planned.Configuration.Provider, planned.Configuration.Region
		sized.Cost.PerMonth.Provider, sized.Cost.PerMonth.Region = planned.Configuration.Provider, planned.Configuration.Region
	}
	price := planned.Evidence.Price
	switch {
	case price.State == PriceNotShown:
		sized.Cost.PerMonth = MonthlyCost{State: CostNotShown, Hours: HoursPerMonth, Replicas: sized.Replicas, Provider: sized.Provider, Region: sized.Region, Reason: optimizationreport.PriceWithheldText}
		sized.Cost.PerMillionOutputTokens = TokenCost{State: CostNotShown, Reason: optimizationreport.PriceWithheldText}
		sized.Fit.Budget = BudgetFit{State: FitUnknown, Reason: "This setup runs on InferCrane's compute, whose price is not shown here, so the budget fit is unknown."}
		return
	case sized.Provider == "":
		sized.Cost.PerMonth.Reason = "No cloud was chosen, and none has a current price for this GPU, so the cost is unknown."
	case price.State != "current" || price.HourlyUSDPerReplica == nil:
		sized.Cost.PerMonth.Reason = "No current price observation for " + gpuCountLabel(sized.GPUCount, sized.GPU) + " on " + sized.Provider + " in this region, so the cost is unknown."
	case !price.DeploymentComparable || !strings.EqualFold(price.Currency, "USD"):
		sized.Cost.PerMonth.Reason = "The only current price for " + gpuCountLabel(sized.GPUCount, sized.GPU) + " on " + sized.Provider + " covers part of the machine, so the monthly cost is unknown."
	default:
		hourly := *price.HourlyUSDPerReplica
		monthly := math.Round(hourly*HoursPerMonth*float64(sized.Replicas)*100) / 100
		sized.Cost.PerMonth = MonthlyCost{State: CostCurrent, USD: &monthly, HourlyUSD: &hourly, Hours: HoursPerMonth, Replicas: sized.Replicas, Provider: sized.Provider, Region: price.regionOr(sized.Region), Source: price.Source, ObservedAt: price.ObservedAt, ValidUntil: price.ValidUntil,
			Reason: fmt.Sprintf("%s's listed price of $%.2f an hour for %s, for %s over %d hours. Stock, quota, discounts, and your invoice are separate.", sized.Provider, hourly, gpuCountLabel(sized.GPUCount, sized.GPU), replicasLabel(sized.Replicas), HoursPerMonth)}
		sized.Cost.PerMillionOutputTokens = tokenCost(*sized, hourly, workload)
	}
	sized.Fit.Budget = budgetFit(sized.Cost.PerMonth, workload.MonthlyBudgetUSD)
}

func (p PriceEvidence) regionOr(region string) string {
	if region != "" {
		return region
	}
	return "global"
}

// tokenCost bounds the cost of a million output tokens at the workload's
// peak from above: one replica's hourly price over the output speed of a
// receipt cell the workload is at least as fast as. Output speed rises with
// load (up to the server's limit) and with answer length, which spreads each
// prompt's prefill over more output; it falls with prompt length and with
// total context, which slows every decode step. So a cell counts only when its
// load is at most the peak, its prompt at least the workload's, its answer at
// most the workload's, and its total context at least the workload's. Among
// those, the fastest gives the tightest bound. Nothing else is comparable.
func tokenCost(sized Setup, hourly float64, workload StartWorkload) TokenCost {
	setup, found := startingSetup(sized.ID)
	if !found || len(setup.Profile.Starting.Measured) == 0 {
		return TokenCost{State: CostUnknown, Reason: "InferCrane has not measured this setup's speed, so the cost per million tokens is unknown. The Proof measures it on your traffic."}
	}
	// Each copy serves its share of the peak. The bound assumes output speed
	// does not fall as load rises to that share, which holds until a server
	// is overloaded; the receipt shows it held up to the heaviest load it
	// measured, so a share above that is unknown.
	workload = shareOf(workload, sized.Replicas)
	heaviest := 0
	for _, point := range setup.Profile.Starting.Measured {
		heaviest = max(heaviest, point.Concurrency)
	}
	scope := measuredScope(setup) + fmt.Sprintf(" Assumes one copy of the model serves %s requests at once without overload; InferCrane measured up to %s, and the Proof measures yours.", count(workload.PeakConcurrentRequests), count(heaviest))
	if sized.Replicas > 1 {
		scope += fmt.Sprintf(" Your peak is spread evenly over %s copies.", count(sized.Replicas))
	}
	if workload.PeakConcurrentRequests > heaviest {
		return TokenCost{State: CostUnknown, Scope: scope, Source: setup.Profile.Starting.Source.ReceiptURL,
			Reason: fmt.Sprintf("Each copy of the model would serve %s requests at once, more than InferCrane measured (%s), where a server can be overloaded and serve fewer tokens, so the cost per million tokens is unknown. The Proof measures it on your traffic.", count(workload.PeakConcurrentRequests), count(heaviest))}
	}
	var best *curatedrecipe.MeasuredPoint
	for index := range setup.Profile.Starting.Measured {
		point := &setup.Profile.Starting.Measured[index]
		slower := point.Concurrency <= workload.PeakConcurrentRequests && point.InputTokens >= workload.InputTokens && point.OutputTokens <= workload.OutputTokens && point.InputTokens+point.OutputTokens >= workload.InputTokens+workload.OutputTokens
		if slower && (best == nil || point.OutputTokensPerSecond > best.OutputTokensPerSecond) {
			best = point
		}
	}
	if best == nil {
		return TokenCost{State: CostUnknown, Scope: scope, Source: setup.Profile.Starting.Source.ReceiptURL,
			Reason: "No run of InferCrane's is one your workload is at least as fast as (a load no heavier, prompts at least as long, answers no longer), so the cost per million tokens is unknown. The nearest was " + describeCell(*nearestCell(setup, workload)) + "."}
	}
	usd := math.Round(hourly/(best.OutputTokensPerSecond*3600)*1e6*100) / 100
	speed := best.OutputTokensPerSecond
	return TokenCost{State: CostDerived, Bound: "at_most", USD: &usd, MeasuredOutputTokensPerSecond: &speed, MeasuredAt: measuredAt(*best), Source: setup.Profile.Starting.Source.ReceiptURL, Scope: scope,
		Reason: fmt.Sprintf("At most this at your peak: the hourly price over %.1f output tokens a second, measured at %s, a load no heavier than yours with prompts at least as long and answers no longer. Traffic lighter than that run's costs more per token.", speed, describeCell(*best))}
}

func startingSetup(id string) (curatedrecipe.Starting, bool) {
	for _, setup := range curatedrecipe.StartingSetups() {
		if setup.ID() == id {
			return setup, true
		}
	}
	return curatedrecipe.Starting{}, false
}

func budgetFit(cost MonthlyCost, budget *float64) BudgetFit {
	switch {
	case budget == nil:
		return BudgetFit{State: FitUnknown, Reason: "No monthly budget was given."}
	case cost.State != CostCurrent || cost.USD == nil:
		return BudgetFit{State: FitUnknown, Reason: "The monthly cost is unknown, so the budget fit is too."}
	case *cost.USD <= *budget:
		return BudgetFit{State: FitFits, Reason: fmt.Sprintf("$%.2f a month at the listed price, within your $%.2f.", *cost.USD, *budget)}
	default:
		return BudgetFit{State: FitOver, Reason: fmt.Sprintf("$%.2f a month at the listed price, over your $%.2f.", *cost.USD, *budget)}
	}
}

func startLess(a, b Setup) bool {
	rank := func(state string, order ...string) int {
		for index, value := range order {
			if state == value {
				return index
			}
		}
		return len(order)
	}
	// A setup with a price comes first: one without a current price on the
	// chosen cloud is often one the cloud does not offer.
	priced := func(cost MonthlyCost) int {
		if cost.State == CostCurrent || cost.State == CostNotShown {
			return 0
		}
		return 1
	}
	if x, y := priced(a.Cost.PerMonth), priced(b.Cost.PerMonth); x != y {
		return x < y
	}
	if x, y := rank(a.Fit.Budget.State, FitFits, FitUnknown, FitOver), rank(b.Fit.Budget.State, FitFits, FitUnknown, FitOver); x != y {
		return x < y
	}
	if x, y := rank(a.Fit.Latency.State, FitFits, FitUnknown, FitMisses), rank(b.Fit.Latency.State, FitFits, FitUnknown, FitMisses); x != y {
		return x < y
	}
	if x, y := rank(a.Source.Kind, curatedrecipe.SourceMeasuredByInferCrane), rank(b.Source.Kind, curatedrecipe.SourceMeasuredByInferCrane); x != y {
		return x < y
	}
	if (a.Cost.PerMonth.USD == nil) != (b.Cost.PerMonth.USD == nil) {
		return a.Cost.PerMonth.USD != nil
	}
	if a.Cost.PerMonth.USD != nil && *a.Cost.PerMonth.USD != *b.Cost.PerMonth.USD {
		return *a.Cost.PerMonth.USD < *b.Cost.PerMonth.USD
	}
	return false
}

// chooseStart takes the first setup and up to two more; when no model was
// named, each from another model.
func chooseStart(candidates []startCandidate, distinctModels bool) []startCandidate {
	chosen := []startCandidate{}
	models := map[string]bool{}
	for _, candidate := range candidates {
		if len(chosen) == 3 {
			break
		}
		if distinctModels && models[candidate.setup.Entry.Name] {
			continue
		}
		models[candidate.setup.Entry.Name] = true
		chosen = append(chosen, candidate)
	}
	return chosen
}

func replicasLabel(count int) string {
	if count == 1 {
		return "1 replica"
	}
	return fmt.Sprintf("%d replicas", count)
}

// count writes a whole number with thousands separators.
func count(value int) string {
	digits := fmt.Sprint(value)
	if value < 0 {
		return "-" + count(-value)
	}
	var out strings.Builder
	for index, digit := range digits {
		if index > 0 && (len(digits)-index)%3 == 0 {
			out.WriteByte(',')
		}
		out.WriteRune(digit)
	}
	return out.String()
}
