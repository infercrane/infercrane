package intentplan

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/integration"
	"github.com/infercrane/infercrane/internal/pricing"
)

func testPlanner(t *testing.T) Planner {
	t.Helper()
	registry, err := integration.V1Catalog()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, time.September, 1, 12, 0, 0, 0, time.UTC)
	return Planner{
		Compatibility: registry.Snapshot().Compatibility,
		Providers: []Provider{
			{ID: "aws", Label: "AWS", State: "connection-required", Reason: "AWS workload identity is not configured"},
			{ID: "gcp", Label: "Google Cloud", State: "connection-required", Reason: "GCP project and workload identity are not configured"},
			{ID: "runpod", Label: "RunPod", State: "ready"},
		},
		Prices: map[pricing.Request]pricing.Estimate{
			{Cloud: "runpod", Region: "global", GPU: "NVIDIA L40S", GPUCount: 1, Replicas: 1}: {Currency: "USD", Hourly: .74, CostScope: pricing.CostScopeInstanceTotal, Authority: pricing.PriceAuthorityProviderAPI, Source: "https://api.runpod.io/graphql", ObservedAt: now.Add(-time.Minute), StaleAfter: time.Hour},
			{Cloud: "gcp", Region: "us-central1", GPU: "nvidia-l4", GPUCount: 1, Replicas: 1}: {Currency: "USD", Hourly: .67, CostScope: pricing.CostScopeAcceleratorOnly, Authority: pricing.PriceAuthorityProviderAPI, Source: "https://cloudbilling.googleapis.com/v1/services/6F81-5844-456A/skus", ObservedAt: now.Add(-time.Minute), StaleAfter: time.Hour},
		},
		Now: func() time.Time { return now },
	}
}

func TestPlanResolvesSimpleIntentIntoEditableReviewedConfiguration(t *testing.T) {
	plan, err := testPlanner(t).Plan(Request{Intent: "Deploy Qwen/Qwen3-8B for low latency on RunPod"})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Status != "ready" || plan.Mutation != "none" || plan.Model == nil || plan.Model.Repository != "Qwen/Qwen3-8B" {
		t.Fatalf("plan identity=%+v", plan)
	}
	if plan.Interpretation.Action != "deploy" || plan.Interpretation.Objective != "latency" {
		t.Fatalf("interpretation=%+v", plan.Interpretation)
	}
	if plan.Configuration == nil || plan.Configuration.Provider != "runpod" || plan.Configuration.ProviderAdapter != "runpod-pods" || plan.Configuration.Profile != "vllm-interactive" || plan.Configuration.GPU != "L40S" {
		t.Fatalf("configuration=%+v", plan.Configuration)
	}
	if plan.Evidence.Performance != "unmeasured" || plan.Evidence.Capacity == "available" || plan.Evidence.Price.HourlyUSDPerReplica == nil || *plan.Evidence.Price.HourlyUSDPerReplica != .74 || !plan.Evidence.Price.DeploymentComparable {
		t.Fatalf("evidence=%+v", plan.Evidence)
	}
	if len(plan.Choices) < 7 || len(plan.Architecture.Nodes) < 5 || len(plan.Architecture.Edges) < 4 {
		t.Fatalf("editable plan is incomplete: choices=%+v architecture=%+v", plan.Choices, plan.Architecture)
	}
	if plan.DeploymentDraft == nil {
		t.Fatal("ready plan did not include a deployment draft")
	}
	before := *plan.DeploymentDraft
	before.RuntimeArgs = append([]string(nil), plan.DeploymentDraft.RuntimeArgs...)
	if err := plan.DeploymentDraft.Validate(); err != nil {
		t.Fatalf("deployment draft does not pass CloudRequest validation: %v", err)
	}
	if !reflect.DeepEqual(before, *plan.DeploymentDraft) {
		t.Fatalf("deployment draft validation mutated the response: before=%+v after=%+v", before, *plan.DeploymentDraft)
	}
	encoded, err := json.Marshal(NewEnvelope(plan))
	if err != nil {
		t.Fatal(err)
	}
	var response struct {
		DeploymentDraft map[string]any `json:"deployment_draft"`
	}
	if err = json.Unmarshal(encoded, &response); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"name", "endpoint_name", "model", "runtime", "cloud", "provider_adapter", "compute_mode", "gpu", "gpu_count", "runtime_version", "model_revision", "runtime_args", "min_replicas", "max_replicas"} {
		if _, ok := response.DeploymentDraft[field]; !ok {
			t.Fatalf("deployment draft missing CloudRequest field %q: %s", field, encoded)
		}
	}
	publicCreateFields := map[string]bool{
		"name": true, "endpoint_name": true, "model": true, "runtime": true,
		"cloud": true, "provider_adapter": true, "compute_mode": true, "gpu": true,
		"gpu_count": true, "region": true, "runtime_version": true,
		"model_revision": true, "runtime_args": true, "port": true,
		"min_replicas": true, "max_replicas": true, "workload": true, "serving": true,
	}
	for field := range response.DeploymentDraft {
		if !publicCreateFields[field] {
			t.Fatalf("deployment draft exposed non-create field %q: %s", field, encoded)
		}
	}
	if _, ok := response.DeploymentDraft["workload"]; ok {
		t.Fatalf("deployment draft emitted an empty optional workload: %s", encoded)
	}
}

