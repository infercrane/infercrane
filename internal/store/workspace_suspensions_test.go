package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestWorkspaceSuspensionsAreDurableAndIdempotent(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	if err := s.CreateTenant(ctx, "abuser", "abuser"); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	item, created, err := s.SuspendWorkspace(ctx, "abuser", "card testing", "bootstrap", at)
	if err != nil || !created || item.Reason != "card testing" || !item.SuspendedAt.Equal(at) {
		t.Fatalf("item=%+v created=%t err=%v", item, created, err)
	}
	item, created, err = s.SuspendWorkspace(ctx, "abuser", "again", "bootstrap", at.Add(time.Hour))
	if err != nil || created || item.Reason != "card testing" {
		t.Fatalf("repeat item=%+v created=%t err=%v", item, created, err)
	}
	if _, _, err = s.SuspendWorkspace(ctx, "missing", "x", "bootstrap", at); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown workspace err=%v", err)
	}
	if _, _, err = s.SuspendWorkspace(ctx, "abuser", "", "bootstrap", at); err == nil {
		t.Fatal("suspension without a reason was stored")
	}
	items, err := s.WorkspaceSuspensions(ctx)
	if err != nil || len(items) != 1 || items[0].TenantID != "abuser" {
		t.Fatalf("items=%+v err=%v", items, err)
	}
	if removed, liftErr := s.LiftWorkspaceSuspension(ctx, "abuser"); liftErr != nil || !removed {
		t.Fatalf("lift removed=%t err=%v", removed, liftErr)
	}
	if removed, liftErr := s.LiftWorkspaceSuspension(ctx, "abuser"); liftErr != nil || removed {
		t.Fatalf("second lift removed=%t err=%v", removed, liftErr)
	}
	if items, err = s.WorkspaceSuspensions(ctx); err != nil || len(items) != 0 {
		t.Fatalf("items after lift=%+v err=%v", items, err)
	}
}
