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

// Plans are reused by their content, so a stage reached again has the same
// plan id: a page rendered on a canary still acts after a rollback and the
// same canary again, since it described the same step. A page rendered at
// another stage cannot act: a primary's id against a canary is refused with
// ErrMigrationPlanChanged, as with an abandon the page promised would change
// nothing, and the endpoint stays on the canary.
func TestAStepFromAnotherStageIsRefusedAndTheSameStageIsNot(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	m := newOpenModelMigration(t, ctx, s)
	pass := m.toCanaryWithTraffic(t, ctx, s)
	canary := activePlan(t, ctx, s, m.endpoint.Name)
	if stage, err := s.StageMigration(ctx, "global", m.endpoint.Name, MigrationStepPrimary, "", 0, time.Hour, canary.ID); err != nil || !stage.Activated {
		t.Fatalf("primary: %+v %v", stage.Evaluation, err)
	}
	primary := activePlan(t, ctx, s, m.endpoint.Name)
	if stage, err := s.StageMigration(ctx, "global", m.endpoint.Name, MigrationStepRollback, "", 0, time.Hour, primary.ID); err != nil || !stage.Activated {
		t.Fatalf("rollback: %+v %v", stage.Evaluation, err)
	}
	if err := s.SetEndpointState(ctx, "global", m.endpoint.ID, "serving"); err != nil {
		t.Fatal(err)
	}
	if stage, err := s.StageMigration(ctx, "global", m.endpoint.Name, MigrationStepCanary, pass.ID, 0, time.Hour, ""); err != nil || !stage.Activated {
		t.Fatalf("the canary again: %+v %v", stage.Evaluation, err)
	}
	if again := activePlan(t, ctx, s, m.endpoint.Name); again.ID != canary.ID {
		t.Fatalf("the same canary again is plan %s, not %s", again.ID, canary.ID)
	}
	for _, step := range []string{MigrationStepAbandon, MigrationStepRollback, MigrationStepPrimary} {
		if _, err := s.StageMigration(ctx, "global", m.endpoint.Name, step, "", 0, time.Hour, primary.ID); !errors.Is(err, domain.ErrMigrationPlanChanged) {
			t.Fatalf("%s from the primary stage, on a canary: %v", step, err)
		}
		if now := activePlan(t, ctx, s, m.endpoint.Name); now.ID != canary.ID {
			t.Fatalf("a refused %s moved the endpoint to %+v", step, now)
		}
	}
	if stage, err := s.StageMigration(ctx, "global", m.endpoint.Name, MigrationStepRollback, "", 0, time.Hour, canary.ID); err != nil || !stage.Activated {
		t.Fatalf("rollback from a page rendered on the same canary: %+v %v", stage.Evaluation, err)
	}
}

// Two steps taken at once from the same page, both citing the canary they
// were taken from: exactly one lands, and the other is refused with
// ErrMigrationPlanChanged.
func TestTwoStepsFromTheSamePlanLandOnce(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	for round := range 6 {
		m := newOpenModelMigration(t, ctx, s)
		pass := m.toCanaryWithTraffic(t, ctx, s)
		canary := activePlan(t, ctx, s, m.endpoint.Name)
		steps := [2]string{MigrationStepPrimary, MigrationStepRollback}
		results := raceMigrationStepsFrom(ctx, s, m.endpoint.Name, pass.ID, canary.ID, steps)
		plan := settledRace(t, ctx, s, m.endpoint.Name, steps, results)
		landed := 0
		for index, result := range results {
			switch {
			case result.activated:
				landed++
			case !errors.Is(result.err, domain.ErrMigrationPlanChanged):
				t.Fatalf("round %d: %s was refused for another reason: %v %s", round, steps[index], result.err, result.reasons)
			}
		}
		onPrimary := plan.RoutingPolicy == "primary-fallback" && plan.MigrationVerdictID == pass.ID
		if landed != 1 || (results[0].activated && !onPrimary) || (results[1].activated && !servesAlone(plan, m.big.ID)) {
			t.Fatalf("round %d: %d steps landed, plan %+v, results %+v", round, landed, plan, results)
		}
	}
}
