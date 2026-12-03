package authn

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	clerk "github.com/clerk/clerk-sdk-go/v2"
	clerkjwt "github.com/clerk/clerk-sdk-go/v2/jwt"
	"github.com/infercrane/infercrane/internal/domain"
)

type PrincipalAuthenticator interface {
	AuthenticatePrincipal(context.Context, string) (domain.Principal, error)
}

type ExternalPrincipalResolver interface {
	ResolveExternalPrincipal(context.Context, domain.ExternalIdentity, string) (domain.Principal, error)
}

type ExternalPrincipalProvisioner interface {
	ResolveOrProvisionExternalPrincipal(context.Context, domain.ExternalIdentity, string, string) (domain.Principal, error)
}

type Chain struct {
	Authenticators []PrincipalAuthenticator
}

func (c Chain) AuthenticatePrincipal(ctx context.Context, token string) (domain.Principal, error) {
	var unavailable error
	for _, authenticator := range c.Authenticators {
		if authenticator == nil {
			continue
		}
		principal, err := authenticator.AuthenticatePrincipal(ctx, token)
		if err == nil && principal.ID != "" {
			return principal, nil
		}
		// A recognised principal that is refused stays refused; the next
		// authenticator must not answer for the same token instead.
		if errors.Is(err, domain.ErrWorkspaceSuspended) || errors.Is(err, domain.ErrRateLimited) {
			return domain.Principal{}, err
		}
		if unavailable == nil && errors.Is(err, domain.ErrIdentityUnavailable) {
			unavailable = err
		}
	}
	// A check that could not finish is not a refusal: reporting it as one
	// told signed-in members their workspace was not enabled.
	if unavailable != nil {
		return domain.Principal{}, unavailable
	}
	return domain.Principal{}, domain.ErrNotFound
}

// clerkClockLeeway is how long past its expiry, or before its start, a Clerk
// session token is still accepted. It matches the clock skew Clerk's own SDKs
// allow: the console's Clerk middleware accepts a token up to five seconds
// after it expires and forwards it here, and refusing it then sent a
// signed-in member to Access pending.
const clerkClockLeeway = 5 * time.Second

type ClerkVerifierConfig struct {
	JWTKey, Issuer, Audience string
	AuthorizedParties        []string
	AutoProvision            bool
}

type ClerkAuthenticator struct {
	key               *clerk.JSONWebKey
	issuer, audience  string
	authorizedParties []string
	autoProvision     bool
	Resolver          ExternalPrincipalResolver
	Entitlement       string
	// ProvisionLimiter bounds new workspaces created by first sign-ins. Nil
	// means no limit.
	ProvisionLimiter *ProvisionLimiter
	refusals         *refusalLog
}

// refusalLog allows one log line a minute for each reason a hosted sign-in
// is refused, so the reason is on record without a flood of refused tokens
// filling the log. Token contents and identities are never logged.
type refusalLog struct {
	mu     sync.Mutex
	logged map[string]time.Time
}

func (l *refusalLog) allow(reason string, now time.Time) bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if last, seen := l.logged[reason]; seen && now.Sub(last) < time.Minute {
		return false
	}
	l.logged[reason] = now
	return true
}

func (a *ClerkAuthenticator) refuse(reason string, err error) (domain.Principal, error) {
	if a.refusals.allow(reason, time.Now()) {
		if errors.Is(err, domain.ErrIdentityUnavailable) {
			// Store errors name no token or identity, and they are what an
			// operator needs to see.
			slog.Default().Warn("hosted sign-in could not be checked", "reason", reason, "error", err)
		} else {
			slog.Default().Info("hosted sign-in not accepted", "reason", reason)
		}
	}
	return domain.Principal{}, err
}

type clerkV2Claims struct {
	Organization struct {
		ID   string `json:"id"`
		Role string `json:"rol"`
	} `json:"o"`
}

