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
)

// hostedInspectionStore has no request log row for any request and one
// hosted Model API call, req_hosted.
type hostedInspectionStore struct {
	*fakeStore
	hostedTenant string
}

func (s *hostedInspectionStore) RequestInspectionForTenant(context.Context, string, string) (domain.RequestInspection, error) {
	return domain.RequestInspection{}, domain.ErrNotFound
}

func (s *hostedInspectionStore) DiagnoseEndpoint(context.Context, string, string, time.Duration) ([]domain.DiagnosticFinding, error) {
	return nil, nil
}

func (s *hostedInspectionStore) HostedModelAPIRequestForTenant(_ context.Context, tenant, requestID string) (domain.HostedModelAPIRequest, error) {
	s.hostedTenant = tenant
	if requestID != "req_hosted" {
		return domain.HostedModelAPIRequest{}, domain.ErrNotFound
	}
	input, output, charged := 18, 100, int64(53)
	sent := time.Date(2026, 11, 30, 3, 30, 25, 0, time.UTC)
	return domain.HostedModelAPIRequest{RequestID: requestID, Model: "glm-5.3-flash", State: "settled", InputTokens: &input, OutputTokens: &output, ChargedMicrousd: &charged, ReservedAt: sent, UpdatedAt: sent, TransmittedAt: &sent}, nil
}

func inspectRequest(t *testing.T, apiStore Store, id string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, "/api/v1/requests/"+id, nil)
	request.Header.Set("Authorization", "Bearer secret")
	response := httptest.NewRecorder()
	(API{Store: apiStore, APIKey: "secret"}).Handler().ServeHTTP(response, request)
	return response
}

func TestRequestInspectionFindsAHostedModelAPICall(t *testing.T) {
	apiStore := &hostedInspectionStore{fakeStore: &fakeStore{}}
	response := inspectRequest(t, apiStore, "req_hosted")
	if response.Code != http.StatusOK {
		t.Fatalf("response=%d %s", response.Code, response.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["kind"] != "hosted_model_api" || body["model"] != "glm-5.3-flash" || body["billing_state"] != "settled" || body["charged_microusd"] != float64(53) || body["request_log"] != "not_recorded" || body["content_recorded"] != false {
		t.Fatalf("body=%s", response.Body.String())
	}
	if strings.Contains(response.Body.String(), "supplier_model") || strings.Contains(response.Body.String(), "offer") {
		t.Fatalf("hosted inspection exposed supplier routing: %s", response.Body.String())
	}
	if apiStore.hostedTenant == "" {
		t.Fatalf("hosted lookup tenant=%q", apiStore.hostedTenant)
	}
	missing := inspectRequest(t, apiStore, "req_unknown")
	if missing.Code != http.StatusNotFound || !strings.Contains(missing.Body.String(), "hosted Model API calls") {
		t.Fatalf("missing=%d %s", missing.Code, missing.Body.String())
	}
}
