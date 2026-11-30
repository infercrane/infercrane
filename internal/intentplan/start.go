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
	FitUnknown    = "unknown"
)

// Cost states: a current price observation, a price at InferCrane's rate
// that is not shown, or unknown.
const (
	CostCurrent  = "current"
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
// DefaultsApplied names the workload fields left out and, when no cloud was
// named and a setup is suggested, "provider": the suggested setup's cloud is
// the planner's choice (the lowest current listed hourly price for its GPU,
// or a fixed order without one), which may have no price or connection.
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

// LatencyFit says what is known about latency on the customer's GPUs, which
// is nothing until the Proof measures it: the state is always unknown. When a
// receipt cell is comparable with the workload, Reference reports it as a
// run on another machine, never as a claim.
type LatencyFit struct {
	State     string     `json:"state"`
	Reason    string     `json:"reason"`
	Reference *Reference `json:"reference,omitempty"`
}

// Reference is one of InferCrane's measured runs that is comparable with the
// workload, shown for what it is: a run on another machine (where it ran and
// how it was measured), not a claim about the customer's deployment.
type Reference struct {
	MeasuredAt  MeasuredAt `json:"measured_at"`
	RanOn       string     `json:"ran_on"`
	Measurement string     `json:"measurement"`
	Source      string     `json:"source"`
	// Latency figures, and whether the run was inside the workload's target.
	TTFTP95MS       *float64 `json:"ttft_p95_ms,omitempty"`
	InterTokenP95MS *float64 `json:"inter_token_p95_ms,omitempty"`
	InsideTarget    *bool    `json:"inside_target,omitempty"`
	// The run's output speed.
	OutputTokensPerSecond *float64 `json:"output_tokens_per_second,omitempty"`
	// Statement says it in one plain sentence for a screen.
	Statement string `json:"statement"`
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

// TokenCost is the cost of a million output tokens on the customer's GPUs,
// which needs their speed: unknown until the Proof measures it, or not_shown
// when the price is InferCrane's rate. Reference gives a comparable run's
// speed on another machine, with no dollar figure.
type TokenCost struct {
	State     string     `json:"state"`
	Reason    string     `json:"reason"`
	Reference *Reference `json:"reference,omitempty"`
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

// StartRequested reports a request that asks for a starting setup: one with
// a workload, a monthly budget, or a closed model.
func StartRequested(request Request) bool {
	return request.Workload != nil || request.CurrentClosedModel != "" || request.MonthlyBudgetUSD != nil
}

func validateStart(request Request) error {
	// context_tokens and concurrency size a plan without a workload; a Start
	// request is sized from its workload. Both at once would leave one
	// silently unused.
	if StartRequested(request) && (request.ContextTokens != 0 || request.Concurrency != 0) {
		return errors.Join(ErrInvalidRequest, errors.New("context_tokens and concurrency size a plan without a workload, and a Start request (workload, monthly_budget_usd, or current_closed_model) is sized from its workload: send one or the other"))
	}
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
	if workload.InputTokens < 1 || workload.OutputTokens < 1 || workload.InputTokens > modelcheck.MaxContextTokens || workload.OutputTokens > modelcheck.MaxContextTokens || workload.InputTokens+workload.OutputTokens > modelcheck.MaxContextTokens {
		return errors.Join(ErrInvalidRequest, fmt.Errorf("workload.input_tokens and workload.output_tokens must be at least 1 and add up to at most %d", modelcheck.MaxContextTokens))
	}
	if target := workload.LatencyTarget; target != nil {
		if target.TTFTP95MS == 0 && target.TPOTP95MS == 0 || target.TTFTP95MS < 0 || target.TTFTP95MS > 600_000 || target.TPOTP95MS < 0 || target.TPOTP95MS > 60_000 {
			return errors.Join(ErrInvalidRequest, errors.New("workload.latency_target needs ttft_p95_ms (1 to 600,000) or tpot_p95_ms (1 to 60,000)"))
		}
	}
	return nil
}

// DefaultInputTokens and DefaultOutputTokens size a Start workload the caller
// did not describe, with modelcheck.DefaultConcurrency requests at once. The
// dashboard's Start form and `infercrane start` use the same values.
const (
	DefaultInputTokens  = 1024
	DefaultOutputTokens = 256
)

// startWorkload applies defaults to a Start request's workload and says
// which.
func startWorkload(request Request) StartWorkload {
	out := StartWorkload{Kind: WorkloadChat, PeakConcurrentRequests: modelcheck.DefaultConcurrency, InputTokens: DefaultInputTokens, OutputTokens: DefaultOutputTokens, MonthlyBudgetUSD: request.MonthlyBudgetUSD, DefaultsApplied: []string{}}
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
// measured before documented, then by known monthly cost, then popularity.
// The first is suggested and the next two, from other models when no model
// was named, are alternatives. The suggested setup also becomes the plan's
// configuration, so its deployment draft is the plan's. With nothing
// suggested, the plan has neither, and the answer says why.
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
	model, tied := startModel(request)
	if len(tied) > 0 {
		return tiedModels(result, answer, tied), nil
	}
	candidates := []startCandidate{}
	matchedModel, modelName := model == "", ""
	excluded := map[exclusionKind]int{}
	for _, setup := range curatedrecipe.StartingSetups() {
		if model != "" && !setupMatchesModel(setup, model) {
			continue
		}
		matchedModel = true
		if model != "" {
			modelName = setup.Entry.DisplayName
		}
		if request.GPU != "" && !strings.EqualFold(setup.Profile.GPUHint, request.GPU) && !provideridentity.MatchesGPU("", setup.Profile.GPUHint, request.GPU) {
			continue
		}
		if workload.Kind == WorkloadAgent && !callsTools(engineArgs(setup.Profile)) {
			answer.NotSuggested = append(answer.NotSuggested, Exclusion{ID: setup.ID(), Reason: "This setup's command doesn't turn on tool calling (--enable-auto-tool-choice with a --tool-call-parser), and agent traffic needs it."})
			excluded[excludedTools]++
			continue
		}
		sized, replicas, kind := p.sizeSetup(setup, workload, registries)
		if kind != excludedNone {
			answer.NotSuggested = append(answer.NotSuggested, Exclusion{ID: setup.ID(), Reason: sized.Fit.Memory.Reason})
			excluded[kind]++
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
	chosen := chooseStart(candidates, model == "")
	if len(chosen) == 0 {
		answer.Reason = noSuggestionReason(model, request.GPU, workload, matchedModel, modelName, excluded)
		result.Start = &answer
		// Nothing is suggested, so the plan has no configuration and no
		// deployment draft: it is not ready, whatever the model.
		remediation := "Choose a model with a starting setup, or change the workload."
		if !matchedModel {
			remediation = "Choose a model with a starting setup, or plan " + model + " without a workload, budget, or closed model."
		}
		result.Missing = append(result.Missing, MissingChoice{Field: "model", Prompt: "Which model do you want to start from?", Reason: answer.Reason, Options: startModelOptions(), Remediation: remediation})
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
			answer.NotSuggested = append(answer.NotSuggested, Exclusion{ID: candidate.setup.ID(), Reason: notListedReason(candidate, chosen, model == "")})
		}
	}
	// A cloud the request did not name is a default too: the suggested
	// setup's cloud is the one the planner chose, priced or not.
	if answer.Suggested.Provider != "" && canonicalProvider(request.Provider) == "" && providerFromIntent(request.Intent) == "" {
		answer.Workload.DefaultsApplied = append(answer.Workload.DefaultsApplied, "provider")
	}
	planned.Start = &answer
	return planned, nil
}

// exclusionKind is why a starting setup that matched was not a candidate.
type exclusionKind int

const (
	excludedNone exclusionKind = iota
	excludedTools
	excludedContext
	excludedMemory
)

// noSuggestionReason says why nothing was suggested, from what excluded the
// setups that matched: tool calling, the context limit, or memory.
func noSuggestionReason(model, gpu string, workload StartWorkload, matchedModel bool, modelName string, excluded map[exclusionKind]int) string {
	if !matchedModel {
		return noStartingSetupReason(model)
	}
	subject := "No starting setup"
	if modelName != "" {
		subject = "None of " + modelName + "'s starting setups"
	}
	onGPU := ""
	if gpu != "" {
		onGPU = " on " + gpu
	}
	contextTokens := max(workload.InputTokens+workload.OutputTokens, modelcheck.MinContextTokens)
	tools := "turns on tool calling (--enable-auto-tool-choice with a --tool-call-parser), and agent traffic needs it." + toolCallersSentence()
	switch {
	case len(excluded) == 0:
		return subject + " runs on " + gpu + "."
	case len(excluded) > 1:
		parts := []string{}
		for _, part := range []struct {
			kind exclusionKind
			text string
		}{
			{excludedTools, "%s %s tool calling, which agent traffic needs"},
			{excludedContext, "%s %s requests as long as yours (about " + count(contextTokens) + " tokens)"},
			{excludedMemory, "%s %s the memory for this workload"},
		} {
			n := excluded[part.kind]
			if n == 0 {
				continue
			}
			verb := map[exclusionKind][2]string{excludedTools: {"doesn't turn on", "don't turn on"}, excludedContext: {"doesn't accept", "don't accept"}, excludedMemory: {"doesn't have", "don't have"}}[part.kind]
			parts = append(parts, fmt.Sprintf(part.text, count(n), verb[min(n-1, 1)]))
		}
		return subject + onGPU + " holds this workload: " + strings.Join(parts, "; ") + ". Each setup's reason is listed with it."
	case excluded[excludedTools] > 0:
		return subject + onGPU + " " + tools
	case excluded[excludedContext] > 0:
		return fmt.Sprintf("%s%s accepts requests as long as yours (about %s tokens). Shorten the requests, or choose a model with a longer context.", subject, onGPU, count(contextTokens))
	default:
		return subject + onGPU + " has the memory for this workload. Lower the peak or the request lengths, or choose a GPU with more memory."
	}
}

func toolCallersSentence() string {
	if callers := toolCallingModels(); len(callers) > 0 {
		return " Models with a starting setup that does: " + strings.Join(callers, ", ") + "."
	}
	return ""
}

// startModel is the model a Start request names: its model, or else the one
// its intent names, a catalog model or a Hugging Face repository. A model
// named only in the intent is still the model asked for, so a Start request
// never answers it with another model's setup. When the intent names more
// than one catalog model equally, it returns them instead.
func startModel(request Request) (string, []curatedrecipe.Entry) {
	if request.Model != "" || request.Intent == "" {
		return request.Model, nil
	}
	recipes := curatedrecipe.All()
	if matches := scoreModels(recipes, "", request.Intent); len(matches) > 0 {
		tied := []curatedrecipe.Entry{}
		for _, match := range matches {
			if match.score == matches[0].score {
				tied = append(tied, match.entry)
			}
		}
		if len(tied) == 1 {
			return tied[0].Name, nil
		}
		return "", tied
	}
	for _, field := range strings.Fields(request.Intent) {
		token := strings.Trim(field, ".,;:!?()[]{}<>\"'`")
		token = strings.TrimPrefix(strings.TrimPrefix(token, "https://huggingface.co/"), "hf://")
		if repository, _, found := strings.Cut(token, "@"); found {
			token = repository
		}
		if modelcheck.ValidRepository(token) {
			return token, nil
		}
	}
	return "", nil
}

// tiedModels is the answer to an intent that names more than one model
// equally: nothing is sized until one is chosen.
func tiedModels(result Plan, answer StartAnswer, tied []curatedrecipe.Entry) Plan {
	names, options := []string{}, []Option{}
	for _, entry := range tied {
		names = append(names, entry.DisplayName)
		options = append(options, Option{Value: entry.Name, Label: entry.DisplayName, State: "reviewed"})
	}
	answer.Reason = "Your request names more than one model (" + strings.Join(names, ", ") + "), so InferCrane can't tell which to size. Choose one."
	result.Start = &answer
	result.Missing = append(result.Missing, MissingChoice{Field: "model", Prompt: "Which model do you want to start from?", Reason: answer.Reason, Options: options, Remediation: "Choose one of the models the request names."})
	result.Choices = append(result.Choices, Choice{Field: "model", Label: "Model", Editable: true, Required: true, Options: options})
	result.Architecture = baseArchitecture(nil)
	return result
}

// noStartingSetupReason is the answer for a named model without a starting
// setup: InferCrane sizes a workload only against starting setups, so it
// names the two ways forward.
func noStartingSetupReason(model string) string {
	name, configuration := model, "check it automatically and use that configuration"
	if entry, found := curatedrecipe.Get(model); found {
		name, configuration = entry.DisplayName, "use its reviewed configuration"
	} else {
		for _, entry := range curatedrecipe.All() {
			if strings.EqualFold(entry.Model, model) || strings.EqualFold(entry.DisplayName, model) {
				name, configuration = entry.DisplayName, "use its reviewed configuration"
			}
		}
	}
	names := []string{}
	for _, option := range startModelOptions() {
		names = append(names, option.Label)
	}
	others := strings.Join(names, ", ")
	if len(names) > 1 {
		others = strings.Join(names[:len(names)-1], ", ") + ", or " + names[len(names)-1]
	}
	return name + " has no starting setup yet, so InferCrane can't size it for your workload. To " + configuration + ", plan it without a workload, budget, or closed model. Or start from a model that has a starting setup: " + others + "."
}

// toolCallingModels names the models with a starting setup whose command
// turns on tool calling.
func toolCallingModels() []string {
	seen, names := map[string]bool{}, []string{}
	for _, setup := range curatedrecipe.StartingSetups() {
		if callsTools(engineArgs(setup.Profile)) && !seen[setup.Entry.Name] {
			seen[setup.Entry.Name] = true
			names = append(names, setup.Entry.DisplayName)
		}
	}
	return names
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

// HasStartingSetup reports whether a model, by catalog name, repository, or
// display name, has a starting setup: only then does a Start request size it
// for a workload.
func HasStartingSetup(model string) bool {
	for _, setup := range curatedrecipe.StartingSetups() {
		if setupMatchesModel(setup, model) {
			return true
		}
	}
	return false
}

func setupMatchesModel(setup curatedrecipe.Starting, model string) bool {
	wanted := normalizeIdentity(model)
	return wanted == normalizeIdentity(setup.Entry.Name) || wanted == normalizeIdentity(setup.Entry.Model) || wanted == normalizeIdentity(setup.Entry.DisplayName)
}

// callsTools reports a vLLM command that turns on tool calling: vLLM parses
// tool calls only with --enable-auto-tool-choice and a --tool-call-parser.
func callsTools(args []string) bool {
	choice, parser := false, false
	for _, arg := range args {
		choice = choice || arg == "--enable-auto-tool-choice"
		parser = parser || arg == "--tool-call-parser" || strings.HasPrefix(arg, "--tool-call-parser=")
	}
	return choice && parser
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
// workload's lengths and peak, and adds the latency reference for the
// replicas that hold the peak. Throughput is never inferred from memory.
func (p Planner) sizeSetup(setup curatedrecipe.Starting, workload StartWorkload, registries modelcheck.RegistrySnapshot) (Setup, int, exclusionKind) {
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
	fit, replicas, replicasReason, kind := fitMemory(setup.Entry, profile, profile.GPUHint, workload, registries)
	sized.Fit = SetupFit{Memory: fit, Budget: BudgetFit{State: FitUnknown, Reason: "No current monthly cost, so the budget fit is unknown."}, Latency: latencyFit(setup, workload, 1)}
	if kind != excludedNone {
		return sized, 0, kind
	}
	sized.Replicas, sized.ReplicasReason = replicas, replicasReason
	if replicas > 1 {
		// Each copy serves its share of the peak, so a reference is compared
		// with that share.
		sized.Fit.Latency = latencyFit(setup, workload, replicas)
	}
	return sized, replicas, excludedNone
}

// fitMemory checks one replica of a profile on gpu against the workload: the
// engine's context limit, the model's own context length, and the memory for
// the peak at the workload's lengths. When one replica does not hold the
// peak's KV cache, it finds how many requests one replica holds and how many
// replicas hold the peak. Without recorded sizes the fit is unknown and the
// profile is not excluded.
func fitMemory(entry curatedrecipe.Entry, profile curatedrecipe.ServingProfile, gpu string, workload StartWorkload, registries modelcheck.RegistrySnapshot) (MemoryFit, int, string, exclusionKind) {
	contextTokens := max(workload.InputTokens+workload.OutputTokens, modelcheck.MinContextTokens)
	fit := MemoryFit{State: FitUnknown, ContextTokens: contextTokens, Concurrency: workload.PeakConcurrentRequests, Source: "InferCrane's model check of the weights and config.json at the pinned commit"}
	gpuCount := max(profile.GPUCount, 1)
	if usable, known := provideridentity.AcceleratorUsableMemoryMiB(gpu); known {
		gib := math.Round(float64(usable)*float64(gpuCount)/1024*10) / 10
		fit.GPUMemoryGiB = &gib
	}
	if value, set := optimizationcapability.ContextLength(engineArgs(profile)); set && contextTokensOver(value, contextTokens) {
		limit, _ := strconv.Atoi(value)
		fit.State = FitDoesNotFit
		fit.Reason = fmt.Sprintf("This setup accepts at most %s tokens per request (--max-model-len %d), and your requests need about %s.", count(limit), limit, count(contextTokens))
		return fit, 0, "", excludedContext
	}
	model, recorded := modelcheck.ReviewedModel(entry.Model, entry.Revision)
	// The model's own context length bounds every request, whatever the GPU;
	// the memory check alone would cap the request silently.
	if recorded && model.Config != nil && model.Config.ContextLength > 0 && contextTokens > model.Config.ContextLength {
		fit.State = FitDoesNotFit
		fit.Reason = fmt.Sprintf("%s handles at most %s tokens per request (its own context length), and your requests need about %s.", entry.DisplayName, count(model.Config.ContextLength), count(contextTokens))
		return fit, 0, "", excludedContext
	}
	usable, known := provideridentity.AcceleratorUsableMemoryMiB(gpu)
	memory, memoryKnown := provideridentity.AcceleratorMemoryGiB(gpu)
	if !recorded || !known || !memoryKnown {
		fit.Reason = "InferCrane has no recorded size for this model version, or no memory figure for this GPU, so whether it fits is unknown."
		return fit, 1, "", excludedNone
	}
	gpus := []modelcheck.GPU{{Name: gpu, MemoryGiB: memory, UsableMiB: usable}}
	// The check runs at exactly the workload's load, or says it cannot: a
	// quietly capped load never reads as the one the workload asked for.
	var loadErr error
	evaluate := func(concurrency int) modelcheck.Report {
		report, err := modelcheck.EvaluateExact(model, modelcheck.EvaluateOptions{ContextTokens: contextTokens, Concurrency: concurrency, GPUs: gpus, Registries: registries, Now: time.Now().UTC()})
		if err != nil && loadErr == nil {
			loadErr = err
		}
		return report
	}
	holds := func(report modelcheck.Report) bool {
		return report.Memory.State == modelcheck.Fits && report.Memory.GPUCount != nil && *report.Memory.GPUCount <= gpuCount && report.Memory.ContextTokens == contextTokens
	}
	peak := workload.PeakConcurrentRequests
	report := evaluate(peak)
	var load *modelcheck.LoadError
	if errors.As(loadErr, &load) {
		fit.State = FitDoesNotFit
		fit.Reason = fmt.Sprintf("InferCrane's model check can't run at your load (%s), so this setup is not sized for it.", load.Error())
		if load.Field == "context_tokens" && load.Declared {
			fit.Reason = fmt.Sprintf("%s handles at most %s tokens per request (its own context length), and your requests need about %s.", entry.DisplayName, count(load.Limit), count(contextTokens))
		}
		if load.Field == "concurrency" {
			return fit, 0, "", excludedMemory
		}
		return fit, 0, "", excludedContext
	}
	if report.Memory.State == modelcheck.Unknown {
		fit.Reason = "InferCrane could not size this setup: " + report.Memory.Reason
		return fit, 1, "", excludedNone
	}
	gpuLabel := gpuCountLabel(gpuCount, gpu)
	if holds(report) {
		fit.State = FitFits
		fit.RequiredGiB = requiredGiB(report)
		fit.Reason = fmt.Sprintf("By InferCrane's estimate, the model and %s of about %s tokens fit in the memory of %s.", requestsLabel(peak), count(contextTokens), gpuLabel)
		return fit, 1, "One copy of the model has room for your peak in GPU memory. The Proof measures whether it answers fast enough.", excludedNone
	}
	if one := evaluate(1); !holds(one) {
		fit.State = FitDoesNotFit
		fit.Reason = fmt.Sprintf("By InferCrane's estimate, even one request of about %s tokens does not fit in the memory of %s next to the model.", count(contextTokens), gpuLabel)
		return fit, 0, "", excludedMemory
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
	fit.State = FitFits
	fit.Concurrency = low
	fit.RequiredGiB = requiredGiB(evaluate(low))
	fit.Reason = fmt.Sprintf("By InferCrane's estimate, one copy of the model on %s has memory for %s of about %s tokens, so %s copies hold your peak of %s.", gpuLabel, requestsLabel(low), count(contextTokens), count(replicas), count(peak))
	return fit, replicas, fmt.Sprintf("%s copies of the model have room for your peak in GPU memory. The Proof measures whether they answer fast enough.", count(replicas)), excludedNone
}

// engineArgs is every engine argument a profile sets: its runtime arguments
// and, for a custom image, the command.
func engineArgs(profile curatedrecipe.ServingProfile) []string {
	return append(append([]string{}, profile.RuntimeArgs...), profile.Workload.Command...)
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

// latencyFit reports latency on the customer's GPUs as unknown, always: the
// receipts ran on another machine, and a performance claim needs the exact
// runtime, router, and provider. A receipt cell becomes a reference only when
// it bounds the workload: at least as heavy as one copy's largest share (load,
// prompt, and answer) and inside the target in that run, or no heavier than
// its smallest share and outside the target.
func latencyFit(setup curatedrecipe.Starting, workload StartWorkload, replicas int) LatencyFit {
	unknown := LatencyFit{State: FitUnknown}
	switch {
	case workload.LatencyTarget == nil:
		unknown.Reason = "No latency target was given."
		return unknown
	case len(setup.Profile.Starting.Measured) == 0:
		unknown.Reason = "InferCrane has not measured this setup. The Proof measures latency on your GPUs."
		return unknown
	}
	target := workload.LatencyTarget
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
	largest, smallest := shareCeil(workload.PeakConcurrentRequests, replicas), shareFloor(workload.PeakConcurrentRequests, replicas)
	var meets, misses *curatedrecipe.MeasuredPoint
	for index := range setup.Profile.Starting.Measured {
		point := &setup.Profile.Starting.Measured[index]
		if point.InputTokens == 0 {
			continue
		}
		inside, outside := within(*point)
		heavier := point.Concurrency >= largest && point.InputTokens >= workload.InputTokens && point.OutputTokens >= workload.OutputTokens
		lighter := point.Concurrency <= smallest && point.InputTokens <= workload.InputTokens && point.OutputTokens <= workload.OutputTokens
		if heavier && inside && (meets == nil || point.Concurrency < meets.Concurrency) {
			meets = point
		}
		if lighter && outside && (misses == nil || point.Concurrency > misses.Concurrency) {
			misses = point
		}
	}
	point, inside := meets, true
	if point == nil {
		point, inside = misses, false
	}
	if point == nil {
		unknown.Reason = "None of InferCrane's runs is comparable with your workload, so there is no reference. The Proof measures latency on your GPUs."
		if nearest := nearestCell(setup, workload); nearest != nil {
			unknown.Reason = "None of InferCrane's runs is comparable with your workload, so there is no reference; the nearest was " + describeCell(*nearest) + ". The Proof measures latency on your GPUs."
		}
		return unknown
	}
	reference := newReference(setup, *point)
	reference.TTFTP95MS, reference.InterTokenP95MS, reference.InsideTarget = point.TTFTP95MS, point.InterTokenP95MS, &inside
	figures := []string{}
	if target.TTFTP95MS > 0 && point.TTFTP95MS != nil {
		figures = append(figures, fmt.Sprintf("the first token arrived in %s ms", count(int(math.Round(*point.TTFTP95MS)))))
	}
	if target.TPOTP95MS > 0 && point.InterTokenP95MS != nil {
		figures = append(figures, fmt.Sprintf("tokens came %.1f ms apart", *point.InterTokenP95MS))
	}
	verdict := "outside the target you set"
	if inside {
		verdict = "inside the target you set"
	}
	// A fact about that run, never a verdict on the caller's servers.
	reference.Statement = fmt.Sprintf("In %s, with %s, %s at the 95th percentile, %s. Your servers may differ; the Proof measures them.", reference.RanOn, describeCell(*point), strings.Join(figures, " and "), verdict)
	unknown.Reason = "Latency on your GPUs is unknown until the Proof measures it. The reference is a run on another machine, not a claim about yours."
	unknown.Reference = &reference
	return unknown
}

func newReference(setup curatedrecipe.Starting, point curatedrecipe.MeasuredPoint) Reference {
	starting := setup.Profile.Starting
	return Reference{MeasuredAt: *measuredAt(point), RanOn: starting.RanOn, Measurement: starting.Measurement, Source: starting.Source.EvidenceURL}
}

// shareCeil and shareFloor are one copy's largest and smallest share of the
// peak when it spreads evenly over replicas copies: a heavier cell must be
// compared with the largest share, a lighter one with the smallest.
func shareCeil(peak, replicas int) int {
	return (peak + max(replicas, 1) - 1) / max(replicas, 1)
}

func shareFloor(peak, replicas int) int {
	return max(peak/max(replicas, 1), 1)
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
		if point.InputTokens == 0 {
			continue
		}
		if nearest == nil || distance(*point) < distance(*nearest) {
			nearest = point
		}
	}
	return nearest
}

// describeCell names a measured cell for a reason.
func describeCell(point curatedrecipe.MeasuredPoint) string {
	return fmt.Sprintf("%s at once, about %s tokens in and %s out (%s)", requestsLabel(point.Concurrency), count(point.InputTokens), count(point.OutputTokens), point.Cell)
}

func measuredAt(point curatedrecipe.MeasuredPoint) *MeasuredAt {
	return &MeasuredAt{Cell: point.Cell, Concurrency: point.Concurrency, InputTokens: point.InputTokens, OutputTokens: point.OutputTokens}
}

// shapeDistance compares lengths by the sum of absolute log ratios, so 1k to
// 2k counts the same as 8k to 16k.
func shapeDistance(point curatedrecipe.MeasuredPoint, workload StartWorkload) float64 {
	return math.Abs(math.Log(float64(point.InputTokens)/float64(workload.InputTokens))) + math.Abs(math.Log(float64(point.OutputTokens)/float64(workload.OutputTokens)))
}

// priceSetup fills the monthly cost and the budget fit from the price the plan
// selected, and the cost per million output tokens, which no price states.
func (p Planner) priceSetup(sized *Setup, planned Plan, workload StartWorkload) {
	sized.Cost.PerMonth = MonthlyCost{State: CostUnknown, Hours: HoursPerMonth, Replicas: sized.Replicas}
	sized.Cost.PerMillionOutputTokens = tokenCost(*sized, workload)
	if planned.Configuration != nil {
		sized.Provider, sized.Region = planned.Configuration.Provider, planned.Configuration.Region
		sized.Cost.PerMonth.Provider, sized.Cost.PerMonth.Region = planned.Configuration.Provider, planned.Configuration.Region
	}
	price := planned.Evidence.Price
	switch {
	case price.State == PriceNotShown:
		sized.Cost.PerMonth = MonthlyCost{State: CostNotShown, Hours: HoursPerMonth, Replicas: sized.Replicas, Provider: sized.Provider, Region: sized.Region, Reason: optimizationreport.PriceWithheldText}
		sized.Cost.PerMillionOutputTokens.State, sized.Cost.PerMillionOutputTokens.Reason = CostNotShown, optimizationreport.PriceWithheldText
		sized.Fit.Budget = BudgetFit{State: FitUnknown, Reason: "This setup runs on InferCrane's compute, whose price is not shown here, so the budget fit is unknown."}
		return
	case sized.Provider == "":
		// With no provider named, one with a current price is chosen, a
		// price at InferCrane's rate included (choosing it by a fixed order),
		// so this says only what is true in every case.
		sized.Cost.PerMonth.Reason = "No cloud was chosen for this setup, so the cost is unknown."
	case price.State != "current" || price.HourlyUSDPerReplica == nil:
		sized.Cost.PerMonth.Reason = "No current price observation for " + gpuCountLabel(sized.GPUCount, sized.GPU) + " on " + sized.Provider + " in this region, so the cost is unknown."
	case !price.DeploymentComparable || !strings.EqualFold(price.Currency, "USD"):
		sized.Cost.PerMonth.Reason = "The only current price for " + gpuCountLabel(sized.GPUCount, sized.GPU) + " on " + sized.Provider + " covers part of the machine, so the monthly cost is unknown."
	default:
		hourly := *price.HourlyUSDPerReplica
		monthly := math.Round(hourly*HoursPerMonth*float64(sized.Replicas)*100) / 100
		sized.Cost.PerMonth = MonthlyCost{State: CostCurrent, USD: &monthly, HourlyUSD: &hourly, Hours: HoursPerMonth, Replicas: sized.Replicas, Provider: sized.Provider, Region: price.regionOr(sized.Region), Source: price.Source, ObservedAt: price.ObservedAt, ValidUntil: price.ValidUntil,
			Reason: fmt.Sprintf("%s's listed price of %s an hour for %s, for %s over %d hours. Stock, quota, discounts, and your invoice are separate.", sized.Provider, USD(hourly), gpuCountLabel(sized.GPUCount, sized.GPU), replicasLabel(sized.Replicas), HoursPerMonth)}
	}
	sized.Fit.Budget = budgetFit(sized.Cost.PerMonth, workload.MonthlyBudgetUSD)
}

func (p PriceEvidence) regionOr(region string) string {
	if region != "" {
		return region
	}
	return "global"
}

// tokenCost reports the cost of a million output tokens on the customer's
// GPUs as unknown: it needs their speed, which only the Proof measures. A
// receipt cell becomes a reference when the workload is at least as fast as
// it, so the speed it gives is not flattering: load at most one copy's
// smallest share of the peak, prompt at least the workload's, answer at most
// the workload's, and total context at least the workload's. Output speed
// rises with load until a server is overloaded, so a share above the heaviest
// load the receipt measured gives no reference. The reference gives the run's
// speed only, never a dollar figure.
func tokenCost(sized Setup, workload StartWorkload) TokenCost {
	cost := TokenCost{State: CostUnknown, Reason: "The cost per million output tokens on your GPUs needs their speed, which the Proof measures."}
	setup, found := startingSetup(sized.ID)
	if !found || len(setup.Profile.Starting.Measured) == 0 {
		cost.Reason += " InferCrane has not measured this setup, so there is no reference."
		return cost
	}
	share, heaviest := shareFloor(workload.PeakConcurrentRequests, sized.Replicas), 0
	for _, point := range setup.Profile.Starting.Measured {
		heaviest = max(heaviest, point.Concurrency)
	}
	if shareCeil(workload.PeakConcurrentRequests, sized.Replicas) > heaviest {
		cost.Reason += fmt.Sprintf(" Each copy of the model would serve up to %s at once, more than InferCrane measured (%s), where a server can be overloaded, so there is no reference.", requestsLabel(shareCeil(workload.PeakConcurrentRequests, sized.Replicas)), count(heaviest))
		return cost
	}
	var best *curatedrecipe.MeasuredPoint
	for index := range setup.Profile.Starting.Measured {
		point := &setup.Profile.Starting.Measured[index]
		if point.InputTokens == 0 {
			continue
		}
		slower := point.Concurrency <= share && point.InputTokens >= workload.InputTokens && point.OutputTokens <= workload.OutputTokens && point.InputTokens+point.OutputTokens >= workload.InputTokens+workload.OutputTokens
		if slower && (best == nil || point.OutputTokensPerSecond > best.OutputTokensPerSecond) {
			best = point
		}
	}
	if best == nil {
		cost.Reason += " None of InferCrane's runs is comparable with your workload, so there is no reference."
		if nearest := nearestCell(setup, workload); nearest != nil {
			cost.Reason = strings.TrimSuffix(cost.Reason, ".") + "; the nearest was " + describeCell(*nearest) + "."
		}
		return cost
	}
	reference := newReference(setup, *best)
	speed := best.OutputTokensPerSecond
	reference.OutputTokensPerSecond = &speed
	reference.Source = setup.Profile.Starting.Source.ReceiptURL
	reference.Statement = fmt.Sprintf("In %s, this setup served %.1f output tokens a second at %s. A reference from another machine, not a figure for yours; the Proof measures it on your GPUs.", reference.RanOn, speed, describeCell(*best))
	cost.Reason = "The cost per million output tokens on your GPUs needs their speed, which the Proof measures. The reference is a run on another machine, not a bound."
	cost.Reference = &reference
	return cost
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
		return BudgetFit{State: FitFits, Reason: fmt.Sprintf("%s a month at the listed price, within your %s.", USD(*cost.USD), USD(*budget))}
	default:
		return BudgetFit{State: FitOver, Reason: fmt.Sprintf("%s a month at the listed price, over your %s.", USD(*cost.USD), USD(*budget))}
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

// notListedReason says why a setup that holds the workload is not among the
// listed ones: another setup of its model is listed, or the first rule of the
// order that puts the last listed setup ahead of it.
func notListedReason(candidate startCandidate, chosen []startCandidate, distinctModels bool) string {
	if distinctModels {
		for _, listed := range chosen {
			if listed.setup.Entry.Name == candidate.setup.Entry.Name {
				return "It holds your workload too. Another setup of " + candidate.setup.Entry.DisplayName + " is listed, and the list shows one setup per model."
			}
		}
	}
	last, setup := chosen[len(chosen)-1].sized, candidate.sized
	priced := func(cost MonthlyCost) bool { return cost.State == CostCurrent || cost.State == CostNotShown }
	switch {
	case priced(last.Cost.PerMonth) && !priced(setup.Cost.PerMonth):
		return "It holds your workload too, but it has no current price on this cloud, and the listed setups have one."
	case last.Fit.Budget.State != setup.Fit.Budget.State && setup.Fit.Budget.State == FitOver:
		return "It holds your workload too, but its listed price is over your budget."
	case last.Fit.Budget.State == FitFits && setup.Fit.Budget.State == FitUnknown:
		return "It holds your workload too, but whether it fits your budget is unknown, and the listed setups fit it."
	case last.Source.Kind == curatedrecipe.SourceMeasuredByInferCrane && setup.Source.Kind != curatedrecipe.SourceMeasuredByInferCrane:
		return "It holds your workload too. The listed setups were measured by InferCrane; this one runs the publisher's command, unmeasured."
	case last.Cost.PerMonth.USD != nil && setup.Cost.PerMonth.USD != nil && *last.Cost.PerMonth.USD < *setup.Cost.PerMonth.USD:
		return fmt.Sprintf("It holds your workload too, but it costs more a month at listed prices (%s).", USD(*setup.Cost.PerMonth.USD))
	default:
		return "It holds your workload too. Up to three setups are listed, and the listed ones are of more popular models."
	}
}

func requestsLabel(n int) string {
	if n == 1 {
		return "1 request"
	}
	return count(n) + " requests"
}

func replicasLabel(count int) string {
	if count == 1 {
		return "1 replica"
	}
	return fmt.Sprintf("%d replicas", count)
}

// USD writes US dollars with thousands separators and cents, rounding half
// away from zero, such as $1,500.00: the one money format of a Start answer,
// which the CLI uses too.
func USD(value float64) string {
	cents := int64(math.Round(math.Abs(value) * 100))
	sign := ""
	if value < 0 && cents != 0 {
		sign = "-"
	}
	return fmt.Sprintf("%s$%s.%02d", sign, count(int(cents/100)), cents%100)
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
