package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/passport"
	"github.com/infercrane/infercrane/internal/qualityevidence"
	"github.com/infercrane/infercrane/internal/releaseguard"
)

// Migration switch steps.
const (
	MigrationStepCanary   = "canary"
	MigrationStepPrimary  = "primary"
	MigrationStepRollback = "rollback"
	// MigrationStepFinish keeps the owned deployment alone and ends the
	// migration: the baseline is no longer a fallback, and rollback ends.
	MigrationStepFinish = "finish"
	// MaxMigrationCanaryBasisPoints is the largest share of an endpoint's
	// traffic a canary sends to the owned deployment before Release Guard
	// has measured it on that endpoint: 5%.
	MaxMigrationCanaryBasisPoints = 500
)

// ErrMigrationRead marks a failure to read what a migration step depends on.
// It is a server error, never a refusal.
var ErrMigrationRead = errors.New("the migration's state could not be read")

// MigrationBindingReady reports whether a migration baseline (or the owned
// deployment) can serve now; see migrationBindingReady.
func (s *Store) MigrationBindingReady(ctx context.Context, tenant string, binding domain.BackendBinding) (bool, error) {
	return migrationBindingReady(ctx, s, tenant, binding)
}

// migrationRollbackEndpoint names an endpoint whose active plan is a
// migration that would roll back to the deployment, or "" when none would.
func migrationRollbackEndpoint(ctx context.Context, q queryRower, tenant, deploymentID string) (string, error) {
	var endpoint string
	err := q.QueryRowContext(ctx, `SELECT e.name FROM endpoints e JOIN serving_plans p ON p.id=e.active_serving_plan_id AND p.tenant_id=e.tenant_id JOIN migration_quality_verdicts v ON v.id=(p.spec_json::jsonb->>'migration_verdict_id') AND v.tenant_id=e.tenant_id JOIN backend_bindings b ON b.id=v.binding_id AND b.tenant_id=e.tenant_id WHERE e.tenant_id=? AND e.desired_state<>'deleted' AND b.kind='deployment' AND b.deployment_id=? ORDER BY e.name LIMIT 1`, tenant, deploymentID).Scan(&endpoint)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return endpoint, err
}

// migrationRollbackTargetError explains why a deployment that a migration
// would roll back to cannot stop serving yet.
func migrationRollbackTargetError(deployment, endpoint, action string) error {
	return fmt.Errorf("%w: deployment %s is the rollback target of endpoint %s's migration, so it cannot be %s while the migration is on; roll back (infercrane migrate rollback %s) or finish the migration (infercrane migrate finish %s) first", ErrConflict, deployment, endpoint, action, endpoint, endpoint)
}

// migrationVerdictEnvelope rebuilds the signed envelope of a stored verdict.
func migrationVerdictEnvelope(verdict domain.MigrationQualityVerdict) passport.Envelope {
	return passport.Envelope{PayloadJSON: verdict.PayloadJSON, Digest: verdict.PayloadDigest, Signature: verdict.Signature, PublicKey: verdict.PublicKey, Algorithm: verdict.Algorithm, KeyID: verdict.KeyID}
}

// checkMigrationVerdict verifies a stored verdict's signature, that the
// signed payload says what the row says, and that it is a PASS for this
// endpoint. It returns the signed payload, or why not.
func checkMigrationVerdict(verdict domain.MigrationQualityVerdict, endpointID string) (qualityevidence.MigrationVerdict, error) {
	payload, err := qualityevidence.DecodeMigrationVerdict(migrationVerdictEnvelope(verdict))
	if err != nil {
		return payload, err
	}
	if payload.BindingID != verdict.BindingID || payload.CandidateRevisionID != verdict.RevisionID || payload.Verdict != verdict.Verdict || payload.CampaignID != verdict.CampaignID {
		return payload, errors.New("the stored migration verdict does not match its signed payload")
	}
	if verdict.EndpointID != endpointID {
		return payload, errors.New("the migration verdict belongs to another endpoint")
	}
	if verdict.Verdict != releaseguard.QualityPass {
		return payload, fmt.Errorf("the migration verdict is %s, not PASS", verdict.Verdict)
	}
	return payload, nil
}

