package controlapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/authz"
	"github.com/infercrane/infercrane/internal/changereport"
	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/pricewithheld"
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

func (f *fakeChangeStore) OptimizationCampaignActivityBetween(_ context.Context, tenant string, since, until time.Time, _ int) ([]domain.CampaignActivity, int, error) {
	f.saw(tenant)
	f.windows = append(f.windows, [2]time.Time{since, until})
	at := f.campaign.UpdatedAt.Add(-time.Hour)
	if tenant != f.campaign.TenantID || at.Before(since) || at.After(until) {
		return nil, 0, nil
	}
	return []domain.CampaignActivity{{CampaignID: f.campaign.ID, At: at}}, 0, nil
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

// priceForms are every form the fixture's withheld prices, and the percentage
// between them, could take in a response. The prices are figures that cannot
// occur by chance in an identifier, a count or a measured number.
var priceForms = []string{"7919.4137", "7919.41", "7,919", "7919", "6007.2903", "6007.29", "6,007", "6007", "31.83", "$"}

// changeReportTimeFields are the report's RFC 3339 time fields, the only
// leaves a price check skips: a timestamp's digits are not a price.
var changeReportTimeFields = map[string]bool{"since": true, "until": true, "covered_since": true, "standing_as_of": true, "decided_at": true, "proof_decided_at": true, "rolled_out_at": true, "undone_at": true}

// assertNoPrice walks the decoded response and fails on any string or number
// leaf, other than a time field, that holds a withheld price in any form.
func assertNoPrice(t *testing.T, body []byte) {
	t.Helper()
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var document any
	if err := decoder.Decode(&document); err != nil {
		t.Fatal(err)
	}
	leaves := 0
	var walk func(path string, value any)
	walk = func(path string, value any) {
		switch typed := value.(type) {
		case map[string]any:
			for key, child := range typed {
				if changeReportTimeFields[key] {
					if _, isText := child.(string); isText || child == nil {
						continue
					}
				}
				walk(path+"."+key, child)
			}
		case []any:
			for index, child := range typed {
				walk(fmt.Sprintf("%s[%d]", path, index), child)
			}
		case string, json.Number:
			leaves++
			text := fmt.Sprint(typed)
			for _, form := range priceForms {
				if strings.Contains(text, form) {
					t.Fatalf("the report leaked the price as %q at %s: %q", form, path, text)
				}
			}
		}
	}
	walk("$", document)
	if leaves < 20 {
		t.Fatalf("the price check walked only %d leaves", leaves)
	}
}

// The change report reads the caller's workspace only, needs only read
// access, matches its documented schema, and never states a price.
func TestChangeReportIsTenantScopedAndDocumented(t *testing.T) {
	campaign, benchmarks := reportCampaign()
	// A fixed clock: the response is the same on every run.
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
	campaign.CreatedAt, campaign.UpdatedAt = now.Add(-2*time.Hour), now.Add(-time.Minute)
	history, _ := json.Marshal(map[string]string{"qualified": now.Add(-time.Hour).Format(time.RFC3339Nano)})
	campaign.Candidates[1].StateEnteredAtJSON = string(history)
	completed := now.Add(-30 * time.Minute)
	store := &fakeChangeStore{
		fakeReportStore: &fakeReportStore{fakeStore: &fakeStore{principal: domain.Principal{ID: "viewer-a", TenantID: "tenant-a", Role: string(authz.Viewer), Kind: "api_key", Scopes: authz.DefaultScopeNames(authz.Viewer)}}, campaign: campaign, bench: benchmarks},
		events:          []domain.RolloutEvent{{ID: "event-1", DeploymentName: "support-bot", Type: domain.RolloutEventRejected, RevisionID: "rev-8", Reason: "readiness failed", CreatedAt: completed}},
		rollouts: map[string]domain.RevisionRollout{"rev-8": {DeploymentName: "support-bot", Revision: domain.DeploymentRevision{ID: "rev-8", DeploymentID: "deployment-1", Number: 8, Status: "rejected", Reason: "readiness failed", SpecJSON: `{"model":"Qwen/Qwen3-0.6B"}`, CompletedAt: &completed},
			Evaluation: &domain.ReleaseGuardEvaluation{ID: "guard-8", CandidateRevisionID: "rev-8", Decision: "REJECT", MetricsJSON: `{"active":{"sourced_hourly_cost":6007.2903},"candidate":{"sourced_hourly_cost":7919.4137}}`,
				ReasonCodesJSON: `[{"code":"cost_regression","metric":"sourced_hourly_cost","active":6007.2903,"candidate":7919.4137,"message":"hourly cost rose from $6007.29 to $7919.41 (31.83%)"}]`}}},
	}
	api := API{Store: store, Authenticator: store, Now: func() time.Time { return now }}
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
	// holds, in any field and in any of its forms.
	assertNoPrice(t, response.Body.Bytes())
	if !report.StandingAsOf.Equal(now) || !report.Window.Until.Equal(now) {
		t.Fatalf("the report was not read at the API's clock: as of %v, until %v", report.StandingAsOf, report.Window.Until)
	}
	// The cost reason is still there, with its figures withheld.
	if detail := strings.Join(byID["rollout:support-bot/rev-8"].Reason.Detail, " "); !strings.Contains(detail, pricewithheld.GuardCostText) {
		t.Fatalf("the withheld cost reason is missing: %q", detail)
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
