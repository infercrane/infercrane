package controlapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/integration"
	"github.com/infercrane/infercrane/internal/managedbilling"
	"github.com/infercrane/infercrane/internal/passport"
	"github.com/infercrane/infercrane/internal/pricewithheld"
)

// The tenant's own prices in these tests, which every reader keeps.
const (
	tenantConnectionRate = "3301.7129"
	tenantRecordedRate   = "4409.6113"
)

// pricedBenchmarks are three measured setups of one model: one quoted from the
// operator's catalog, one through the tenant's own connection, and one priced
// by cost evidence the tenant recorded. The observation times are the real
// clock's, since the handlers that read them check their age against it and
// take no clock of their own; the prices are ones no timestamp, digest or
// signature can hold by chance.
func pricedBenchmarks(model string) []domain.BenchmarkResult {
	observed := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano)
	cost := func(hourly, source, origin, class string) string {
		encoded, _ := json.Marshal(map[string]any{"available": true, "hourly": hourly, "currency": "USD", "billing_unit": "hour", "source": source, "evidence_class": class, pricewithheld.OriginKey: origin, "observed_at": observed})
		return strings.Replace(string(encoded), `"`+hourly+`"`, hourly, 1)
	}
	tps, ttft := 1300.0, 180.0
	row := func(id, costJSON string) domain.BenchmarkResult {
		return domain.BenchmarkResult{ID: id, DeploymentName: "prod", RevisionID: "rev-1", ModelIdentity: model, Runtime: "vllm", RuntimeVersion: "0.34.0", Provider: "runpod", GPU: "L4", GPUCount: new(int),
			RuntimeConfigJSON: `{}`, WorkloadJSON: `{"profile":"chat"}`, RequestCount: 100, Succeeded: 100, OutputTokenThroughput: &tps, TTFTP95MS: &ttft, CostMetadataJSON: costJSON, CreatedAt: time.Now().UTC()}
	}
	return []domain.BenchmarkResult{
		row("bench-operator", cost(operatorRate, "https://api.runpod.io/graphql#gpuTypes.lowestPrice.secureCloud", pricewithheld.OriginOperator, "provider_reported")),
		row("bench-connection", cost(tenantConnectionRate, "runpod-account/your-key", pricewithheld.OriginTenantConnection, "provider_reported")),
		row("bench-recorded", cost(tenantRecordedRate, "your-invoice/2026-11", pricewithheld.OriginTenantRecorded, "measured")),
	}
}

