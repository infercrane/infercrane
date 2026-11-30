package controlapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/infercrane/infercrane/internal/doctor"
	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/secrets"
)

// A workspace on a shared control plane must not be able to name the control
// plane's own environment, which holds the operator's keys.
func TestSecretAPIRefusesEnvironmentReferencesFromOtherWorkspaces(t *testing.T) {
	policy := secrets.Environment{Tenants: secrets.NewTenantPolicy(secrets.BootstrapTenant)}
	store := &fakeStore{principal: domain.Principal{ID: "signed-up-admin", TenantID: "signed-up", Name: "admin", Role: "admin", Scopes: []string{"manage_secrets"}}}
	body := `{"name":"stolen","resolver":"env","reference":"INFERCRANE_API_KEY"}`

	request := httptest.NewRequest(http.MethodPost, "/api/v1/secrets", strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer workspace")
	response := httptest.NewRecorder()
	(API{Store: store, Authenticator: store, Secrets: policy}).Handler().ServeHTTP(response, request)
	if response.Code != http.StatusForbidden || !strings.Contains(response.Body.String(), "env_secret_reference_not_allowed") {
		t.Fatalf("workspace reference to the control plane's environment was not refused: %d %s", response.Code, response.Body.String())
	}

	// The operator's own key belongs to the bootstrap workspace and keeps working.
	request = httptest.NewRequest(http.MethodPost, "/api/v1/secrets", strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer secret")
	response = httptest.NewRecorder()
	(API{Store: &fakeStore{}, APIKey: "secret", Secrets: policy}).Handler().ServeHTTP(response, request)
	if response.Code != http.StatusCreated {
		t.Fatalf("operator reference refused: %d %s", response.Code, response.Body.String())
	}
}

// Control-plane diagnostics describe the server (database, binary paths, the
// operator's provider credentials). Only the operator's workspaces get them.
func TestDoctorDiagnosticsAnswerOnlyTheOperatorsWorkspaces(t *testing.T) {
	diagnostics := func(context.Context, bool, bool, bool, bool, bool, string) doctor.Report {
		return doctor.Report{Ready: true, Checks: []doctor.Check{{Name: "vLLM Router", Status: doctor.Pass, Message: "Router binary found at /usr/local/bin/vllm-router"}}}
	}
	policy := secrets.Environment{Tenants: secrets.NewTenantPolicy(secrets.BootstrapTenant, "operator-workspace")}
	cases := []struct {
		name      string
		principal domain.Principal
		want      int
	}{
		{"signed-up workspace", domain.Principal{ID: "member", TenantID: "hosted-1b5e", Name: "member", Role: "admin"}, http.StatusForbidden},
		{"operator workspace", domain.Principal{ID: "founder", TenantID: "operator-workspace", Name: "founder", Role: "viewer"}, http.StatusOK},
		{"bootstrap workspace member", domain.Principal{ID: "ops", TenantID: secrets.BootstrapTenant, Name: "ops", Role: "viewer"}, http.StatusOK},
	}
	for _, tc := range cases {
		store := &fakeStore{principal: tc.principal}
		request := httptest.NewRequest(http.MethodGet, "/api/v1/doctor", nil)
		request.Header.Set("Authorization", "Bearer workspace")
		response := httptest.NewRecorder()
		(API{Store: store, Authenticator: store, Secrets: policy, Diagnostics: diagnostics}).Handler().ServeHTTP(response, request)
		if response.Code != tc.want {
			t.Fatalf("%s: status=%d %s", tc.name, response.Code, response.Body.String())
		}
		leaked := strings.Contains(response.Body.String(), "/usr/local/bin")
		if tc.want == http.StatusForbidden && (leaked || !strings.Contains(response.Body.String(), "diagnostics_operator_only")) {
			t.Fatalf("%s: body=%s", tc.name, response.Body.String())
		}
	}

	// Without a tenant policy only the bootstrap key's workspace qualifies.
	store := &fakeStore{principal: domain.Principal{ID: "member", TenantID: "hosted-1b5e", Name: "member", Role: "admin"}}
	request := httptest.NewRequest(http.MethodGet, "/api/v1/doctor", nil)
	request.Header.Set("Authorization", "Bearer workspace")
	response := httptest.NewRecorder()
	(API{Store: store, Authenticator: store, Diagnostics: diagnostics}).Handler().ServeHTTP(response, request)
	if response.Code != http.StatusForbidden {
		t.Fatalf("no policy: status=%d", response.Code)
	}
}
