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
	"github.com/infercrane/infercrane/internal/workflows"
)

// openModelMigration is an endpoint that serves a large model alone, onto
// which the fixture's small deployment is migrated.
type openModelMigration struct {
	migrationFixture
	big, small    domain.BackendBinding
	bigDeployment domain.Deployment
	bigTarget     domain.Target
}

func newOpenModelMigration(t *testing.T, ctx context.Context, s *Store) openModelMigration {
	t.Helper()
	m := openModelMigration{migrationFixture: newMigrationFixture(t, ctx, s)}
	var err error
	if m.bigTarget, err = s.AddTarget(ctx, domain.Target{Name: "big-" + m.suffix, URL: "http://big-" + m.suffix, Provider: "existing", Runtime: "llama.cpp", UpstreamModel: "qwen-big"}); err != nil {
		t.Fatal(err)
	}
	if err = s.SetTargetHealth(ctx, m.bigTarget.ID, "healthy"); err != nil {
		t.Fatal(err)
	}
	created, err := s.CreateDeployment(ctx, domain.Deployment{Name: "qwen-big-" + strings.ReplaceAll(m.suffix, ".", ""), Model: "Qwen/Qwen3-32B", Runtime: "llama.cpp"}, []string{m.bigTarget.Name})
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := s.ResolveForTenant(ctx, "global", created.Name)
	if err != nil {
		t.Fatal(err)
	}
	m.bigDeployment = resolved.Deployment
	if m.big, err = s.CreateBackendBinding(ctx, "global", domain.BackendBinding{EndpointID: m.endpoint.ID, Name: "current-model", Kind: "deployment", OwnershipMode: "traffic-managed", DeploymentID: m.bigDeployment.ID}); err != nil {
		t.Fatal(err)
	}
	bigPlan, err := s.CreateServingPlan(ctx, "global", domain.ServingPlan{EndpointID: m.endpoint.ID, RoutingPolicy: "manual", Bindings: []domain.ServingPlanBinding{{BindingID: m.big.ID, Weight: 100}}})
	if err != nil {
		t.Fatal(err)
	}
	// The endpoint already serves the large model alone (see
	// TestMigrationSwitchFromAnOpenModelYouServe for why this is set directly).
	if _, err = s.ExecContext(ctx, `UPDATE endpoints SET active_serving_plan_id=? WHERE id=?`, bigPlan.ID, m.endpoint.ID); err != nil {
		t.Fatal(err)
	}
	if m.small, err = s.CreateBackendBinding(ctx, "global", domain.BackendBinding{EndpointID: m.endpoint.ID, Name: "small", Kind: "deployment", OwnershipMode: "traffic-managed", DeploymentID: m.deployment.ID}); err != nil {
		t.Fatal(err)
	}
	return m
}

func (m openModelMigration) canaryPlan(verdictID string, smallWeight, bigWeight int) domain.ServingPlan {
	return domain.ServingPlan{EndpointID: m.endpoint.ID, RoutingPolicy: "weighted", MigrationVerdictID: verdictID, Bindings: []domain.ServingPlanBinding{{BindingID: m.small.ID, Priority: 0, Weight: smallWeight}, {BindingID: m.big.ID, Priority: 1, Weight: bigWeight}}}
}

func activePlan(t *testing.T, ctx context.Context, s *Store, endpoint string) domain.ServingPlan {
	t.Helper()
	resolved, err := s.ResolveEndpointForTenant(ctx, "global", endpoint)
	if err != nil {
		t.Fatal(err)
	}
	return resolved.ActivePlan
}

