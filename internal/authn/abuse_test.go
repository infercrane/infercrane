package authn

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/pem"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/domain"
)

type suspensionSource struct {
	items []domain.WorkspaceSuspension
	err   error
}

func (s *suspensionSource) WorkspaceSuspensions(context.Context) ([]domain.WorkspaceSuspension, error) {
	return s.items, s.err
}

type fixedAuthenticator struct {
	principal domain.Principal
	err       error
}

func (f fixedAuthenticator) AuthenticatePrincipal(context.Context, string) (domain.Principal, error) {
	return f.principal, f.err
}

func TestSuspensionGuardRefusesSuspendedWorkspacesFromSnapshot(t *testing.T) {
	source := &suspensionSource{items: []domain.WorkspaceSuspension{{TenantID: "abuser"}}}
	suspensions := &Suspensions{Source: source}
	if suspensions.Suspended("abuser") {
		t.Fatal("suspended before the first snapshot")
	}
	if err := suspensions.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	guard := SuspensionGuard{Next: fixedAuthenticator{principal: domain.Principal{ID: "key", TenantID: "abuser"}}, Suspensions: suspensions}
	if _, err := guard.AuthenticatePrincipal(context.Background(), "token"); !errors.Is(err, domain.ErrWorkspaceSuspended) {
		t.Fatalf("suspended workspace err=%v", err)
	}
	other := SuspensionGuard{Next: fixedAuthenticator{principal: domain.Principal{ID: "key", TenantID: "customer"}}, Suspensions: suspensions}
	if principal, err := other.AuthenticatePrincipal(context.Background(), "token"); err != nil || principal.TenantID != "customer" {
		t.Fatalf("other workspace principal=%+v err=%v", principal, err)
	}
	// A failed refresh keeps the last snapshot rather than unsuspending.
	source.err = errors.New("database unavailable")
	if err := suspensions.Refresh(context.Background()); err == nil || !suspensions.Suspended("abuser") {
		t.Fatalf("refresh err=%v suspended=%t", err, suspensions.Suspended("abuser"))
	}
	source.err, source.items = nil, nil
	if err := suspensions.Refresh(context.Background()); err != nil || suspensions.Suspended("abuser") {
		t.Fatalf("lifted suspension still applies: err=%v", err)
	}
}

func TestChainKeepsDecisiveRefusals(t *testing.T) {
	for _, refusal := range []error{domain.ErrWorkspaceSuspended, domain.ErrRateLimited} {
		chain := Chain{Authenticators: []PrincipalAuthenticator{fixedAuthenticator{err: refusal}, fixedAuthenticator{principal: domain.Principal{ID: "other"}}}}
		if _, err := chain.AuthenticatePrincipal(context.Background(), "token"); !errors.Is(err, refusal) {
			t.Fatalf("chain err=%v, want %v", err, refusal)
		}
	}
	chain := Chain{Authenticators: []PrincipalAuthenticator{fixedAuthenticator{err: domain.ErrNotFound}, fixedAuthenticator{principal: domain.Principal{ID: "second"}}}}
	if principal, err := chain.AuthenticatePrincipal(context.Background(), "token"); err != nil || principal.ID != "second" {
		t.Fatalf("principal=%+v err=%v", principal, err)
	}
}

func TestProvisionLimiterBoundsNewWorkspacesGloballyAndPerUser(t *testing.T) {
	now := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	limiter := &ProvisionLimiter{PerMinute: 2, Burst: 6, PerUserPerHour: 2}
	if !limiter.Allow("user-a", "org-1", now) || !limiter.Allow("user-a", "org-1", now) {
		t.Fatal("repeated first-load attempts for one organization were refused")
	}
	if !limiter.Allow("user-a", "org-2", now) {
		t.Fatal("second organization refused")
	}
	if limiter.Allow("user-a", "org-3", now) {
		t.Fatal("third organization in an hour was allowed for one user")
	}
	// Global burst is six: org-1 and org-2 used two.
	for index, user := range []string{"b", "c", "d", "e"} {
		if !limiter.Allow(user, "org-"+user, now) {
			t.Fatalf("user %d refused within the global burst", index)
		}
	}
	if limiter.Allow("f", "org-f", now) {
		t.Fatal("global burst exceeded")
	}
	if !limiter.Allow("f", "org-f", now.Add(31*time.Second)) {
		t.Fatal("global bucket did not refill")
	}
	if !limiter.Allow("user-a", "org-1", now.Add(5*time.Minute)) {
		t.Fatal("an admitted organization was refused within ten minutes")
	}
}

func TestClerkAuthenticatorRefusesProvisioningOverTheLimit(t *testing.T) {
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	publicPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: mustMarshalPublicKey(t, &privateKey.PublicKey)})
	resolver := &hostedResolver{err: domain.ErrNotFound}
	authenticator, err := NewClerkAuthenticator(ClerkVerifierConfig{JWTKey: string(publicPEM), Issuer: "https://infercrane.clerk.accounts.dev", Audience: "infercrane-control", AuthorizedParties: []string{"https://app.infercrane.ai"}, AutoProvision: true}, resolver, "web_console_access")
	if err != nil {
		t.Fatal(err)
	}
	authenticator.ProvisionLimiter = &ProvisionLimiter{PerMinute: 1, PerUserPerHour: 1}
	token := func(organization string) string {
		return signClerkToken(t, privateKey, map[string]any{
			"iss": "https://infercrane.clerk.accounts.dev", "sub": "user_external", "sid": "sess_external",
			"azp": "https://app.infercrane.ai", "aud": []string{"infercrane-control"}, "v": 2,
			"o":   map[string]any{"id": organization, "rol": "admin"},
			"iat": time.Now().Add(-time.Minute).Unix(), "nbf": time.Now().Add(-time.Minute).Unix(), "exp": time.Now().Add(time.Minute).Unix(),
		})
	}
	if _, err = authenticator.AuthenticatePrincipal(context.Background(), token("org_one")); err != nil || !resolver.provisioned {
		t.Fatalf("first workspace err=%v provisioned=%t", err, resolver.provisioned)
	}
	resolver.provisioned = false
	if _, err = authenticator.AuthenticatePrincipal(context.Background(), token("org_two")); !errors.Is(err, domain.ErrRateLimited) || resolver.provisioned {
		t.Fatalf("second workspace err=%v provisioned=%t", err, resolver.provisioned)
	}
}

func TestProvisionLimiterDefaultsLeaveRoomForALaunchSpike(t *testing.T) {
	now := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	limiter := &ProvisionLimiter{}
	for index := 0; index < DefaultProvisionsBurst; index++ {
		user := "user-" + strconv.Itoa(index)
		if !limiter.Allow(user, "org-"+user, now) {
			t.Fatalf("sign-up %d of a %d burst refused", index+1, DefaultProvisionsBurst)
		}
	}
	if limiter.Allow("one-more", "org-one-more", now) {
		t.Fatal("burst exceeded")
	}
	if !limiter.Allow("one-more", "org-one-more", now.Add(time.Second)) {
		t.Fatal("120 a minute is two a second; one second later a sign-up must pass")
	}
	configured := &ProvisionLimiter{PerMinute: 10}
	for index := 0; index < 25; index++ {
		user := "c-" + strconv.Itoa(index)
		if !configured.Allow(user, "org-"+user, now) {
			t.Fatalf("configured rate 10 should allow a burst of 25, refused at %d", index+1)
		}
	}
	if configured.Allow("c-over", "org-c-over", now) {
		t.Fatal("configured burst exceeded")
	}
}
