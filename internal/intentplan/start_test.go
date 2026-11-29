package intentplan

import (
	"encoding/json"
	"errors"
	"math"
	"os"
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

// Latency and the cost per token on the customer's GPUs are unknown, always:
// the receipts ran on Modal with no router. A comparable receipt cell is a
// reference, labelled with where it ran.
func TestStartGivesReferencesNotClaims(t *testing.T) {
	plan := func(peak, input, output int, target LatencyTarget) Setup {
		t.Helper()
		request := Request{Model: "qwen3-8b", GPU: "L4", Provider: "runpod", Workload: chat(peak, input, output)}
		request.Workload.LatencyTarget = &target
		planned, err := startPlanner(t).Plan(request)
		if err != nil || planned.Start.Suggested == nil || planned.Start.Suggested.ID != "qwen3-8b-l4" {
			t.Fatalf("plan %+v err=%v", planned.Start, err)
		}
		return *planned.Start.Suggested
	}
	// Short chat at 16 (43 in, 264 out) is at least as heavy as 16 at 40 in
	// and 264 out, and was inside both targets in that run.
	setup := plan(16, 40, 264, LatencyTarget{TTFTP95MS: 500, TPOTP95MS: 70})
	latency := setup.Fit.Latency
	reference := latency.Reference
	if latency.State != FitUnknown || reference == nil || reference.MeasuredAt.Cell != "short chat" || reference.MeasuredAt.Concurrency != 16 || *reference.TTFTP95MS != 218.1 || *reference.InterTokenP95MS != 65.5 || reference.InsideTarget == nil || !*reference.InsideTarget ||
		reference.RanOn != "InferCrane's run on one L4 on Modal, no router" || !strings.Contains(reference.Measurement, "median of the three servers") || !strings.Contains(reference.Source, "evidence/") ||
		reference.Statement != "In InferCrane's run on one L4 on Modal, no router, with 16 requests at once, about 43 tokens in and 264 out (short chat), the first token arrived in 218 ms and tokens came 65.5 ms apart at the 95th percentile, inside the target you set. Your servers may differ; the Proof measures them." {
		t.Fatalf("latency reference %+v %+v", latency, reference)
	}
	// The page for people quotes the statement exactly as the planner says it.
	page, err := os.ReadFile("../../docs/start.mdx")
	if err != nil {
		t.Fatal(err)
	}
	if quoted := plan(16, 40, 264, LatencyTarget{TTFTP95MS: 500}).Fit.Latency.Reference.Statement; !strings.Contains(strings.Join(strings.Fields(string(page)), " "), `"`+quoted+`"`) {
		t.Fatalf("docs/start.mdx does not quote %q", quoted)
	}
	// The same cell is one the workload is at least as fast as, so it is a
	// cost reference: its speed only, with no dollar figure, never a bound
	// and never the state.
	cost := setup.Cost.PerMillionOutputTokens
	if cost.State != CostUnknown || cost.Reference == nil || *cost.Reference.OutputTokensPerSecond != 242.7 || cost.Reference.MeasuredAt.Cell != "short chat" || !strings.Contains(cost.Reference.Statement, "A reference from another machine, not a figure for yours") || strings.Contains(cost.Reference.Statement, "$") {
		t.Fatalf("cost reference %+v", cost)
	}
	if encoded, _ := json.Marshal(cost); strings.Contains(string(encoded), "usd") {
		t.Fatalf("the cost reference has a dollar figure: %s", encoded)
	}
	// 16 requests of 4,300 tokens need four copies on L4s; long context at 4
	// is no heavier than one copy's smallest share and was outside the target.
	missed := plan(16, 4000, 300, LatencyTarget{TTFTP95MS: 1000})
	if reference := missed.Fit.Latency.Reference; missed.Replicas != 4 || missed.Fit.Latency.State != FitUnknown || reference == nil || reference.MeasuredAt.Cell != "long context" || reference.MeasuredAt.Concurrency != 4 || *reference.InsideTarget || !strings.Contains(reference.Statement, "the first token arrived in 1,380 ms at the 95th percentile, outside the target you set. Your servers may differ") {
		t.Fatalf("outside reference: replicas %d %+v", missed.Replicas, missed.Fit.Latency)
	}
	// No cell bounds 16 at 50 in and 250 out: no reference, the nearest named.
	setup = plan(16, 50, 250, LatencyTarget{TTFTP95MS: 500})
	if setup.Fit.Latency.Reference != nil || !strings.Contains(setup.Fit.Latency.Reason, "the nearest was 16 requests at once, about 43 tokens in and 264 out (short chat)") {
		t.Fatalf("no latency reference: %+v", setup.Fit.Latency)
	}
	if setup.Cost.PerMillionOutputTokens.Reference != nil || !strings.Contains(setup.Cost.PerMillionOutputTokens.Reason, "the nearest was") {
		t.Fatalf("no cost reference: %+v", setup.Cost.PerMillionOutputTokens)
	}
	// Among the cells the workload is at least as fast as, the fastest.
	if reference := plan(16, 800, 300, LatencyTarget{TTFTP95MS: 5000}).Cost.PerMillionOutputTokens.Reference; reference == nil || reference.MeasuredAt.Cell != "long context" || reference.MeasuredAt.Concurrency != 16 || *reference.OutputTokensPerSecond != 60.0 {
		t.Fatalf("fastest comparable cell %+v", reference)
	}
	// Above the heaviest measured load (32 for Qwen3.8 on H100) there is no
	// reference; the Qwen3.8 cell has no measured lengths, so it never is one.
	for _, peak := range []int{40, 32} {
		heavy, err := startPlanner(t).Plan(Request{Model: "qwen3.8-27b-fp8", Provider: "runpod", Workload: chat(peak, 5587, 564)})
		if err != nil {
			t.Fatal(err)
		}
		cost := heavy.Start.Suggested.Cost.PerMillionOutputTokens
		if cost.Reference != nil || peak == 40 && !strings.Contains(cost.Reason, "more than InferCrane measured (32)") || peak == 32 && !strings.Contains(cost.Reason, "None of InferCrane's runs is comparable") {
			t.Fatalf("peak %d: %+v", peak, cost)
		}
	}
}

// One copy's share of an uneven peak: the smallest for a lighter cell, the
// largest for a heavier one.
func TestStartSharesRoundTheSafeWay(t *testing.T) {
	for _, test := range []struct{ peak, replicas, floor, ceil int }{{7, 2, 3, 4}, {11, 2, 5, 6}, {8, 2, 4, 4}, {1, 4, 1, 1}, {9, 1, 9, 9}} {
		if shareFloor(test.peak, test.replicas) != test.floor || shareCeil(test.peak, test.replicas) != test.ceil {
			t.Fatalf("%+v: floor %d ceil %d", test, shareFloor(test.peak, test.replicas), shareCeil(test.peak, test.replicas))
		}
	}
}

// A workload longer than the model's own context is never suggested, on any
// GPU, and the reason names the model's limit.
func TestStartRespectsTheModelsOwnContext(t *testing.T) {
	for _, test := range []struct {
		model         string
		input, output int
		limit         string
	}{{"qwen3-8b", 60000, 1000, "40,960"}, {"deepseek-r1-0528-qwen3-8b", 200000, 1000, "131,072"}, {"glm-4.7-flash", 250000, 1000, "202,752"}} {
		plan, err := startPlanner(t).Plan(Request{Model: test.model, Provider: "runpod", Workload: chat(1, test.input, test.output)})
		if err != nil {
			t.Fatal(err)
		}
		if plan.Start.Suggested != nil || len(plan.Start.NotSuggested) == 0 {
			t.Fatalf("%s: suggested %+v", test.model, plan.Start.Suggested)
		}
		for _, exclusion := range plan.Start.NotSuggested {
			if !strings.Contains(exclusion.Reason, "at most "+test.limit+" tokens per request") && !strings.Contains(exclusion.Reason, "--max-model-len") {
				t.Fatalf("%s: %s: %s", test.model, exclusion.ID, exclusion.Reason)
			}
		}
	}
}

// Agent traffic gets only setups whose command turns on tool calling.
func TestStartGivesAgentTrafficOnlySetupsThatCallTools(t *testing.T) {
	plan, err := startPlanner(t).Plan(Request{Provider: "runpod", Workload: &Workload{Kind: WorkloadAgent, PeakConcurrentRequests: 4, InputTokens: 2000, OutputTokens: 400}})
	if err != nil {
		t.Fatal(err)
	}
	for _, setup := range append([]Setup{*plan.Start.Suggested}, plan.Start.Alternatives...) {
		if !callsTools(setup.Engine.Args) {
			t.Fatalf("%s does not call tools: %v", setup.ID, setup.Engine.Args)
		}
	}
	excluded := map[string]bool{}
	for _, exclusion := range plan.Start.NotSuggested {
		if strings.Contains(exclusion.Reason, "doesn't turn on tool calling") {
			excluded[exclusion.ID] = true
		}
	}
	for _, id := range []string{"qwen3-8b-l4", "qwen3-8b-a10g", "qwen3-8b-l40s", "qwen3-8b-h100", "deepseek-r1-0528-qwen3-8b-l40s", "deepseek-r1-0528-qwen3-8b-h100"} {
		if !excluded[id] {
			t.Fatalf("%s was not excluded for agent traffic: %+v", id, plan.Start.NotSuggested)
		}
	}
}

// A price at InferCrane's rate decides nothing visible: with no provider
// named on a managed plane, the same provider is chosen whatever the hidden
// price, and its cost says the price is withheld. Where prices are shown, the
// lower one may choose.
func TestStartChoosesNoProviderByAHiddenPrice(t *testing.T) {
	choose := func(managed bool, aws float64) string {
		t.Helper()
		planner := startPlanner(t)
		planner.ManagedCompute = managed
		planner.Providers = []Provider{{ID: "runpod", Label: "RunPod", State: "ready"}, {ID: "aws", Label: "AWS", State: "ready"}}
		planner.Prices[pricing.Request{Cloud: "aws", Region: "global", GPU: "NVIDIA L40S", GPUCount: 1, Replicas: 1}] = pricing.Estimate{Currency: "USD", Hourly: aws, CostScope: pricing.CostScopeInstanceTotal, Authority: pricing.PriceAuthorityProviderAPI, Source: "https://pricing.us-east-1.amazonaws.com", ObservedAt: planner.Now().Add(-time.Minute), StaleAfter: time.Hour}
		plan, err := planner.Plan(Request{Model: "qwen3-8b", GPU: "L40S", Workload: chat(4, 500, 200)})
		if err != nil {
			t.Fatal(err)
		}
		if monthly := plan.Start.Suggested.Cost.PerMonth; managed && (monthly.State != CostNotShown || monthly.Reason != "priced at InferCrane's rate, not shown") {
			t.Fatalf("withheld monthly cost %+v", monthly)
		}
		return plan.Start.Suggested.Provider
	}
	// Both are ready and the setup has no cloud hint, so the order is
	// provider ID.
	if cheap, dear := choose(true, .30), choose(true, .90); cheap != dear || cheap != "aws" {
		t.Fatalf("a hidden price chose the provider: %q at $0.30, %q at $0.90; want the first ready provider by ID", cheap, dear)
	}
	if cheap, dear := choose(false, .30), choose(false, .90); cheap != "aws" || dear != "runpod" {
		t.Fatalf("shown prices: %q at $0.30, %q at $0.90", cheap, dear)
	}
}

// A setup that holds the workload but is not listed says why, truly.
func TestStartSaysWhyASetupIsNotListed(t *testing.T) {
	plan, err := startPlanner(t).Plan(Request{Provider: "runpod", Workload: chat(1, 500, 200)})
	if err != nil {
		t.Fatal(err)
	}
	reasons := map[string]string{}
	for _, exclusion := range plan.Start.NotSuggested {
		reasons[exclusion.ID] = exclusion.Reason
	}
	listed := map[string]bool{plan.Start.Suggested.Model.Name: true}
	for _, setup := range plan.Start.Alternatives {
		listed[setup.Model.Name] = true
	}
	for id, reason := range reasons {
		for name := range listed {
			if strings.HasPrefix(id, name+"-") && !strings.Contains(reason, "Another setup of") {
				t.Fatalf("%s: %s", id, reason)
			}
		}
		if strings.Contains(reason, "Fits this workload too") {
			t.Fatalf("%s: old reason %s", id, reason)
		}
	}
	// On a managed plane no cost is compared, so no reason mentions one.
	managed := startPlanner(t)
	managed.ManagedCompute = true
	plan, _ = managed.Plan(Request{Model: "qwen3-8b", Provider: "runpod", Workload: chat(1, 500, 200)})
	for _, exclusion := range plan.Start.NotSuggested {
		if strings.Contains(exclusion.Reason, "costs more") || strings.Contains(exclusion.Reason, "$") {
			t.Fatalf("a hidden price in a reason: %s", exclusion.Reason)
		}
	}
	if !strings.Contains(plan.Start.Suggested.Fit.Memory.Reason, "1 request of about") {
		t.Fatalf("plural: %s", plan.Start.Suggested.Fit.Memory.Reason)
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
		if strings.HasPrefix(exclusion.ID, "deepseek-r1-0528-qwen3-8b") && strings.Contains(exclusion.Reason, "doesn't turn on tool calling") {
			excluded++
		}
	}
	if excluded != 2 {
		t.Fatalf("agent exclusions %+v", plan.Start.NotSuggested)
	}
	// Nothing fits: no suggestion, the true reason, and the model is a
	// choice to make.
	plan, _ = startPlanner(t).Plan(Request{GPU: "L4", Provider: "runpod", Workload: chat(1, 200000, 1000)})
	if plan.Start.Suggested != nil || plan.Start.Reason != "No starting setup on L4 accepts requests as long as yours (about 201,000 tokens). Shorten the requests, or choose a model with a longer context." || plan.Status != "needs_input" || len(plan.Missing) != 1 || plan.Missing[0].Field != "model" {
		t.Fatalf("nothing fits: %+v %+v", plan.Start, plan.Missing)
	}
}

// A named model whose starting setups all fail the workload gets no
// suggestion, and the plan is not ready and has no draft: it never falls back
// to the model's reviewed plan, and the reason is the one that excluded them.
func TestStartSuggestsNothingAndDraftsNothingWhenNoSetupHolds(t *testing.T) {
	for _, test := range []struct {
		name     string
		request  Request
		reason   string
		excluded string
	}{
		{"agent", Request{Model: "qwen3-8b", Provider: "runpod", Workload: &Workload{Kind: WorkloadAgent, PeakConcurrentRequests: 4, InputTokens: 2000, OutputTokens: 400}},
			"None of Qwen3 8B's starting setups turns on tool calling (--enable-auto-tool-choice with a --tool-call-parser), and agent traffic needs it. Models with a starting setup that does: ", "doesn't turn on tool calling"},
		{"context", Request{Model: "qwen3-8b", Provider: "runpod", Workload: chat(1, 60000, 1000)},
			"None of Qwen3 8B's starting setups accepts requests as long as yours (about 61,000 tokens). Shorten the requests, or choose a model with a longer context.", "tokens per request"},
		{"one GPU", Request{Model: "qwen3-8b", GPU: "L4", Provider: "runpod", Workload: &Workload{Kind: WorkloadAgent, PeakConcurrentRequests: 1, InputTokens: 9000, OutputTokens: 400}},
			"None of Qwen3 8B's starting setups on L4 turns on tool calling", "doesn't turn on tool calling"},
	} {
		plan, err := startPlanner(t).Plan(test.request)
		if err != nil {
			t.Fatal(err)
		}
		if plan.Start == nil || plan.Start.Suggested != nil || !strings.HasPrefix(plan.Start.Reason, test.reason) {
			t.Fatalf("%s: start %+v", test.name, plan.Start)
		}
		if plan.Status == "ready" || plan.DeploymentDraft != nil || plan.Configuration != nil || len(plan.Missing) != 1 || plan.Missing[0].Reason != plan.Start.Reason {
			t.Fatalf("%s: status %s draft %+v configuration %+v missing %+v", test.name, plan.Status, plan.DeploymentDraft, plan.Configuration, plan.Missing)
		}
		for _, exclusion := range plan.Start.NotSuggested {
			if !strings.Contains(exclusion.Reason, test.excluded) {
				t.Fatalf("%s: %s: %s", test.name, exclusion.ID, exclusion.Reason)
			}
		}
		if test.name == "agent" && !strings.Contains(plan.Start.Reason, "Qwen3.5 9B") {
			t.Fatalf("agent: no tool-calling model named: %s", plan.Start.Reason)
		}
	}
	// Setups excluded for different reasons get a reason that counts each.
	plan, err := startPlanner(t).Plan(Request{Provider: "runpod", Workload: &Workload{Kind: WorkloadAgent, PeakConcurrentRequests: 1, InputTokens: 270000, OutputTokens: 1000}})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Start.Suggested != nil || plan.Status == "ready" || !strings.HasPrefix(plan.Start.Reason, "No starting setup holds this workload: ") || !strings.Contains(plan.Start.Reason, "don't turn on tool calling, which agent traffic needs") || !strings.Contains(plan.Start.Reason, "requests as long as yours (about 271,000 tokens)") {
		t.Fatalf("mixed: %+v", plan.Start)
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

// A workload is sized only against starting setups. A named model without
// one, reviewed or not, gets the empty state: not ready, no configuration, no
// draft, no replicas or cost, and a reason that names the two ways forward.
// The same model planned without a workload keeps its reviewed plan.
func TestStartGivesTheEmptyStateForAModelWithoutAStartingSetup(t *testing.T) {
	const others = "Or start from a model that has a starting setup: Qwen3.8 27B FP8, Qwen3 8B, Qwen3.5 9B, GLM-4.7 Flash, or DeepSeek R1 0528 Qwen3 8B."
	for _, test := range []struct {
		name    string
		request Request
		reason  string
	}{
		{"fits", Request{Model: "mistral-7b-instruct", Provider: "runpod", Workload: chat(4, 500, 200)},
			"Mistral 7B Instruct has no starting setup yet, so InferCrane can't size it for your workload. To use its reviewed configuration, plan it without a workload, budget, or closed model. " + others},
		{"beyond its context", Request{Model: "mistral-7b-instruct", Provider: "runpod", Workload: chat(1, 60000, 1000)}, "Mistral 7B Instruct has no starting setup yet"},
		{"agent", Request{Model: "granite-3.3-8b-instruct", Provider: "runpod", Workload: &Workload{Kind: WorkloadAgent, PeakConcurrentRequests: 4, InputTokens: 2000, OutputTokens: 400}}, "Granite 3.3 8B Instruct has no starting setup yet"},
		{"peak and context", Request{Model: "qwen2.5-coder-7b-instruct", Provider: "runpod", Workload: chat(1024, 100000, 1000)}, "Qwen2.5 Coder 7B Instruct has no starting setup yet"},
		{"budget", Request{Model: "mistral-7b-instruct", Provider: "runpod", Workload: chat(512, 8000, 1000), MonthlyBudgetUSD: budget(500)}, "Mistral 7B Instruct has no starting setup yet"},
		{"no recorded size", Request{Model: "llama-3.1-8b-instruct", Provider: "runpod", Workload: chat(1024, 1000000, 1000)}, "Llama 3.1 8B Instruct has no starting setup yet"},
		{"by repository", Request{Model: "mistralai/Mistral-7B-Instruct-v0.3", Provider: "runpod", MonthlyBudgetUSD: budget(500)}, "Mistral 7B Instruct has no starting setup yet"},
		{"outside the catalog", Request{Model: "microsoft/phi-4", Provider: "runpod", Workload: chat(1, 60000, 1000)},
			"microsoft/phi-4 has no starting setup yet, so InferCrane can't size it for your workload. To check it automatically and use that configuration, plan it without a workload, budget, or closed model. " + others},
	} {
		plan, err := startPlanner(t).Plan(test.request)
		if err != nil {
			t.Fatal(err)
		}
		start := plan.Start
		if plan.Status != "needs_input" || plan.Configuration != nil || plan.DeploymentDraft != nil || plan.Model != nil || start == nil || start.Suggested != nil || len(start.Alternatives) != 0 || len(start.NotSuggested) != 0 || !strings.HasPrefix(start.Reason, test.reason) || !strings.HasSuffix(start.Reason, others) {
			t.Fatalf("%s: status %s configuration %+v draft %+v model %+v start %+v", test.name, plan.Status, plan.Configuration, plan.DeploymentDraft, plan.Model, start)
		}
		if len(plan.Missing) != 1 || plan.Missing[0].Field != "model" || plan.Missing[0].Reason != start.Reason || len(plan.Missing[0].Options) != 5 {
			t.Fatalf("%s: missing %+v", test.name, plan.Missing)
		}
		// Both are absent from the envelope, not null.
		encoded, _ := json.Marshal(NewEnvelope(plan))
		var envelope map[string]json.RawMessage
		var inner struct {
			Plan map[string]json.RawMessage `json:"plan"`
		}
		if json.Unmarshal(encoded, &envelope) != nil || json.Unmarshal(encoded, &inner) != nil {
			t.Fatalf("%s: %s", test.name, encoded)
		}
		if _, found := envelope["deployment_draft"]; found {
			t.Fatalf("%s: deployment_draft in the envelope: %s", test.name, encoded)
		}
		if _, found := inner.Plan["configuration"]; found {
			t.Fatalf("%s: configuration in the plan: %s", test.name, encoded)
		}
	}
	// Without a workload, budget, or closed model, the reviewed plan is as it
	// was.
	plan, err := startPlanner(t).Plan(Request{Model: "mistral-7b-instruct", Provider: "runpod"})
	if err != nil || plan.Start != nil || plan.Status != "ready" || plan.Configuration == nil || plan.Configuration.MinReplicas != 1 || plan.DeploymentDraft == nil {
		t.Fatalf("ordinary plan %s %+v err=%v", plan.Status, plan.Configuration, err)
	}
}

// A model named only in the intent is the model asked for: it gets its own
// setups or the empty state, never another model's setup. An intent that
// names two models equally asks which one.
func TestStartCountsAModelNamedInTheIntent(t *testing.T) {
	for _, test := range []struct {
		intent, model, reason string
	}{
		{"Deploy Mistral 7B Instruct on runpod", "", "Mistral 7B Instruct has no starting setup yet, so InferCrane can't size it for your workload."},
		{"Deploy microsoft/phi-4 for our support chat", "", "microsoft/phi-4 has no starting setup yet, so InferCrane can't size it for your workload."},
		{"Deploy https://huggingface.co/microsoft/phi-4.", "", "microsoft/phi-4 has no starting setup yet"},
		{"Deploy Qwen3 8B on runpod", "qwen3-8b", ""},
		{"Serve Qwen/Qwen3.5-9B for agents", "qwen3.5-9b", ""},
		{"Deploy DeepSeek R1 0528 Qwen3 8B", "", "Your request names more than one model (DeepSeek R1 0528 Qwen3 8B, Qwen3 8B), so InferCrane can't tell which to size. Choose one."},
	} {
		plan, err := startPlanner(t).Plan(Request{Intent: test.intent, Provider: "runpod", Workload: chat(4, 500, 200)})
		if err != nil {
			t.Fatal(err)
		}
		if test.model == "" {
			if plan.Status != "needs_input" || plan.Configuration != nil || plan.DeploymentDraft != nil || plan.Start.Suggested != nil || !strings.HasPrefix(plan.Start.Reason, test.reason) || len(plan.Missing) != 1 || plan.Missing[0].Field != "model" {
				t.Fatalf("%q: status %s draft %t start %+v missing %+v", test.intent, plan.Status, plan.DeploymentDraft != nil, plan.Start, plan.Missing)
			}
			continue
		}
		listed := listedSetups(plan)
		if plan.Status != "ready" || len(listed) == 0 {
			t.Fatalf("%q: status %s start %+v", test.intent, plan.Status, plan.Start)
		}
		for _, setup := range listed {
			if setup.Model.Name != test.model {
				t.Fatalf("%q: listed %s, want only %s", test.intent, setup.ID, test.model)
			}
		}
	}
	// The tie offers the two models it names.
	plan, _ := startPlanner(t).Plan(Request{Intent: "Deploy DeepSeek R1 0528 Qwen3 8B", Workload: chat(4, 500, 200)})
	if options := plan.Missing[0].Options; len(options) != 2 || options[0].Value != "deepseek-r1-0528-qwen3-8b" || options[1].Value != "qwen3-8b" {
		t.Fatalf("tie options %+v", options)
	}
	// An intent that names no model plans across models.
	plan, err := startPlanner(t).Plan(Request{Intent: "A support chatbot for our docs", Provider: "runpod", Workload: chat(4, 500, 200)})
	if err != nil || plan.Status != "ready" || plan.Start.Suggested == nil || len(plan.Start.Alternatives) != 2 {
		t.Fatalf("no model named: %s %+v err=%v", plan.Status, plan.Start, err)
	}
}

// context_tokens and concurrency size a plan without a workload; beside any
// Start field they are refused, not silently ignored.
func TestStartRefusesContextTokensBesideAWorkload(t *testing.T) {
	for _, request := range []Request{
		{Model: "qwen3-8b", ContextTokens: 256, Workload: chat(1, 16000, 1000)},
		{Model: "microsoft/phi-4", Concurrency: 4, Workload: chat(1, 1000, 1000)},
		{ContextTokens: 4096, MonthlyBudgetUSD: budget(500)},
		{Concurrency: 2, CurrentClosedModel: "gpt-4o-mini"},
	} {
		if _, err := startPlanner(t).Plan(request); !errors.Is(err, ErrInvalidRequest) || !strings.Contains(err.Error(), "send one or the other") {
			t.Fatalf("%+v: err %v", request, err)
		}
	}
}

func TestStartRefusesAnUnboundedRequest(t *testing.T) {
	for name, request := range map[string]Request{
		"kind":       {Workload: &Workload{Kind: "voice", PeakConcurrentRequests: 1, InputTokens: 1, OutputTokens: 1}},
		"peak":       {Workload: chat(0, 10, 10)},
		"lengths":    {Workload: chat(1, 1<<20, 1)},
		"overflow":   {Workload: chat(1, math.MaxInt, 1)},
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
	request := Request{Model: "qwen3-8b", GPU: "L4", Provider: "runpod", Workload: chat(16, 40, 264), MonthlyBudgetUSD: budget(1500)}
	plan, err := planner.Plan(request)
	if err != nil {
		t.Fatal(err)
	}
	setup := plan.Start.Suggested
	if setup.Cost.PerMonth.State != CostNotShown || setup.Cost.PerMonth.USD != nil || setup.Cost.PerMonth.HourlyUSD != nil || setup.Cost.PerMonth.Source != "" || setup.Cost.PerMonth.Reason != "priced at InferCrane's rate, not shown" {
		t.Fatalf("monthly %+v", setup.Cost.PerMonth)
	}
	if setup.Cost.PerMillionOutputTokens.State != CostNotShown || setup.Cost.PerMillionOutputTokens.Reference == nil || setup.Fit.Budget.State != FitUnknown {
		t.Fatalf("per token %+v budget %+v", setup.Cost.PerMillionOutputTokens, setup.Fit.Budget)
	}
	if plan.Evidence.Price.State != PriceNotShown || plan.Evidence.Price.HourlyUSDPerReplica != nil || plan.Evidence.Price.Source != "" {
		t.Fatalf("plan price %+v", plan.Evidence.Price)
	}
	encoded, _ := json.Marshal(NewEnvelope(plan))
	if strings.Contains(string(encoded), "0.44") || strings.Contains(string(encoded), "321.2") || strings.Contains(string(encoded), "usd_per_million_output_tokens") {
		t.Fatalf("the rate leaked: %s", encoded)
	}
	planner.OwnCompute = func(provider string) bool { return provider == "runpod" }
	if plan, err = planner.Plan(request); err != nil || plan.Start.Suggested.Cost.PerMonth.State != CostCurrent || plan.Evidence.Price.State != "current" {
		t.Fatalf("own account: %+v err=%v", plan.Start.Suggested.Cost.PerMonth, err)
	}
}

// Money in a Start answer has one format, with thousands separators: the
// header's budget, the Budget line, and the monthly cost read alike.
func TestStartWritesMoneyOneWay(t *testing.T) {
	for value, expected := range map[float64]string{0: "$0.00", .44: "$0.44", 321.2: "$321.20", 1500: "$1,500.00", 1234567.891: "$1,234,567.89", -2.5: "-$2.50", 1500.125: "$1,500.13", 0.125: "$0.13"} {
		if got := USD(value); got != expected {
			t.Fatalf("USD(%v) = %q, want %q", value, got, expected)
		}
	}
	plan, err := startPlanner(t).Plan(Request{Model: "qwen3-8b", GPU: "L4", Provider: "runpod", Workload: chat(16, 40, 264), MonthlyBudgetUSD: budget(1500)})
	if err != nil {
		t.Fatal(err)
	}
	if reason := plan.Start.Suggested.Fit.Budget.Reason; reason != "$321.20 a month at the listed price, within your $1,500.00." {
		t.Fatalf("budget reason %q", reason)
	}
	plan, err = startPlanner(t).Plan(Request{Model: "qwen3-8b", GPU: "L4", Provider: "runpod", Workload: chat(16, 40, 264), MonthlyBudgetUSD: budget(100)})
	if err != nil {
		t.Fatal(err)
	}
	if reason := plan.Start.Suggested.Fit.Budget.Reason; reason != "$321.20 a month at the listed price, over your $100.00." {
		t.Fatalf("budget reason %q", reason)
	}
	if reason := plan.Start.Suggested.Cost.PerMonth.Reason; !strings.HasPrefix(reason, "runpod's listed price of $0.44 an hour") {
		t.Fatalf("monthly reason %q", reason)
	}
}

// The cloud the planner chose is a default like the workload's: named in
// defaults_applied when the request names none, and only then.
func TestStartNamesTheCloudItChoseAsADefault(t *testing.T) {
	for _, test := range []struct {
		name     string
		request  Request
		expected string
	}{
		{"no cloud", Request{Model: "qwen3-8b", Workload: chat(4, 500, 200)}, "provider"},
		{"no cloud, no workload", Request{MonthlyBudgetUSD: budget(500)}, "kind,peak_concurrent_requests,input_tokens,output_tokens,provider"},
		{"cloud named", Request{Model: "qwen3-8b", Provider: "runpod", Workload: chat(4, 500, 200)}, ""},
		{"cloud named in the intent", Request{Intent: "serve qwen3-8b on runpod", Model: "qwen3-8b", Workload: chat(4, 500, 200)}, ""},
		{"nothing suggested", Request{Model: "qwen3-8b", Workload: &Workload{Kind: WorkloadAgent, PeakConcurrentRequests: 4, InputTokens: 500, OutputTokens: 200}}, ""},
	} {
		plan, err := startPlanner(t).Plan(test.request)
		if err != nil {
			t.Fatalf("%s: %v", test.name, err)
		}
		if applied := strings.Join(plan.Start.Workload.DefaultsApplied, ","); applied != test.expected {
			t.Fatalf("%s: defaults applied %q, want %q", test.name, applied, test.expected)
		}
		if suggested := plan.Start.Suggested; test.expected != "" && strings.HasSuffix(test.expected, "provider") && (suggested == nil || suggested.Provider != "runpod") {
			t.Fatalf("%s: the default cloud is not the suggested setup's: %+v", test.name, suggested)
		}
	}
}

// With no cloud named, each setup goes to the compatible cloud with the
// lowest current listed hourly price for its GPU, so a price change moves it
// and alternatives can sit on different clouds; the default names that cloud.
func TestStartChoosesTheDefaultCloudByListedPrice(t *testing.T) {
	plan := func(awsL4, awsH100 float64) Plan {
		t.Helper()
		planner := startPlanner(t)
		planner.Providers = []Provider{{ID: "runpod", Label: "RunPod", State: "ready"}, {ID: "aws", Label: "AWS", State: "ready"}}
		price := func(hourly float64) pricing.Estimate {
			return pricing.Estimate{Currency: "USD", Hourly: hourly, CostScope: pricing.CostScopeInstanceTotal, Authority: pricing.PriceAuthorityProviderAPI, Source: "https://pricing.us-east-1.amazonaws.com", ObservedAt: planner.Now().Add(-time.Minute), StaleAfter: time.Hour}
		}
		planner.Prices[pricing.Request{Cloud: "aws", Region: "global", GPU: "NVIDIA L4", GPUCount: 1, Replicas: 1}] = price(awsL4)
		planner.Prices[pricing.Request{Cloud: "aws", Region: "global", GPU: "NVIDIA H100 80GB HBM3", GPUCount: 1, Replicas: 1}] = price(awsH100)
		result, err := planner.Plan(Request{Model: "qwen3-8b", Workload: chat(4, 500, 200)})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	clouds := func(result Plan) map[string]string {
		out := map[string]string{}
		for _, setup := range append([]Setup{*result.Start.Suggested}, result.Start.Alternatives...) {
			out[setup.GPU] = setup.Provider
		}
		if out["L4"] == "" || out["H100"] == "" {
			t.Fatalf("the L4 and H100 setups are not both listed: %v", out)
		}
		return out
	}
	// RunPod lists L4 at $0.44 and H100 at $2.39.
	cheaperAWS, dearerAWS := plan(.30, 3.10), plan(.60, 1.90)
	for _, test := range []struct {
		result Plan
		l4     string
	}{{cheaperAWS, "aws"}, {dearerAWS, "runpod"}} {
		suggested := test.result.Start.Suggested
		if !strings.Contains(strings.Join(test.result.Start.Workload.DefaultsApplied, ","), "provider") || suggested.Cost.PerMonth.Provider != suggested.Provider {
			t.Fatalf("default cloud not named or not the priced one: %+v %+v", test.result.Start.Workload, suggested.Cost.PerMonth)
		}
		if suggested.GPU == "L4" && suggested.Provider != test.l4 {
			t.Fatalf("L4 went to %q, want the lower listed price on %q", suggested.Provider, test.l4)
		}
	}
	for gpu, cloud := range clouds(cheaperAWS) {
		want := map[string]string{"L4": "aws", "H100": "runpod"}[gpu]
		if want != "" && cloud != want {
			t.Fatalf("%s went to %q, want %q (lowest listed price per GPU)", gpu, cloud, want)
		}
	}
	for gpu, cloud := range clouds(dearerAWS) {
		want := map[string]string{"L4": "runpod", "H100": "aws"}[gpu]
		if want != "" && cloud != want {
			t.Fatalf("%s went to %q, want %q (lowest listed price per GPU)", gpu, cloud, want)
		}
	}
}