// A verdict names the revision of the large model that answered. Another
// revision there, or a verdict that names none, needs a new Proof.
func TestOpenModelMigrationPinsTheBaselineRevision(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	m := newOpenModelMigration(t, ctx, s)
	stale, err := m.recordPinnedVerdict(t, ctx, s, m.big, releaseguard.QualityPass, m.deployment.ActiveRevisionID, m.bigDeployment.ID, "an-earlier-revision")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.CreateServingPlan(ctx, "global", m.canaryPlan(stale.ID, 1, 19)); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "another revision") {
		t.Fatalf("a plan on a verdict for another baseline revision: %v", err)
	}
	if _, err = s.StageMigration(ctx, "global", m.endpoint.Name, MigrationStepCanary, stale.ID, 0, time.Hour); !errors.Is(err, ErrConflict) {
		t.Fatalf("a canary on a verdict for another baseline revision: %v", err)
	}
	unpinned, err := m.recordPinnedVerdict(t, ctx, s, m.big, releaseguard.QualityPass, m.deployment.ActiveRevisionID, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.CreateServingPlan(ctx, "global", m.canaryPlan(unpinned.ID, 1, 19)); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "does not name the baseline revision") {
		t.Fatalf("a plan on a verdict that names no baseline revision: %v", err)
	}
	if plan := activePlan(t, ctx, s, m.endpoint.Name); len(plan.Bindings) != 1 || plan.Bindings[0].BindingID != m.big.ID {
		t.Fatalf("the endpoint left the large model: %+v", plan)
	}
	pass := m.verdictAgainst(t, ctx, s, m.big, releaseguard.QualityPass, m.deployment.ActiveRevisionID)
	canary, err := s.StageMigration(ctx, "global", m.endpoint.Name, MigrationStepCanary, pass.ID, 0, time.Hour)
	if err != nil || !canary.Activated {
		t.Fatalf("a canary on the current revision: %+v %v", canary.Evaluation, err)
	}
}

// A weighted plan publishes only ready routes, so a canary waits until the
// endpoint is routed on the large model and the large model is ready.
func TestOpenModelMigrationCanaryWaitsForARoutedReadyBaseline(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	m := newOpenModelMigration(t, ctx, s)
	pass := m.verdictAgainst(t, ctx, s, m.big, releaseguard.QualityPass, m.deployment.ActiveRevisionID)
	refused := func(name string) {
		t.Helper()
		stage, err := s.StageMigration(ctx, "global", m.endpoint.Name, MigrationStepCanary, pass.ID, 0, time.Hour)
		if err != nil || stage.Activated || stage.Evaluation.Decision != "REJECT" || !strings.Contains(stage.Evaluation.ReasonCodesJSON, "migration_canary_baseline_not_routed") {
			t.Fatalf("%s: %+v %v", name, stage.Evaluation, err)
		}
		if plan := activePlan(t, ctx, s, m.endpoint.Name); plan.RoutingPolicy != "manual" || plan.Bindings[0].BindingID != m.big.ID {
			t.Fatalf("%s: the endpoint left the large model: %+v", name, plan)
		}
	}
	if err := s.SetEndpointState(ctx, "global", m.endpoint.ID, "degraded"); err != nil {
		t.Fatal(err)
	}
	refused("the endpoint has no published route")
	if err := s.SetEndpointState(ctx, "global", m.endpoint.ID, "serving"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTargetHealth(ctx, m.bigTarget.ID, "unhealthy"); err != nil {
		t.Fatal(err)
	}
	refused("the large model has no ready server")
	if err := s.SetTargetHealth(ctx, m.bigTarget.ID, "healthy"); err != nil {
		t.Fatal(err)
	}
	if stage, err := s.StageMigration(ctx, "global", m.endpoint.Name, MigrationStepCanary, pass.ID, 0, time.Hour); err != nil || !stage.Activated {
		t.Fatalf("a routed, ready baseline: %+v %v", stage.Evaluation, err)
	}
}

// While a migration can roll back to the large model, it cannot be deleted
// or scaled to zero, and rollback is refused if it stops serving anyway.
func TestOpenModelMigrationKeepsItsRollbackTarget(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	m := newOpenModelMigration(t, ctx, s)
	pass := m.verdictAgainst(t, ctx, s, m.big, releaseguard.QualityPass, m.deployment.ActiveRevisionID)
	if stage, err := s.StageMigration(ctx, "global", m.endpoint.Name, MigrationStepCanary, pass.ID, 0, time.Hour); err != nil || !stage.Activated {
		t.Fatalf("canary: %+v %v", stage.Evaluation, err)
	}
	if endpoint, err := migrationRollbackEndpoint(ctx, s, "global", m.bigDeployment.ID); err != nil || endpoint != m.endpoint.Name {
		t.Fatalf("rollback target = %q, %v", endpoint, err)
	}
	if endpoint, err := migrationRollbackEndpoint(ctx, s, "other-tenant", m.bigDeployment.ID); err != nil || endpoint != "" {
		t.Fatalf("another tenant's rollback target = %q, %v", endpoint, err)
	}
	if _, _, err := s.SubmitDeploymentDelete(ctx, "global", m.bigDeployment.Name, m.bigDeployment.ID, domain.Operation{Kind: workflows.DeleteKind, IdempotencyKey: "delete-big-" + m.suffix}); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "rollback target") || !strings.Contains(err.Error(), "migrate finish") {
		t.Fatalf("deleting the rollback target: %v", err)
	}

	// The large model stops serving anyway (scaled down outside InferCrane):
	// rollback is refused and traffic stays where it is.
	if err := s.SetTargetHealth(ctx, m.bigTarget.ID, "unhealthy"); err != nil {
		t.Fatal(err)
	}
	stage, err := s.StageMigration(ctx, "global", m.endpoint.Name, MigrationStepRollback, "", 0, time.Hour)
	if err != nil || stage.Activated || !strings.Contains(stage.Evaluation.ReasonCodesJSON, "migration_rollback_baseline_not_ready") {
		t.Fatalf("rollback to a baseline that cannot serve: %+v %v", stage.Evaluation, err)
	}
	if plan := activePlan(t, ctx, s, m.endpoint.Name); plan.RoutingPolicy != "weighted" || plan.MigrationVerdictID != pass.ID {
		t.Fatalf("a refused rollback moved traffic: %+v", plan)
	}
	if err = s.SetTargetHealth(ctx, m.bigTarget.ID, "healthy"); err != nil {
		t.Fatal(err)
	}
	if stage, err = s.StageMigration(ctx, "global", m.endpoint.Name, MigrationStepRollback, "", 0, time.Hour); err != nil || !stage.Activated {
		t.Fatalf("rollback to a ready baseline: %+v %v", stage.Evaluation, err)
	}
	if endpoint, err := migrationRollbackEndpoint(ctx, s, "global", m.bigDeployment.ID); err != nil || endpoint != "" {
		t.Fatalf("after rollback the large model is no migration's target: %q %v", endpoint, err)
	}
}