// On a control plane that sells managed compute, these readers of a benchmark
// withhold the price of InferCrane's compute: the rows, a signed passport and
// its Release Guard evaluation, the Lab, and a FinOps report's fallback price.
// The tenant's own prices stay, and a self-hosted control plane withholds
// nothing.
func TestServedBenchmarksWithholdInferCranesRate(t *testing.T) {
	for _, managed := range []bool{false, true} {
		policy := managedbilling.DeploymentPolicy{Enabled: managed}
		post := func(handler http.Handler, method, path, body string) *httptest.ResponseRecorder {
			request := httptest.NewRequest(method, path, strings.NewReader(body))
			request.Header.Set("Authorization", "Bearer secret")
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			return response
		}
		states := func(documents ...string) bool {
			t.Helper()
			return len(operatorPrice(t, documents...)) != 0
		}

		// The benchmark rows.
		base := &fakeStore{resolved: domain.ResolvedDeployment{Deployment: domain.Deployment{ID: "deployment-1", Name: "prod", ActiveRevisionID: "rev-1"}}, benchmarks: pricedBenchmarks("org/model")}
		rows := post((API{Store: base, APIKey: "secret", ManagedDeployments: policy}).Handler(), http.MethodGet, "/api/v1/deployments/prod/benchmarks", "")
		body := rows.Body.String()
		if rows.Code != http.StatusOK || states(body) != !managed || strings.Contains(body, pricewithheld.Marker) != managed || !strings.Contains(body, tenantConnectionRate) || !strings.Contains(body, tenantRecordedRate) {
			t.Fatalf("managed=%v rows: %d %s", managed, rows.Code, body)
		}

		// A passport is signed as issued, without the rate, and verifies.
		_, key, err := passport.GenerateKey()
		if err != nil {
			t.Fatal(err)
		}
		const regression = "316676.5%"
		payload := passport.Payload{Schema: "infercrane.inference-passport/v1", Deployment: "prod", RevisionID: "rev-1", RevisionSpec: domain.DeploymentRevisionSpec{Runtime: "vllm"}}
		for _, row := range base.benchmarks {
			payload.Benchmarks = append(payload.Benchmarks, passport.Benchmark{ID: row.ID, Runtime: row.Runtime, CostMetadata: json.RawMessage(row.CostMetadataJSON), CreatedAt: row.CreatedAt})
		}
		payload.GuardEvaluation = &passport.GuardEvidence{ID: "guard-1", Decision: "REJECT", Policy: json.RawMessage(`{}`),
			Metrics: json.RawMessage(`{"active":{"requests":100,"sourced_hourly_cost":2.5,"sourced_hourly_cost_origin":"tenant_recorded"},"candidate":{"requests":100,"sourced_hourly_cost":` + operatorRate + `,"sourced_hourly_cost_origin":"operator_catalog"}}`),
			Reasons: json.RawMessage(`[{"code":"cost_regression","metric":"sourced_hourly_cost","active":2.5,"candidate":` + operatorRate + `,"limit":10,"message":"Candidate sourced cost regression ` + regression + ` exceeds policy"}]`)}
		passports := &fakePassportStore{fakeStore: base, payload: payload}
		issued := post((API{Store: passports, APIKey: "secret", PassportPrivateKey: key, ManagedDeployments: policy}).Handler(), http.MethodPost, "/api/v1/deployments/prod/passports", `{"revision_id":"rev-1"}`)
		if issued.Code != http.StatusCreated || len(passports.passports) != 1 {
			t.Fatalf("managed=%v passport: %d %s", managed, issued.Code, issued.Body.String())
		}
		signed := passports.passports[0]
		if states(signed.PayloadJSON) != !managed || states(issued.Body.String()) != !managed || strings.Contains(signed.PayloadJSON, regression) != !managed || !strings.Contains(signed.PayloadJSON, `"decision":"REJECT"`) {
			t.Fatalf("managed=%v passport payload: %s", managed, signed.PayloadJSON)
		}
		if err = passport.Verify(passport.Envelope{PayloadJSON: signed.PayloadJSON, Digest: signed.PayloadDigest, Signature: signed.Signature, PublicKey: signed.PublicKey, Algorithm: signed.Algorithm, KeyID: signed.KeyID}); err != nil {
			t.Fatalf("managed=%v passport does not verify: %v", managed, err)
		}

		// The Lab neither states nor ranks on the rate.
		lab := &fakeRecipeLabStore{fakeStore: base}
		evaluated := post((API{Store: lab, APIKey: "secret", ManagedDeployments: policy}).Handler(), http.MethodPost, "/api/v1/lab/evaluations", `{"model_identity":"org/model","objective":"cost-efficiency"}`)
		if evaluated.Code != http.StatusCreated || states(evaluated.Body.String()) != !managed || states(lab.lab.ResultsJSON) != !managed {
			t.Fatalf("managed=%v lab: %d %s", managed, evaluated.Code, evaluated.Body.String())
		}

		// FinOps falls back to a benchmark price only when it is the customer's.
		finops := &fakeOptimizationStore{fakeStore: &fakeStore{resolved: base.resolved, benchmarks: pricedBenchmarks("org/model")[:1]}}
		reported := post((API{Store: finops, APIKey: "secret", ManagedDeployments: policy}).Handler(), http.MethodPost, "/api/v1/deployments/prod/finops/reports", `{"window_seconds":3600}`)
		if reported.Code != http.StatusCreated || states(finops.report.EvidenceJSON) != !managed || (finops.report.Status == "unavailable") != managed {
			t.Fatalf("managed=%v finops: %d report=%#v", managed, reported.Code, finops.report)
		}
	}
}

// A recommendation on a control plane that sells managed compute neither
// states InferCrane's rate nor checks the customer's cost limit with it: the
// limit reads as unchecked, as for any price that is not the customer's.
func TestRecommendationsLeaveInferCranesRateOut(t *testing.T) {
	registry, err := integration.PortableCatalog()
	if err != nil {
		t.Fatal(err)
	}
	maxHourly := 9000.0
	for _, managed := range []bool{false, true} {
		store := recommendationStore(t)
		store.sloPolicy.MaxHourlyCost = &maxHourly
		observed := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano)
		store.benchmarks[0].CostMetadataJSON = `{"available":true,"hourly":` + operatorRate + `,"currency":"USD","source":"https://api.runpod.io/graphql","evidence_class":"provider_reported","observed_at":"` + observed + `","` + pricewithheld.OriginKey + `":"` + pricewithheld.OriginOperator + `"}`
		request := httptest.NewRequest(http.MethodPost, "/api/v1/deployments/qwen/recommendations", strings.NewReader(`{}`))
		request.Header.Set("Authorization", "Bearer secret")
		response := httptest.NewRecorder()
		(API{Store: store, APIKey: "secret", Integrations: registry.Snapshot(), ManagedDeployments: managedbilling.DeploymentPolicy{Enabled: managed}}).Handler().ServeHTTP(response, request)
		body := response.Body.String()
		if response.Code != http.StatusCreated || len(store.recommendations) != 1 {
			t.Fatalf("managed=%v: %d %s", managed, response.Code, body)
		}
		snapshot := store.recommendations[0].InputSnapshotJSON
		inBody, inSnapshot := operatorPrice(t, body), operatorPrice(t, snapshot)
		unchecked := strings.Contains(body, "trustworthy_hourly_cost")
		if (len(inBody) != 0) == managed || (len(inSnapshot) != 0) == managed || unchecked != managed {
			t.Fatalf("managed=%v: the response states the rate at %v, the snapshot at %v, cost limit unchecked %v: %s", managed, inBody, inSnapshot, unchecked, body)
		}
	}
}

