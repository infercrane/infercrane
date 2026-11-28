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
	"strconv"
	"strings"
	"testing"

	"github.com/infercrane/infercrane/internal/curatedrecipe"
	"github.com/infercrane/infercrane/internal/modelcheck"
	"github.com/infercrane/infercrane/internal/optimizationcapability"
)

// TestStartPropertiesHoldOverEveryModelAndWorkload plans every catalog model,
// no model at all, and one model outside the catalog (with its automatic
// check in hand, so a path that sized it would show) against a grid of
// workloads: lengths at and one token above each context limit the starting
// setups have, peaks of 1, 16 and 1,024, chat and agent traffic, with and
// without a budget, on a control plane that shows prices and on one that
// sells managed compute. Every plan must keep the Start properties.
func TestStartPropertiesHoldOverEveryModelAndWorkload(t *testing.T) {
	phi := outsideTheCatalog(t)
	models := []string{""}
	for _, entry := range curatedrecipe.All() {
		models = append(models, entry.Name)
	}
	models = append(models, phi.Repository)
	lengths := [][2]int{{40, 264}, {800, 300}, {8000, 192}, {8000, 193}, {40000, 960}, {40000, 961}, {130000, 1072}, {130000, 1073}, {202000, 752}, {202000, 753}, {262000, 144}, {262000, 145}, {1000000, 48576}}
	failures, plans := []string{}, 0
	for _, managed := range []bool{false, true} {
		for _, model := range models {
			for _, length := range lengths {
				for _, peak := range []int{1, 16, 1024} {
					for _, kind := range []string{WorkloadChat, WorkloadAgent} {
						for _, monthly := range []*float64{nil, budget(500)} {
							planner := startPlanner(t)
							planner.ManagedCompute = managed
							planner.Unreviewed = phi
							workload := &Workload{Kind: kind, PeakConcurrentRequests: peak, InputTokens: length[0], OutputTokens: length[1], LatencyTarget: &LatencyTarget{TTFTP95MS: 1000, TPOTP95MS: 50}}
							request := Request{Model: model, Provider: "runpod", Workload: workload, MonthlyBudgetUSD: monthly}
							plan, err := planner.Plan(request)
							plans++
							label := fmt.Sprintf("managed=%t model=%q %d+%d peak %d %s budget=%t", managed, model, length[0], length[1], peak, kind, monthly != nil)
							if err != nil {
								failures = append(failures, label+": "+err.Error())
								continue
							}
							for _, problem := range startProperties(plan, request, managed) {
								failures = append(failures, label+": "+problem)
							}
						}
					}
				}
			}
		}
	}
	if len(failures) > 0 {
		t.Fatalf("%d of %d plans break a Start property; the first:\n%s", len(failures), plans, strings.Join(failures[:min(len(failures), 20)], "\n"))
	}
	t.Logf("%d plans keep every Start property", plans)
}

// startProperties lists what a Start plan breaks.
func startProperties(plan Plan, request Request, managed bool) []string {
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
	length := request.Workload.InputTokens + request.Workload.OutputTokens
	sized := max(length, modelcheck.MinContextTokens)
	setups := append([]Setup{}, start.Alternatives...)
	if start.Suggested != nil {
		setups = append(setups, *start.Suggested)
	}
	for _, setup := range setups {
		// The model's context, and the engine's, hold the workload's length,
		// and the memory check ran at exactly that length.
		if limit, known := setupContext(setup); !known || limit < length {
			problems = append(problems, fmt.Sprintf("%s: context %d (known %t) below the workload's %d tokens", setup.ID, limit, known, length))
		}
		if setup.Fit.Memory.ContextTokens != sized || setup.Fit.Memory.State != FitFits {
			problems = append(problems, fmt.Sprintf("%s: memory %s at %d tokens, not fits at the workload's %d", setup.ID, setup.Fit.Memory.State, setup.Fit.Memory.ContextTokens, sized))
		}
		if request.Workload.Kind == WorkloadAgent && !callsTools(setup.Engine.Args) {
			problems = append(problems, setup.ID+": agent traffic on a command without tool calling")
		}
		// Latency and the cost per token on the caller's GPUs are never
		// stated.
		if setup.Fit.Latency.State != FitUnknown {
			problems = append(problems, setup.ID+": latency state "+setup.Fit.Latency.State)
		}
		if state := setup.Cost.PerMillionOutputTokens.State; state != CostUnknown && state != CostNotShown {
			problems = append(problems, setup.ID+": cost per token state "+state)
		}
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
		problems = append(problems, dollarFigures(plan)...)
	}
	return problems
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

// dollarFigures lists every price a plan shows: on a managed plane there must
// be none. The caller's own budget is not a price.
func dollarFigures(plan Plan) []string {
	encoded, err := json.Marshal(NewEnvelope(plan))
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