// Finish keeps the small model alone after primary, while it is ready; the
// rollback path then ends and the large model may be deleted.
func TestOpenModelMigrationFinishes(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	m := newOpenModelMigration(t, ctx, s)
	pass := m.verdictAgainst(t, ctx, s, m.big, releaseguard.QualityPass, m.deployment.ActiveRevisionID)
	if stage, err := s.StageMigration(ctx, "global", m.endpoint.Name, MigrationStepCanary, pass.ID, 0, time.Hour); err != nil || !stage.Activated {
		t.Fatalf("canary: %+v %v", stage.Evaluation, err)
	}
	if _, err := s.StageMigration(ctx, "global", m.endpoint.Name, MigrationStepFinish, "", 0, time.Hour); !errors.Is(err, ErrConflict) {
		t.Fatalf("finish from a canary: %v", err)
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
		if err = s.RecordRequest(ctx, domain.InferenceRecord{RequestID: "big-finish-" + string(rune('a'+index)) + m.suffix, TenantID: "global", EndpointID: m.endpoint.ID, BindingID: m.big.ID, DeploymentID: m.bigDeployment.ID, RevisionID: m.bigDeployment.ActiveRevisionID, OperationName: "chat", StartedAt: time.Now().UTC(), StatusCode: 200, LatencyMS: served * 2, TTFTMS: &served, InputTokens: &input, OutputTokens: &output, CachedInputTokens: &cached}); err != nil {
			t.Fatal(err)
		}
	}
	m.record(t, ctx, s, m.small, "small-finish-1", 250, 100, 0, 20)
	m.record(t, ctx, s, m.small, "small-finish-2", 260, 100, 0, 20)
	if stage, err := s.StageMigration(ctx, "global", m.endpoint.Name, MigrationStepPrimary, "", 0, time.Hour); err != nil || !stage.Activated {
		t.Fatalf("primary: %+v %v", stage.Evaluation, err)
	}

	// Finish needs the small model ready: it will serve alone.
	if _, err = s.ExecContext(ctx, `UPDATE targets SET health='unhealthy' WHERE id IN (SELECT target_id FROM deployment_targets WHERE deployment_id=?)`, m.deployment.ID); err != nil {
		t.Fatal(err)
	}
	stage, err := s.StageMigration(ctx, "global", m.endpoint.Name, MigrationStepFinish, "", 0, time.Hour)
	if err != nil || stage.Activated || !strings.Contains(stage.Evaluation.ReasonCodesJSON, "migration_finish_owned_not_ready") {
		t.Fatalf("finish with the small model down: %+v %v", stage.Evaluation, err)
	}
	if _, err = s.ExecContext(ctx, `UPDATE targets SET health='healthy' WHERE id IN (SELECT target_id FROM deployment_targets WHERE deployment_id=?)`, m.deployment.ID); err != nil {
		t.Fatal(err)
	}
	if stage, err = s.StageMigration(ctx, "global", m.endpoint.Name, MigrationStepFinish, "", 0, time.Hour); err != nil || !stage.Activated || !strings.Contains(stage.Evaluation.ReasonCodesJSON, "migration_finished") {
		t.Fatalf("finish: %+v %v", stage.Evaluation, err)
	}
	if plan := activePlan(t, ctx, s, m.endpoint.Name); plan.RoutingPolicy != "manual" || plan.MigrationVerdictID != "" || len(plan.Bindings) != 1 || plan.Bindings[0].BindingID != m.small.ID {
		t.Fatalf("finished plan = %+v", plan)
	}
	if _, err = s.StageMigration(ctx, "global", m.endpoint.Name, MigrationStepRollback, "", 0, time.Hour); !errors.Is(err, ErrConflict) {
		t.Fatalf("rollback after finish: %v", err)
	}
	if _, _, err = s.SubmitDeploymentDelete(ctx, "global", m.bigDeployment.Name, m.bigDeployment.ID, domain.Operation{Kind: workflows.DeleteKind, IdempotencyKey: "delete-big-" + m.suffix}); err != nil {
		t.Fatalf("deleting the large model after finish: %v", err)
	}
}

