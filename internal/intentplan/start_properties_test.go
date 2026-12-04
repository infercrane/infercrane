package intentplan

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/curatedrecipe"
	"github.com/infercrane/infercrane/internal/integration"
	"github.com/infercrane/infercrane/internal/modelcheck"
	"github.com/infercrane/infercrane/internal/optimizationcapability"
	"github.com/infercrane/infercrane/internal/pricing"
	"github.com/infercrane/infercrane/internal/provideridentity"
)

// TestStartPropertiesHoldOverEveryModelAndWorkload plans every catalog model,
// no model at all, and one model outside the catalog (with its automatic
// check in hand, so a path that sized it would show) against a grid of
// workloads: lengths at and one token above the starting setups' context
// limits and just past the measured cells, peaks of 1, 7, 9, 11, 16, 129 and
// 1,024 (some that no replica count divides evenly), chat and agent traffic,
// with and without a budget, on a
// control plane that shows prices and on one that sells managed compute.
// Every plan must keep the Start properties, and a chat plan without a
// budget must list its setups in the same order without its latency target.
func TestStartPropertiesHoldOverEveryModelAndWorkload(t *testing.T) {
	phi := outsideTheCatalog(t)
	models := []string{""}
	for _, entry := range curatedrecipe.All() {
		models = append(models, entry.Name)
	}
	models = append(models, phi.Repository)
	// Beside the context limits, lengths just past the measured L4 cells, so
	// references inside and outside the target both occur.
	lengths := [][2]int{{40, 264}, {800, 300}, {800, 1400}, {3900, 295}, {4000, 300}, {8000, 192}, {8000, 193}, {40000, 960}, {40000, 961}, {130000, 1073}, {202000, 753}, {262000, 145}}
	for _, run := range []struct {
		managed bool
		kind    string
	}{{false, WorkloadChat}, {false, WorkloadAgent}, {true, WorkloadChat}, {true, WorkloadAgent}} {
		managed, kind := run.managed, run.kind
		t.Run(fmt.Sprintf("managed=%t/%s", managed, kind), func(t *testing.T) {
			t.Parallel()
			failures, plans := []string{}, 0
			plan := func(request Request) (Plan, error) {
				planner := startPlanner(t)
				planner.ManagedCompute = managed
				planner.Unreviewed = phi
				plans++
				return planner.Plan(request)
			}
			for _, model := range models {
				for _, length := range lengths {
					// 129 needs two L4 copies of Qwen3-8B at short lengths, so one
					// copy's shares (64 and 65) straddle the 64-request cell.
					for _, peak := range []int{1, 7, 9, 11, 16, 129, 1024} {
						for _, monthly := range []*float64{nil, budget(500)} {
							// Both targets without a budget; time to first token only
							// with one, so the 64-request cell can be inside.
							target := &LatencyTarget{TTFTP95MS: 1000, TPOTP95MS: 70}
							if monthly != nil {
								target = &LatencyTarget{TTFTP95MS: 1500}
							}
							workload := &Workload{Kind: kind, PeakConcurrentRequests: peak, InputTokens: length[0], OutputTokens: length[1], LatencyTarget: target}
							request := Request{Model: model, Provider: "runpod", Workload: workload, MonthlyBudgetUSD: monthly}
							label := fmt.Sprintf("model=%q %d+%d peak %d %s budget=%t", model, length[0], length[1], peak, kind, monthly != nil)
							planned, err := plan(request)
							if err != nil {
								failures = append(failures, label+": "+err.Error())
								continue
							}
							for _, problem := range startProperties(planned, request, managed, model) {
								failures = append(failures, label+": "+problem)
							}
							// The latency target never changes the order.
							if kind == WorkloadChat && monthly == nil {
								untargeted := *workload
								untargeted.LatencyTarget = nil
								request.Workload = &untargeted
								other, err := plan(request)
								if err != nil || startOrder(other) != startOrder(planned) {
									failures = append(failures, fmt.Sprintf("%s: the order changes without the latency target:\n  with    %s\n  without %s", label, startOrder(planned), startOrder(other)))
								}
							}
						}
					}
				}
			}
			// A model named only in the intent is still the model asked for.
			named := map[string]string{phi.Repository: phi.Repository}
			for _, entry := range curatedrecipe.All() {
				named[entry.DisplayName], named[entry.Model] = entry.Name, entry.Name
			}
			for identity, model := range named {
				for _, length := range [][2]int{{40, 264}, {800, 300}} {
					for _, peak := range []int{1, 129} {
						for _, monthly := range []*float64{nil, budget(500)} {
							request := Request{Intent: "Deploy " + identity + " on runpod", Provider: "runpod", Workload: &Workload{Kind: kind, PeakConcurrentRequests: peak, InputTokens: length[0], OutputTokens: length[1]}, MonthlyBudgetUSD: monthly}
							planned, err := plan(request)
							if err != nil {
								failures = append(failures, request.Intent+": "+err.Error())
								continue
							}
							for _, problem := range startProperties(planned, request, managed, model) {
								failures = append(failures, fmt.Sprintf("intent %q %d+%d peak %d: %s", request.Intent, length[0], length[1], peak, problem))
							}
						}
					}
				}
			}
			if len(failures) > 0 {
				t.Fatalf("%d of %d plans break a Start property; the first:\n%s", len(failures), plans, strings.Join(failures[:min(len(failures), 20)], "\n"))
			}
			t.Logf("%d plans keep every Start property", plans)
		})
	}
}

