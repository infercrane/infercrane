package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/releaseguard"
)

// later moves a verdict's record time forward, so the test does not depend
// on two inserts landing at different instants.
func later(t *testing.T, ctx context.Context, s *Store, verdict domain.MigrationQualityVerdict, by time.Duration) {
	t.Helper()
	if _, err := s.ExecContext(ctx, `UPDATE migration_quality_verdicts SET created_at=? WHERE id=?`, verdict.CreatedAt.Add(by), verdict.ID); err != nil {
		t.Fatal(err)
	}
}

// The newest verdict for a setup's revision decides. A PASS that a newer
// UNKNOWN or BLOCK replaced starts no canary: the guard refuses it with
// migration_verdict_superseded and the endpoint stays where it was. Rollback
// cites no verdict and is never refused this way, and a newer PASS does not
// supersede an older one.
func TestMigrationCanaryRefusesASupersededPass(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	for _, newer := range []string{releaseguard.QualityUnknown, releaseguard.QualityBlock} {
		t.Run(newer, func(t *testing.T) {
			f := newMigrationFixture(t, ctx, s)
			before := activePlan(t, ctx, s, f.endpoint.Name)
			pass := f.verdict(t, ctx, s, releaseguard.QualityPass, f.deployment.ActiveRevisionID)
			replaced := f.verdict(t, ctx, s, newer, f.deployment.ActiveRevisionID)
			later(t, ctx, s, replaced, time.Second)
			activated, _, err := s.StartMigrationCanary(ctx, "global", f.endpoint.Name, pass.ID)
			if activated || !errors.Is(err, domain.ErrMigrationVerdictSuperseded) {
				t.Fatalf("a superseded PASS: activated=%v err=%v", activated, err)
			}
			stage, err := s.StageMigration(ctx, "global", f.endpoint.Name, MigrationStepCanary, pass.ID, 0, time.Hour)
			if err != nil || stage.Activated || !strings.Contains(stage.Evaluation.ReasonCodesJSON, "migration_verdict_superseded") || !strings.Contains(stage.Evaluation.MetricsJSON, replaced.ID) {
				t.Fatalf("the refusal does not say why: %+v %v", stage.Evaluation, err)
			}
			if now := activePlan(t, ctx, s, f.endpoint.Name); now.ID != before.ID {
				t.Fatalf("the endpoint moved: %s -> %s", before.ID, now.ID)
			}
			again := f.verdict(t, ctx, s, releaseguard.QualityPass, f.deployment.ActiveRevisionID)
			later(t, ctx, s, again, 2*time.Second)
			if activated, _, err = s.StartMigrationCanary(ctx, "global", f.endpoint.Name, pass.ID); err != nil || !activated {
				t.Fatalf("a newer PASS still refused the older PASS's canary: activated=%v err=%v", activated, err)
			}
			rollback, err := s.StageMigration(ctx, "global", f.endpoint.Name, MigrationStepRollback, "", 0, time.Hour)
			if err != nil || !rollback.Activated {
				t.Fatalf("rollback: %+v %v", rollback.Evaluation, err)
			}
		})
	}
}

// Under the endpoint's lock, the activation reads the verdicts again: one
// recorded after the guard admitted the canary still supersedes its PASS.
func TestMigrationActivationRefusesAPassSupersededAfterTheGuard(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	f := newMigrationFixture(t, ctx, s)
	pass := f.verdict(t, ctx, s, releaseguard.QualityPass, f.deployment.ActiveRevisionID)
	owned, err := s.CreateBackendBinding(ctx, "global", domain.BackendBinding{EndpointID: f.endpoint.ID, Name: "owned", Kind: "deployment", OwnershipMode: "traffic-managed", DeploymentID: f.deployment.ID})
	if err != nil {
		t.Fatal(err)
	}
	canary, err := s.CreateServingPlan(ctx, "global", domain.ServingPlan{EndpointID: f.endpoint.ID, RoutingPolicy: "weighted", MigrationVerdictID: pass.ID,
		Bindings: []domain.ServingPlanBinding{{BindingID: owned.ID, Priority: 0, Weight: 1}, {BindingID: f.closedAPI.ID, Priority: 1, Weight: 19}}})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.SetEndpointPlan(ctx, "global", f.endpoint.Name, canary.ID, "candidate"); err != nil {
		t.Fatal(err)
	}
	evaluation, err := s.EvaluateEndpointReleaseGuard(ctx, "global", f.endpoint.Name, time.Hour)
	if err != nil || evaluation.Decision != "PASS" {
		t.Fatalf("the guard did not admit the canary: %+v %v", evaluation, err)
	}
	replaced := f.verdict(t, ctx, s, releaseguard.QualityUnknown, f.deployment.ActiveRevisionID)
	later(t, ctx, s, replaced, time.Second)
	if err = s.SetEndpointPlan(ctx, "global", f.endpoint.Name, canary.ID, "active"); !errors.Is(err, domain.ErrMigrationVerdictSuperseded) || !errors.Is(err, ErrConflict) {
		t.Fatalf("the activation took a PASS superseded after the guard: %v", err)
	}
}