// A verdict belongs to the endpoint it judged, and the new queries read only
// the caller's tenant.
func TestOpenModelMigrationStaysOnItsEndpointAndTenant(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	m := newOpenModelMigration(t, ctx, s)
	pass := m.verdictAgainst(t, ctx, s, m.big, releaseguard.QualityPass, m.deployment.ActiveRevisionID)

	otherModel, err := s.CreateLogicalModel(ctx, "global", domain.LogicalModel{Name: "other-" + m.suffix})
	if err != nil {
		t.Fatal(err)
	}
	other, err := s.CreateEndpoint(ctx, "global", domain.Endpoint{Name: "other-" + strings.ReplaceAll(m.suffix, ".", ""), LogicalModelID: otherModel.ID, EnvironmentID: m.endpoint.EnvironmentID})
	if err != nil {
		t.Fatal(err)
	}
	otherBig, err := s.CreateBackendBinding(ctx, "global", domain.BackendBinding{EndpointID: other.ID, Name: "current-model", Kind: "deployment", OwnershipMode: "traffic-managed", DeploymentID: m.bigDeployment.ID})
	if err != nil {
		t.Fatal(err)
	}
	otherSmall, err := s.CreateBackendBinding(ctx, "global", domain.BackendBinding{EndpointID: other.ID, Name: "small", Kind: "deployment", OwnershipMode: "traffic-managed", DeploymentID: m.deployment.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.CreateServingPlan(ctx, "global", domain.ServingPlan{EndpointID: other.ID, RoutingPolicy: "weighted", MigrationVerdictID: pass.ID, Bindings: []domain.ServingPlanBinding{{BindingID: otherSmall.ID, Weight: 1}, {BindingID: otherBig.ID, Priority: 1, Weight: 19}}}); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "another endpoint") {
		t.Fatalf("a verdict from another endpoint: %v", err)
	}

	if _, err = s.MigrationBaseline(ctx, "other-tenant", m.endpoint.Name, "current-model"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("another tenant resolved the baseline: %v", err)
	}
	if _, err = m.recordVerdictAs(t, ctx, s, "other-tenant", m.big); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("another tenant recorded a verdict: %v", err)
	}
	if _, err = s.StageMigration(ctx, "other-tenant", m.endpoint.Name, MigrationStepCanary, pass.ID, 0, time.Hour); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("another tenant staged a canary: %v", err)
	}
	if ready, readyErr := s.MigrationBindingReady(ctx, "other-tenant", m.big); readyErr != nil || ready {
		t.Fatalf("another tenant read the baseline as ready: %v %v", ready, readyErr)
	}
	if ready, readyErr := s.MigrationBindingReady(ctx, "global", m.big); readyErr != nil || !ready {
		t.Fatalf("the baseline is ready: %v %v", ready, readyErr)
	}
}

