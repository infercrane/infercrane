package store

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/releaseguard"
)

// Two migration steps taken at the same moment. Each one either takes
// effect, as it would have alone in some order, or is refused with
// ErrConflict and leaves the endpoint's plans as the other one left them.
// These races show only under load: run many -race binaries at once with
// -test.cpu=1 to reproduce them.

type raceStepResult struct {
	activated bool
	reasons   string
	err       error
}

// raceMigrationSteps takes two steps on the endpoint at once.
func raceMigrationSteps(ctx context.Context, s *Store, endpoint, verdictID string, steps [2]string) [2]raceStepResult {
	return raceMigrationStepsFrom(ctx, s, endpoint, verdictID, "", steps)
}

// raceMigrationStepsFrom takes two steps on the endpoint at once, both
// citing expected as the plan they were taken from.
func raceMigrationStepsFrom(ctx context.Context, s *Store, endpoint, verdictID, expected string, steps [2]string) [2]raceStepResult {
	var results [2]raceStepResult
	var wg sync.WaitGroup
	start := make(chan struct{})
	for index, step := range steps {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			id := ""
			if step == MigrationStepCanary {
				id = verdictID
			}
			stage, err := s.StageMigration(ctx, "global", endpoint, step, id, 0, time.Hour, expected)
			results[index] = raceStepResult{activated: stage.Activated, reasons: stage.Evaluation.ReasonCodesJSON, err: err}
		}()
	}
	close(start)
	wg.Wait()
	return results
}

// settledRace checks that each step took effect or was refused with
// ErrConflict, that no step left its plan as the candidate, and returns the
// active plan.
func settledRace(t *testing.T, ctx context.Context, s *Store, endpoint string, steps [2]string, results [2]raceStepResult) domain.ServingPlan {
	t.Helper()
	for index, result := range results {
		if result.err != nil && !errors.Is(result.err, ErrConflict) {
			t.Fatalf("%s: %v", steps[index], result.err)
		}
		if result.err == nil && !result.activated {
			t.Fatalf("%s was neither taken nor refused: %s", steps[index], result.reasons)
		}
	}
	resolved, err := s.ResolveEndpointForTenant(ctx, "global", endpoint)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.CandidatePlan != nil {
		t.Fatalf("a step left its plan as the candidate: %+v (steps %v: %+v)", *resolved.CandidatePlan, steps, results)
	}
	return resolved.ActivePlan
}

// toCanaryWithTraffic takes the open-model migration to its canary and gives
// the guard the traffic it needs to admit primary.
func (m openModelMigration) toCanaryWithTraffic(t *testing.T, ctx context.Context, s *Store) domain.MigrationQualityVerdict {
	t.Helper()
	pass := m.verdictAgainst(t, ctx, s, m.big, releaseguard.QualityPass, m.deployment.ActiveRevisionID)
	if stage, err := s.StageMigration(ctx, "global", m.endpoint.Name, MigrationStepCanary, pass.ID, 0, time.Hour, ""); err != nil || !stage.Activated {
		t.Fatalf("canary: %+v %v", stage.Evaluation, err)
	}
	policy, err := s.EndpointReleaseGuardPolicy(ctx, "global", m.endpoint.Name)
	if err != nil {
		t.Fatal(err)
	}
	policy.Enabled, policy.MinimumRequests, policy.MaxTTFTRegressionPercent, policy.MaxLatencyRegressionPercent = true, 2, 300, 300
	if _, err = s.SetEndpointReleaseGuardPolicy(ctx, "global", m.endpoint.Name, policy); err != nil {
		t.Fatal(err)
	}
	for index, ttft := range []float64{300, 320} {
		input, cached, output, served := 100, 0, 20, ttft
		if err = s.RecordRequest(ctx, domain.InferenceRecord{RequestID: "big-race-" + string(rune('a'+index)) + m.suffix, TenantID: "global", EndpointID: m.endpoint.ID, BindingID: m.big.ID, DeploymentID: m.bigDeployment.ID, RevisionID: m.bigDeployment.ActiveRevisionID, OperationName: "chat", StartedAt: time.Now().UTC(), StatusCode: 200, LatencyMS: served * 2, TTFTMS: &served, InputTokens: &input, OutputTokens: &output, CachedInputTokens: &cached}); err != nil {
			t.Fatal(err)
		}
	}
	m.record(t, ctx, s, m.small, "small-race-1", 250, 100, 0, 20)
	m.record(t, ctx, s, m.small, "small-race-2", 260, 100, 0, 20)
	return pass
}

func servesAlone(plan domain.ServingPlan, binding string) bool {
	return plan.RoutingPolicy == "manual" && plan.MigrationVerdictID == "" && len(plan.Bindings) == 1 && plan.Bindings[0].BindingID == binding
}

// A canary request (the activation retrying, say) while the operator rolls
// back: the rollback lands, and the canary is never staged on top of itself.
// It takes effect only after the rollback, as a new canary from the large
// model.
func TestMigrationCanaryRacingRollback(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	m := newOpenModelMigration(t, ctx, s)
	pass := m.verdictAgainst(t, ctx, s, m.big, releaseguard.QualityPass, m.deployment.ActiveRevisionID)
	if stage, err := s.StageMigration(ctx, "global", m.endpoint.Name, MigrationStepCanary, pass.ID, 0, time.Hour, ""); err != nil || !stage.Activated {
		t.Fatalf("canary: %+v %v", stage.Evaluation, err)
	}
	steps := [2]string{MigrationStepCanary, MigrationStepRollback}
	results := raceMigrationSteps(ctx, s, m.endpoint.Name, pass.ID, steps)
	plan := settledRace(t, ctx, s, m.endpoint.Name, steps, results)
	switch {
	case !results[1].activated:
		t.Fatalf("the rollback did not land: %+v", results)
	case results[0].activated && (plan.RoutingPolicy != "weighted" || plan.MigrationVerdictID != pass.ID):
		t.Fatalf("a canary after the rollback left %+v", plan)
	case !results[0].activated && !servesAlone(plan, m.big.ID):
		t.Fatalf("after the rollback: %+v", plan)
	}
}

