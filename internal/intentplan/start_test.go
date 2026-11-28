package intentplan

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/integration"
	"github.com/infercrane/infercrane/internal/pricing"
)

// startPlanner prices one replica of L4, L40S, and H100 on RunPod, which is
// connected, and nothing else.
func startPlanner(t *testing.T) Planner {
	t.Helper()
	registry, err := integration.V1Catalog()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, time.November, 28, 15, 0, 0, 0, time.UTC)
	price := func(hourly float64) pricing.Estimate {
		return pricing.Estimate{Currency: "USD", Hourly: hourly, CostScope: pricing.CostScopeInstanceTotal, Authority: pricing.PriceAuthorityProviderAPI, Source: "https://api.runpod.io/graphql", ObservedAt: now.Add(-time.Minute), StaleAfter: time.Hour}
	}
	return Planner{
		Compatibility: registry.Snapshot().Compatibility,
		Providers:     []Provider{{ID: "runpod", Label: "RunPod", State: "ready"}, {ID: "aws", Label: "AWS", State: "connection-required", Reason: "AWS workload identity is not configured"}},
		Prices: map[pricing.Request]pricing.Estimate{
			{Cloud: "runpod", Region: "global", GPU: "NVIDIA L4", GPUCount: 1, Replicas: 1}:             price(.44),
			{Cloud: "runpod", Region: "global", GPU: "NVIDIA L40S", GPUCount: 1, Replicas: 1}:           price(.86),
			{Cloud: "runpod", Region: "global", GPU: "NVIDIA H100 80GB HBM3", GPUCount: 1, Replicas: 1}: price(2.39),
		},
		Now: func() time.Time { return now },
	}
}

func budget(value float64) *float64 { return &value }

func chat(peak, input, output int) *Workload {
	return &Workload{Kind: WorkloadChat, PeakConcurrentRequests: peak, InputTokens: input, OutputTokens: output}
}

// A team with no model gets one suggested setup and up to two alternatives
// from other models, each sized, priced, and sourced; the suggestion is also
// the plan, with a deployment draft.
func TestStartSuggestsASetupWithSourcedFigures(t *testing.T) {
	plan, err := startPlanner(t).Plan(Request{Workload: chat(16, 800, 300), MonthlyBudgetUSD: budget(1500), Provider: "runpod"})
	if err != nil {
		t.Fatal(err)
	}
	start := plan.Start
	if start == nil || start.SchemaVersion != StartSchemaVersion || start.Suggested == nil || len(start.Alternatives) != 2 || start.Boundary == "" || start.ClosedModel != nil {
		t.Fatalf("start=%+v", start)
	}
	models := map[string]bool{}
	for _, setup := range append([]Setup{*start.Suggested}, start.Alternatives...) {
		if models[setup.Model.Name] {
			t.Fatalf("two setups of %s", setup.Model.Name)
		}
		models[setup.Model.Name] = true
		if setup.Fit.Memory.State != FitFits || setup.Fit.Memory.Source == "" || setup.Fit.Memory.RequiredGiB == nil || setup.Fit.Memory.GPUMemoryGiB == nil || *setup.Fit.Memory.RequiredGiB > *setup.Fit.Memory.GPUMemoryGiB {
			t.Fatalf("%s memory fit %+v", setup.ID, setup.Fit.Memory)
		}
		month := setup.Cost.PerMonth
		if month.State != CostCurrent || month.USD == nil || month.Source != "https://api.runpod.io/graphql" || month.ObservedAt == nil || month.ValidUntil == nil || month.Hours != HoursPerMonth || month.Provider != "runpod" {
			t.Fatalf("%s monthly cost %+v", setup.ID, month)
		}
		if want := math.Round(*month.HourlyUSD*HoursPerMonth*float64(setup.Replicas)*100) / 100; *month.USD != want {
			t.Fatalf("%s: monthly %.2f, want %.2f", setup.ID, *month.USD, want)
		}
		if setup.Fit.Budget.State == FitUnknown || setup.Fit.Latency.State != FitUnknown || setup.Fit.Latency.Reason != "No latency target was given." {
			t.Fatalf("%s fits %+v", setup.ID, setup.Fit)
		}
		if setup.Source.Kind == "" || setup.Source.PublisherCommandURL == "" || setup.Model.LicenseNote == "" || !strings.HasPrefix(setup.Engine.Image, "vllm/vllm-openai@sha256:") || setup.Engine.Version != "0.34.0" {
			t.Fatalf("%s source %+v engine %+v", setup.ID, setup.Source, setup.Engine)
		}
		if setup.Source.Kind != "measured_by_infercrane" && setup.Cost.PerMillionOutputTokens.State != CostUnknown {
			t.Fatalf("%s: a cost per token without a measurement: %+v", setup.ID, setup.Cost.PerMillionOutputTokens)
		}
		if setup.DeploymentDraft == nil || setup.DeploymentDraft.Validate() != nil || setup.DeploymentDraft.ModelRevision != setup.Model.Revision || setup.DeploymentDraft.GPU != setup.GPU {
			t.Fatalf("%s draft %+v missing %+v", setup.ID, setup.DeploymentDraft, setup.Missing)
		}
	}
	// The suggestion is the plan.
	suggested := start.Suggested
	if plan.Status != "ready" || plan.Model == nil || plan.Model.Repository != suggested.Model.Repository || plan.Configuration == nil || plan.Configuration.GPU != suggested.GPU || plan.DeploymentDraft == nil || plan.DeploymentDraft.Model != suggested.Model.Repository {
		t.Fatalf("plan does not follow the suggestion: %+v %+v", plan.Model, plan.Configuration)
	}
	// Within budget comes first.
	if suggested.Fit.Budget.State != FitFits {
		t.Fatalf("the suggestion is not within budget: %+v", suggested.Fit.Budget)
	}
	encoded, _ := json.Marshal(NewEnvelope(plan))
	for _, field := range []string{`"start":`, `"suggested":`, `"alternatives":`, `"not_suggested":`, `"per_million_output_tokens":`, `"defaults_applied":[]`, `"boundary":`} {
		if !strings.Contains(string(encoded), field) {
			t.Fatalf("envelope lacks %s", field)
		}
	}
}