// checkMigrationBaseline compares what a verdict judged with what its
// baseline binding serves now. A closed API is named by its binding alone.
// An open model is pinned to the deployment and revision that answered the
// graded check; another revision there, or a verdict that does not name one,
// needs a new Proof.
func checkMigrationBaseline(payload qualityevidence.MigrationVerdict, kind, deploymentID, activeRevision string) error {
	if kind != "deployment" {
		return nil
	}
	if payload.BaselineDeploymentID == "" || payload.BaselineRevisionID == "" {
		return errors.New("the migration verdict does not name the baseline revision it judged; run a new Proof")
	}
	if payload.BaselineDeploymentID != deploymentID || payload.BaselineRevisionID != activeRevision {
		return errors.New("the baseline now serves another revision than the one the migration verdict judged; run a new Proof")
	}
	return nil
}

// migrationBindingReady reports whether a binding can serve now: a healthy
// closed-API target, or a live deployment with a healthy target or a ready,
// healthy replica of its active revision.
func migrationBindingReady(ctx context.Context, q queryRower, tenant string, binding domain.BackendBinding) (bool, error) {
	var ready int
	if binding.Kind == "external" {
		err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM targets WHERE id=? AND health='healthy'`, binding.TargetID).Scan(&ready)
		return ready > 0, err
	}
	err := q.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM deployment_targets dt JOIN targets t ON t.id=dt.target_id WHERE dt.deployment_id=d.id AND t.health='healthy')+(SELECT COUNT(*) FROM replicas r WHERE r.revision_id=d.active_revision_id AND r.lifecycle_state IN ('ready','active') AND r.health='healthy') FROM deployments d WHERE d.id=? AND d.tenant_id=? AND d.desired_state<>'deleted'`, binding.DeploymentID, tenant).Scan(&ready)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return ready > 0, err
}

type queryRower interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// migrationVerdictRow reads a verdict through a transaction or the store.
func migrationVerdictRow(ctx context.Context, q queryRower, tenant, id string) (domain.MigrationQualityVerdict, error) {
	return scanMigrationVerdict(q.QueryRowContext(ctx, `SELECT `+migrationVerdictColumns+` FROM migration_quality_verdicts WHERE tenant_id=? AND id=?`, tenant, id))
}

// validateMigrationPlan admits a plan that routes between a migration's
// baseline binding (a closed API's external binding, or a deployment the
// endpoint already serves) and an owned deployment binding only when it cites
// a signed PASS verdict for exactly that baseline binding and the owned
// deployment's active revision. The baseline is the binding the verdict
// names, never chosen by kind, and is never the owned deployment. In a
// primary-fallback plan the owned deployment is the primary.
func validateMigrationPlan(ctx context.Context, tx *tx, tenant string, plan domain.ServingPlan) error {
	verdict, err := migrationVerdictRow(ctx, tx, tenant, plan.MigrationVerdictID)
	if errors.Is(err, domain.ErrNotFound) {
		return fmt.Errorf("%w: migration verdict", ErrNotFound)
	}
	if err != nil {
		return err
	}
	payload, err := checkMigrationVerdict(verdict, plan.EndpointID)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrConflict, err)
	}
	baseline, owned := -1, -1
	for index, planned := range plan.Bindings {
		var kind, deploymentID, targetID, activeRevision string
		err = tx.QueryRowContext(ctx, `SELECT b.kind,COALESCE(b.deployment_id,''),COALESCE(b.target_id,''),COALESCE(d.active_revision_id,'') FROM backend_bindings b LEFT JOIN deployments d ON d.id=b.deployment_id AND d.desired_state<>'deleted' WHERE b.id=? AND b.endpoint_id=? AND b.tenant_id=?`, planned.BindingID, plan.EndpointID, tenant).Scan(&kind, &deploymentID, &targetID, &activeRevision)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: binding %s", ErrNotFound, planned.BindingID)
		}
		if err != nil {
			return err
		}
		switch {
		case planned.BindingID == verdict.BindingID && (kind == "external" || kind == "deployment" && deploymentID != verdict.DeploymentID):
			if err = checkMigrationBaseline(payload, kind, deploymentID, activeRevision); err != nil {
				return fmt.Errorf("%w: %v", ErrConflict, err)
			}
			baseline = index
		case kind == "deployment" && planned.BindingID != verdict.BindingID && deploymentID == verdict.DeploymentID && activeRevision == verdict.RevisionID:
			owned = index
		}
	}
	if baseline < 0 || owned < 0 {
		return fmt.Errorf("%w: a migration plan routes between the verdict's baseline binding and the verdict's revision, active on its deployment", ErrConflict)
	}
	if plan.RoutingPolicy == "primary-fallback" && plan.Bindings[owned].Priority > plan.Bindings[baseline].Priority {
		return fmt.Errorf("%w: in a migration primary-fallback plan the owned deployment is the primary and the baseline the fallback", ErrConflict)
	}
	return nil
}

