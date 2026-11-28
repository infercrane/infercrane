package controlapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/infercrane/infercrane/internal/apicontract"
	"github.com/infercrane/infercrane/internal/computeconnection"
	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/integration"
	"github.com/infercrane/infercrane/internal/pricing"
)

// A team with no model describes its workload, budget, and closed model,
// and gets a sourced starting setup; the answer matches the published
// contract, and an unbounded workload is refused.
func TestIntentPlanningAnswersAStartRequest(t *testing.T) {
	registry, err := integration.V1Catalog()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	price := func(hourly float64) pricing.Estimate {
		return pricing.Estimate{Currency: "USD", Hourly: hourly, CostScope: pricing.CostScopeInstanceTotal, Authority: pricing.PriceAuthorityProviderAPI, Source: "https://api.runpod.io/graphql", ObservedAt: now, StaleAfter: time.Hour}
	}
	catalog := pricing.NewDynamicCatalog(map[pricing.Request]pricing.Estimate{
		{Cloud: "runpod", Region: "global", GPU: "NVIDIA L4", GPUCount: 1, Replicas: 1}:             price(.44),
		{Cloud: "runpod", Region: "global", GPU: "NVIDIA H100 80GB HBM3", GPUCount: 1, Replicas: 1}: price(2.39),
	})
	handler := (API{APIKey: "secret", Integrations: registry.Snapshot(), ComputeProviders: []ComputeProvider{{ID: "runpod", Label: "RunPod", State: "ready"}}, GPUPriceCatalog: catalog}).Handler()
	post := func(body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, "/api/v1/planning/intents", strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer secret")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	response := post(`{"provider":"runpod","model":"qwen3-8b","gpu":"L4","workload":{"kind":"chat","peak_concurrent_requests":16,"input_tokens":40,"output_tokens":264,"latency_target":{"ttft_p95_ms":500}},"monthly_budget_usd":1500,"current_closed_model":"gpt-4o-mini"}`)
	body := response.Body.String()
	for _, expected := range []string{`"start":{`, `"schema_version":"infercrane.start/v1"`, `"suggested":{`, `"closed_model":{"named":"gpt-4o-mini","open_equivalent":"unknown","next_step":"migration_proof"`, `"per_month":{"state":"current"`, `"kind":"measured_by_infercrane"`, `"deployment_draft":{`, `"reference":{"measured_at":{"cell":"short chat"`, `"inside_target":true`, `"measured_image":"vllm/vllm-openai@sha256:cf5b2fdd`} {
		if response.Code != http.StatusOK || !strings.Contains(body, expected) {
			t.Fatalf("start status=%d missing=%q body=%s", response.Code, expected, body)
		}
	}
	doc, err := apicontract.Document()
	if err != nil {
		t.Fatal(err)
	}
	components, _ := json.Marshal(doc["components"].(map[string]any)["schemas"])
	rewritten := strings.ReplaceAll(string(components), "#/components/schemas/", "#/$defs/")
	var schema jsonschema.Schema
	if err := json.Unmarshal([]byte(`{"$ref":"#/$defs/IntentPlanEnvelope","$defs":`+rewritten+`}`), &schema); err != nil {
		t.Fatal(err)
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		t.Fatal(err)
	}
	var instance any
	if err := json.Unmarshal(response.Body.Bytes(), &instance); err != nil {
		t.Fatal(err)
	}
	if err := resolved.Validate(instance); err != nil {
		t.Fatalf("start answer does not match the published contract: %v", err)
	}
	// The check has teeth: a state the contract does not list fails it.
	instance.(map[string]any)["plan"].(map[string]any)["start"].(map[string]any)["suggested"].(map[string]any)["fit"].(map[string]any)["memory"].(map[string]any)["state"] = "probably"
	if err := resolved.Validate(instance); err == nil {
		t.Fatal("the contract accepted a fit state it does not list")
	}
	for _, body := range []string{
		`{"workload":{"peak_concurrent_requests":0,"input_tokens":10,"output_tokens":10}}`,
		`{"workload":{"peak_concurrent_requests":1,"input_tokens":10,"output_tokens":10,"kind":"voice"}}`,
		`{"monthly_budget_usd":-5}`,
	} {
		if response := post(body); response.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s: status=%d body=%s", body, response.Code, response.Body.String())
		}
	}
	if response := post(`{"workload":{"peak_concurrent_requests":1,"input_tokens":10,"output_tokens":10,"surprise":1}}`); response.Code != http.StatusBadRequest {
		t.Fatalf("unknown workload field: status=%d", response.Code)
	}
}

// countingConnections counts reads of a tenant's compute connections and can
// fail them.
type countingConnections struct {
	lists int
	fail  bool
	items []domain.ComputeConnection
}