// The setup InferCrane measured on an L4 carries the receipt's numbers. The
// latency fit uses sound bounds only: a cell at least as heavy as the
// workload that met the target, or one no heavier that missed it. The cost
// per million tokens comes from the speed of the nearest cell no heavier than
// the peak.
func TestStartUsesTheReceiptForAMeasuredSetup(t *testing.T) {
	request := Request{Model: "qwen3-8b", GPU: "L4", Provider: "runpod", Workload: chat(16, 40, 250)}
	request.Workload.LatencyTarget = &LatencyTarget{TTFTP95MS: 500, TPOTP95MS: 70}
	plan, err := startPlanner(t).Plan(request)
	if err != nil {
		t.Fatal(err)
	}
	setup := plan.Start.Suggested
	if setup == nil || setup.ID != "qwen3-8b-l4" || setup.Source.Kind != "measured_by_infercrane" || !strings.HasSuffix(setup.Source.ReceiptURL, "qwen3-8b-fp8-l4-confirmation-2026-11-26.md") {
		t.Fatalf("setup %+v", setup)
	}
	// short chat at 16: 43 tokens in, 264 out, both at least the workload's.
	latency := setup.Fit.Latency
	if latency.State != FitFits || latency.MeasuredAt == nil || latency.MeasuredAt.Concurrency != 16 || latency.MeasuredAt.Cell != "short chat" || *latency.TTFTP95MS != 218.1 || *latency.InterTokenP95MS != 65.5 || !strings.Contains(latency.Source, "evidence/") || !strings.Contains(latency.Reason, "Measured inside your target") {
		t.Fatalf("latency %+v", latency)
	}
	tokens := setup.Cost.PerMillionOutputTokens
	if want := math.Round(.44/(242.7*3600)*1e6*100) / 100; tokens.State != CostDerived || tokens.USD == nil || *tokens.USD != want || *tokens.MeasuredOutputTokensPerSecond != 242.7 || tokens.MeasuredAt.Concurrency != 16 {
		t.Fatalf("per million tokens %+v, want %.2f", tokens, want)
	}
	// Longer prompts than any lighter-or-equal cell met: no bound either way.
	request.Workload.InputTokens = 50
	plan, _ = startPlanner(t).Plan(request)
	if plan.Start.Suggested.Fit.Latency.State != FitUnknown {
		t.Fatalf("unbounded %+v", plan.Start.Suggested.Fit.Latency)
	}
	// A cell no heavier than the workload that missed the target: misses.
	request.Workload = chat(16, 4000, 300)
	request.Workload.LatencyTarget = &LatencyTarget{TTFTP95MS: 1000}
	plan, _ = startPlanner(t).Plan(request)
	if latency := plan.Start.Suggested.Fit.Latency; latency.State != FitMisses || latency.MeasuredAt.Cell != "long context" || latency.MeasuredAt.Concurrency != 16 || !strings.Contains(latency.Reason, "Measured outside your target") {
		t.Fatalf("missed target %+v", latency)
	}
	// A tighter time between tokens than a heavier cell met is not a fit,
	// and with no lighter cell that missed it, it is unknown.
	request.Workload = chat(16, 40, 250)
	request.Workload.LatencyTarget = &LatencyTarget{TPOTP95MS: 50}
	plan, _ = startPlanner(t).Plan(request)
	if plan.Start.Suggested.Fit.Latency.State != FitUnknown {
		t.Fatalf("tight target %+v", plan.Start.Suggested.Fit.Latency)
	}
	// Below the lightest measured load the speed is not known, so neither is
	// the cost per token.
	request.Workload = chat(8, 40, 250)
	plan, _ = startPlanner(t).Plan(request)
	if setup := plan.Start.Suggested; setup.Cost.PerMillionOutputTokens.State != CostUnknown {
		t.Fatalf("lighter load %+v", setup.Cost.PerMillionOutputTokens)
	}
}

