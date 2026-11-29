package controlapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/authz"
	"github.com/infercrane/infercrane/internal/changereport"
	"github.com/infercrane/infercrane/internal/domain"
)

// fakeChangeStore adds the change report's window reads to the one run
// fakeReportStore owns: the run changed a minute ago, and one rollout outside
// any run was rejected.
type fakeChangeStore struct {
	*fakeReportStore
	events   []domain.RolloutEvent
	rollouts map[string]domain.RevisionRollout
	windows  [][2]time.Time
}

func (f *fakeChangeStore) OptimizationCampaignUpdatesBetween(_ context.Context, tenant string, since, until time.Time, _ int) ([]domain.OptimizationCampaign, error) {
	f.saw(tenant)
	f.windows = append(f.windows, [2]time.Time{since, until})
	if tenant != f.campaign.TenantID || f.campaign.UpdatedAt.Before(since) || f.campaign.CreatedAt.After(until) {
		return nil, nil
	}
	return []domain.OptimizationCampaign{{ID: f.campaign.ID, UpdatedAt: f.campaign.UpdatedAt}}, nil
}

func (f *fakeChangeStore) OptimizationCampaignsByIDs(_ context.Context, tenant string, ids []string) (map[string]domain.OptimizationCampaign, error) {
	f.saw(tenant)
	out := map[string]domain.OptimizationCampaign{}
	for _, id := range ids {
		if tenant == f.campaign.TenantID && id == f.campaign.ID {
			out[id] = f.campaign
		}
	}
	return out, nil
}

func (f *fakeChangeStore) OptimizationCampaignsOfRevisions(_ context.Context, tenant string, _, _ []string) (map[string]string, error) {
	f.saw(tenant)
	return map[string]string{}, nil
}

func (f *fakeChangeStore) DeploymentEndpoints(_ context.Context, tenant string, _ []string) (map[string][]string, error) {
	f.saw(tenant)
	return map[string][]string{}, nil
}

func (f *fakeChangeStore) RolloutEventsBetween(_ context.Context, tenant string, since, until time.Time, _ int) ([]domain.RolloutEvent, error) {
	f.saw(tenant)
	var out []domain.RolloutEvent
	for _, event := range f.events {
		if tenant == f.campaign.TenantID && !event.CreatedAt.Before(since) && !event.CreatedAt.After(until) {
			out = append(out, event)
		}
	}
	return out, nil
}

func (f *fakeChangeStore) RevisionRollouts(_ context.Context, tenant string, ids []string) (map[string]domain.RevisionRollout, error) {
	f.saw(tenant)
	out := map[string]domain.RevisionRollout{}
	for _, id := range ids {
		if rollout, found := f.rollouts[id]; found && tenant == f.campaign.TenantID {
			out[id] = rollout
		}
	}
	return out, nil
}

func (f *fakeChangeStore) OptimizationActivations(_ context.Context, tenant string, _ []string) ([]domain.Operation, error) {
	f.saw(tenant)
	return nil, nil
}

// The workspace has one endpoint, support-bot.
func (f *fakeChangeStore) ResolveEndpointForTenant(_ context.Context, tenant, name string) (domain.ResolvedEndpoint, error) {
	f.saw(tenant)
	if tenant != f.campaign.TenantID || name != "support-bot" {
		return domain.ResolvedEndpoint{}, domain.ErrNotFound
	}
	return domain.ResolvedEndpoint{}, nil
}

