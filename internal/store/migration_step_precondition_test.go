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

// servingPlanCount counts the endpoint's serving plans, so a test can show a
// refused step staged none.
func servingPlanCount(t *testing.T, ctx context.Context, s *Store, endpointID string) int {
	t.Helper()
	var count int
	if err := s.QueryRowContext(ctx, `SELECT COUNT(*) FROM serving_plans WHERE endpoint_id=?`, endpointID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// A step that names the plan its caller decided from (expected_plan_id) is
// taken only while the endpoint serves that plan. A caller that read the
// endpoint before another step landed, such as a page rendered on the closed
// API alone with a canary started since, is refused with
// ErrMigrationPlanChanged and nothing changes: no plan is created or staged
// and the endpoint keeps serving what it served. Without the field the step
// is taken as before.
func TestMigrationStepRefusesAnotherPlanThanTheCallerSaw(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	f := newMigrationFixture(t, ctx, s)
	pass := f.verdict(t, ctx, s, releaseguard.QualityPass, f.deployment.ActiveRevisionID)
	seen := activePlan(t, ctx, s, f.endpoint.Name)
	if seen.ID == "" {
		t.Fatal("the fixture's endpoint serves no plan")
	}
	stage, err := s.StageMigration(ctx, "global", f.endpoint.Name, MigrationStepCanary, pass.ID, 0, time.Hour, seen.ID)
	if err != nil || !stage.Activated {
		t.Fatalf("a canary from the plan the caller saw: %+v %v", stage.Evaluation, err)
	}
	canary := activePlan(t, ctx, s, f.endpoint.Name)
	plans := servingPlanCount(t, ctx, s, f.endpoint.ID)

	for name, expected := range map[string]string{"the plan before the canary": seen.ID, "a plan that never existed": "plan-the-caller-made-up"} {
		t.Run(name, func(t *testing.T) {
			for _, step := range []string{MigrationStepPrimary, MigrationStepRollback} {
				_, err := s.StageMigration(ctx, "global", f.endpoint.Name, step, "", 0, time.Hour, expected)
				if !errors.Is(err, ErrConflict) || !errors.Is(err, domain.ErrMigrationPlanChanged) || !strings.Contains(err.Error(), expected) {
					t.Fatalf("%s from another plan: %v", step, err)
				}
				resolved, err := s.ResolveEndpointForTenant(ctx, "global", f.endpoint.Name)
				if err != nil {
					t.Fatal(err)
				}
				if resolved.ActivePlan.ID != canary.ID || resolved.CandidatePlan != nil {
					t.Fatalf("a refused %s moved the endpoint: active %s, candidate %+v", step, resolved.ActivePlan.ID, resolved.CandidatePlan)
				}
				if now := servingPlanCount(t, ctx, s, f.endpoint.ID); now != plans {
					t.Fatalf("a refused %s created a plan: %d -> %d", step, plans, now)
				}
			}
		})
	}

	rollback, err := s.StageMigration(ctx, "global", f.endpoint.Name, MigrationStepRollback, "", 0, time.Hour, canary.ID)
	if err != nil || !rollback.Activated {
		t.Fatalf("rollback from the plan the endpoint serves: %+v %v", rollback.Evaluation, err)
	}
	// Two steps at once are refused with the same error as a stale caller.
	if !errors.Is(errEndpointPlanChanged, domain.ErrMigrationPlanChanged) || !errors.Is(errEndpointPlanChanged, ErrConflict) {
		t.Fatal("a step that lost a race is not ErrMigrationPlanChanged")
	}
}
