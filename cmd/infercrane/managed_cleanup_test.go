package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/store"
	"github.com/infercrane/infercrane/internal/workflows"
)

// cleanupStore holds one deployment with, optionally, one unfinished
// operation, and answers a delete the way the store's cancel rule does.
type cleanupStore struct {
	mu     sync.Mutex
	open   *domain.Operation
	leased bool
	submit []domain.Operation
	kinds  [][]string
	audits []domain.AuditEvent
	// heldBy: the deletion is refused because this endpoint's migration can
	// still roll back to the deployment.
	heldBy string
}

func (s *cleanupStore) ResolveForTenant(_ context.Context, tenant, name string) (domain.ResolvedDeployment, error) {
	return domain.ResolvedDeployment{Deployment: domain.Deployment{ID: "dep-" + name, TenantID: tenant, Name: name}}, nil
}

func (s *cleanupStore) ActiveOperationForResource(context.Context, string, string, string) (domain.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.open == nil {
		return domain.Operation{}, domain.ErrNotFound
	}
	return *s.open, nil
}

func (s *cleanupStore) SubmitDeploymentDeleteCancelling(_ context.Context, _, _, _ string, operation domain.Operation, cancelKinds []string) (store.DeploymentDeletion, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.submit, s.kinds = append(s.submit, operation), append(s.kinds, cancelKinds)
	if s.heldBy != "" {
		return store.DeploymentDeletion{}, &store.MigrationRollbackTargetError{Deployment: operation.ResourceName, Endpoint: s.heldBy}
	}
	deletion := store.DeploymentDeletion{Operation: operation, Created: true}
	if s.open != nil {
		if s.leased || !slices.Contains(cancelKinds, s.open.Kind) {
			return store.DeploymentDeletion{}, &store.OpenOperationError{ID: s.open.ID, Kind: s.open.Kind, Status: s.open.Status, Running: s.leased}
		}
		cancelled := *s.open
		cancelled.Status = "cancelled"
		deletion.Cancelled, s.open = &cancelled, nil
	}
	return deletion, nil
}

func (s *cleanupStore) Audit(_ context.Context, event domain.AuditEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.audits = append(s.audits, event)
	return nil
}

func (s *cleanupStore) AuditEventRecorded(_ context.Context, tenant, action, resourceType, resourceName, outcome string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, event := range s.audits {
		if event.TenantID == tenant && event.Action == action && event.ResourceType == resourceType && event.ResourceName == resourceName && event.Outcome == outcome {
			return true, nil
		}
	}
	return false, nil
}

type heldNotices struct{ raised []string }

func (n *heldNotices) RaiseDeploymentHeld(_ context.Context, tenant, deploymentID, deployment, endpoint string) (int, error) {
	n.raised = append(n.raised, tenant+"/"+deploymentID+"/"+deployment+"/"+endpoint)
	return 1, nil
}

func runCleanup(t *testing.T, s *cleanupStore) string {
	t.Helper()
	return runCleanupNotifying(t, s, nil, slog.LevelError)
}

func runCleanupNotifying(t *testing.T, s *cleanupStore, held heldDeploymentNotifier, level slog.Level) string {
	t.Helper()
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: level}))
	queueManagedDeploymentCleanup(context.Background(), s, []domain.ManagedSpendReservation{{ID: "res-1", TenantID: "tenant", ResourceName: "qwen"}}, "managed-expiry:", logger, held)
	return logs.String()
}