func (c *countingConnections) Create(context.Context, string, computeconnection.CreateRequest) (domain.ComputeConnection, error) {
	return domain.ComputeConnection{}, errors.New("unused")
}
func (c *countingConnections) Get(context.Context, string, string) (domain.ComputeConnection, error) {
	return domain.ComputeConnection{}, errors.New("unused")
}
func (c *countingConnections) Resolve(context.Context, string, string, string) (domain.ComputeConnection, string, error) {
	return domain.ComputeConnection{}, "", errors.New("unused")
}
func (c *countingConnections) List(context.Context, string) ([]domain.ComputeConnection, error) {
	c.lists++
	if c.fail {
		return nil, errors.New("database unavailable")
	}
	return c.items, nil
}
func (c *countingConnections) Delete(context.Context, string, string) error {
	return errors.New("unused")
}

// Compute connections are read only on a control plane that sells managed
// compute, at most once per planning request, and only when a price depends
// on them. A verified connection shows its price; when the read fails, no
// connection counts as the caller's own and the price is not shown.
func TestPlanningReadsComputeConnectionsOnlyWhenAPriceDependsOnThem(t *testing.T) {
	registry, err := integration.V1Catalog()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	l4 := map[pricing.Request]pricing.Estimate{
		{Cloud: "runpod", Region: "global", GPU: "NVIDIA L4", GPUCount: 1, Replicas: 1}: {Currency: "USD", Hourly: .44, CostScope: pricing.CostScopeInstanceTotal, Authority: pricing.PriceAuthorityProviderAPI, Source: "https://api.runpod.io/graphql", ObservedAt: now, StaleAfter: time.Hour},
	}
	catalog := pricing.NewDynamicCatalog(l4)
	const start = `{"model":"qwen3-8b","gpu":"L4","provider":"runpod","workload":{"peak_concurrent_requests":4,"input_tokens":200,"output_tokens":200}}`
	planBody := func(managed bool, connections *countingConnections, body string) string {
		t.Helper()
		api := API{APIKey: "secret", Integrations: registry.Snapshot(), ComputeProviders: []ComputeProvider{{ID: "runpod", Label: "RunPod", State: "ready"}}, GPUPriceCatalog: catalog, ComputeConnections: connections}
		api.ManagedDeployments.Enabled = managed
		request := httptest.NewRequest(http.MethodPost, "/api/v1/planning/intents", strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer secret")
		response := httptest.NewRecorder()
		api.Handler().ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("status %d: %s", response.Code, response.Body.String())
		}
		return response.Body.String()
	}
	plan := func(managed bool, connections *countingConnections) string {
		t.Helper()
		return planBody(managed, connections, start)
	}
	connections := &countingConnections{}
	if body := plan(false, connections); connections.lists != 0 || !strings.Contains(body, `"per_month":{"state":"current"`) {
		t.Fatalf("a plane without managed compute read connections %d times", connections.lists)
	}
	connections = &countingConnections{items: []domain.ComputeConnection{{Provider: "runpod", Status: "verified"}}}
	if body := plan(true, connections); connections.lists != 1 || !strings.Contains(body, `"per_month":{"state":"current"`) {
		t.Fatalf("own connection: %d reads, body %s", connections.lists, body)
	}
	connections = &countingConnections{fail: true}
	if body := plan(true, connections); connections.lists != 1 || !strings.Contains(body, `"per_month":{"state":"not_shown"`) || strings.Contains(body, "0.44") {
		t.Fatalf("failed read: %d reads, body %s", connections.lists, body)
	}
	// No price for the GPU, in a Start plan or an ordinary one: nothing
	// depends on the connections, so they are not read.
	for _, body := range []string{
		`{"model":"qwen3-8b","gpu":"H100","provider":"runpod","workload":{"peak_concurrent_requests":4,"input_tokens":200,"output_tokens":200}}`,
		`{"model":"qwen3-8b","gpu":"L40S","provider":"runpod"}`,
	} {
		connections = &countingConnections{}
		if response := planBody(true, connections, body); connections.lists != 0 || strings.Contains(response, "not_shown") {
			t.Fatalf("no price: %d reads for %s: %s", connections.lists, body, response)
		}
	}
	// An ordinary plan with a price reads them once, since whether that price
	// is shown depends on them.
	l4[pricing.Request{Cloud: "runpod", Region: "global", GPU: "NVIDIA L40S", GPUCount: 1, Replicas: 1}] = pricing.Estimate{Currency: "USD", Hourly: .86, CostScope: pricing.CostScopeInstanceTotal, Authority: pricing.PriceAuthorityProviderAPI, Source: "https://api.runpod.io/graphql", ObservedAt: now, StaleAfter: time.Hour}
	catalog = pricing.NewDynamicCatalog(l4)
	connections = &countingConnections{}
	if body := planBody(true, connections, `{"model":"qwen3-8b","gpu":"L40S","provider":"runpod"}`); connections.lists != 1 || !strings.Contains(body, `"status":"ready"`) || !strings.Contains(body, `"state":"not_shown"`) || strings.Contains(body, "0.86") {
		t.Fatalf("ordinary plan with a price: %d reads, body %s", connections.lists, body)
	}
}