// migrationTransition classifies the change from the active plan to the
// candidate plan as a step of a staged migration, or returns "" when it is
// none. baselineOf names the baseline binding of a migration plan: the binding
// its verdict judged against, a closed API's or a deployment's.
//
//   - canary:   [baseline] -> weighted [owned <= 5%, baseline], citing a PASS
//     verdict. No metric can exist for the owned binding on this endpoint
//     yet; the canary is how they are made.
//   - primary:  canary -> primary-fallback [owned, baseline] over the same two
//     bindings, guarded by per-binding metrics from the canary.
//   - rollback: any migration plan -> [baseline] on its own.
//   - finish:   primary -> [owned] on its own, without a verdict. The
//     baseline stops being a fallback and rollback ends.
func migrationTransition(resolved domain.ResolvedEndpoint, baselineOf func(domain.ServingPlan) string) (step, owned, baseline string) {
	active, candidate := resolved.ActivePlan, resolved.CandidatePlan
	if candidate == nil {
		return "", "", ""
	}
	pair := func(plan domain.ServingPlan) (string, string, bool) {
		if len(plan.Bindings) != 2 {
			return "", "", false
		}
		base := baselineOf(plan)
		first, second := plan.Bindings[0].BindingID, plan.Bindings[1].BindingID
		other := ""
		switch base {
		case "":
			return "", "", false
		case first:
			other = second
		case second:
			other = first
		default:
			return "", "", false
		}
		if other == base || planBinding(resolved, other).Kind != "deployment" {
			return "", "", false
		}
		return other, base, true
	}
	switch {
	case candidate.MigrationVerdictID != "" && candidate.RoutingPolicy == "weighted" && active.RoutingPolicy == "manual" && len(active.Bindings) == 1:
		ownedID, baselineID, ok := pair(*candidate)
		if ok && active.Bindings[0].BindingID == baselineID {
			return MigrationStepCanary, ownedID, baselineID
		}
	case candidate.MigrationVerdictID != "" && candidate.RoutingPolicy == "primary-fallback" && active.MigrationVerdictID != "" && active.RoutingPolicy == "weighted":
		ownedID, baselineID, ok := pair(*candidate)
		activeOwned, activeBaseline, activeOK := pair(active)
		if ok && activeOK && ownedID == activeOwned && baselineID == activeBaseline {
			return MigrationStepPrimary, ownedID, baselineID
		}
	case active.MigrationVerdictID != "" && candidate.MigrationVerdictID == "" && candidate.RoutingPolicy == "manual" && len(candidate.Bindings) == 1:
		ownedID, baselineID, ok := pair(active)
		switch {
		case ok && candidate.Bindings[0].BindingID == baselineID:
			return MigrationStepRollback, ownedID, baselineID
		case ok && candidate.Bindings[0].BindingID == ownedID && active.RoutingPolicy == "primary-fallback":
			return MigrationStepFinish, ownedID, baselineID
		}
	}
	return "", "", ""
}

// migrationBaselines names a migration plan's baseline binding from its
// verdict. A verdict that is not found falls back to the plan's one closed
// API binding, which is how plans were read before a baseline could be an
// open model; the verdict is checked again before any step is admitted. A
// verdict that cannot be read is an error, returned by the second function,
// never a plan without a baseline.
func (s *Store) migrationBaselines(ctx context.Context, tenant string, resolved domain.ResolvedEndpoint) (func(domain.ServingPlan) string, func() error) {
	read := map[string]string{}
	var readErr error
	return func(plan domain.ServingPlan) string {
		if plan.MigrationVerdictID != "" {
			if id, ok := read[plan.MigrationVerdictID]; ok {
				return id
			}
			verdict, err := s.MigrationVerdict(ctx, tenant, plan.MigrationVerdictID)
			switch {
			case err == nil && verdict.BindingID != "":
				read[plan.MigrationVerdictID] = verdict.BindingID
				return verdict.BindingID
			case err != nil && !errors.Is(err, domain.ErrNotFound):
				if readErr == nil {
					readErr = err
				}
				return ""
			}
		}
		external := ""
		for _, planned := range plan.Bindings {
			if planBinding(resolved, planned.BindingID).Kind == "external" {
				if external != "" {
					return ""
				}
				external = planned.BindingID
			}
		}
		return external
	}, func() error { return readErr }
}

