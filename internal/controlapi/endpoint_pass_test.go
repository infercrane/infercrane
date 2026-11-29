package controlapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/infercrane/infercrane/internal/domain"
)

// fakeEndpointPassStore answers whether the PASS a plan cites still holds.
type fakeEndpointPassStore struct {
	*fakeEndpointStore
	by    *domain.MigrationQualityVerdict
	err   error
	asked []string
}

func (f *fakeEndpointPassStore) MigrationPassSupersededBy(_ context.Context, tenant, verdictID string) (*domain.MigrationQualityVerdict, error) {
	f.asked = append(f.asked, tenant+"/"+verdictID)
	return f.by, f.err
}

func readEndpoint(t *testing.T, store Store) map[string]any {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, "/api/v1/endpoints/coder-production", nil)
	request.Header.Set("Authorization", "Bearer secret")
	response := httptest.NewRecorder()
	(API{Store: store, APIKey: "secret"}).Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("response=%d %s", response.Code, response.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return body
}

// The endpoint read says whether the PASS its active plan serves on still
// holds: the verdict that superseded it, or that its verdicts could not be
// read. A plan that cites no verdict gets neither field.
func TestEndpointReadSaysWhetherTheActivePlansPassHolds(t *testing.T) {
	block := &domain.MigrationQualityVerdict{ID: "verdict-block", Verdict: "BLOCK", Code: "quality_drop_exceeds_margin"}
	canary := domain.ServingPlan{ID: "plan-canary", RoutingPolicy: "weighted", MigrationVerdictID: "verdict-pass"}
	for name, test := range map[string]struct {
		plan       domain.ServingPlan
		by         *domain.MigrationQualityVerdict
		err        error
		read       any
		superseded any
		asked      bool
	}{
		"no migration":         {plan: domain.ServingPlan{ID: "plan-single", RoutingPolicy: "single"}, read: nil, superseded: nil},
		"the PASS holds":       {plan: canary, read: true, superseded: nil, asked: true},
		"a later BLOCK":        {plan: canary, by: block, read: true, superseded: map[string]any{"verdict_id": "verdict-block", "verdict": "BLOCK", "code": "quality_drop_exceeds_margin"}, asked: true},
		"verdicts not read":    {plan: canary, err: errors.New("database unavailable"), read: false, superseded: nil, asked: true},
		"the PASS not found":   {plan: canary, err: domain.ErrNotFound, read: false, superseded: nil, asked: true},
		"a later BLOCK unread": {plan: canary, by: block, err: errors.New("database unavailable"), read: false, superseded: nil, asked: true},
	} {
		t.Run(name, func(t *testing.T) {
			store := &fakeEndpointPassStore{fakeEndpointStore: &fakeEndpointStore{fakeStore: &fakeStore{}, resolvedEndpoint: domain.ResolvedEndpoint{Endpoint: domain.Endpoint{ID: "endpoint", TenantID: "global", Name: "coder-production"}, ActivePlan: test.plan}}, by: test.by, err: test.err}
			body := readEndpoint(t, store)
			if got := body["active_plan_pass_read"]; got != test.read {
				t.Fatalf("active_plan_pass_read=%v, want %v: %v", got, test.read, body)
			}
			got, present := body["active_plan_pass_superseded_by"]
			if test.superseded == nil && present {
				t.Fatalf("superseded_by on a PASS that holds or was not read: %v", got)
			}
			if test.superseded != nil {
				encoded, _ := json.Marshal(got)
				want, _ := json.Marshal(test.superseded)
				if string(encoded) != string(want) {
					t.Fatalf("superseded_by=%s, want %s", encoded, want)
				}
			}
			if test.asked != (len(store.asked) == 1) || (test.asked && store.asked[0] != "global/verdict-pass") {
				t.Fatalf("asked=%v", store.asked)
			}
		})
	}
}

// A store that cannot read the verdicts never lets the PASS read as holding.
func TestEndpointReadWithoutVerdictsSaysThePassWasNotRead(t *testing.T) {
	store := &fakeEndpointStore{fakeStore: &fakeStore{}, resolvedEndpoint: domain.ResolvedEndpoint{Endpoint: domain.Endpoint{ID: "endpoint", TenantID: "global", Name: "coder-production"}, ActivePlan: domain.ServingPlan{ID: "plan-primary", RoutingPolicy: "primary-fallback", MigrationVerdictID: "verdict-pass"}}}
	body := readEndpoint(t, store)
	if body["active_plan_pass_read"] != false {
		t.Fatalf("active_plan_pass_read=%v", body["active_plan_pass_read"])
	}
	if _, present := body["active_plan_pass_superseded_by"]; present {
		t.Fatalf("superseded_by without verdicts: %v", body)
	}
}
