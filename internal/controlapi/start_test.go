package controlapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/infercrane/infercrane/internal/apicontract"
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
		{Cloud: "runpod", Region: "global", GPU: "NVIDIA L4", GPUCount: 1, Replicas: 1}:              price(.44),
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
	response := post(`{"provider":"runpod","workload":{"kind":"chat","peak_concurrent_requests":16,"input_tokens":50,"output_tokens":260,"latency_target":{"ttft_p95_ms":500}},"monthly_budget_usd":1500,"current_closed_model":"gpt-4o-mini"}`)
	body := response.Body.String()
	for _, expected := range []string{`"start":{`, `"schema_version":"infercrane.start/v1"`, `"suggested":{`, `"closed_model":{"named":"gpt-4o-mini","open_equivalent":"unknown","next_step":"migration_proof"`, `"per_month":{"state":"current"`, `"kind":"measured_by_infercrane"`, `"deployment_draft":{`} {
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