func planBinding(resolved domain.ResolvedEndpoint, id string) domain.BackendBinding {
	for _, binding := range resolved.Bindings {
		if binding.ID == id {
			return binding
		}
	}
	return domain.BackendBinding{}
}

func canaryBasisPoints(plan domain.ServingPlan, owned string) int {
	total, share := 0, 0
	for _, binding := range plan.Bindings {
		total += binding.Weight
		if binding.BindingID == owned {
			share = binding.Weight
		}
	}
	if total == 0 {
		return 10000
	}
	return share * 10000 / total
}

// evaluateMigrationGuard decides a migration step. It returns ok=false when
// the endpoint's change is not a migration step.
func (s *Store) evaluateMigrationGuard(ctx context.Context, tenant string, resolved domain.ResolvedEndpoint, policy domain.EndpointReleaseGuardPolicy, window time.Duration) (domain.EndpointReleaseGuardEvaluation, bool, error) {
	baselineOf, readErr := s.migrationBaselines(ctx, tenant, resolved)
	step, ownedID, baselineID := migrationTransition(resolved, baselineOf)
	if err := readErr(); err != nil {
		return domain.EndpointReleaseGuardEvaluation{}, true, fmt.Errorf("%w: read the migration verdict: %v", ErrMigrationRead, err)
	}
	if step == "" {
		return domain.EndpointReleaseGuardEvaluation{}, false, nil
	}
	owned, external := planBinding(resolved, ownedID), planBinding(resolved, baselineID)
	externalMetrics, err := s.BindingMetrics(ctx, tenant, external, window)
	if err != nil {
		return domain.EndpointReleaseGuardEvaluation{}, true, err
	}
	topology := map[string]any{"migration_step": step, "owned_binding": owned.Name, "baseline_binding": external.Name}
	if external.Kind == "external" {
		topology["closed_api_binding"] = external.Name
	}
	record := func(decision string, reasons any, metrics map[string]any) (domain.EndpointReleaseGuardEvaluation, bool, error) {
		evaluation, recordErr := s.recordEndpointGuardEvaluation(ctx, tenant, resolved, policy, decision, reasons, metrics)
		return evaluation, true, recordErr
	}
	if step == MigrationStepRollback {
		// Going back to the baseline that served before is allowed while it
		// can still serve. A baseline scaled down or deleted would leave the
		// endpoint without a route, so traffic stays where it is.
		ready, readyErr := migrationBindingReady(ctx, s, tenant, external)
		if readyErr != nil {
			return domain.EndpointReleaseGuardEvaluation{}, true, fmt.Errorf("%w: %v", ErrMigrationRead, readyErr)
		}
		if !ready {
			return record("REJECT", []string{"migration_rollback_baseline_not_ready"}, map[string]any{"active": externalMetrics, "plan_topology": topology})
		}
		reason := "migration_rollback_to_closed_api"
		if external.Kind != "external" {
			reason = "migration_rollback_to_baseline"
		}
		return record("PASS", []string{reason}, map[string]any{"active": externalMetrics, "plan_topology": topology})
	}
	if step == MigrationStepFinish {
		// The owned deployment already leads; finishing removes the fallback,
		// so it must be able to serve on its own.
		ready, readyErr := migrationBindingReady(ctx, s, tenant, owned)
		if readyErr != nil {
			return domain.EndpointReleaseGuardEvaluation{}, true, fmt.Errorf("%w: %v", ErrMigrationRead, readyErr)
		}
		if !ready {
			return record("REJECT", []string{"migration_finish_owned_not_ready"}, map[string]any{"active": externalMetrics, "plan_topology": topology})
		}
		return record("PASS", []string{"migration_finished"}, map[string]any{"active": externalMetrics, "plan_topology": topology})
	}
	verdict, err := s.MigrationVerdict(ctx, tenant, resolved.CandidatePlan.MigrationVerdictID)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return domain.EndpointReleaseGuardEvaluation{}, true, err
	}
	verdictErr := err
	var payload qualityevidence.MigrationVerdict
	if verdictErr == nil {
		payload, verdictErr = checkMigrationVerdict(verdict, resolved.Endpoint.ID)
	}
	if verdictErr == nil {
		var activeRevision string
		if err = s.QueryRowContext(ctx, `SELECT COALESCE(active_revision_id,'') FROM deployments WHERE id=? AND tenant_id=?`, owned.DeploymentID, tenant).Scan(&activeRevision); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return domain.EndpointReleaseGuardEvaluation{}, true, err
		}
		if owned.DeploymentID != verdict.DeploymentID || activeRevision != verdict.RevisionID {
			verdictErr = errors.New("the owned deployment no longer serves the revision the verdict judged")
		}
	}
	if verdictErr == nil && external.Kind == "deployment" {
		var baselineRevision string
		if err = s.QueryRowContext(ctx, `SELECT COALESCE(active_revision_id,'') FROM deployments WHERE id=? AND tenant_id=? AND desired_state<>'deleted'`, external.DeploymentID, tenant).Scan(&baselineRevision); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return domain.EndpointReleaseGuardEvaluation{}, true, err
		}
		verdictErr = checkMigrationBaseline(payload, external.Kind, external.DeploymentID, baselineRevision)
	}
	topology["migration_verdict_id"] = resolved.CandidatePlan.MigrationVerdictID
	if verdictErr != nil {
		topology["migration_verdict"] = verdictErr.Error()
		return record("REJECT", []string{"migration_quality_verdict_invalid"}, map[string]any{"active": externalMetrics, "plan_topology": topology})
	}
	if step == MigrationStepCanary {
		if share := canaryBasisPoints(*resolved.CandidatePlan, ownedID); share > MaxMigrationCanaryBasisPoints {
			topology["canary_basis_points"] = share
			return record("REJECT", []string{"migration_canary_too_large"}, map[string]any{"active": externalMetrics, "plan_topology": topology})
		}
		// A weighted plan publishes only the routes that are ready. Without
		// the baseline's route the canary would take all traffic, so it waits
		// until the baseline is routed (the endpoint serves on it alone) and
		// ready.
		ready, readyErr := migrationBindingReady(ctx, s, tenant, external)
		if readyErr != nil {
			return domain.EndpointReleaseGuardEvaluation{}, true, fmt.Errorf("%w: %v", ErrMigrationRead, readyErr)
		}
		if resolved.Endpoint.ObservedState != "serving" || !ready {
			topology["endpoint_state"] = resolved.Endpoint.ObservedState
			return record("REJECT", []string{"migration_canary_baseline_not_routed"}, map[string]any{"active": externalMetrics, "plan_topology": topology})
		}
		// The owned deployment has served nothing on this endpoint yet. The
		// signed quality verdict admits a canary of at most 5%; its traffic
		// is what the next step is guarded on.
		return record("PASS", []string{"migration_canary_admitted_on_quality_verdict"}, map[string]any{"active": externalMetrics, "plan_topology": topology})
	}
	candidateMetrics, err := s.BindingMetrics(ctx, tenant, owned, window)
	if err != nil {
		return domain.EndpointReleaseGuardEvaluation{}, true, err
	}
	compatible := true
	externalMetrics.Compatible, candidateMetrics.Compatible = &compatible, &compatible
	externalMetrics.EvidenceID, candidateMetrics.EvidenceID = external.ID, owned.ID
	externalMetrics.CompatibilityEvidence = "signed migration quality verdict " + verdict.ID
	candidateMetrics.CompatibilityEvidence = externalMetrics.CompatibilityEvidence
	result := releaseguard.Evaluate(releaseguard.Input{Policy: endpointGuardPolicy(policy), Active: externalMetrics, Candidate: candidateMetrics})
	decision := map[string]string{"ACCEPT": "PASS", "REJECT": "REJECT", "WAIT": "INCONCLUSIVE"}[result.Decision]
	return record(decision, result.Reasons, map[string]any{"active": externalMetrics, "candidate": candidateMetrics, "plan_topology": topology})
}