func TestPlanDoesNotSubstituteUnknownOrAmbiguousModel(t *testing.T) {
	planner := testPlanner(t)
	for _, request := range []Request{
		{Intent: "Plan Qwen/Qwen3.5-35B-A3B on RunPod"},
		{Intent: "Compare Qwen/Qwen3-8B with mistralai/Mistral-7B-Instruct-v0.3"},
	} {
		plan, err := planner.Plan(request)
		if err != nil {
			t.Fatal(err)
		}
		if plan.Status != "needs_input" || plan.Model != nil || plan.Configuration != nil || plan.DeploymentDraft != nil || len(plan.Missing) != 1 || plan.Missing[0].Field != "model" || len(plan.Missing[0].Options) == 0 || len(plan.Missing[0].Options) > 8 {
			t.Fatalf("unsupported model was silently resolved: %+v", plan)
		}
	}
}

func TestPlanRequiresProviderChoiceWhenSeveralReadyConnectionsMatch(t *testing.T) {
	planner := testPlanner(t)
	planner.Providers[0].State = "ready"
	planner.Prices = nil
	plan, err := planner.Plan(Request{Intent: "Deploy Qwen/Qwen3-8B"})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Status != "needs_input" || plan.Configuration == nil || plan.Configuration.Provider != "" || !hasMissing(plan, "provider") {
		t.Fatalf("ambiguous provider was silently selected: %+v", plan)
	}
}

func TestPlanRecommendsCheaperCompatibleProviderEvenWhenConnectionIsMissing(t *testing.T) {
	planner := testPlanner(t)
	planner.Prices[pricing.Request{Cloud: "aws", Region: "global", GPU: "NVIDIA L40S", GPUCount: 1, Replicas: 1}] = pricing.Estimate{Currency: "USD", Hourly: .42, CostScope: pricing.CostScopeInstanceTotal, Authority: pricing.PriceAuthorityProviderAPI, Source: "https://pricing.us-east-1.amazonaws.com", ObservedAt: planner.Now().Add(-time.Minute), StaleAfter: time.Hour}
	plan, err := planner.Plan(Request{Intent: "Deploy Qwen/Qwen3-8B"})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Configuration == nil || plan.Configuration.Provider != "aws" || !hasMissing(plan, "provider_connection") || plan.Evidence.Price.HourlyUSDPerReplica == nil || *plan.Evidence.Price.HourlyUSDPerReplica != .42 {
		t.Fatalf("cheaper unconnected provider was not recommended with remediation: %+v", plan)
	}
}

func TestPlanExcludesNonComparableAndStalePricesFromProviderRanking(t *testing.T) {
	now := testPlanner(t).Now()
	tests := map[string]pricing.Estimate{
		"accelerator-only":  {Currency: "USD", Hourly: .01, CostScope: pricing.CostScopeAcceleratorOnly, Authority: pricing.PriceAuthorityProviderAPI, Source: "https://pricing.us-east-1.amazonaws.com", ObservedAt: now.Add(-time.Minute), StaleAfter: time.Hour},
		"non-authoritative": {Currency: "USD", Hourly: .01, CostScope: pricing.CostScopeInstanceTotal, Authority: pricing.PriceAuthorityUnknown, Source: "operator snapshot", ObservedAt: now.Add(-time.Minute), StaleAfter: time.Hour},
		"stale":             {Currency: "USD", Hourly: .01, CostScope: pricing.CostScopeInstanceTotal, Authority: pricing.PriceAuthorityProviderAPI, Source: "https://pricing.us-east-1.amazonaws.com", ObservedAt: now.Add(-2 * time.Hour), StaleAfter: time.Hour},
	}
	for name, estimate := range tests {
		t.Run(name, func(t *testing.T) {
			planner := testPlanner(t)
			planner.Prices[pricing.Request{Cloud: "aws", Region: "global", GPU: "NVIDIA L40S", GPUCount: 1, Replicas: 1}] = estimate
			plan, err := planner.Plan(Request{Intent: "Deploy Qwen/Qwen3-8B"})
			if err != nil {
				t.Fatal(err)
			}
			if plan.Configuration == nil || plan.Configuration.Provider != "runpod" || plan.Status != "ready" {
				t.Fatalf("%s price influenced provider ranking: %+v", name, plan)
			}
		})
	}
}