// Two canary requests at once leave one valid canary, and the guard's cap
// refuses a larger share whichever way the plan is staged.
func TestOpenModelMigrationSerializesSwitchesAndCapsTheCanary(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	m := newOpenModelMigration(t, ctx, s)
	pass := m.verdictAgainst(t, ctx, s, m.big, releaseguard.QualityPass, m.deployment.ActiveRevisionID)

	if _, err := s.StageMigration(ctx, "global", m.endpoint.Name, MigrationStepCanary, pass.ID, MaxMigrationCanaryBasisPoints+1, time.Hour); err == nil {
		t.Fatal("a canary above 5% was staged")
	}
	wide, err := s.CreateServingPlan(ctx, "global", m.canaryPlan(pass.ID, 1, 1))
	if err != nil {
		t.Fatal(err)
	}
	if err = s.SetEndpointPlan(ctx, "global", m.endpoint.Name, wide.ID, "candidate"); err != nil {
		t.Fatal(err)
	}
	evaluation, err := s.EvaluateEndpointReleaseGuard(ctx, "global", m.endpoint.Name, time.Hour)
	if err != nil || evaluation.Decision != "REJECT" || !strings.Contains(evaluation.ReasonCodesJSON, "migration_canary_too_large") {
		t.Fatalf("a 50%% canary: %+v %v", evaluation, err)
	}
	if err = s.SetEndpointPlan(ctx, "global", m.endpoint.Name, wide.ID, "active"); !errors.Is(err, ErrConflict) {
		t.Fatalf("a 50%% canary was activated: %v", err)
	}

	var wg sync.WaitGroup
	results := make([]error, 2)
	activated := make([]bool, 2)
	for index := range results {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			stage, stageErr := s.StageMigration(ctx, "global", m.endpoint.Name, MigrationStepCanary, pass.ID, 0, time.Hour)
			results[index], activated[index] = stageErr, stage.Activated
		}(index)
	}
	wg.Wait()
	for index, stageErr := range results {
		if stageErr != nil && !errors.Is(stageErr, ErrConflict) {
			t.Fatalf("switch %d: %v", index, stageErr)
		}
	}
	if !activated[0] && !activated[1] {
		t.Fatalf("neither switch took the canary: %v", results)
	}
	plan := activePlan(t, ctx, s, m.endpoint.Name)
	if plan.RoutingPolicy != "weighted" || plan.MigrationVerdictID != pass.ID || len(plan.Bindings) != 2 || canaryBasisPoints(plan, m.small.ID) > MaxMigrationCanaryBasisPoints {
		t.Fatalf("after two switches at once: %+v", plan)
	}
}