// MigrationStage is the outcome of one staged-switch step.
type MigrationStage struct {
	Step       string                                `json:"step"`
	Plan       domain.ServingPlan                    `json:"-"`
	Evaluation domain.EndpointReleaseGuardEvaluation `json:"-"`
	Activated  bool                                  `json:"activated"`
}

// StageMigration takes one step of a staged switch from a baseline (a closed
// API, or an open model the endpoint already serves) to an owned deployment
// on an endpoint: it creates (or reuses) the step's plan,
// stages it as the candidate, evaluates Release Guard, and activates it on
// PASS. The caller refreshes routes after an activation.
func (s *Store) StageMigration(ctx context.Context, tenant, endpointName, step, verdictID string, canaryBasis int, window time.Duration) (MigrationStage, error) {
	resolved, err := s.ResolveEndpointForTenant(ctx, tenant, endpointName)
	if err != nil {
		return MigrationStage{}, err
	}
	stage := MigrationStage{Step: step}
	var plan domain.ServingPlan
	switch step {
	case MigrationStepCanary:
		if canaryBasis == 0 {
			canaryBasis = MaxMigrationCanaryBasisPoints
		}
		if canaryBasis < 1 || canaryBasis > MaxMigrationCanaryBasisPoints {
			return stage, fmt.Errorf("a canary sends 1 to %d basis points of traffic to the owned deployment", MaxMigrationCanaryBasisPoints)
		}
		verdict, verdictErr := s.MigrationVerdict(ctx, tenant, verdictID)
		if verdictErr != nil {
			return stage, verdictErr
		}
		owned, ownedErr := s.migrationOwnedBinding(ctx, tenant, resolved, verdict.DeploymentID)
		if ownedErr != nil {
			return stage, ownedErr
		}
		// Weighted routing hands out contiguous runs of picks per binding, so
		// the weights are reduced to their smallest equal ratio: 500:9500
		// would send the first 500 requests to the canary, 1:19 sends one in
		// every 20.
		ownedWeight, closedWeight := reducedWeights(canaryBasis, 10000-canaryBasis)
		plan = domain.ServingPlan{EndpointID: resolved.Endpoint.ID, RoutingPolicy: "weighted", MigrationVerdictID: verdict.ID, Bindings: []domain.ServingPlanBinding{{BindingID: owned.ID, Priority: 0, Weight: ownedWeight}, {BindingID: verdict.BindingID, Priority: 1, Weight: closedWeight}}}
	case MigrationStepPrimary:
		active := resolved.ActivePlan
		if active.MigrationVerdictID == "" || active.RoutingPolicy != "weighted" {
			return stage, fmt.Errorf("%w: the endpoint is not on a migration canary", ErrConflict)
		}
		if verdictID == "" {
			verdictID = active.MigrationVerdictID
		}
		verdict, verdictErr := s.MigrationVerdict(ctx, tenant, verdictID)
		if verdictErr != nil {
			return stage, verdictErr
		}
		owned, ownedErr := s.migrationOwnedBinding(ctx, tenant, resolved, verdict.DeploymentID)
		if ownedErr != nil {
			return stage, ownedErr
		}
		plan = domain.ServingPlan{EndpointID: resolved.Endpoint.ID, RoutingPolicy: "primary-fallback", MigrationVerdictID: verdict.ID, Bindings: []domain.ServingPlanBinding{{BindingID: owned.ID, Priority: 0, Weight: 100}, {BindingID: verdict.BindingID, Priority: 1, Weight: 100}}}
	case MigrationStepRollback:
		active := resolved.ActivePlan
		if active.MigrationVerdictID == "" {
			return stage, fmt.Errorf("%w: the endpoint is not on a migration plan", ErrConflict)
		}
		baselineOf, readErr := s.migrationBaselines(ctx, tenant, resolved)
		baselineID := baselineOf(active)
		if err = readErr(); err != nil {
			return stage, fmt.Errorf("%w: read the migration verdict: %v", ErrMigrationRead, err)
		}
		if baselineID == "" {
			return stage, fmt.Errorf("%w: the migration plan names no baseline to roll back to", ErrConflict)
		}
		plan = domain.ServingPlan{EndpointID: resolved.Endpoint.ID, RoutingPolicy: "manual", Bindings: []domain.ServingPlanBinding{{BindingID: baselineID, Priority: 0, Weight: 100}}}
	case MigrationStepFinish:
		active := resolved.ActivePlan
		if active.MigrationVerdictID == "" || active.RoutingPolicy != "primary-fallback" {
			return stage, fmt.Errorf("%w: the endpoint is not on a migration's primary step", ErrConflict)
		}
		baselineOf, readErr := s.migrationBaselines(ctx, tenant, resolved)
		baselineID := baselineOf(active)
		if err = readErr(); err != nil {
			return stage, fmt.Errorf("%w: read the migration verdict: %v", ErrMigrationRead, err)
		}
		ownedID := ""
		for _, planned := range active.Bindings {
			if planned.BindingID != baselineID {
				ownedID = planned.BindingID
			}
		}
		if baselineID == "" || ownedID == "" || len(active.Bindings) != 2 {
			return stage, fmt.Errorf("%w: the migration plan names no baseline and owned deployment", ErrConflict)
		}
		plan = domain.ServingPlan{EndpointID: resolved.Endpoint.ID, RoutingPolicy: "manual", Bindings: []domain.ServingPlanBinding{{BindingID: ownedID, Priority: 0, Weight: 100}}}
	default:
		return stage, errors.New("step must be canary, primary, rollback, or finish")
	}
	if plan, err = s.findOrCreatePlan(ctx, tenant, resolved, plan); err != nil {
		return stage, err
	}
	stage.Plan = plan
	if err = s.SetEndpointPlan(ctx, tenant, endpointName, plan.ID, "candidate"); err != nil {
		return stage, err
	}
	if stage.Evaluation, err = s.EvaluateEndpointReleaseGuard(ctx, tenant, endpointName, window); err != nil {
		return stage, err
	}
	if stage.Evaluation.Decision != "PASS" {
		return stage, nil
	}
	if err = s.SetEndpointPlan(ctx, tenant, endpointName, plan.ID, "active"); err != nil {
		return stage, err
	}
	stage.Activated = true
	return stage, nil
}