// A setup that does not hold the workload is not suggested, and says why.
func TestStartExplainsWhatItDidNotSuggest(t *testing.T) {
	plan, err := startPlanner(t).Plan(Request{Model: "qwen3-8b", Provider: "runpod", Workload: chat(4, 8000, 1000)})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, exclusion := range plan.Start.NotSuggested {
		if exclusion.ID == "qwen3-8b-l4" {
			found = strings.Contains(exclusion.Reason, "--max-model-len 8192") && strings.Contains(exclusion.Reason, "about 9,000")
		}
	}
	if !found || plan.Start.Suggested == nil || plan.Start.Suggested.ID == "qwen3-8b-l4" {
		t.Fatalf("not suggested %+v", plan.Start.NotSuggested)
	}
	// Agent traffic needs tool calling.
	plan, _ = startPlanner(t).Plan(Request{Provider: "runpod", Workload: &Workload{Kind: WorkloadAgent, PeakConcurrentRequests: 4, InputTokens: 2000, OutputTokens: 400}})
	excluded := 0
	for _, exclusion := range plan.Start.NotSuggested {
		if strings.HasPrefix(exclusion.ID, "deepseek-r1-0528-qwen3-8b") && strings.Contains(exclusion.Reason, "can't call tools") {
			excluded++
		}
	}
	if excluded != 2 {
		t.Fatalf("agent exclusions %+v", plan.Start.NotSuggested)
	}
	// Nothing fits: no suggestion, and the model is a choice to make.
	plan, _ = startPlanner(t).Plan(Request{GPU: "L4", Provider: "runpod", Workload: chat(1, 200000, 1000)})
	if plan.Start.Suggested != nil || !strings.Contains(plan.Start.Reason, "has the memory for this workload") || plan.Status != "needs_input" || len(plan.Missing) != 1 || plan.Missing[0].Field != "model" {
		t.Fatalf("nothing fits: %+v %+v", plan.Start, plan.Missing)
	}
}