// TestStartChoosesTheProviderByTheRuleWhenNoneIsNamed checks the provider of
// every listed setup when the request names none, with two ready clouds that
// price the GPUs differently: where prices are shown, the lowest listed price
// for the setup's GPU; at InferCrane's rate, the fixed order (no cloud hint
// on a starting setup, both ready, so provider ID), the same whichever cloud
// is dearer.
func TestStartChoosesTheProviderByTheRuleWhenNoneIsNamed(t *testing.T) {
	prices := func(runpod, aws [3]float64) map[pricing.Request]pricing.Estimate {
		now := startPlanner(t).Now()
		out := map[pricing.Request]pricing.Estimate{}
		for index, gpu := range []string{"NVIDIA L4", "NVIDIA L40S", "NVIDIA H100 80GB HBM3"} {
			for cloud, hourly := range map[string]float64{"runpod": runpod[index], "aws": aws[index]} {
				out[pricing.Request{Cloud: cloud, Region: "global", GPU: gpu, GPUCount: 1, Replicas: 1}] = pricing.Estimate{Currency: "USD", Hourly: hourly, CostScope: pricing.CostScopeInstanceTotal, Authority: pricing.PriceAuthorityProviderAPI, Source: "https://example.test/" + cloud, ObservedAt: now.Add(-time.Minute), StaleAfter: time.Hour}
			}
		}
		return out
	}
	runpod, aws := [3]float64{.44, .86, 2.39}, [3]float64{.50, .70, 2.10}
	choose := func(managed bool, table map[pricing.Request]pricing.Estimate, request Request) (Planner, Plan) {
		planner := startPlanner(t)
		planner.ManagedCompute = managed
		planner.Providers = []Provider{{ID: "runpod", Label: "RunPod", State: "ready"}, {ID: "aws", Label: "AWS", State: "ready"}}
		planner.Prices = table
		plan, err := planner.Plan(request)
		if err != nil {
			t.Fatal(err)
		}
		return planner, plan
	}
	checked := 0
	for _, managed := range []bool{false, true} {
		for _, model := range []string{"", "qwen3-8b", "qwen3.8-27b-fp8", "qwen3.5-9b", "glm-4.7-flash", "deepseek-r1-0528-qwen3-8b"} {
			for _, workload := range []*Workload{chat(1, 800, 300), chat(9, 40000, 961)} {
				request := Request{Model: model, Workload: workload, MonthlyBudgetUSD: budget(500)}
				planner, plan := choose(managed, prices(runpod, aws), request)
				_, swapped := choose(managed, prices(aws, runpod), request)
				chosen := map[string]string{}
				for _, setup := range listedSetups(plan) {
					want := expectedProvider(planner, setup, managed)
					if setup.Provider != want {
						t.Fatalf("managed=%t %s: %s chose %q, want %q", managed, startOrder(plan), setup.ID, setup.Provider, want)
					}
					chosen[setup.ID] = setup.Provider
					checked++
				}
				if managed {
					for _, setup := range listedSetups(swapped) {
						if provider, found := chosen[setup.ID]; found && provider != setup.Provider {
							t.Fatalf("a withheld price chose the provider for %s: %q, then %q with the prices swapped", setup.ID, provider, setup.Provider)
						}
					}
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("no setup was listed")
	}
}

// expectedProvider is the provider rule, written out apart from the planner.
func expectedProvider(planner Planner, setup Setup, managed bool) string {
	type priced struct {
		id     string
		ready  bool
		hourly float64
	}
	candidates := []priced{}
	for _, provider := range planner.Providers {
		compatible := false
		for _, row := range planner.Compatibility {
			compatible = compatible || row.Cloud == provider.ID && row.Runtime == setup.Engine.Runtime && string(row.Mode) == "elastic" && row.State != integration.QualificationDeferred
		}
		if !compatible {
			continue
		}
		for key, estimate := range planner.Prices {
			if key.Cloud == provider.ID && key.Region == "global" && key.GPUCount == setup.GPUCount && key.Replicas == 1 && provideridentity.MatchesGPU(provider.ID, key.GPU, setup.GPU) && estimate.DeploymentComparable() {
				candidates = append(candidates, priced{provider.ID, provider.State == "ready", estimate.Hourly})
			}
		}
	}
	if len(candidates) == 0 {
		return ""
	}
	sort.Slice(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		if !managed && a.hourly != b.hourly {
			return a.hourly < b.hourly
		}
		if managed && a.ready != b.ready {
			return a.ready
		}
		return a.id < b.id
	})
	return candidates[0].id
}

// startProperties lists what a Start plan breaks.
func startProperties(plan Plan, request Request, managed bool, model string) []string {
	problems := []string{}
	start := plan.Start
	if start == nil {
		return []string{"a Start request has no start answer"}
	}
	// Never ready, and never a configuration or a draft, without a
	// suggestion.
	if start.Suggested == nil && (plan.Status == "ready" || plan.Configuration != nil || plan.DeploymentDraft != nil) {
		problems = append(problems, fmt.Sprintf("status %s with no suggestion (configuration %t, draft %t)", plan.Status, plan.Configuration != nil, plan.DeploymentDraft != nil))
	}
	if start.Suggested == nil && start.Reason == "" {
		problems = append(problems, "nothing suggested and no reason")
	}
	workload := request.Workload
	length := workload.InputTokens + workload.OutputTokens
	sized := max(length, modelcheck.MinContextTokens)
	for _, setup := range listedSetups(plan) {
		// A named model is the only model listed.
		if model != "" && setup.Model.Name != model {
			problems = append(problems, fmt.Sprintf("%s listed for a request that names %s", setup.ID, model))
		}
		// The model's context, and the engine's, hold the workload's length,
		// and the memory check ran at exactly that length.
		if limit, known := setupContext(setup); !known || limit < length {
			problems = append(problems, fmt.Sprintf("%s: context %d (known %t) below the workload's %d tokens", setup.ID, limit, known, length))
		}
		if setup.Fit.Memory.ContextTokens != sized || setup.Fit.Memory.State != FitFits {
			problems = append(problems, fmt.Sprintf("%s: memory %s at %d tokens, not fits at the workload's %d", setup.ID, setup.Fit.Memory.State, setup.Fit.Memory.ContextTokens, sized))
		}
		// The replicas, times what one copy holds, cover the peak, with no
		// copy to spare.
		if capacity := setup.Fit.Memory.Concurrency; capacity < 1 || setup.Replicas*capacity < workload.PeakConcurrentRequests || (setup.Replicas-1)*capacity >= workload.PeakConcurrentRequests {
			problems = append(problems, fmt.Sprintf("%s: %d replicas of %d requests for a peak of %d", setup.ID, setup.Replicas, capacity, workload.PeakConcurrentRequests))
		}
		if workload.Kind == WorkloadAgent && !callsTools(setup.Engine.Args) {
			problems = append(problems, setup.ID+": agent traffic on a command without tool calling")
		}
		// Latency and the cost per token on the caller's GPUs are never
		// stated; references are comparable runs on Modal, with no dollar
		// figure.
		if setup.Fit.Latency.State != FitUnknown {
			problems = append(problems, setup.ID+": latency state "+setup.Fit.Latency.State)
		}
		if state := setup.Cost.PerMillionOutputTokens.State; state != CostUnknown && state != CostNotShown {
			problems = append(problems, setup.ID+": cost per token state "+state)
		}
		problems = append(problems, referenceProperties(setup, workload)...)
		// The monthly cost counts every replica, and a budget always gets a
		// fit.
		monthly := setup.Cost.PerMonth
		if monthly.Replicas != setup.Replicas || setup.Replicas < 1 {
			problems = append(problems, fmt.Sprintf("%s: monthly cost for %d replicas, setup has %d", setup.ID, monthly.Replicas, setup.Replicas))
		}
		if monthly.State == CostCurrent && (monthly.USD == nil || monthly.HourlyUSD == nil || *monthly.USD != math.Round(*monthly.HourlyUSD*HoursPerMonth*float64(setup.Replicas)*100)/100) {
			problems = append(problems, fmt.Sprintf("%s: monthly cost %+v does not count %d replicas", setup.ID, monthly, setup.Replicas))
		}
		if request.MonthlyBudgetUSD != nil {
			fit := setup.Fit.Budget
			switch {
			case fit.Reason == "":
				problems = append(problems, setup.ID+": budget fit without a reason")
			case monthly.State == CostCurrent && (fit.State == FitFits) != (*monthly.USD <= *request.MonthlyBudgetUSD):
				problems = append(problems, fmt.Sprintf("%s: budget fit %s for $%.2f against $%.2f", setup.ID, fit.State, *monthly.USD, *request.MonthlyBudgetUSD))
			case monthly.State == CostCurrent && fit.State != FitFits && fit.State != FitOver:
				problems = append(problems, setup.ID+": a current cost and budget fit "+fit.State)
			case monthly.State != CostCurrent && fit.State != FitUnknown:
				problems = append(problems, setup.ID+": no current cost and budget fit "+fit.State)
			}
		}
		if managed && (monthly.State != CostNotShown || setup.Cost.PerMillionOutputTokens.State != CostNotShown) {
			problems = append(problems, fmt.Sprintf("%s: on a managed plane, monthly %s and per token %s", setup.ID, monthly.State, setup.Cost.PerMillionOutputTokens.State))
		}
	}
	if suggested := start.Suggested; suggested != nil && plan.Status == "ready" {
		if plan.Configuration == nil || plan.DeploymentDraft == nil || plan.Configuration.MinReplicas != suggested.Replicas || plan.DeploymentDraft.MinReplicas != suggested.Replicas {
			problems = append(problems, fmt.Sprintf("ready plan does not deploy the suggestion's %d replicas", suggested.Replicas))
		}
		// A ready plan with a budget has a monthly cost, shown or withheld,
		// and a budget fit.
		if request.MonthlyBudgetUSD != nil {
			want := CostCurrent
			if managed {
				want = CostNotShown
			}
			if suggested.Cost.PerMonth.State != want || suggested.Fit.Budget.State == "" {
				problems = append(problems, fmt.Sprintf("ready with a budget: monthly %s, budget fit %q", suggested.Cost.PerMonth.State, suggested.Fit.Budget.State))
			}
		}
	}
	for _, exclusion := range start.NotSuggested {
		if exclusion.Reason == "" {
			problems = append(problems, exclusion.ID+": not suggested without a reason")
		}
	}
	if managed {
		problems = append(problems, dollarFigures(NewEnvelope(plan))...)
	}
	return problems
}

// referenceProperties checks a setup's references against its receipt,
// with the shares of the peak worked out here rather than by the planner: a
// latency reference is a run at least as heavy as one copy's largest share
// that was inside the target, or no heavier than its smallest share and
// outside it; a cost reference is a run the workload is at least as fast as,
// not past the heaviest load measured. A comparable run is always shown, and
// every reference names Modal and carries no dollar figure.
func referenceProperties(setup Setup, workload *Workload) []string {
	problems := []string{}
	var measured []curatedrecipe.MeasuredPoint
	for _, starting := range curatedrecipe.StartingSetups() {
		if starting.ID() == setup.ID {
			measured = starting.Profile.Starting.Measured
		}
	}
	peak, replicas := workload.PeakConcurrentRequests, setup.Replicas
	largest, smallest := (peak+replicas-1)/replicas, peak/replicas
	if smallest < 1 {
		smallest = 1
	}
	heaviest := 0
	for _, point := range measured {
		heaviest = max(heaviest, point.Concurrency)
	}
	target := workload.LatencyTarget
	verdict := func(point curatedrecipe.MeasuredPoint) (inside, outside bool) {
		inside = true
		for _, pair := range []struct {
			goal     int
			measured *float64
		}{{target.TTFTP95MS, point.TTFTP95MS}, {target.TPOTP95MS, point.InterTokenP95MS}} {
			if pair.goal == 0 {
				continue
			}
			if pair.measured == nil {
				inside = false
			} else if *pair.measured > float64(pair.goal) {
				inside, outside = false, true
			}
		}
		return inside, outside
	}
	find := func(at MeasuredAt) (curatedrecipe.MeasuredPoint, bool) {
		for _, point := range measured {
			if point.Cell == at.Cell && point.Concurrency == at.Concurrency && point.InputTokens == at.InputTokens && point.OutputTokens == at.OutputTokens && point.InputTokens > 0 {
				return point, true
			}
		}
		return curatedrecipe.MeasuredPoint{}, false
	}
	latencyComparable, costComparable := false, false
	for _, point := range measured {
		if point.InputTokens == 0 {
			continue
		}
		if target != nil {
			inside, outside := verdict(point)
			heavier := point.Concurrency >= largest && point.InputTokens >= workload.InputTokens && point.OutputTokens >= workload.OutputTokens
			lighter := point.Concurrency <= smallest && point.InputTokens <= workload.InputTokens && point.OutputTokens <= workload.OutputTokens
			latencyComparable = latencyComparable || heavier && inside || lighter && outside
		}
		costComparable = costComparable || largest <= heaviest && point.Concurrency <= smallest && point.InputTokens >= workload.InputTokens && point.OutputTokens <= workload.OutputTokens && point.InputTokens+point.OutputTokens >= workload.InputTokens+workload.OutputTokens
	}
	if reference := setup.Fit.Latency.Reference; reference != nil {
		point, found := find(reference.MeasuredAt)
		inside, outside := false, false
		if found && target != nil {
			inside, outside = verdict(point)
		}
		heavier := point.Concurrency >= largest && point.InputTokens >= workload.InputTokens && point.OutputTokens >= workload.OutputTokens
		lighter := point.Concurrency <= smallest && point.InputTokens <= workload.InputTokens && point.OutputTokens <= workload.OutputTokens
		switch {
		case !found || target == nil || reference.InsideTarget == nil:
			problems = append(problems, fmt.Sprintf("%s: latency reference %+v is not a receipt cell for a target", setup.ID, reference.MeasuredAt))
		case *reference.InsideTarget && !(inside && heavier), !*reference.InsideTarget && !(outside && lighter):
			problems = append(problems, fmt.Sprintf("%s: latency reference %s at %d is not comparable with shares %d..%d of %d (inside %t)", setup.ID, point.Cell, point.Concurrency, smallest, largest, peak, *reference.InsideTarget))
		}
	} else if latencyComparable {
		problems = append(problems, setup.ID+": a comparable run for latency is not shown")
	}
	if reference := setup.Cost.PerMillionOutputTokens.Reference; reference != nil {
		point, found := find(reference.MeasuredAt)
		if !found || largest > heaviest || point.Concurrency > smallest || point.InputTokens < workload.InputTokens || point.OutputTokens > workload.OutputTokens || point.InputTokens+point.OutputTokens < workload.InputTokens+workload.OutputTokens || reference.OutputTokensPerSecond == nil || *reference.OutputTokensPerSecond != point.OutputTokensPerSecond {
			problems = append(problems, fmt.Sprintf("%s: cost reference %+v is not comparable with shares %d..%d of %d", setup.ID, reference.MeasuredAt, smallest, largest, peak))
		}
	} else if costComparable {
		problems = append(problems, setup.ID+": a comparable run for cost is not shown")
	}
	for _, reference := range []*Reference{setup.Fit.Latency.Reference, setup.Cost.PerMillionOutputTokens.Reference} {
		if reference == nil {
			continue
		}
		if !strings.Contains(reference.RanOn, "Modal") || !strings.Contains(reference.Statement, "on Modal") {
			problems = append(problems, setup.ID+": a reference that does not say it ran on Modal: "+reference.Statement)
		}
		problems = append(problems, dollarFigures(reference)...)
	}
	return problems
}

// listedSetups is the suggestion and the alternatives.
func listedSetups(plan Plan) []Setup {
	if plan.Start == nil {
		return nil
	}
	setups := append([]Setup{}, plan.Start.Alternatives...)
	if plan.Start.Suggested != nil {
		setups = append([]Setup{*plan.Start.Suggested}, setups...)
	}
	return setups
}

// startOrder is the order of a Start answer: what is listed, and what is not
// and why.
func startOrder(plan Plan) string {
	if plan.Start == nil {
		return "no start answer"
	}
	parts := []string{}
	for _, setup := range listedSetups(plan) {
		parts = append(parts, setup.ID)
	}
	for _, exclusion := range plan.Start.NotSuggested {
		parts = append(parts, "-"+exclusion.ID+": "+exclusion.Reason)
	}
	return strings.Join(parts, " | ") + " / " + plan.Start.Reason
}

// setupContext is the most tokens a setup accepts per request: the engine's
// --max-model-len and the model's own context length, the lower of the two.
func setupContext(setup Setup) (int, bool) {
	model, recorded := modelcheck.ReviewedModel(setup.Model.Repository, setup.Model.Revision)
	if !recorded || model.Config == nil || model.Config.ContextLength <= 0 {
		return 0, false
	}
	limit := model.Config.ContextLength
	if value, set := optimizationcapability.ContextLength(setup.Engine.Args); set {
		engine, err := strconv.Atoi(value)
		if err != nil {
			return 0, false
		}
		limit = min(limit, engine)
	}
	return limit, true
}

// dollarFigures lists every price a value shows: none on a managed plane,
// and none in a reference anywhere. The caller's own budget is not a price.
func dollarFigures(value any) []string {
	encoded, err := json.Marshal(value)
	if err != nil {
		return []string{err.Error()}
	}
	var document any
	if err := json.Unmarshal(encoded, &document); err != nil {
		return []string{err.Error()}
	}
	found := []string{}
	var walk func(path string, value any)
	walk = func(path string, value any) {
		switch typed := value.(type) {
		case map[string]any:
			for key, child := range typed {
				if strings.Contains(key, "usd") && key != "monthly_budget_usd" && child != nil {
					found = append(found, fmt.Sprintf("%s.%s = %v", path, key, child))
				}
				walk(path+"."+key, child)
			}
		case []any:
			for index, child := range typed {
				walk(fmt.Sprintf("%s[%d]", path, index), child)
			}
		case string:
			if strings.Contains(typed, "$") {
				found = append(found, fmt.Sprintf("%s = %q", path, typed))
			}
		}
	}
	walk("", document)
	return found
}

// outsideTheCatalog is Microsoft's Phi-4 checked automatically from the
// recorded Hugging Face answers, as the control API would hand it over.
func outsideTheCatalog(t *testing.T) *UnreviewedModel {
	t.Helper()
	read := func(name string) []byte {
		raw, err := os.ReadFile(filepath.Join("..", "modelcheck", "testdata", "huggingface", name))
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/models/") {
			_, _ = w.Write(read("phi-4.info.json"))
			return
		}
		_, _ = w.Write(read("phi-4.config.json"))
	}))
	t.Cleanup(server.Close)
	resolver, err := modelcheck.New(modelcheck.ResolverOptions{Endpoint: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	model, err := resolver.Resolve(context.Background(), modelcheck.Request{Repository: "microsoft/phi-4"})
	if err != nil {
		t.Fatal(err)
	}
	registries, err := modelcheck.Registries()
	if err != nil {
		t.Fatal(err)
	}
	planner := startPlanner(t)
	report := modelcheck.Evaluate(model, modelcheck.EvaluateOptions{GPUs: modelcheck.PricedGPUs(planner.Prices, planner.Now()), Registries: registries, Now: planner.Now()})
	if report.Verdict == modelcheck.Unsupported {
		t.Fatalf("the fixture must be a model the automatic check supports: %+v", report)
	}
	// Planned without a workload, it is ready: so a Start path that sized it
	// would show in the properties.
	planner.Unreviewed = &UnreviewedModel{Repository: "microsoft/phi-4", Report: &report}
	if plan, err := planner.Plan(Request{Model: "microsoft/phi-4", Provider: "runpod"}); err != nil || plan.Status != "ready" {
		t.Fatalf("phi-4 without a workload: %s err=%v", plan.Status, err)
	}
	return planner.Unreviewed
}