// A managed deployment past its prepaid time that a migration can still roll
// back to keeps running, and that is never silent: it is logged and audited
// once, and the deployment_held notification is raised (queuing it again is
// a no-op, so it is raised on every pass).
func TestManagedExpiryHeldByAMigrationIsLoggedAuditedAndNotified(t *testing.T) {
	s := &cleanupStore{heldBy: "support-bot"}
	notices := &heldNotices{}
	logs := runCleanupNotifying(t, s, notices, slog.LevelWarn)
	if !strings.Contains(logs, "kept past its prepaid time") || !strings.Contains(logs, "support-bot") {
		t.Fatalf("logs = %q", logs)
	}
	if len(s.audits) != 1 || s.audits[0].Action != heldForMigration || s.audits[0].ResourceName != "qwen" || s.audits[0].Outcome != "held_for_migration:support-bot" || !strings.Contains(s.audits[0].Payload, "finish or roll back") {
		t.Fatalf("audits = %+v", s.audits)
	}
	if len(notices.raised) != 1 || notices.raised[0] != "tenant/dep-qwen/qwen/support-bot" {
		t.Fatalf("raised = %v", notices.raised)
	}
	if logs = runCleanupNotifying(t, s, notices, slog.LevelWarn); logs != "" || len(s.audits) != 1 {
		t.Fatalf("a second pass logged %q or audited again: %+v", logs, s.audits)
	}
	if len(notices.raised) != 2 {
		t.Fatalf("the notification is raised on every pass, queued once by its event ID: %v", notices.raised)
	}
	// Without a notification service it is still logged and audited.
	bare := &cleanupStore{heldBy: "support-bot"}
	if logs = runCleanupNotifying(t, bare, nil, slog.LevelWarn); !strings.Contains(logs, "kept past its prepaid time") || len(bare.audits) != 1 {
		t.Fatalf("without notifications: logs=%q audits=%+v", logs, bare.audits)
	}
}

// A managed deployment whose deploy keeps waiting between attempts is
// cleaned up at expiry: the delete cancels the deploy, audited as operation
// cancel records it, and queues the cleanup.
func TestManagedExpiryCancelsADeployThatNeverFinished(t *testing.T) {
	for _, test := range []struct{ deploy, delete string }{
		{workflows.ConvergeKind, workflows.DeleteKind},
		{workflows.ServerlessConvergeKind, workflows.ServerlessDeleteKind},
	} {
		s := &cleanupStore{open: &domain.Operation{ID: "deploy-1", Kind: test.deploy, Status: "waiting"}}
		if logs := runCleanup(t, s); logs != "" {
			t.Fatalf("%s: logged %q", test.deploy, logs)
		}
		var request workflows.DeleteRequest
		if len(s.submit) != 1 || s.submit[0].Kind != test.delete || s.submit[0].IdempotencyKey != "managed-expiry:res-1" || json.Unmarshal([]byte(s.submit[0].RequestJSON), &request) != nil || request.Actor != managedCleanupActor || request.DeploymentID != "dep-qwen" {
			t.Fatalf("%s: submitted %+v", test.deploy, s.submit)
		}
		if !slices.Equal(s.kinds[0], workflows.DeleteCancelsKinds()) {
			t.Fatalf("%s: delete may cancel %v", test.deploy, s.kinds[0])
		}
		if len(s.audits) != 1 || s.audits[0].Action != "operation.cancel" || s.audits[0].ResourceName != "deploy-1" || s.audits[0].Actor != managedCleanupActor {
			t.Fatalf("%s: audits %+v", test.deploy, s.audits)
		}
	}
}

// A deploy a worker holds, or another kind of unfinished operation, refuses
// the delete and changes nothing; the next pass tries again.
func TestManagedExpiryLeavesADeployAWorkerHolds(t *testing.T) {
	for _, s := range []*cleanupStore{
		{open: &domain.Operation{ID: "deploy-1", Kind: workflows.ConvergeKind, Status: "running"}, leased: true},
		{open: &domain.Operation{ID: "scale-1", Kind: workflows.ScaleKind, Status: "waiting"}},
	} {
		if logs := runCleanup(t, s); logs != "" {
			t.Fatalf("%s: a refused delete logged %q", s.open.ID, logs)
		}
		if len(s.audits) != 0 || s.open == nil {
			t.Fatalf("%s: a refused delete changed something: audits %+v", s.open.ID, s.audits)
		}
	}
	s := &cleanupStore{}
	if logs := runCleanup(t, s); logs != "" || len(s.submit) != 1 || len(s.audits) != 0 {
		t.Fatalf("no open operation: logs %q, submitted %+v, audits %+v", logs, s.submit, s.audits)
	}
}
