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

	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/modelapirouting"
)

type fakeModelAPIHoldStore struct {
	*fakeModelAPIOperatorStore
	holds        []modelapirouting.UsageHold
	listOperator string
	listCutoff   time.Time
	listLimit    int
	resolved     []modelapirouting.HoldResolution
	resolveErr   error
}

func (f *fakeModelAPIHoldStore) OperatorModelAPIUsageHolds(_ context.Context, operator string, cutoff time.Time, limit int) ([]modelapirouting.UsageHold, error) {
	f.listOperator, f.listCutoff, f.listLimit = operator, cutoff, limit
	return f.holds, nil
}

func (f *fakeModelAPIHoldStore) OperatorModelAPIUsageReservation(_ context.Context, operator, id string) (modelapirouting.UsageHold, error) {
	for _, hold := range f.holds {
		if hold.ID == id && hold.OperatorTenantID == operator {
			return hold, nil
		}
	}
	return modelapirouting.UsageHold{}, domain.ErrNotFound
}

func (f *fakeModelAPIHoldStore) ResolveOperatorModelAPIUsageHold(_ context.Context, operator, _ string, id string, decision modelapirouting.HoldResolution) (modelapirouting.Reservation, error) {
	if f.resolveErr != nil {
		return modelapirouting.Reservation{}, f.resolveErr
	}
	f.resolved = append(f.resolved, decision)
	hold, err := f.OperatorModelAPIUsageReservation(context.Background(), operator, id)
	if err != nil {
		return modelapirouting.Reservation{}, err
	}
	row := hold.Reservation
	row.State = map[string]string{modelapirouting.HoldActionRelease: "released", modelapirouting.HoldActionSettle: "settled"}[decision.Action]
	return row, nil
}

func holdFixtureStore() *fakeModelAPIHoldStore {
	september := time.Date(2026, 9, 24, 10, 0, 0, 0, time.UTC)
	return &fakeModelAPIHoldStore{
		fakeModelAPIOperatorStore: &fakeModelAPIOperatorStore{fakeStore: &fakeStore{}},
		holds: []modelapirouting.UsageHold{{Reservation: modelapirouting.Reservation{
			ID: "model_usage_old", RequestID: "req-old", TenantID: "customer-one", OperatorTenantID: "global", ProductID: "glm-5.3",
			Supplier: "zai", State: "pending_reconciliation", ReservedMicrousd: 2_000_000, CreatedAt: september, UpdatedAt: september,
		}}},
	}
}

func holdRequest(t *testing.T, handler http.Handler, method, path, key string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(encoded)
	} else {
		reader = bytes.NewReader(nil)
	}
	request := httptest.NewRequest(method, path, reader)
	request.Header.Set("Authorization", "Bearer "+key)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func TestModelAPIHoldListIsOperatorOnlyAndBounded(t *testing.T) {
	store := holdFixtureStore()
	handler := (API{Store: store, APIKey: "secret", ModelAPIOperatorTenantID: "global"}).Handler()
	started := time.Now().UTC()
	response := holdRequest(t, handler, http.MethodGet, "/api/v1/admin/model-api/usage-reservations?older_than_minutes=60&limit=10", "secret", nil)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if store.listOperator != "global" || store.listLimit != 10 || store.listCutoff.After(started.Add(-59*time.Minute)) || store.listCutoff.Before(started.Add(-61*time.Minute)) {
		t.Fatalf("operator=%q limit=%d cutoff=%s", store.listOperator, store.listLimit, store.listCutoff)
	}
	var listed struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &listed); err != nil || len(listed.Data) != 1 || listed.Data[0]["id"] != "model_usage_old" || listed.Data[0]["customer_tenant_id"] != "customer-one" || listed.Data[0]["reserved_microusd"] != float64(2_000_000) {
		t.Fatalf("listed=%+v err=%v", listed, err)
	}
	for _, query := range []string{"older_than_minutes=-1", "limit=0", "limit=501", "older_than_minutes=x"} {
		if response = holdRequest(t, handler, http.MethodGet, "/api/v1/admin/model-api/usage-reservations?"+query, "secret", nil); response.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s: status=%d", query, response.Code)
		}
	}

	otherOperator := (API{Store: store, APIKey: "secret", ModelAPIOperatorTenantID: "platform-operator"}).Handler()
	if response = holdRequest(t, otherOperator, http.MethodGet, "/api/v1/admin/model-api/usage-reservations", "secret", nil); response.Code != http.StatusForbidden {
		t.Fatalf("a workspace that is not the operator listed holds: status=%d", response.Code)
	}
}

func TestModelAPIHoldResolutionIsValidatedAndAudited(t *testing.T) {
	store := holdFixtureStore()
	handler := (API{Store: store, APIKey: "secret", ModelAPIOperatorTenantID: "global"}).Handler()
	path := "/api/v1/admin/model-api/usage-reservations/model_usage_old/resolution"
	input, output := 10, 2
	for name, body := range map[string]any{
		"no action":            map[string]any{"reason": "x"},
		"no reason":            map[string]any{"action": "release"},
		"long reason":          map[string]any{"action": "release", "reason": strings.Repeat("x", 401)},
		"settle without usage": map[string]any{"action": "settle", "reason": "ledger"},
		"release with usage":   map[string]any{"action": "release", "reason": "x", "input_tokens": input, "output_tokens": output},
		"negative tokens":      map[string]any{"action": "settle", "reason": "x", "input_tokens": -1, "output_tokens": output},
	} {
		if response := holdRequest(t, handler, http.MethodPost, path, "secret", body); response.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s: status=%d body=%s", name, response.Code, response.Body.String())
		}
	}
	if len(store.resolved) != 0 {
		t.Fatalf("invalid requests reached storage: %+v", store.resolved)
	}
	if response := holdRequest(t, handler, http.MethodPost, "/api/v1/admin/model-api/usage-reservations/unknown/resolution", "secret", map[string]any{"action": "release", "reason": "x"}); response.Code != http.StatusNotFound {
		t.Fatalf("unknown hold status=%d", response.Code)
	}

	response := holdRequest(t, handler, http.MethodPost, path, "secret", map[string]any{"action": "release", "reason": "September test hold, no Z.ai charge"})
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"state":"released"`) {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if len(store.resolved) != 1 || store.resolved[0].Reason != "September test hold, no Z.ai charge" {
		t.Fatalf("resolved=%+v", store.resolved)
	}
	audit := store.modelAPIAudit
	if audit.Action != "model_api_usage.hold_release" || audit.TenantID != "customer-one" || audit.ResourceName != "model_usage_old" || audit.Outcome != "accepted" ||
		!strings.Contains(audit.Payload, `"previous_state":"pending_reconciliation"`) || !strings.Contains(audit.Payload, `"reason":"September test hold, no Z.ai charge"`) {
		t.Fatalf("audit=%+v", audit)
	}

	store.resolveErr = fmt.Errorf("%w: the hold was already settled", domain.ErrConflict)
	response = holdRequest(t, handler, http.MethodPost, path, "secret", map[string]any{"action": "release", "reason": "again"})
	if response.Code != http.StatusConflict || store.modelAPIAudit.Outcome != "refused" {
		t.Fatalf("status=%d audit=%+v", response.Code, store.modelAPIAudit)
	}
}