// The change report reads the caller's workspace only, needs only read
// access, matches its documented schema, and never states a price.
func TestChangeReportIsTenantScopedAndDocumented(t *testing.T) {
	campaign, benchmarks := reportCampaign()
	now := time.Now().UTC()
	campaign.CreatedAt, campaign.UpdatedAt = now.Add(-2*time.Hour), now.Add(-time.Minute)
	history, _ := json.Marshal(map[string]string{"qualified": now.Add(-time.Hour).Format(time.RFC3339Nano)})
	campaign.Candidates[1].StateEnteredAtJSON = string(history)
	completed := now.Add(-30 * time.Minute)
	store := &fakeChangeStore{
		fakeReportStore: &fakeReportStore{fakeStore: &fakeStore{principal: domain.Principal{ID: "viewer-a", TenantID: "tenant-a", Role: string(authz.Viewer), Kind: "api_key", Scopes: authz.DefaultScopeNames(authz.Viewer)}}, campaign: campaign, bench: benchmarks},
		events:          []domain.RolloutEvent{{ID: "event-1", DeploymentName: "support-bot", Type: domain.RolloutEventRejected, RevisionID: "rev-8", Reason: "readiness failed", CreatedAt: completed}},
		rollouts: map[string]domain.RevisionRollout{"rev-8": {DeploymentName: "support-bot", Revision: domain.DeploymentRevision{ID: "rev-8", DeploymentID: "deployment-1", Number: 8, Status: "rejected", Reason: "readiness failed", SpecJSON: `{"model":"Qwen/Qwen3-0.6B"}`, CompletedAt: &completed},
			Evaluation: &domain.ReleaseGuardEvaluation{ID: "guard-8", CandidateRevisionID: "rev-8", Decision: "REJECT", MetricsJSON: `{"active":{"sourced_hourly_cost":4.1},"candidate":{"sourced_hourly_cost":6.3}}`,
				ReasonCodesJSON: `[{"code":"cost_regression","metric":"sourced_hourly_cost","active":4.1,"candidate":6.3,"message":"hourly cost rose from $4.10 to $6.30"}]`}}},
	}
	api := API{Store: store, Authenticator: store}
	api.ManagedDeployments.Enabled = true
	handler := api.Handler()
	get := func(path, token string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodGet, path, nil)
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}

	if response := get("/api/v1/changes", ""); response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status=%d", response.Code)
	}
	response := get("/api/v1/changes", "viewer-token")
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("status=%d headers=%v body=%s", response.Code, response.Header(), response.Body.String())
	}
	var document map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &document); err != nil {
		t.Fatal(err)
	}
	assertMatchesDocumentedSchema(t, "ChangeReport", document)
	var report changereport.Report
	if err := json.Unmarshal(response.Body.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if !report.Window.Default || report.Window.Until.Sub(report.Window.Since) != 24*time.Hour || report.StandingAsOf.IsZero() {
		t.Fatalf("window = %+v as of %v", report.Window, report.StandingAsOf)
	}
	// The run starts a new endpoint, so its starting setup is a change too;
	// nothing is recorded about it here, so it reads not known.
	if report.Summary.Tried != 3 || report.Summary.ProvenNotRolledOut != 1 || report.Summary.Refused != 1 || report.Summary.NotKnown != 1 || report.Summary.Kept != 0 {
		t.Fatalf("summary = %+v", report.Summary)
	}
	byID := map[string]changereport.Change{}
	for _, change := range report.Changes {
		byID[change.ID] = change
	}
	// The run measured on a simulated CPU: its number carries that with it.
	setup := byID["run:campaign-1/winner"]
	if setup.ID != "run:campaign-1/winner" || setup.Outcome != changereport.OutcomeProvenNotRolledOut || setup.Standing != changereport.StandingWaiting || setup.Measured == nil || !setup.Measured.StandIn || setup.Measured.ChangePercent == nil {
		t.Fatalf("setup = %+v measured = %+v", setup, setup.Measured)
	}
	// A managed control plane never states the price a Release Guard reason
	// holds.
	for _, leak := range []string{"6.3", "4.1", "$"} {
		if strings.Contains(response.Body.String(), leak) {
			t.Fatalf("the report leaked %q: %s", leak, response.Body.String())
		}
	}
	if rollout := byID["rollout:support-bot/rev-8"]; rollout.ID != "rollout:support-bot/rev-8" || rollout.Outcome != changereport.OutcomeRefused {
		t.Fatalf("rollout = %+v", rollout)
	}

	for path, status := range map[string]int{
		"/api/v1/changes?since=7d": http.StatusOK,
		"/api/v1/changes?since=2026-11-01T00:00:00Z&until=2026-11-02T00:00:00Z": http.StatusOK,
		"/api/v1/changes?endpoint=support-bot":                                  http.StatusOK,
		"/api/v1/changes?since=yesterday":                                       http.StatusBadRequest,
		"/api/v1/changes?until=tomorrow":                                        http.StatusBadRequest,
		"/api/v1/changes?since=40d":                                             http.StatusBadRequest,
		"/api/v1/changes?since=2026-11-02T00:00:00Z&until=2026-11-01T00:00:00Z": http.StatusBadRequest,
		"/api/v1/changes?endpoint=a%2Fb":                                        http.StatusBadRequest,
		"/api/v1/changes?endpoint=suport-bot":                                   http.StatusNotFound,
	} {
		if response := get(path, "viewer-token"); response.Code != status {
			t.Errorf("%s: status=%d want %d body=%s", path, response.Code, status, response.Body.String())
		}
	}
	// A past window that holds nothing is an empty report, not an error.
	response = get("/api/v1/changes?since=2026-11-01T00:00:00Z&until=2026-11-02T00:00:00Z", "viewer-token")
	if !strings.Contains(response.Body.String(), `"changes":[]`) || !strings.Contains(response.Body.String(), `"headline":"No change was tried in this window."`) {
		t.Fatalf("empty window: %s", response.Body.String())
	}
	// Narrowed to one endpoint, only its changes are returned.
	_ = json.Unmarshal(get("/api/v1/changes?endpoint=support-bot", "viewer-token").Body.Bytes(), &report)
	if len(report.Changes) != 1 || report.Changes[0].Endpoint != "support-bot" {
		t.Fatalf("narrowed = %+v", report.Changes)
	}

	// Another workspace reads none of it, and the store is never asked for
	// any tenant but the caller's.
	store.principal.TenantID = "tenant-b"
	_ = json.Unmarshal(get("/api/v1/changes", "viewer-token").Body.Bytes(), &report)
	if report.Summary.Tried != 0 || len(report.Changes) != 0 {
		t.Fatalf("another workspace read %+v", report.Changes)
	}
	for _, tenant := range store.tenants {
		if tenant != "tenant-a" && tenant != "tenant-b" {
			t.Fatalf("store was asked for tenant %q", tenant)
		}
	}
}