// recordVerdictAs records a verdict for the fixture's endpoint as another
// tenant would try to.
func (f migrationFixture) recordVerdictAs(t *testing.T, ctx context.Context, s *Store, tenant string, baseline domain.BackendBinding) (domain.MigrationQualityVerdict, error) {
	t.Helper()
	return s.RecordMigrationVerdict(ctx, tenant, f.deployment.Name, domain.MigrationQualityVerdict{CampaignID: f.campaign.ID, CandidateRunID: f.campaign.Candidates[0].ID, EndpointID: f.endpoint.ID, BindingID: baseline.ID, RevisionID: f.deployment.ActiveRevisionID, Verdict: releaseguard.QualityPass, Code: "fixture", MarginPercent: 5, PayloadJSON: "{}", PayloadDigest: "sha256:" + strings.Repeat("e", 64), Signature: "s", PublicKey: "p", Algorithm: "ed25519", KeyID: "k", EvaluatedAt: time.Now().UTC()})
}

// A closed API's migration behaves as it did before an open model could be a
// baseline: its canary is not held back by the endpoint's state, rollback to
// it is always allowed, and it has no finish or abandon step.
func TestClosedAPIMigrationBehavesAsBefore(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	f := newMigrationFixture(t, ctx, s)
	pass := f.verdict(t, ctx, s, releaseguard.QualityPass, f.deployment.ActiveRevisionID)
	if err := s.SetEndpointState(ctx, "global", f.endpoint.ID, "degraded"); err != nil {
		t.Fatal(err)
	}
	canary, err := s.StageMigration(ctx, "global", f.endpoint.Name, MigrationStepCanary, pass.ID, 0, time.Hour)
	if err != nil || !canary.Activated || !strings.Contains(canary.Evaluation.MetricsJSON, `"closed_api_binding":"primary"`) {
		t.Fatalf("a closed API's canary on a degraded endpoint: %+v %v", canary.Evaluation, err)
	}
	for _, step := range []string{MigrationStepFinish, MigrationStepAbandon} {
		if _, err = s.StageMigration(ctx, "global", f.endpoint.Name, step, "", 0, time.Hour); !errors.Is(err, ErrConflict) {
			t.Fatalf("%s for a closed API: %v", step, err)
		}
	}
	if _, err = s.ExecContext(ctx, `UPDATE targets SET health='unhealthy' WHERE id=?`, f.closedAPI.TargetID); err != nil {
		t.Fatal(err)
	}
	rollback, err := s.StageMigration(ctx, "global", f.endpoint.Name, MigrationStepRollback, "", 0, time.Hour)
	if err != nil || !rollback.Activated || !strings.Contains(rollback.Evaluation.ReasonCodesJSON, "migration_rollback_to_closed_api") {
		t.Fatalf("rollback to a closed API whose health check failed: %+v %v", rollback.Evaluation, err)
	}
}

