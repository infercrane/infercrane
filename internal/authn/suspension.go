package authn

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/infercrane/infercrane/internal/domain"
)

// SuspensionSource lists suspended workspaces.
type SuspensionSource interface {
	WorkspaceSuspensions(context.Context) ([]domain.WorkspaceSuspension, error)
}

// Suspensions is an in-memory snapshot of suspended workspaces, so request
// paths can refuse them without reading the database.
type Suspensions struct {
	Source   SuspensionSource
	Interval time.Duration
	snapshot atomic.Pointer[map[string]struct{}]
}

func (s *Suspensions) Refresh(ctx context.Context) error {
	if s == nil || s.Source == nil {
		return errors.New("suspension source is required")
	}
	items, err := s.Source.WorkspaceSuspensions(ctx)
	if err != nil {
		return err
	}
	next := make(map[string]struct{}, len(items))
	for _, item := range items {
		next[item.TenantID] = struct{}{}
	}
	s.snapshot.Store(&next)
	return nil
}

// Suspended reports whether tenant is suspended in the latest snapshot.
func (s *Suspensions) Suspended(tenant string) bool {
	if s == nil {
		return false
	}
	current := s.snapshot.Load()
	if current == nil {
		return false
	}
	_, found := (*current)[tenant]
	return found
}

// Run refreshes the snapshot until ctx ends. A failed refresh keeps the
// previous snapshot.
func (s *Suspensions) Run(ctx context.Context) {
	interval := s.Interval
	if interval <= 0 {
		interval = 5 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	failing := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			err := s.Refresh(ctx)
			if err != nil && !failing && ctx.Err() == nil {
				slog.Default().Error("workspace suspensions could not be refreshed; keeping the last snapshot", "error", err)
			} else if err == nil && failing {
				slog.Default().Info("workspace suspensions refreshed again")
			}
			failing = err != nil
		}
	}
}

// SuspensionGuard refuses principals of suspended workspaces with
// domain.ErrWorkspaceSuspended.
type SuspensionGuard struct {
	Next        PrincipalAuthenticator
	Suspensions *Suspensions
}

func (g SuspensionGuard) AuthenticatePrincipal(ctx context.Context, token string) (domain.Principal, error) {
	if g.Next == nil {
		return domain.Principal{}, domain.ErrNotFound
	}
	principal, err := g.Next.AuthenticatePrincipal(ctx, token)
	if err != nil {
		return principal, err
	}
	if g.Suspensions.Suspended(principal.TenantID) {
		return domain.Principal{}, domain.ErrWorkspaceSuspended
	}
	return principal, nil
}
