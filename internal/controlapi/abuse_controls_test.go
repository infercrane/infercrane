package controlapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/domain"
)

type fakeSuspensionStore struct {
	*fakeStore
	mu          sync.Mutex
	suspensions map[string]domain.WorkspaceSuspension
}

func (f *fakeSuspensionStore) SuspendWorkspace(_ context.Context, tenant, reason, actor string, at time.Time) (domain.WorkspaceSuspension, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if tenant == "missing" {
		return domain.WorkspaceSuspension{}, false, domain.ErrNotFound
	}
	if existing, found := f.suspensions[tenant]; found {
		return existing, false, nil
	}
	item := domain.WorkspaceSuspension{TenantID: tenant, Reason: reason, SuspendedBy: actor, SuspendedAt: at}
	f.suspensions[tenant] = item
	return item, true, nil
}

func (f *fakeSuspensionStore) LiftWorkspaceSuspension(_ context.Context, tenant string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, found := f.suspensions[tenant]
	delete(f.suspensions, tenant)
	return found, nil
}

func (f *fakeSuspensionStore) WorkspaceSuspensions(context.Context) ([]domain.WorkspaceSuspension, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]domain.WorkspaceSuspension, 0, len(f.suspensions))
	for _, item := range f.suspensions {
		out = append(out, item)
	}
	return out, nil
}

type tokenAuthenticator map[string]domain.Principal

func (t tokenAuthenticator) AuthenticatePrincipal(_ context.Context, token string) (domain.Principal, error) {
	if token == "suspended" {
		return domain.Principal{}, domain.ErrWorkspaceSuspended
	}
	if token == "signup-limited" {
		return domain.Principal{}, domain.ErrRateLimited
	}
	if token == "store-down" {
		return domain.Principal{}, fmt.Errorf("%w: connection refused", domain.ErrIdentityUnavailable)
	}
	if principal, found := t[token]; found {
		return principal, nil
	}
	return domain.Principal{}, domain.ErrNotFound
}

func TestWorkspaceSuspensionIsBootstrapOnlyAuditedAndRefreshed(t *testing.T) {
	store := &fakeSuspensionStore{fakeStore: &fakeStore{}, suspensions: map[string]domain.WorkspaceSuspension{}}
	refreshes := 0
	api := API{Store: store, APIKey: "secret", ModelAPIOperatorTenantID: "operator", SuspensionRefresh: func(context.Context) error { refreshes++; return nil },
		Authenticator: tokenAuthenticator{"admin-key": {ID: "admin", TenantID: "customer", Name: "admin", Role: "admin", Scopes: []string{"read", "write", "admin"}}}}
	handler := api.Handler()
	send := func(method, path, key, body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer "+key)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	if response := send(http.MethodPost, "/api/v1/admin/workspaces/abuser/suspension", "admin-key", `{"reason":"x"}`); response.Code != http.StatusForbidden {
		t.Fatalf("a workspace admin suspended a workspace: %d %s", response.Code, response.Body.String())
	}
	for _, tenant := range []string{"global", "operator"} {
		if response := send(http.MethodPost, "/api/v1/admin/workspaces/"+tenant+"/suspension", "secret", `{"reason":"x"}`); response.Code != http.StatusUnprocessableEntity {
			t.Fatalf("suspending %s: %d", tenant, response.Code)
		}
	}
	if response := send(http.MethodPost, "/api/v1/admin/workspaces/abuser/suspension", "secret", `{}`); response.Code != http.StatusUnprocessableEntity {
		t.Fatalf("suspension without a reason: %d", response.Code)
	}
	if response := send(http.MethodPost, "/api/v1/admin/workspaces/missing/suspension", "secret", `{"reason":"x"}`); response.Code != http.StatusNotFound {
		t.Fatalf("unknown workspace: %d", response.Code)
	}
	response := send(http.MethodPost, "/api/v1/admin/workspaces/abuser/suspension", "secret", `{"reason":"card testing from many keys"}`)
	if response.Code != http.StatusCreated || !strings.Contains(response.Body.String(), `"in_effect":true`) || refreshes != 1 {
		t.Fatalf("suspend: %d %s refreshes=%d", response.Code, response.Body.String(), refreshes)
	}
	if response = send(http.MethodPost, "/api/v1/admin/workspaces/abuser/suspension", "secret", `{"reason":"again"}`); response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "card testing") {
		t.Fatalf("repeat suspend: %d %s", response.Code, response.Body.String())
	}
	if response = send(http.MethodGet, "/api/v1/admin/workspaces/suspensions", "secret", ""); response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"workspace_id":"abuser"`) {
		t.Fatalf("list: %d %s", response.Code, response.Body.String())
	}
	if response = send(http.MethodDelete, "/api/v1/admin/workspaces/abuser/suspension", "secret", `{"reason":"customer explained"}`); response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"lifted":true`) {
		t.Fatalf("lift: %d %s", response.Code, response.Body.String())
	}
	var actions []string
	for _, event := range store.audited {
		if event.TenantID == "abuser" {
			actions = append(actions, event.Action+":"+event.Actor)
		}
	}
	if strings.Join(actions, ",") != "workspace.suspend:bootstrap,workspace.suspend:bootstrap,workspace.suspension_lift:bootstrap" {
		t.Fatalf("audit=%v", actions)
	}
}

func TestControlAPIExplainsSuspensionAndSignupLimit(t *testing.T) {
	handler := (API{Store: &fakeStore{}, Authenticator: tokenAuthenticator{}}).Handler()
	for token, want := range map[string]struct {
		status int
		code   string
	}{
		"suspended":      {http.StatusForbidden, "workspace_suspended"},
		"signup-limited": {http.StatusTooManyRequests, "signup_rate_limited"},
		// A sign-in the store could not check is retried, never read as a refusal.
		"store-down": {http.StatusServiceUnavailable, "identity_unavailable"},
		"unknown":    {http.StatusUnauthorized, "unauthenticated"},
	} {
		request := httptest.NewRequest(http.MethodGet, "/api/v1/deployments", nil)
		request.Header.Set("Authorization", "Bearer "+token)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != want.status || !strings.Contains(response.Body.String(), want.code) {
			t.Fatalf("%s: %d %s", token, response.Code, response.Body.String())
		}
	}
}

func TestStripeWebhookFailuresAreCountedAndLogged(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(previous)
	checkout := &fakeManagedCheckoutProvider{err: errors.New("Stripe Checkout livemode does not match the configured environment")}
	handler := (API{Store: &fakeStore{}, BillingCheckout: checkout}).Handler()
	request := httptest.NewRequest(http.MethodPost, "/api/v1/billing/webhooks/stripe", strings.NewReader(`{"id":"evt_1"}`))
	request.Header.Set("Stripe-Signature", "t=1,v1=sig")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status=%d", response.Code)
	}
	request = httptest.NewRequest(http.MethodPost, "/api/v1/billing/webhooks/stripe", strings.NewReader(`{"id":"evt_2"}`))
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	var metrics bytes.Buffer
	WriteStripeWebhookPrometheus(&metrics)
	if !strings.Contains(metrics.String(), `infercrane_stripe_webhook_failures_total{reason="livemode_mismatch"}`) || !strings.Contains(metrics.String(), `infercrane_stripe_webhook_failures_total{reason="invalid_event"}`) {
		t.Fatalf("metrics=%s", metrics.String())
	}
	if !strings.Contains(logs.String(), "Stripe webhook refused") || !strings.Contains(logs.String(), "reason=livemode_mismatch") || strings.Contains(logs.String(), "t=1,v1=sig") {
		t.Fatalf("logs=%s", logs.String())
	}
}