// A peak one replica cannot hold in memory gets more replicas, and the
// monthly cost counts them.
func TestStartSizesReplicasForThePeak(t *testing.T) {
	plan, err := startPlanner(t).Plan(Request{Model: "qwen3.8-27b-fp8", Provider: "runpod", Workload: chat(200, 5587, 564)})
	if err != nil {
		t.Fatal(err)
	}
	setup := plan.Start.Suggested
	if setup == nil || setup.Replicas < 2 || setup.Fit.Memory.Concurrency >= 200 || !strings.Contains(setup.ReplicasReason, "copies of the model have room for your peak") {
		t.Fatalf("replicas %+v", setup)
	}
	if *setup.Cost.PerMonth.USD != math.Round(2.39*HoursPerMonth*float64(setup.Replicas)*100)/100 || plan.Configuration.MinReplicas != setup.Replicas {
		t.Fatalf("cost %+v configuration %+v", setup.Cost.PerMonth, plan.Configuration)
	}
	// The measured setup deploys the commit and front end its receipt ran.
	draft := setup.DeploymentDraft
	if draft == nil || draft.ModelRevision != "c3a462cc3d38cf351f3b26cbd763469eeb74ef81" || draft.RuntimeEnv["VLLM_USE_RUST_FRONTEND"] != "1" || draft.Validate() != nil {
		t.Fatalf("draft %+v", draft)
	}
}

// Without a price the cost and the budget fit stay unknown; over budget is
// said, and a setup within budget comes first.
func TestStartNeverGuessesACost(t *testing.T) {
	planner := startPlanner(t)
	planner.Prices = nil
	plan, err := planner.Plan(Request{Provider: "runpod", Workload: chat(4, 500, 200), MonthlyBudgetUSD: budget(100)})
	if err != nil {
		t.Fatal(err)
	}
	for _, setup := range append([]Setup{*plan.Start.Suggested}, plan.Start.Alternatives...) {
		if setup.Cost.PerMonth.State != CostUnknown || setup.Cost.PerMonth.USD != nil || setup.Fit.Budget.State != FitUnknown || setup.Cost.PerMillionOutputTokens.State != CostUnknown {
			t.Fatalf("%s guessed %+v %+v", setup.ID, setup.Cost, setup.Fit.Budget)
		}
	}
	plan, _ = startPlanner(t).Plan(Request{Provider: "runpod", Workload: chat(4, 500, 200), MonthlyBudgetUSD: budget(400)})
	if plan.Start.Suggested.Fit.Budget.State != FitFits {
		t.Fatalf("the suggestion %+v is not the one within budget", plan.Start.Suggested.Fit.Budget)
	}
	over := false
	for _, setup := range plan.Start.Alternatives {
		over = over || setup.Fit.Budget.State == FitOver && strings.Contains(setup.Fit.Budget.Reason, "over your $400.00")
	}
	if !over {
		t.Fatalf("no alternative says it is over budget: %+v", plan.Start.Alternatives)
	}
	// A priced setup over budget comes before one with no price on the
	// chosen cloud, which the cloud may not offer.
	plan, _ = startPlanner(t).Plan(Request{Provider: "runpod", Workload: chat(8, 800, 300), MonthlyBudgetUSD: budget(100)})
	if suggested := plan.Start.Suggested; suggested.Cost.PerMonth.State != CostCurrent || suggested.Fit.Budget.State != FitOver || suggested.GPU == "A10G" {
		t.Fatalf("an unpriced setup came first: %+v", suggested)
	}
}

// "I use a closed model today" leads to the migration Proof, with no guessed
// open equivalent, and still offers starting setups.
func TestStartSendsAClosedModelToTheMigrationProof(t *testing.T) {
	plan, err := startPlanner(t).Plan(Request{CurrentClosedModel: "gpt-4o-mini", Provider: "runpod"})
	if err != nil {
		t.Fatal(err)
	}
	closed := plan.Start.ClosedModel
	if closed == nil || closed.Named != "gpt-4o-mini" || closed.OpenEquivalent != FitUnknown || closed.NextStep != "migration_proof" || closed.DocsPath != "/features/migration" || plan.Start.Suggested == nil {
		t.Fatalf("closed model %+v", plan.Start)
	}
	if applied := strings.Join(plan.Start.Workload.DefaultsApplied, ","); applied != "kind,peak_concurrent_requests,input_tokens,output_tokens" {
		t.Fatalf("defaults applied %s", applied)
	}
}