func NewClerkAuthenticator(config ClerkVerifierConfig, resolver ExternalPrincipalResolver, entitlement string) (*ClerkAuthenticator, error) {
	if strings.TrimSpace(config.JWTKey) == "" || strings.TrimSpace(config.Issuer) == "" {
		return nil, errors.New("Clerk JWT public key and issuer are required")
	}
	if len(config.AuthorizedParties) == 0 {
		return nil, errors.New("at least one Clerk authorized party is required")
	}
	if resolver == nil || entitlement == "" {
		return nil, errors.New("hosted identity resolver and entitlement are required")
	}
	key, err := clerk.JSONWebKeyFromPEM(config.JWTKey)
	if err != nil {
		return nil, fmt.Errorf("parse Clerk JWT public key: %w", err)
	}
	if config.AutoProvision {
		if _, ok := resolver.(ExternalPrincipalProvisioner); !ok {
			return nil, errors.New("hosted identity resolver does not support automatic provisioning")
		}
	}
	return &ClerkAuthenticator{key: key, issuer: strings.TrimSuffix(config.Issuer, "/"), audience: config.Audience, authorizedParties: append([]string(nil), config.AuthorizedParties...), autoProvision: config.AutoProvision, Resolver: resolver, Entitlement: entitlement, refusals: &refusalLog{logged: map[string]time.Time{}}}, nil
}

func (a *ClerkAuthenticator) AuthenticatePrincipal(ctx context.Context, token string) (domain.Principal, error) {
	if a == nil || a.key == nil || token == "" {
		return domain.Principal{}, domain.ErrNotFound
	}
	claims, err := clerkjwt.Verify(ctx, &clerkjwt.VerifyParams{
		Token:  token,
		JWK:    a.key,
		Leeway: clerkClockLeeway,
		AuthorizedPartyHandler: func(actual string) bool {
			for _, expected := range a.authorizedParties {
				if subtle.ConstantTimeCompare([]byte(actual), []byte(expected)) == 1 {
					return true
				}
			}
			return false
		},
		CustomClaimsConstructor: func(context.Context) any { return &clerkV2Claims{} },
	})
	if err != nil || claims == nil {
		return a.refuse("token_invalid_or_expired", domain.ErrNotFound)
	}
	if strings.TrimSuffix(claims.Issuer, "/") != a.issuer || claims.Subject == "" || claims.SessionID == "" {
		return a.refuse("token_issuer_or_subject", domain.ErrNotFound)
	}
	if a.audience != "" && !containsString(claims.Audience, a.audience) {
		return a.refuse("token_audience", domain.ErrNotFound)
	}
	organizationID := claims.ActiveOrganizationID
	organizationRole := ""
	if organizationID == "" {
		if custom, ok := claims.Custom.(*clerkV2Claims); ok {
			organizationID = custom.Organization.ID
			organizationRole = custom.Organization.Role
		}
	} else if custom, ok := claims.Custom.(*clerkV2Claims); ok {
		organizationRole = custom.Organization.Role
	}
	if organizationID == "" {
		return a.refuse("token_without_organization", domain.ErrNotFound)
	}
	identity := domain.ExternalIdentity{Provider: "clerk", ExternalUserID: claims.Subject, ExternalOrganizationID: organizationID}
	principal, err := a.Resolver.ResolveExternalPrincipal(ctx, identity, a.Entitlement)
	if err == nil {
		return principal, nil
	}
	if !errors.Is(err, domain.ErrNotFound) {
		return a.refuse("identity_lookup_failed", fmt.Errorf("%w: %w", domain.ErrIdentityUnavailable, err))
	}
	if !a.autoProvision {
		return a.refuse("no_membership", err)
	}
	if now := time.Now(); !a.ProvisionLimiter.Allow(claims.Subject, organizationID, now) {
		if a.ProvisionLimiter.shouldLogRefusal(now) {
			slog.Default().Warn("hosted sign-in refused: new workspace limit reached", "external_user", claims.Subject, "external_organization", organizationID)
		}
		return domain.Principal{}, domain.ErrRateLimited
	}
	provisioner := a.Resolver.(ExternalPrincipalProvisioner)
	principal, err = provisioner.ResolveOrProvisionExternalPrincipal(ctx, identity, a.Entitlement, clerkMembershipRole(organizationRole))
	if err != nil && !errors.Is(err, domain.ErrNotFound) && !errors.Is(err, domain.ErrRateLimited) {
		return a.refuse("identity_provisioning_failed", fmt.Errorf("%w: %w", domain.ErrIdentityUnavailable, err))
	}
	return principal, err
}

func clerkMembershipRole(clerkRole string) string {
	clerkRole = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(clerkRole)), "org:")
	if clerkRole == "admin" {
		return "admin"
	}
	return "operator"
}

func containsString(values []string, expected string) bool {
	for _, value := range values {
		if value == expected {
			return true
		}
	}
	return false
}