func TestPlanSurfacesConnectionAndRegionWithoutTreatingPriceAsCapacity(t *testing.T) {
	plan, err := testPlanner(t).Plan(Request{Intent: "Deploy Qwen/Qwen3-8B on Google Cloud"})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Status != "needs_input" || plan.Configuration == nil || plan.Configuration.Provider != "gcp" || !hasMissing(plan, "provider_connection") || !hasMissing(plan, "region") {
		t.Fatalf("provider requirements=%+v", plan)
	}
	if plan.Evidence.Capacity != "unknown until a bounded provider probe or accepted launch" || plan.Evidence.Price.State != "unavailable" {
		t.Fatalf("missing region fabricated deployability or price: %+v", plan.Evidence)
	}
}

func TestPlanFailsClosedWhenRequestedModeHasNoReviewedProfile(t *testing.T) {
	plan, err := testPlanner(t).Plan(Request{Intent: "Deploy Qwen/Qwen3-8B serverless", Provider: "runpod"})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Status != "needs_input" || plan.Configuration != nil || !hasMissing(plan, "compute_mode") {
		t.Fatalf("unreviewed serverless profile was emitted: %+v", plan)
	}
}

func TestPlanIsDeterministicAndBounded(t *testing.T) {
	planner := testPlanner(t)
	request := Request{Intent: "Optimize Qwen/Qwen3-8B for throughput", Provider: "runpod"}
	first, err := planner.Plan(request)
	if err != nil {
		t.Fatal(err)
	}
	second, err := planner.Plan(request)
	if err != nil || !reflect.DeepEqual(first, second) {
		t.Fatalf("plans differ: first=%+v second=%+v err=%v", first, second, err)
	}
	if first.Interpretation.Action != "optimize" || first.Interpretation.Objective != "throughput" || first.Configuration == nil || first.Configuration.Profile != "vllm-throughput" {
		t.Fatalf("optimization intent=%+v", first)
	}
	if _, err = planner.Plan(Request{Intent: strings.Repeat("x", 2049)}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("oversized intent err=%v", err)
	}
}

func hasMissing(plan Plan, field string) bool {
	for _, missing := range plan.Missing {
		if missing.Field == field {
			return true
		}
	}
	return false
}

// On a control plane that sells managed compute, a price at InferCrane's rate
// is not shown and chooses nothing, yet an ordinary plan stays ready: with no
// provider named, the provider comes from a fixed order (the profile's cloud
// hint, then ready before needing a connection, then provider ID), so the
// choice is the same whatever the withheld prices are.
func TestPlanChoosesAProviderAtInferCranesRateByAFixedOrder(t *testing.T) {
	plan := func(awsHourly, runpodHourly float64, awsState, own string) Plan {
		t.Helper()
		planner := testPlanner(t)
		planner.ManagedCompute = true
		planner.OwnCompute = func(provider string) bool { return provider == own }
		planner.Providers[0].State = awsState
		price := func(hourly float64) pricing.Estimate {
			return pricing.Estimate{Currency: "USD", Hourly: hourly, CostScope: pricing.CostScopeInstanceTotal, Authority: pricing.PriceAuthorityProviderAPI, Source: "https://example.test/prices", ObservedAt: planner.Now().Add(-time.Minute), StaleAfter: time.Hour}
		}
		planner.Prices[pricing.Request{Cloud: "aws", Region: "us-east-1", GPU: "NVIDIA L40S", GPUCount: 1, Replicas: 1}] = price(awsHourly)
		planner.Prices[pricing.Request{Cloud: "runpod", Region: "us-east-1", GPU: "NVIDIA L40S", GPUCount: 1, Replicas: 1}] = price(runpodHourly)
		result, err := planner.Plan(Request{Intent: "Deploy Qwen/Qwen3-8B", Region: "us-east-1"})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	for _, prices := range [][2]float64{{.42, .74}, {.95, .74}, {.74, .74}} {
		result := plan(prices[0], prices[1], "ready", "")
		if result.Status != "ready" || result.Configuration == nil || result.Configuration.Provider != "aws" || result.DeploymentDraft == nil || result.Evidence.Price.State != PriceNotShown || result.Evidence.Price.HourlyUSDPerReplica != nil {
			t.Fatalf("aws $%.2f, runpod $%.2f: status %s configuration %+v price %+v missing %+v", prices[0], prices[1], result.Status, result.Configuration, result.Evidence.Price, result.Missing)
		}
	}
	// A ready provider comes before one that needs a connection.
	for _, awsHourly := range []float64{.42, .95} {
		if result := plan(awsHourly, .74, "connection-required", ""); result.Status != "ready" || result.Configuration.Provider != "runpod" {
			t.Fatalf("aws $%.2f needing a connection: %s %+v", awsHourly, result.Status, result.Configuration)
		}
	}
	// A shown price (the caller's own account) is chosen by its listed price
	// before any at InferCrane's rate, however low that one is.
	if result := plan(.95, .42, "ready", "aws"); result.Status != "ready" || result.Configuration.Provider != "aws" || result.Evidence.Price.State != "current" {
		t.Fatalf("own account: %s %+v %+v", result.Status, result.Configuration, result.Evidence.Price)
	}
}
