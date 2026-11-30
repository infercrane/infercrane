package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/routes"
)

type refusingAuthenticator struct{ err error }

func (f refusingAuthenticator) AuthenticatePrincipal(context.Context, string) (domain.Principal, error) {
	return domain.Principal{}, f.err
}

func TestSuspendedWorkspaceKeysAreRefusedWithACode(t *testing.T) {
	directory := routes.New()
	directory.Put(routes.Snapshot{TenantID: "team", DeploymentID: "d", Alias: "coder", UpstreamModel: "coder", RouterURL: "http://router.invalid"})
	handler := (&Gateway{Routes: directory, Authenticator: refusingAuthenticator{err: domain.ErrWorkspaceSuspended}}).Handler()
	for _, request := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/v1/models", nil),
		httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.3","messages":[]}`)),
	} {
		request.Header.Set("Authorization", "Bearer ic_suspended")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusForbidden || !strings.Contains(response.Body.String(), `"code":"workspace_suspended"`) {
			t.Fatalf("%s %s: %d %s", request.Method, request.URL.Path, response.Code, response.Body.String())
		}
	}
}