// migrationOwnedBinding returns the endpoint's traffic-managed binding to
// the deployment, creating it when the endpoint has none.
func (s *Store) migrationOwnedBinding(ctx context.Context, tenant string, resolved domain.ResolvedEndpoint, deploymentID string) (domain.BackendBinding, error) {
	for _, binding := range resolved.Bindings {
		if binding.Kind == "deployment" && binding.DeploymentID == deploymentID && binding.OwnershipMode != "observe-only" {
			return binding, nil
		}
	}
	suffix := deploymentID
	if len(suffix) > 12 {
		suffix = suffix[:12]
	}
	return s.CreateBackendBinding(ctx, tenant, domain.BackendBinding{EndpointID: resolved.Endpoint.ID, Name: "owned-" + suffix, Kind: "deployment", OwnershipMode: "traffic-managed", DeploymentID: deploymentID, ConfigJSON: "{}"})
}

// findOrCreatePlan returns the endpoint's existing plan with the same
// canonical spec, or creates it. Plans are immutable, so a step taken twice
// reuses its plan.
func (s *Store) findOrCreatePlan(ctx context.Context, tenant string, resolved domain.ResolvedEndpoint, plan domain.ServingPlan) (domain.ServingPlan, error) {
	_, body, err := normalizePlan(plan.RoutingPolicy, plan.Bindings, plan.MigrationVerdictID)
	if err != nil {
		return plan, err
	}
	sum := sha256.Sum256(body)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	plans, err := s.plansForEndpoint(ctx, tenant, resolved.Endpoint.ID)
	if err != nil {
		return plan, err
	}
	for _, existing := range plans {
		if existing.SpecDigest == digest {
			return existing, nil
		}
	}
	return s.CreateServingPlan(ctx, tenant, plan)
}

// StartMigrationCanary is the canary step a migration campaign's activation
// takes: at most 5% of the endpoint's traffic to the verdict's deployment.
func (s *Store) StartMigrationCanary(ctx context.Context, tenant, endpoint, verdictID string) (bool, string, error) {
	stage, err := s.StageMigration(ctx, tenant, endpoint, MigrationStepCanary, verdictID, MaxMigrationCanaryBasisPoints, time.Hour)
	return stage.Activated, stage.Evaluation.Decision, err
}

// reducedWeights divides two weights by their greatest common divisor.
func reducedWeights(left, right int) (int, int) {
	a, b := left, right
	for b != 0 {
		a, b = b, a%b
	}
	if a <= 1 {
		return left, right
	}
	return left / a, right / a
}