// A model with no starting setup keeps its reviewed plan, and the answer says
// so.
func TestStartKeepsTheReviewedPlanForOtherModels(t *testing.T) {
	plan, err := startPlanner(t).Plan(Request{Model: "mistral-7b-instruct", Provider: "runpod", Workload: chat(4, 500, 200)})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Start == nil || plan.Start.Suggested != nil || !strings.Contains(plan.Start.Reason, "no starting setup for mistral-7b-instruct") || plan.Model == nil || plan.Model.Name != "mistral-7b-instruct" || plan.Configuration == nil {
		t.Fatalf("plan %+v start %+v", plan.Model, plan.Start)
	}
}

func TestStartRefusesAnUnboundedRequest(t *testing.T) {
	for name, request := range map[string]Request{
		"kind":       {Workload: &Workload{Kind: "voice", PeakConcurrentRequests: 1, InputTokens: 1, OutputTokens: 1}},
		"peak":       {Workload: chat(0, 10, 10)},
		"lengths":    {Workload: chat(1, 1<<20, 1)},
		"budget":     {Workload: chat(1, 10, 10), MonthlyBudgetUSD: budget(-1)},
		"no target":  {Workload: &Workload{PeakConcurrentRequests: 1, InputTokens: 1, OutputTokens: 1, LatencyTarget: &LatencyTarget{}}},
		"closed":     {CurrentClosedModel: strings.Repeat("g", 129)},
		"unprinting": {CurrentClosedModel: "gpt\x00"},
	} {
		if _, err := startPlanner(t).Plan(request); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("%s: err=%v", name, err)
		}
	}
}

// On a control plane that sells managed compute, a setup on a provider the
// caller does not use with its own account is priced at InferCrane's rate,
// which is not shown: not the monthly cost, the cost per token, the budget
// fit, or the plan's own price evidence. A provider the caller owns keeps its
// price.
func TestStartShowsNoPriceAtInferCranesRate(t *testing.T) {
	planner := startPlanner(t)
	planner.ManagedCompute = true
	request := Request{Model: "qwen3-8b", GPU: "L4", Provider: "runpod", Workload: chat(16, 50, 260), MonthlyBudgetUSD: budget(1500)}
	plan, err := planner.Plan(request)
	if err != nil {
		t.Fatal(err)
	}
	setup := plan.Start.Suggested
	if setup.Cost.PerMonth.State != CostNotShown || setup.Cost.PerMonth.USD != nil || setup.Cost.PerMonth.HourlyUSD != nil || setup.Cost.PerMonth.Source != "" || setup.Cost.PerMonth.Reason != "priced at InferCrane's rate, not shown" {
		t.Fatalf("monthly %+v", setup.Cost.PerMonth)
	}
	if setup.Cost.PerMillionOutputTokens.State != CostNotShown || setup.Cost.PerMillionOutputTokens.USD != nil || setup.Fit.Budget.State != FitUnknown {
		t.Fatalf("per token %+v budget %+v", setup.Cost.PerMillionOutputTokens, setup.Fit.Budget)
	}
	if plan.Evidence.Price.State != PriceNotShown || plan.Evidence.Price.HourlyUSDPerReplica != nil || plan.Evidence.Price.Source != "" {
		t.Fatalf("plan price %+v", plan.Evidence.Price)
	}
	encoded, _ := json.Marshal(NewEnvelope(plan))
	if strings.Contains(string(encoded), "0.44") || strings.Contains(string(encoded), "321.2") {
		t.Fatalf("the rate leaked: %s", encoded)
	}
	planner.OwnCompute = map[string]bool{"runpod": true}
	if plan, err = planner.Plan(request); err != nil || plan.Start.Suggested.Cost.PerMonth.State != CostCurrent || plan.Evidence.Price.State != "current" {
		t.Fatalf("own account: %+v err=%v", plan.Start.Suggested.Cost.PerMonth, err)
	}
}
