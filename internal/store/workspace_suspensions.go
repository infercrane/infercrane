package store

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/infercrane/infercrane/internal/domain"
)

// SuspendWorkspace records that tenant is suspended. Suspending a suspended
// workspace keeps the first record and reports created=false.
func (s *Store) SuspendWorkspace(ctx context.Context, tenant, reason, actor string, at time.Time) (domain.WorkspaceSuspension, bool, error) {
	tenant, reason, actor = strings.TrimSpace(tenant), strings.TrimSpace(reason), strings.TrimSpace(actor)
	if tenant == "" || reason == "" || len(reason) > 400 || actor == "" || at.IsZero() {
		return domain.WorkspaceSuspension{}, false, errors.New("workspace, a reason of at most 400 characters, actor, and time are required")
	}
	var exists bool
	if err := s.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tenants WHERE id=?)`, tenant).Scan(&exists); err != nil {
		return domain.WorkspaceSuspension{}, false, err
	}
	if !exists {
		return domain.WorkspaceSuspension{}, false, ErrNotFound
	}
	result, err := s.ExecContext(ctx, `INSERT INTO workspace_suspensions(tenant_id,reason,suspended_by,suspended_at) VALUES(?,?,?,?) ON CONFLICT(tenant_id) DO NOTHING`, tenant, reason, actor, at.UTC())
	if err != nil {
		return domain.WorkspaceSuspension{}, false, err
	}
	created, _ := result.RowsAffected()
	suspension, err := s.workspaceSuspension(ctx, tenant)
	return suspension, created == 1, err
}

// LiftWorkspaceSuspension removes the suspension and reports whether one
// existed.
func (s *Store) LiftWorkspaceSuspension(ctx context.Context, tenant string) (bool, error) {
	result, err := s.ExecContext(ctx, `DELETE FROM workspace_suspensions WHERE tenant_id=?`, strings.TrimSpace(tenant))
	if err != nil {
		return false, err
	}
	removed, _ := result.RowsAffected()
	return removed == 1, nil
}

// WorkspaceSuspensions lists every suspended workspace, newest first.
func (s *Store) WorkspaceSuspensions(ctx context.Context) ([]domain.WorkspaceSuspension, error) {
	rows, err := s.QueryContext(ctx, `SELECT tenant_id,reason,suspended_by,suspended_at FROM workspace_suspensions ORDER BY suspended_at DESC,tenant_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.WorkspaceSuspension, 0)
	for rows.Next() {
		var item domain.WorkspaceSuspension
		if err = rows.Scan(&item.TenantID, &item.Reason, &item.SuspendedBy, &item.SuspendedAt); err != nil {
			return nil, err
		}
		item.SuspendedAt = item.SuspendedAt.UTC()
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *Store) workspaceSuspension(ctx context.Context, tenant string) (domain.WorkspaceSuspension, error) {
	var item domain.WorkspaceSuspension
	err := s.QueryRowContext(ctx, `SELECT tenant_id,reason,suspended_by,suspended_at FROM workspace_suspensions WHERE tenant_id=?`, tenant).Scan(&item.TenantID, &item.Reason, &item.SuspendedBy, &item.SuspendedAt)
	item.SuspendedAt = item.SuspendedAt.UTC()
	return item, err
}