// Primary and abandon at once, from a canary. With the large model ready,
// abandon is a rollback whichever comes first. With it down, abandon from a
// canary leaves the small model alone, and from primary it is refused: so
// exactly one of them lands, and abandon never commits to the small model
// after primary has.
func TestMigrationPrimaryRacingAbandon(t *testing.T) {
	for _, baselineReady := range []bool{true, false} {
		name := "large model ready"
		if !baselineReady {
			name = "large model down"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := openStore(t, ctx)
			m := newOpenModelMigration(t, ctx, s)
			pass := m.toCanaryWithTraffic(t, ctx, s)
			if !baselineReady {
				if err := s.SetTargetHealth(ctx, m.bigTarget.ID, "unhealthy"); err != nil {
					t.Fatal(err)
				}
			}
			steps := [2]string{MigrationStepPrimary, MigrationStepAbandon}
			results := raceMigrationSteps(ctx, s, m.endpoint.Name, pass.ID, steps)
			plan := settledRace(t, ctx, s, m.endpoint.Name, steps, results)
			primary, abandon := results[0], results[1]
			onPrimary := plan.RoutingPolicy == "primary-fallback" && plan.MigrationVerdictID == pass.ID
			switch {
			case baselineReady && abandon.activated && !servesAlone(plan, m.big.ID):
				t.Fatalf("abandon with the large model ready left %+v", plan)
			case baselineReady && !abandon.activated && (!primary.activated || !onPrimary):
				t.Fatalf("abandon refused, primary: %+v, plan %+v", primary, plan)
			case !baselineReady && primary.activated && abandon.activated:
				t.Fatalf("abandon committed to the small model after primary: %s, plan %+v", abandon.reasons, plan)
			case !baselineReady && abandon.activated && (!servesAlone(plan, m.small.ID) || !strings.Contains(abandon.reasons, "migration_abandoned_to_owned")):
				t.Fatalf("abandon with the large model down: %s, plan %+v", abandon.reasons, plan)
			case !baselineReady && !abandon.activated && (!primary.activated || !onPrimary):
				t.Fatalf("abandon refused, primary: %+v, plan %+v", primary, plan)
			}
		})
	}
}

// Finish and rollback at once, from primary: exactly one lands.
func TestMigrationFinishRacingRollback(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	m := newOpenModelMigration(t, ctx, s)
	pass := m.toCanaryWithTraffic(t, ctx, s)
	if stage, err := s.StageMigration(ctx, "global", m.endpoint.Name, MigrationStepPrimary, pass.ID, 0, time.Hour, ""); err != nil || !stage.Activated {
		t.Fatalf("primary: %+v %v", stage.Evaluation, err)
	}
	steps := [2]string{MigrationStepFinish, MigrationStepRollback}
	results := raceMigrationSteps(ctx, s, m.endpoint.Name, pass.ID, steps)
	plan := settledRace(t, ctx, s, m.endpoint.Name, steps, results)
	finish, rollback := results[0], results[1]
	switch {
	case finish.activated == rollback.activated:
		t.Fatalf("finish %+v and rollback %+v: exactly one lands; plan %+v", finish, rollback, plan)
	case finish.activated && !servesAlone(plan, m.small.ID):
		t.Fatalf("after finish: %+v", plan)
	case rollback.activated && !servesAlone(plan, m.big.ID):
		t.Fatalf("after rollback: %+v", plan)
	}
}

// A step whose plan the endpoint already serves is refused and changes
// nothing. The activation, retried after its canary landed (after a route
// refresh failed, say), finds that canary serving and is done.
func TestMigrationStepTheEndpointAlreadyServes(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	m := newOpenModelMigration(t, ctx, s)
	pass := m.verdictAgainst(t, ctx, s, m.big, releaseguard.QualityPass, m.deployment.ActiveRevisionID)
	if activated, _, err := s.StartMigrationCanary(ctx, "global", m.endpoint.Name, pass.ID); !activated || err != nil {
		t.Fatalf("canary: %v %v", activated, err)
	}
	canary := activePlan(t, ctx, s, m.endpoint.Name)
	if _, err := s.StageMigration(ctx, "global", m.endpoint.Name, MigrationStepCanary, pass.ID, 0, time.Hour, ""); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "already serves this plan") {
		t.Fatalf("the same canary again: %v", err)
	}
	if err := s.SetEndpointPlan(ctx, "global", m.endpoint.Name, canary.ID, "candidate"); !errors.Is(err, ErrConflict) {
		t.Fatalf("the active plan as the candidate: %v", err)
	}
	if activated, _, err := s.StartMigrationCanary(ctx, "global", m.endpoint.Name, pass.ID); !activated || err != nil {
		t.Fatalf("the activation retried: %v %v", activated, err)
	}
	resolved, err := s.ResolveEndpointForTenant(ctx, "global", m.endpoint.Name)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.ActivePlan.ID != canary.ID || resolved.CandidatePlan != nil {
		t.Fatalf("a refused step changed the plans: active %s (was %s), candidate %+v", resolved.ActivePlan.ID, canary.ID, resolved.CandidatePlan)
	}
}