// guardEvaluationStore serves recorded Release Guard evaluations.
type guardEvaluationStore struct {
	*fakeStore
	evaluations []domain.ReleaseGuardEvaluation
}

func (s *guardEvaluationStore) ReleaseGuardEvaluations(context.Context, string, string, int) ([]domain.ReleaseGuardEvaluation, error) {
	return s.evaluations, nil
}

// A benchmark's price is also copied into a campaign candidate's measured
// evidence and into the Release Guard's comparison of two revisions. Both
// serve InferCrane's rate only off a managed control plane, and the guard's
// cost percentage leaves with it; the tenant's own price, the measurements
// and the decision always stay.
func TestCopiesOfABenchmarkPriceWithholdInferCranesRate(t *testing.T) {
	evidence := `{"benchmark_id":"bench-operator","ttft_p95_ms":180,"cost":{"available":true,"hourly":` + operatorRate + `,"source":"https://api.runpod.io/graphql","price_origin":"operator_catalog"}}`
	campaign := domain.OptimizationCampaign{ID: "campaign-1", Candidates: []domain.OptimizationCandidateRun{{ID: "candidate-1", DeploymentSpecJSON: `{}`, PredictedEvidenceJSON: `{}`, ActualEvidenceJSON: evidence}}}
	metrics := `{"active":{"requests":100,"sourced_hourly_cost":0.44,"sourced_hourly_cost_origin":"tenant_recorded"},"candidate":{"requests":100,"sourced_hourly_cost":` + operatorRate + `,"sourced_hourly_cost_origin":"operator_catalog"}}`
	const regression = "1799766.8%"
	reasons := `[{"code":"cost_regression","metric":"sourced_hourly_cost","active":0.44,"candidate":` + operatorRate + `,"limit":10,"message":"Candidate sourced cost regression ` + regression + ` exceeds policy"}]`
	for _, managed := range []bool{false, true} {
		policy := managedbilling.DeploymentPolicy{Enabled: managed}
		states := func(body string) bool {
			t.Helper()
			return len(operatorPrice(t, body)) != 0
		}

		served, err := json.Marshal(optimizationCampaignResponse((API{ManagedDeployments: policy}).servedCampaign(campaign), campaignQualityInputs{}))
		if err != nil || states(string(served)) != !managed || !strings.Contains(string(served), `"ttft_p95_ms":180`) || campaign.Candidates[0].ActualEvidenceJSON != evidence {
			t.Fatalf("managed=%v campaign: %v %s", managed, err, served)
		}

		store := &guardEvaluationStore{fakeStore: &fakeStore{resolved: domain.ResolvedDeployment{Deployment: domain.Deployment{ID: "deployment", Name: "qwen"}}}, evaluations: []domain.ReleaseGuardEvaluation{{ID: "guard-1", Decision: "REJECT", MetricsJSON: metrics, ReasonCodesJSON: reasons, PolicyJSON: `{}`}}}
		request := httptest.NewRequest(http.MethodGet, "/api/v1/deployments/qwen", nil)
		request.Header.Set("Authorization", "Bearer secret")
		response := httptest.NewRecorder()
		(API{Store: store, APIKey: "secret", ManagedDeployments: policy}).Handler().ServeHTTP(response, request)
		body := response.Body.String()
		if response.Code != http.StatusOK || states(body) != !managed || !strings.Contains(body, `"sourced_hourly_cost":0.44`) || strings.Contains(body, regression) != !managed || strings.Contains(body, pricewithheld.GuardCostText) != managed || !strings.Contains(body, `"decision":"REJECT"`) || strings.Contains(body, pricewithheld.Marker) != managed {
			t.Fatalf("managed=%v deployment: %d %s", managed, response.Code, body)
		}
	}
}