// A canary stuck because the large model went down can be abandoned: to the
// large model alone when it is ready again, otherwise to the small model alone
// on its PASS verdict. Finish and abandon check the small model still serves
// the revision the verdict judged.
func TestOpenModelMigrationCanBeAbandoned(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	m := newOpenModelMigration(t, ctx, s)
	pass := m.verdictAgainst(t, ctx, s, m.big, releaseguard.QualityPass, m.deployment.ActiveRevisionID)
	if stage, err := s.StageMigration(ctx, "global", m.endpoint.Name, MigrationStepCanary, pass.ID, 0, time.Hour); err != nil || !stage.Activated {
		t.Fatalf("canary: %+v %v", stage.Evaluation, err)
	}
	// The large model is ready: abandoning is a rollback to it.
	stage, err := s.StageMigration(ctx, "global", m.endpoint.Name, MigrationStepAbandon, "", 0, time.Hour)
	if err != nil || !stage.Activated || !strings.Contains(stage.Evaluation.ReasonCodesJSON, "migration_rollback_to_baseline") {
		t.Fatalf("abandon with the large model ready: %+v %v", stage.Evaluation, err)
	}
	if plan := activePlan(t, ctx, s, m.endpoint.Name); len(plan.Bindings) != 1 || plan.Bindings[0].BindingID != m.big.ID {
		t.Fatalf("after abandoning to the large model: %+v", plan)
	}

	// Canary again; then the large model goes down, rollback is refused, and
	// abandon leaves the small model alone.
	if stage, err = s.StageMigration(ctx, "global", m.endpoint.Name, MigrationStepCanary, pass.ID, 0, time.Hour); err != nil || !stage.Activated {
		t.Fatalf("second canary: %+v %v", stage.Evaluation, err)
	}
	if err = s.SetTargetHealth(ctx, m.bigTarget.ID, "unhealthy"); err != nil {
		t.Fatal(err)
	}
	if stage, err = s.StageMigration(ctx, "global", m.endpoint.Name, MigrationStepRollback, "", 0, time.Hour); err != nil || stage.Activated || !strings.Contains(stage.Evaluation.MetricsJSON, "wake it") {
		t.Fatalf("rollback with the large model down: %+v %v", stage.Evaluation, err)
	}
	if stage, err = s.StageMigration(ctx, "global", m.endpoint.Name, MigrationStepAbandon, "", 0, time.Hour); err != nil || !stage.Activated || !strings.Contains(stage.Evaluation.ReasonCodesJSON, "migration_abandoned_to_owned") {
		t.Fatalf("abandon with the large model down: %+v %v", stage.Evaluation, err)
	}
	if plan := activePlan(t, ctx, s, m.endpoint.Name); plan.MigrationVerdictID != "" || len(plan.Bindings) != 1 || plan.Bindings[0].BindingID != m.small.ID {
		t.Fatalf("after abandoning to the small model: %+v", plan)
	}
}

