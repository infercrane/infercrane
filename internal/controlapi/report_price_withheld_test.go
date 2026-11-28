package controlapi

import (
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/infercrane/infercrane/internal/authz"
	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/managedbilling"
	"github.com/infercrane/infercrane/internal/optimizationreport"
	"github.com/infercrane/infercrane/internal/passport"
	"github.com/infercrane/infercrane/internal/proofreport"
)

// A control plane that sells managed compute serves no InferCrane price: the
// run report and the Proof Report of a run on its compute carry no hourly
// price or its source, match their documented schemas, and verify byte for
// byte as served. Without managed compute the same run states its price.
func TestReportsServeNoInferCranePriceOnManagedCompute(t *testing.T) {
	_, key, err := passport.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	const source = "https://api.runpod.io/graphql#gpuTypes.lowestPrice.secureCloud"
	campaign, benchmarks := reportCampaign()
	benchmarks[0].CostMetadataJSON = `{"available":true,"hourly":0.83,"currency":"USD","source":"` + source + `"}`
	serve := func(managed bool) func(string) *httptest.ResponseRecorder {
		store := &fakeReportStore{fakeStore: &fakeStore{principal: domain.Principal{ID: "viewer-a", TenantID: "tenant-a", Role: string(authz.Viewer), Kind: "api_key", Scopes: authz.DefaultScopeNames(authz.Viewer)}}, campaign: campaign, bench: benchmarks}
		handler := (API{Store: store, Authenticator: store, PassportPrivateKey: key, ManagedDeployments: managedbilling.DeploymentPolicy{Enabled: managed}}).Handler()
		return func(path string) *httptest.ResponseRecorder {
			request := httptest.NewRequest(http.MethodGet, path, nil)
			request.Header.Set("Authorization", "Bearer viewer-token")
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusOK {
				t.Fatalf("%s: status=%d body=%s", path, response.Code, response.Body.String())
			}
			return response
		}
	}
	const runReport, proof = "/api/v1/optimization/campaigns/campaign-1/report", "/api/v1/optimization/proof-report?campaigns=campaign-1"
	if body := serve(false)(runReport).Body.String(); !strings.Contains(body, source) || !strings.Contains(body, `"hourly_usd_per_replica":0.83`) {
		t.Fatalf("a self-hosted control plane did not state the recorded price: %s", body)
	}

	get := serve(true)
	trusted := key.Public().(ed25519.PublicKey)
	served := get(runReport).Body.Bytes()
	if strings.Contains(string(served), source) || strings.Contains(string(served), "0.83") {
		t.Fatalf("the run report states the price: %s", served)
	}
	var document struct {
		Report map[string]any `json:"report"`
	}
	if err = json.Unmarshal(served, &document); err != nil {
		t.Fatal(err)
	}
	assertMatchesDocumentedSchema(t, "OptimizationCampaignReport", document.Report)
	if winner := document.Report["appendix"].(map[string]any)["winner"].(map[string]any); winner["price_withheld"] != optimizationreport.PriceWithheldInferCraneRate || winner["hourly_usd_per_replica"] != nil {
		t.Fatalf("winner = %v", winner)
	}
	if verified, err := optimizationreport.Verify(served, trusted); err != nil || !verified.Pinned {
		t.Fatalf("the served run report does not verify: %+v %v", verified, err)
	}

	served = get(proof).Body.Bytes()
	if strings.Contains(string(served), source) || strings.Contains(string(served), "0.83") {
		t.Fatalf("the Proof Report states the price: %s", served)
	}
	var envelope map[string]any
	if err = json.Unmarshal(served, &envelope); err != nil {
		t.Fatal(err)
	}
	assertMatchesDocumentedSchema(t, "ProofReport", envelope["report"].(map[string]any))
	if verified, err := proofreport.Verify(served, trusted); err != nil || !verified.Pinned {
		t.Fatalf("the served Proof Report does not verify: %+v %v", verified, err)
	}
	for _, format := range []string{"markdown", "html"} {
		if body := get(proof + "&format=" + format).Body.String(); strings.Contains(body, "0.83") || strings.Contains(body, "api.runpod.io") {
			t.Fatalf("the %s rendering states the price", format)
		}
	}
}