// Finish and abandon refuse when the small model now serves a revision the verdict did
// not judge, and the canary entry point says when the baseline is not routed.
func TestOpenModelMigrationFinishAndAbandonCheckTheJudgedRevision(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	m := newOpenModelMigration(t, ctx, s)
	pass := m.verdictAgainst(t, ctx, s, m.big, releaseguard.QualityPass, m.deployment.ActiveRevisionID)
	if err := s.SetEndpointState(ctx, "global", m.endpoint.ID, "degraded"); err != nil {
		t.Fatal(err)
	}
	if activated, _, err := s.StartMigrationCanary(ctx, "global", m.endpoint.Name, pass.ID); activated || !errors.Is(err, domain.ErrMigrationBaselineNotRouted) {
		t.Fatalf("a canary on an endpoint not routed on its baseline: %v %v", activated, err)
	}
	if err := s.SetEndpointState(ctx, "global", m.endpoint.ID, "serving"); err != nil {
		t.Fatal(err)
	}
	if activated, _, err := s.StartMigrationCanary(ctx, "global", m.endpoint.Name, pass.ID); !activated || err != nil {
		t.Fatalf("canary: %v %v", activated, err)
	}
	// The small model's revision is no longer the one judged (rolled out
	// during the canary), so it cannot be left serving alone.
	if _, err := s.ExecContext(ctx, `UPDATE deployments SET active_revision_id=NULL WHERE id=?`, m.deployment.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTargetHealth(ctx, m.bigTarget.ID, "unhealthy"); err != nil {
		t.Fatal(err)
	}
	stage, err := s.StageMigration(ctx, "global", m.endpoint.Name, MigrationStepAbandon, "", 0, time.Hour)
	if err != nil || stage.Activated || !strings.Contains(stage.Evaluation.ReasonCodesJSON, "migration_abandon_revision_not_judged") || !strings.Contains(stage.Evaluation.MetricsJSON, "put the judged revision back") {
		t.Fatalf("abandon to a revision the verdict did not judge: %+v %v", stage.Evaluation, err)
	}
}

// The cleanup sweep audits a held deployment once by looking up the event.
func TestAuditEventRecordedFindsOnlyTheSameEvent(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	if err := s.Audit(ctx, domain.AuditEvent{TenantID: "global", Actor: "managed-budget-guard", Action: "deployment.cleanup_held", ResourceType: "deployment", ResourceName: "qwen-big", Outcome: "held_for_migration:support-bot"}); err != nil {
		t.Fatal(err)
	}
	for name, test := range map[string]struct {
		tenant, outcome string
		want            bool
	}{
		"the same event":   {"global", "held_for_migration:support-bot", true},
		"another endpoint": {"global", "held_for_migration:other", false},
		"another tenant":   {"other-tenant", "held_for_migration:support-bot", false},
	} {
		if found, err := s.AuditEventRecorded(ctx, test.tenant, "deployment.cleanup_held", "deployment", "qwen-big", test.outcome); err != nil || found != test.want {
			t.Errorf("%s: found=%v err=%v", name, found, err)
		}
	}
}

// From primary, abandon never commits to the small model: with the large
// model down it is refused and names finish; with it ready it rolls back.
func TestOpenModelMigrationAbandonFromPrimaryNeverCommits(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	m := newOpenModelMigration(t, ctx, s)
	pass := m.verdictAgainst(t, ctx, s, m.big, releaseguard.QualityPass, m.deployment.ActiveRevisionID)
	if stage, err := s.StageMigration(ctx, "global", m.endpoint.Name, MigrationStepCanary, pass.ID, 0, time.Hour); err != nil || !stage.Activated {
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
		if err = s.RecordRequest(ctx, domain.InferenceRecord{RequestID: "big-abandon-" + string(rune('a'+index)) + m.suffix, TenantID: "global", EndpointID: m.endpoint.ID, BindingID: m.big.ID, DeploymentID: m.bigDeployment.ID, RevisionID: m.bigDeployment.ActiveRevisionID, OperationName: "chat", StartedAt: time.Now().UTC(), StatusCode: 200, LatencyMS: served * 2, TTFTMS: &served, InputTokens: &input, OutputTokens: &output, CachedInputTokens: &cached}); err != nil {
			t.Fatal(err)
		}
	}
	m.record(t, ctx, s, m.small, "small-abandon-1", 250, 100, 0, 20)
	m.record(t, ctx, s, m.small, "small-abandon-2", 260, 100, 0, 20)
	if stage, err := s.StageMigration(ctx, "global", m.endpoint.Name, MigrationStepPrimary, "", 0, time.Hour); err != nil || !stage.Activated {
		t.Fatalf("primary: %+v %v", stage.Evaluation, err)
	}

	// The large model down: abandon is refused and names the real choices.
	if err = s.SetTargetHealth(ctx, m.bigTarget.ID, "unhealthy"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.StageMigration(ctx, "global", m.endpoint.Name, MigrationStepAbandon, "", 0, time.Hour); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "migrate finish") || !strings.Contains(err.Error(), "roll back") {
		t.Fatalf("abandon from primary with the large model down: %v", err)
	}
	if plan := activePlan(t, ctx, s, m.endpoint.Name); plan.RoutingPolicy != "primary-fallback" || plan.MigrationVerdictID != pass.ID {
		t.Fatalf("a refused abandon moved traffic: %+v", plan)
	}

	// The large model ready again: abandon rolls back to it.
	if err = s.SetTargetHealth(ctx, m.bigTarget.ID, "healthy"); err != nil {
		t.Fatal(err)
	}
	stage, err := s.StageMigration(ctx, "global", m.endpoint.Name, MigrationStepAbandon, "", 0, time.Hour)
	if err != nil || !stage.Activated || !strings.Contains(stage.Evaluation.ReasonCodesJSON, "migration_rollback_to_baseline") || strings.Contains(stage.Evaluation.ReasonCodesJSON, "migration_finished") {
		t.Fatalf("abandon from primary with the large model ready: %+v %v", stage.Evaluation, err)
	}
	if plan := activePlan(t, ctx, s, m.endpoint.Name); plan.MigrationVerdictID != "" || len(plan.Bindings) != 1 || plan.Bindings[0].BindingID != m.big.ID {
		t.Fatalf("after abandoning from primary: %+v", plan)
	}
}
