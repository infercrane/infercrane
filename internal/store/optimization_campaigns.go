package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/optimizationcampaign"
)

const maxOptimizationEvidenceBytes = 1 << 20

func (s *Store) CreateOptimizationCampaign(ctx context.Context, campaign domain.OptimizationCampaign, candidates []domain.OptimizationCandidateRun) (domain.OptimizationCampaign, bool, error) {
	if err := validateOptimizationCampaign(campaign, candidates); err != nil {
		return campaign, false, err
	}
	requested := campaign
	tx, err := s.beginTx(ctx)
	if err != nil {
		return campaign, false, err
	}
	defer tx.Rollback()
	if campaign.ID == "" {
		campaign.ID, err = newID()
		if err != nil {
			return campaign, false, err
		}
	}
	stamp := now()
	if campaign.AgentID != "" {
		// A run on an agent's endpoint is measured by that agent: it must be
		// the tenant's own, and active.
		var agentState string
		lookupErr := tx.QueryRowContext(ctx, `SELECT state FROM agents WHERE tenant_id=? AND id=?`, campaign.TenantID, campaign.AgentID).Scan(&agentState)
		if errors.Is(lookupErr, sql.ErrNoRows) {
			return campaign, false, fmt.Errorf("%w: agent", domain.ErrNotFound)
		}
		if lookupErr != nil {
			return campaign, false, lookupErr
		}
		if agentState != "active" {
			return campaign, false, fmt.Errorf("%w: the endpoint's agent is revoked", domain.ErrConflict)
		}
	} else if campaign.Intent == optimizationcampaign.IntentEvolveEndpoint {
		var deploymentModel string
		lookupErr := tx.QueryRowContext(ctx, `SELECT model FROM deployments WHERE tenant_id=? AND name=? AND desired_state!='deleted'`, campaign.TenantID, campaign.TargetDeployment).Scan(&deploymentModel)
		if errors.Is(lookupErr, sql.ErrNoRows) {
			return campaign, false, fmt.Errorf("%w: target deployment", domain.ErrNotFound)
		}
		if lookupErr != nil {
			return campaign, false, lookupErr
		}
		if !optimizationcampaign.SameTargetModel(deploymentModel, campaign.ModelIdentity) {
			return campaign, false, fmt.Errorf("%w: the deployment serves %s, the run names %s", optimizationcampaign.ErrTargetModelMismatch, deploymentModel, campaign.ModelIdentity)
		}
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO optimization_campaigns(id,tenant_id,idempotency_key,input_digest,model_identity,objective,source,intent,target_deployment_name,target_endpoint_name,agent_id,state,proposal_json,max_candidates,origin_json,migration_baseline_kind,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,NULLIF(?,''),NULLIF(?,''),NULLIF(?,''),?,?::jsonb,?,NULLIF(?,'')::jsonb,NULLIF(?,''),?,?) ON CONFLICT(tenant_id,idempotency_key) DO NOTHING`, campaign.ID, campaign.TenantID, campaign.IdempotencyKey, campaign.InputDigest, campaign.ModelIdentity, campaign.Objective, campaign.Source, campaign.Intent, campaign.TargetDeployment, campaign.TargetEndpoint, campaign.AgentID, optimizationcampaign.CampaignAwaitingApproval, campaign.ProposalJSON, len(candidates), campaign.OriginJSON, campaign.MigrationBaselineKind, stamp, stamp)
	if err != nil {
		return campaign, false, err
	}
	count, _ := result.RowsAffected()
	if count == 0 {
		if err = tx.Rollback(); err != nil {
			return campaign, false, err
		}
		existing, lookupErr := s.OptimizationCampaignByIdempotencyKey(ctx, requested.TenantID, requested.IdempotencyKey)
		if lookupErr != nil {
			return campaign, false, lookupErr
		}
		if !optimizationcampaign.SameRequest(existing, requested, len(candidates)) {
			return existing, false, domain.ErrConflict
		}
		return existing, false, nil
	}
	for index := range candidates {
		candidate := candidates[index]
		candidate.ID, err = newID()
		if err != nil {
			return campaign, false, err
		}
		candidate.TenantID, candidate.CampaignID = campaign.TenantID, campaign.ID
		if _, err = tx.ExecContext(ctx, `INSERT INTO optimization_candidate_runs(id,tenant_id,campaign_id,proposal_candidate_id,rank,state,evidence_state,deployment_spec_json,predicted_evidence_json,actual_evidence_json,state_entered_at,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?::jsonb,?::jsonb,jsonb_build_object(?::text,?::text),?,?)`, candidate.ID, candidate.TenantID, candidate.CampaignID, candidate.ProposalCandidateID, candidate.Rank, optimizationcampaign.CandidateProposed, candidate.EvidenceState, candidate.DeploymentSpecJSON, candidate.PredictedEvidenceJSON, candidate.ActualEvidenceJSON, optimizationcampaign.CandidateProposed, stamp, stamp, stamp); err != nil {
			return campaign, false, err
		}
	}
	if err = tx.Commit(); err != nil {
		return campaign, false, err
	}
	created, err := s.OptimizationCampaign(ctx, campaign.TenantID, campaign.ID)
	return created, true, err
}

func validateOptimizationCampaign(campaign domain.OptimizationCampaign, candidates []domain.OptimizationCandidateRun) error {
	if campaign.TenantID == "" || campaign.IdempotencyKey == "" || len(campaign.IdempotencyKey) > 128 || len(campaign.InputDigest) != 64 || campaign.ModelIdentity == "" || campaign.Objective == "" || campaign.Source == "" || !boundedJSON(campaign.ProposalJSON) {
		return errors.New("complete immutable optimization campaign identity and proposal are required")
	}
	if campaign.OriginJSON != "" && (!boundedJSON(campaign.OriginJSON) || campaign.Intent != optimizationcampaign.IntentEvolveEndpoint) {
		return errors.New("a proposed run's origin must be bounded JSON on a run that evolves an endpoint")
	}
	if campaign.Intent != optimizationcampaign.IntentNewEndpoint && campaign.Intent != optimizationcampaign.IntentEvolveEndpoint {
		return errors.New("optimization campaign intent must be new_endpoint or evolve_endpoint")
	}
	// The same boundary as optimization_campaign_target_boundary: a new
	// endpoint names no target; an evolve_endpoint run names either the
	// deployment it evolves or an agent's endpoint and that agent.
	deployment, agentEndpoint := campaign.TargetDeployment != "", campaign.TargetEndpoint != "" && campaign.AgentID != ""
	halfAgent := (campaign.TargetEndpoint != "") != (campaign.AgentID != "")
	if halfAgent || campaign.Intent == optimizationcampaign.IntentNewEndpoint && (deployment || agentEndpoint) || campaign.Intent == optimizationcampaign.IntentEvolveEndpoint && deployment == agentEndpoint {
		return errors.New("new_endpoint cannot name a target; evolve_endpoint names a deployment, or an agent's endpoint and its agent")
	}
	if len(candidates) < 1 || len(candidates) > 100 {
		return errors.New("optimization campaign requires between 1 and 100 candidates")
	}
	seenIDs, seenRanks := map[string]struct{}{}, map[int]struct{}{}
	for _, candidate := range candidates {
		if candidate.ProposalCandidateID == "" || candidate.Rank < 1 || candidate.Rank > len(candidates) || !boundedJSON(candidate.DeploymentSpecJSON) || !boundedJSON(candidate.PredictedEvidenceJSON) || !boundedJSON(candidate.ActualEvidenceJSON) {
			return errors.New("complete bounded candidate identity, rank, deployment spec, and evidence are required")
		}
		if candidate.EvidenceState != "unmeasured" && candidate.EvidenceState != "modeled" {
			return errors.New("new candidates must start with unmeasured or modeled evidence")
		}
		if _, duplicate := seenIDs[candidate.ProposalCandidateID]; duplicate {
			return errors.New("candidate IDs must be unique")
		}
		if _, duplicate := seenRanks[candidate.Rank]; duplicate {
			return errors.New("candidate ranks must be unique")
		}
		seenIDs[candidate.ProposalCandidateID], seenRanks[candidate.Rank] = struct{}{}, struct{}{}
	}
	return nil
}

func boundedJSON(value string) bool {
	return len(value) > 0 && len(value) <= maxOptimizationEvidenceBytes && json.Valid([]byte(value))
}

func (s *Store) OptimizationCampaign(ctx context.Context, tenant, id string) (domain.OptimizationCampaign, error) {
	return s.optimizationCampaign(ctx, `tenant_id=? AND id=?`, tenant, id)
}

// RetriedOptimizationCampaign returns the run this request's idempotency key
// already made, when the request is the same one (optimizationcampaign.
// SameRequest, as CreateOptimizationCampaign decides it): found is then true.
// A key that made a run for another request is domain.ErrConflict, and a key
// that made none is found false.
func (s *Store) RetriedOptimizationCampaign(ctx context.Context, requested domain.OptimizationCampaign, setups int) (domain.OptimizationCampaign, bool, error) {
	if requested.TenantID == "" {
		requested.TenantID = "global"
	}
	existing, err := s.OptimizationCampaignByIdempotencyKey(ctx, requested.TenantID, requested.IdempotencyKey)
	if errors.Is(err, domain.ErrNotFound) {
		return domain.OptimizationCampaign{}, false, nil
	}
	if err != nil {
		return domain.OptimizationCampaign{}, false, err
	}
	if !optimizationcampaign.SameRequest(existing, requested, setups) {
		return existing, false, domain.ErrConflict
	}
	return existing, true, nil
}

func (s *Store) OptimizationCampaignByIdempotencyKey(ctx context.Context, tenant, key string) (domain.OptimizationCampaign, error) {
	return s.optimizationCampaign(ctx, `tenant_id=? AND idempotency_key=?`, tenant, key)
}

func (s *Store) optimizationCampaign(ctx context.Context, predicate string, values ...any) (domain.OptimizationCampaign, error) {
	row, err := scanOptimizationCampaign(s.QueryRowContext(ctx, `SELECT `+optimizationCampaignColumns+` FROM optimization_campaigns WHERE `+predicate, values...))
	if errors.Is(err, sql.ErrNoRows) {
		return row, domain.ErrNotFound
	}
	if err != nil {
		return row, err
	}
	row.Candidates, err = s.optimizationCandidates(ctx, row.TenantID, row.ID)
	return row, err
}

const optimizationCampaignColumns = `id,tenant_id,idempotency_key,input_digest,model_identity,objective,source,intent,COALESCE(target_deployment_name,''),COALESCE(target_endpoint_name,''),COALESCE(agent_id,''),state,proposal_json::text,max_candidates,approved_max_cost_usd,approval_expires_at,approved_by,approved_at,cancel_requested,failure_code,origin_json::text,COALESCE(migration_baseline_kind,''),created_at,updated_at`

// scanOptimizationCampaign reads one campaign row selected with
// optimizationCampaignColumns, without its candidates.
func scanOptimizationCampaign(scanner interface{ Scan(...any) error }) (domain.OptimizationCampaign, error) {
	var row domain.OptimizationCampaign
	var cost sql.NullFloat64
	var expiry, approvedAt, approvedBy, failure, origin sql.NullString
	var created, updated string
	if err := scanner.Scan(&row.ID, &row.TenantID, &row.IdempotencyKey, &row.InputDigest, &row.ModelIdentity, &row.Objective, &row.Source, &row.Intent, &row.TargetDeployment, &row.TargetEndpoint, &row.AgentID, &row.State, &row.ProposalJSON, &row.MaxCandidates, &cost, &expiry, &approvedBy, &approvedAt, &row.CancelRequested, &failure, &origin, &row.MigrationBaselineKind, &created, &updated); err != nil {
		return row, err
	}
	if cost.Valid {
		row.ApprovedMaxCostUSD = &cost.Float64
	}
	if expiry.Valid {
		value := parseTime(expiry.String)
		row.ApprovalExpiresAt = &value
	}
	if approvedAt.Valid {
		value := parseTime(approvedAt.String)
		row.ApprovedAt = &value
	}
	row.ApprovedBy, row.FailureCode, row.OriginJSON = approvedBy.String, failure.String, origin.String
	row.CreatedAt, row.UpdatedAt = parseTime(created), parseTime(updated)
	return row, nil
}

func (s *Store) OptimizationCampaigns(ctx context.Context, tenant string, limit int) ([]domain.OptimizationCampaign, error) {
	if limit < 1 || limit > 100 {
		limit = 20
	}
	rows, err := s.QueryContext(ctx, `SELECT id FROM optimization_campaigns WHERE tenant_id=? ORDER BY created_at DESC LIMIT ?`, tenant, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	out := make([]domain.OptimizationCampaign, 0, len(ids))
	for _, id := range ids {
		row, lookupErr := s.OptimizationCampaign(ctx, tenant, id)
		if lookupErr != nil {
			return nil, lookupErr
		}
		out = append(out, row)
	}
	return out, nil
}

const optimizationCandidateColumns = `id,tenant_id,campaign_id,proposal_candidate_id,rank,state,evidence_state,deployment_spec_json::text,predicted_evidence_json::text,actual_evidence_json::text,COALESCE(deployment_name,''),COALESCE(revision_id,''),COALESCE(benchmark_id,''),COALESCE(quality_evidence_id,''),COALESCE(lab_evaluation_id,''),COALESCE(release_guard_evaluation_id,''),COALESCE(optimized_artifact_id,''),COALESCE(failure_code,''),state_entered_at::text,measurement_progress::text,cost_quote::text,measurement_checkpoint::text,machine_replacements::text,created_at,updated_at`

func (s *Store) optimizationCandidates(ctx context.Context, tenant, campaignID string) ([]domain.OptimizationCandidateRun, error) {
	rows, err := s.QueryContext(ctx, `SELECT `+optimizationCandidateColumns+` FROM optimization_candidate_runs WHERE tenant_id=? AND campaign_id=? ORDER BY rank`, tenant, campaignID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanOptimizationCandidates(rows)
}

// scanOptimizationCandidates reads candidate rows selected with
// optimizationCandidateColumns, in the order the query returned them.
func scanOptimizationCandidates(rows *sql.Rows) ([]domain.OptimizationCandidateRun, error) {
	var out []domain.OptimizationCandidateRun
	for rows.Next() {
		var row domain.OptimizationCandidateRun
		var created, updated string
		if err := rows.Scan(&row.ID, &row.TenantID, &row.CampaignID, &row.ProposalCandidateID, &row.Rank, &row.State, &row.EvidenceState, &row.DeploymentSpecJSON, &row.PredictedEvidenceJSON, &row.ActualEvidenceJSON, &row.DeploymentName, &row.RevisionID, &row.BenchmarkID, &row.QualityEvidenceID, &row.LabEvaluationID, &row.ReleaseGuardEvaluationID, &row.OptimizedArtifactID, &row.FailureCode, &row.StateEnteredAtJSON, &row.MeasurementProgressJSON, &row.CostQuoteJSON, &row.MeasurementCheckpointJSON, &row.MachineReplacementsJSON, &created, &updated); err != nil {
			return nil, err
		}
		row.CreatedAt, row.UpdatedAt = parseTime(created), parseTime(updated)
		out = append(out, row)
	}
	return out, rows.Err()
}

func (s *Store) ApproveOptimizationCampaign(ctx context.Context, tenant, id, actor string, maxCostUSD float64, expiresAt time.Time) (domain.OptimizationCampaign, error) {
	if actor == "" || maxCostUSD <= 0 || maxCostUSD > 1_000_000 || math.IsNaN(maxCostUSD) || math.IsInf(maxCostUSD, 0) || !expiresAt.After(time.Now()) || expiresAt.After(time.Now().Add(24*time.Hour)) {
		return domain.OptimizationCampaign{}, errors.New("approval requires an actor, maximum cost in (0,1000000], and expiry within 24 hours")
	}
	stamp := now()
	result, err := s.ExecContext(ctx, `UPDATE optimization_campaigns SET state=?,approved_max_cost_usd=?,approval_expires_at=?,approved_by=?,approved_at=?,updated_at=? WHERE tenant_id=? AND id=? AND state=? AND cancel_requested=FALSE`, optimizationcampaign.CampaignApproved, maxCostUSD, expiresAt.UTC(), actor, stamp, stamp, tenant, id, optimizationcampaign.CampaignAwaitingApproval)
	if err != nil {
		return domain.OptimizationCampaign{}, err
	}
	count, _ := result.RowsAffected()
	if count == 0 {
		row, lookupErr := s.OptimizationCampaign(ctx, tenant, id)
		if lookupErr != nil {
			return row, lookupErr
		}
		// Retrying an approval expressed as a relative duration naturally
		// computes a slightly different absolute expiry. The first persisted
		// boundary remains authoritative; identical actor and cost retries are
		// idempotent and never extend paid-resource authority.
		if (row.State == optimizationcampaign.CampaignApproved || row.State == optimizationcampaign.CampaignRunning) && row.ApprovedBy == actor && row.ApprovedMaxCostUSD != nil && *row.ApprovedMaxCostUSD == maxCostUSD && row.ApprovalExpiresAt != nil && row.ApprovalExpiresAt.After(time.Now()) {
			return row, nil
		}
		return row, domain.ErrConflict
	}
	return s.OptimizationCampaign(ctx, tenant, id)
}

func (s *Store) CancelOptimizationCampaign(ctx context.Context, tenant, id string) (domain.OptimizationCampaign, error) {
	stamp := now()
	tx, err := s.beginTx(ctx)
	if err != nil {
		return domain.OptimizationCampaign{}, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE optimization_campaigns SET state=?,cancel_requested=TRUE,updated_at=? WHERE tenant_id=? AND id=? AND state NOT IN ('promoted','observed','cleaned')`, optimizationcampaign.CampaignCancelled, stamp, tenant, id)
	if err != nil {
		return domain.OptimizationCampaign{}, err
	}
	count, _ := result.RowsAffected()
	if count == 0 {
		var state string
		lookupErr := tx.QueryRowContext(ctx, `SELECT state FROM optimization_campaigns WHERE tenant_id=? AND id=?`, tenant, id).Scan(&state)
		if errors.Is(lookupErr, sql.ErrNoRows) {
			return domain.OptimizationCampaign{}, domain.ErrNotFound
		}
		if lookupErr != nil {
			return domain.OptimizationCampaign{}, lookupErr
		}
		if state == optimizationcampaign.CampaignCancelled {
			if err = tx.Commit(); err != nil {
				return domain.OptimizationCampaign{}, err
			}
			return s.OptimizationCampaign(ctx, tenant, id)
		}
		return domain.OptimizationCampaign{}, domain.ErrConflict
	}
	if _, err = tx.ExecContext(ctx, `UPDATE optimization_candidate_runs SET state=?,evidence_state='stale',state_entered_at=`+enteredState+`,updated_at=? WHERE tenant_id=? AND campaign_id=? AND state IN ('proposed','provisioning','ready','measuring','validating','ranked','qualified','guarding','guard_passed')`, optimizationcampaign.CandidateCancelled, optimizationcampaign.CandidateCancelled, optimizationcampaign.CandidateCancelled, stamp, stamp, tenant, id); err != nil {
		return domain.OptimizationCampaign{}, err
	}
	if err = tx.Commit(); err != nil {
		return domain.OptimizationCampaign{}, err
	}
	return s.OptimizationCampaign(ctx, tenant, id)
}

// setOptimizationCampaignState stores the aggregate state and records the
// change, so a decision stays readable after cleanup rewrites the state. The
// first failure code of a failed campaign is kept for the same reason.
func (s *Store) setOptimizationCampaignState(ctx context.Context, tenant, campaignID, state, failureCode, stamp string) error {
	transaction, err := s.beginTx(ctx)
	if err != nil {
		return err
	}
	defer transaction.Rollback()
	var previous string
	if err = transaction.QueryRowContext(ctx, `SELECT state FROM optimization_campaigns WHERE tenant_id=? AND id=? FOR UPDATE`, tenant, campaignID).Scan(&previous); errors.Is(err, sql.ErrNoRows) {
		return domain.ErrNotFound
	} else if err != nil {
		return err
	}
	if _, err = transaction.ExecContext(ctx, `UPDATE optimization_campaigns SET state=?,failure_code=COALESCE(failure_code,?),updated_at=? WHERE tenant_id=? AND id=?`, state, null(failureCode), stamp, tenant, campaignID); err != nil {
		return err
	}
	if previous != state {
		id, idErr := newID()
		if idErr != nil {
			return idErr
		}
		if _, err = transaction.ExecContext(ctx, `INSERT INTO optimization_campaign_transitions(id,tenant_id,campaign_id,from_state,to_state,created_at) VALUES(?,?,?,?,?,?)`, id, tenant, campaignID, previous, state, stamp); err != nil {
			return err
		}
	}
	return transaction.Commit()
}

// TransitionOptimizationCandidate is the fenced worker boundary. The caller
// must supply the state it observed; stale workers cannot overwrite newer
// evidence. Actual evidence is append-by-replacement only for the same legal
// transition and remains distinct from PredictedEvidenceJSON.
func (s *Store) TransitionOptimizationCandidate(ctx context.Context, tenant, campaignID, candidateID, from, to string, updates domain.OptimizationCandidateRun) (domain.OptimizationCandidateRun, error) {
	if err := optimizationcampaign.ValidateCandidateTransition(from, to); err != nil {
		return domain.OptimizationCandidateRun{}, err
	}
	if updates.ActualEvidenceJSON != "" && !boundedJSON(updates.ActualEvidenceJSON) {
		return domain.OptimizationCandidateRun{}, errors.New("actual evidence must be bounded valid JSON")
	}
	evidence, err := optimizationcampaign.EvidenceForState(to)
	if err != nil {
		return domain.OptimizationCandidateRun{}, err
	}
	if to == optimizationcampaign.CandidateReady && (updates.DeploymentName == "" || updates.RevisionID == "") {
		return domain.OptimizationCandidateRun{}, errors.New("ready candidate requires deployment and immutable revision identity")
	}
	if (to == optimizationcampaign.CandidateValidating || to == optimizationcampaign.CandidateRanked) && updates.BenchmarkID == "" {
		return domain.OptimizationCandidateRun{}, errors.New("measured candidate requires benchmark evidence")
	}
	if to == optimizationcampaign.CandidateRanked && updates.QualityEvidenceID == "" {
		return domain.OptimizationCandidateRun{}, errors.New("ranked candidate requires quality evidence")
	}
	if (to == optimizationcampaign.CandidateQualified || to == optimizationcampaign.CandidateGuarding || to == optimizationcampaign.CandidateRejected || to == optimizationcampaign.CandidateInconclusive) && from == optimizationcampaign.CandidateRanked && updates.LabEvaluationID == "" {
		return domain.OptimizationCandidateRun{}, errors.New("rank decision requires persisted Lab evaluation evidence")
	}
	if to == optimizationcampaign.CandidateGuardPassed && updates.ReleaseGuardEvaluationID == "" {
		return domain.OptimizationCandidateRun{}, errors.New("qualified candidate requires Release Guard evidence")
	}
	currentRows, err := s.optimizationCandidates(ctx, tenant, campaignID)
	if err != nil {
		return domain.OptimizationCandidateRun{}, err
	}
	var current domain.OptimizationCandidateRun
	for _, row := range currentRows {
		if row.ID == candidateID {
			current = row
			break
		}
	}
	if current.ID == "" {
		return domain.OptimizationCandidateRun{}, domain.ErrNotFound
	}
	if current.State != from {
		return current, domain.ErrConflict
	}
	var campaignIntent, campaignEndpoint, campaignAgent string
	if err = s.QueryRowContext(ctx, `SELECT intent,COALESCE(target_endpoint_name,''),COALESCE(agent_id,'') FROM optimization_campaigns WHERE tenant_id=? AND id=?`, tenant, campaignID).Scan(&campaignIntent, &campaignEndpoint, &campaignAgent); err != nil {
		return current, err
	}
	if to == optimizationcampaign.CandidateQualified && campaignIntent != optimizationcampaign.IntentNewEndpoint {
		return current, errors.New("only a new-endpoint campaign may qualify without Release Guard")
	}
	if to == optimizationcampaign.CandidateGuarding && campaignIntent != optimizationcampaign.IntentEvolveEndpoint {
		return current, errors.New("only an evolve-endpoint campaign may enter Release Guard")
	}
	if current.OptimizedArtifactID != "" && updates.OptimizedArtifactID != "" && current.OptimizedArtifactID != updates.OptimizedArtifactID {
		return current, errors.New("optimized artifact identity is immutable once attached to a candidate")
	}
	if current.QualityEvidenceID != "" && updates.QualityEvidenceID != "" && current.QualityEvidenceID != updates.QualityEvidenceID {
		return current, errors.New("quality evidence identity is immutable once attached to a candidate")
	}
	if current.LabEvaluationID != "" && updates.LabEvaluationID != "" && current.LabEvaluationID != updates.LabEvaluationID {
		return current, errors.New("Lab evaluation identity is immutable once attached to a candidate")
	}
	effectiveArtifactID, effectiveQualityID := current.OptimizedArtifactID, current.QualityEvidenceID
	effectiveDeploymentName, effectiveRevisionID := current.DeploymentName, current.RevisionID
	if updates.OptimizedArtifactID != "" {
		effectiveArtifactID = updates.OptimizedArtifactID
	}
	if updates.QualityEvidenceID != "" {
		effectiveQualityID = updates.QualityEvidenceID
	}
	if updates.DeploymentName != "" {
		effectiveDeploymentName = updates.DeploymentName
	}
	if updates.RevisionID != "" {
		effectiveRevisionID = updates.RevisionID
	}
	if to == optimizationcampaign.CandidateQualified && effectiveQualityID == "" {
		return current, errors.New("qualified new-endpoint candidate requires quality evidence")
	}
	var revisionArtifactID string
	if to == optimizationcampaign.CandidateReady && campaignAgent != "" {
		// A setup an agent measures has no deployment revision: its identity
		// is the setup itself, on the run's endpoint.
		if !agentSetupIdentity.MatchString(effectiveRevisionID) || effectiveDeploymentName != campaignEndpoint || effectiveArtifactID != "" {
			return current, errors.New("a setup an agent measures is named by its agent identity on the run's endpoint")
		}
	} else if to == optimizationcampaign.CandidateReady {
		var revisionDeploymentName string
		lookupErr := s.QueryRowContext(ctx, `SELECT d.name,COALESCE(r.model_artifact_id,'') FROM deployment_revisions r JOIN deployments d ON d.id=r.deployment_id WHERE d.tenant_id=? AND r.id=?`, tenant, effectiveRevisionID).Scan(&revisionDeploymentName, &revisionArtifactID)
		if errors.Is(lookupErr, sql.ErrNoRows) {
			return current, fmt.Errorf("%w: candidate revision", domain.ErrNotFound)
		}
		if lookupErr != nil {
			return current, lookupErr
		}
		if revisionDeploymentName != effectiveDeploymentName {
			return current, errors.New("candidate deployment and revision identity do not match")
		}
	}
	if effectiveArtifactID != "" {
		artifact, _, lookupErr := s.OptimizedArtifact(ctx, tenant, effectiveArtifactID)
		if lookupErr != nil {
			return current, fmt.Errorf("optimized artifact: %w", lookupErr)
		}
		if artifact.State != "ready" {
			return current, errors.New("candidate optimized artifact must have an immutable ready build attestation")
		}
		if to == optimizationcampaign.CandidateReady && (revisionArtifactID == "" || artifact.BaseModelArtifactID != revisionArtifactID) {
			return current, errors.New("candidate optimized artifact base model does not match the immutable deployment revision artifact")
		}
		if (to == optimizationcampaign.CandidateQualified || to == optimizationcampaign.CandidateGuardPassed || to == optimizationcampaign.CandidatePromoted) && (effectiveQualityID == "" || artifact.EvidenceState != "qualified" || artifact.QualityEvidenceID != effectiveQualityID) {
			return current, errors.New("optimized artifact candidate requires matching qualified semantic evidence before Release Guard can pass")
		}
	}
	stamp := now()
	cleanup := to == optimizationcampaign.CandidateCleaned
	// Expired approval is the reason the coordinator fails an active
	// candidate. Failing only removes authority, so the expiry fence must not
	// block it, or the candidate never reaches cleanup and its paid resources
	// stay allocated.
	failClosed := to == optimizationcampaign.CandidateFailed
	result, err := s.ExecContext(ctx, `UPDATE optimization_candidate_runs c SET state=?,state_entered_at=`+enteredStateAs("c")+`,evidence_state=CASE WHEN c.evidence_state='modeled' AND ?='unmeasured' THEN 'modeled' ELSE ? END,actual_evidence_json=COALESCE(NULLIF(?,'')::jsonb,c.actual_evidence_json),deployment_name=COALESCE(NULLIF(?,''),c.deployment_name),revision_id=COALESCE(NULLIF(?,''),c.revision_id),benchmark_id=COALESCE(NULLIF(?,''),c.benchmark_id),quality_evidence_id=COALESCE(NULLIF(?,''),c.quality_evidence_id),lab_evaluation_id=COALESCE(NULLIF(?,''),c.lab_evaluation_id),release_guard_evaluation_id=COALESCE(NULLIF(?,''),c.release_guard_evaluation_id),optimized_artifact_id=COALESCE(NULLIF(?,''),c.optimized_artifact_id),failure_code=COALESCE(NULLIF(?,''),c.failure_code),updated_at=? FROM optimization_campaigns campaign WHERE c.tenant_id=? AND c.campaign_id=? AND c.id=? AND c.state=? AND campaign.id=c.campaign_id AND campaign.tenant_id=c.tenant_id AND ((? AND campaign.state IN ('running','ranked','qualified','guard_passed','rejected','inconclusive','promoted','observed','cancelled','failed','cleaned')) OR (NOT ? AND campaign.state IN ('approved','running','ranked','qualified','guard_passed','rejected','inconclusive','promoted','observed') AND campaign.cancel_requested=FALSE AND (? OR campaign.approval_expires_at>NOW())))`, to, to, to, stamp, evidence, evidence, updates.ActualEvidenceJSON, updates.DeploymentName, updates.RevisionID, updates.BenchmarkID, updates.QualityEvidenceID, updates.LabEvaluationID, updates.ReleaseGuardEvaluationID, updates.OptimizedArtifactID, updates.FailureCode, stamp, tenant, campaignID, candidateID, from, cleanup, cleanup, failClosed)
	if err != nil {
		return domain.OptimizationCandidateRun{}, err
	}
	count, _ := result.RowsAffected()
	if count == 0 {
		return domain.OptimizationCandidateRun{}, domain.ErrConflict
	}
	rows, err := s.optimizationCandidates(ctx, tenant, campaignID)
	if err != nil {
		return domain.OptimizationCandidateRun{}, err
	}
	states := make([]string, 0, len(rows))
	for _, row := range rows {
		states = append(states, row.State)
	}
	campaignState, stateErr := optimizationcampaign.AggregateState(states)
	if stateErr != nil {
		return domain.OptimizationCandidateRun{}, stateErr
	}
	failureCode := ""
	if campaignState == optimizationcampaign.CampaignFailed {
		for _, row := range rows {
			if row.State == optimizationcampaign.CandidateFailed && row.FailureCode != "" {
				failureCode = row.FailureCode
				break
			}
		}
	}
	if err = s.setOptimizationCampaignState(ctx, tenant, campaignID, campaignState, failureCode, stamp); err != nil {
		return domain.OptimizationCandidateRun{}, err
	}
	for _, row := range rows {
		if row.ID == candidateID {
			return row, nil
		}
	}
	return domain.OptimizationCandidateRun{}, fmt.Errorf("%w: candidate", domain.ErrNotFound)
}

// enteredState records the first time a candidate enters a state. Candidate
// states never repeat, so an existing entry is kept rather than overwritten.
// Its placeholders are the state twice, then the timestamp. The jsonb ?
// operator is avoided because rebind treats every question mark as a
// placeholder.
var enteredState = enteredStateAs("optimization_candidate_runs")

func enteredStateAs(table string) string {
	return `CASE WHEN ` + table + `.state_entered_at->>? IS NOT NULL THEN ` + table + `.state_entered_at ELSE ` + table + `.state_entered_at || jsonb_build_object(?::text,?::text) END`
}

// maxMeasurementProgressBytes bounds one candidate's live measurement record.
// A measurement has at most a few warmups and interleaved runs.
const maxMeasurementProgressBytes = 32 << 10

// RecordOptimizationMeasurementProgress replaces a measuring candidate's live
// measurement record. It writes only while the candidate is measuring, so a
// late write from a superseded worker cannot overwrite a finished candidate;
// it reports whether the record was written.
func (s *Store) RecordOptimizationMeasurementProgress(ctx context.Context, tenant, campaignID, candidateID, progressJSON string) (bool, error) {
	if len(progressJSON) > maxMeasurementProgressBytes || !json.Valid([]byte(progressJSON)) {
		return false, errors.New("measurement progress must be bounded valid JSON")
	}
	result, err := s.ExecContext(ctx, `UPDATE optimization_candidate_runs SET measurement_progress=?::jsonb WHERE tenant_id=? AND campaign_id=? AND id=? AND state=?`, progressJSON, tenant, campaignID, candidateID, optimizationcampaign.CandidateMeasuring)
	if err != nil {
		return false, err
	}
	count, _ := result.RowsAffected()
	return count > 0, nil
}

// maxMeasurementCheckpointBytes bounds one candidate's resumable measurement.
// It holds the AIPerf summaries of a bounded number of runs and
// interruptions.
const maxMeasurementCheckpointBytes = 256 << 10

// RecordOptimizationMeasurementCheckpoint replaces a measuring candidate's
// resumable measurement. Like the progress record it is written only while
// the candidate is measuring and never moves updated_at, so evidence adoption
// keeps comparing benchmark rows with the last state transition. It reports
// whether the checkpoint was written.
func (s *Store) RecordOptimizationMeasurementCheckpoint(ctx context.Context, tenant, campaignID, candidateID, checkpointJSON string) (bool, error) {
	if len(checkpointJSON) > maxMeasurementCheckpointBytes || !json.Valid([]byte(checkpointJSON)) {
		return false, errors.New("measurement checkpoint must be bounded valid JSON")
	}
	result, err := s.ExecContext(ctx, `UPDATE optimization_candidate_runs SET measurement_checkpoint=?::jsonb WHERE tenant_id=? AND campaign_id=? AND id=? AND state=?`, checkpointJSON, tenant, campaignID, candidateID, optimizationcampaign.CandidateMeasuring)
	if err != nil {
		return false, err
	}
	count, _ := result.RowsAffected()
	return count > 0, nil
}

// RecordOptimizationMachineReplacement adds or updates the entry for one lost
// replica on the candidate that owns the machine. The entry is keyed by
// lost_replica_id, so a retried recovery updates its own entry and can never
// count one lost machine twice. A new entry is refused once limit entries
// other than given_up markers exist; an existing entry can always be
// updated.
func (s *Store) RecordOptimizationMachineReplacement(ctx context.Context, tenant, campaignID, candidateID, entryJSON string, limit int) (string, error) {
	var entry struct {
		LostReplicaID string `json:"lost_replica_id"`
	}
	if len(entryJSON) > 4096 || json.Unmarshal([]byte(entryJSON), &entry) != nil || entry.LostReplicaID == "" || limit < 1 {
		return "", errors.New("machine replacement must be bounded JSON naming the lost replica")
	}
	var updated string
	err := s.QueryRowContext(ctx, `UPDATE optimization_candidate_runs SET machine_replacements = CASE
  WHEN EXISTS (SELECT 1 FROM jsonb_array_elements(machine_replacements) existing WHERE existing->>'lost_replica_id' = ?)
    THEN (SELECT COALESCE(jsonb_agg(CASE WHEN existing->>'lost_replica_id' = ? THEN existing || ?::jsonb ELSE existing END ORDER BY position), '[]'::jsonb) FROM jsonb_array_elements(machine_replacements) WITH ORDINALITY AS item(existing, position))
  ELSE machine_replacements || jsonb_build_array(?::jsonb) END
WHERE tenant_id=? AND campaign_id=? AND id=? AND (EXISTS (SELECT 1 FROM jsonb_array_elements(machine_replacements) existing WHERE existing->>'lost_replica_id' = ?) OR (SELECT count(*) FROM jsonb_array_elements(machine_replacements) existing WHERE existing->>'state' IS DISTINCT FROM 'given_up') < ?)
RETURNING machine_replacements::text`, entry.LostReplicaID, entry.LostReplicaID, entryJSON, entryJSON, tenant, campaignID, candidateID, entry.LostReplicaID, limit).Scan(&updated)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrConflict
	}
	return updated, err
}

// RecordOptimizationCandidateCostQuote keeps the first sourced quote that
// authorized a candidate's provider mutation. Later retries re-authorize with
// fresh quotes but never replace the rate the candidate was bound to.
func (s *Store) RecordOptimizationCandidateCostQuote(ctx context.Context, tenant, campaignID, candidateID, quoteJSON string) error {
	if len(quoteJSON) > 4096 || !json.Valid([]byte(quoteJSON)) {
		return errors.New("cost quote must be bounded valid JSON")
	}
	_, err := s.ExecContext(ctx, `UPDATE optimization_candidate_runs SET cost_quote=?::jsonb WHERE tenant_id=? AND campaign_id=? AND id=? AND cost_quote='{}'::jsonb`, quoteJSON, tenant, campaignID, candidateID)
	return err
}

// OptimizationReplicaSpans returns when each replica of a candidate's capacity
// was created and, once deleted, when it was removed. A revision selects the
// replicas of that exact revision; otherwise every replica of the named
// deployment created at or after since is returned.
func (s *Store) OptimizationReplicaSpans(ctx context.Context, tenant, deploymentName, revisionID string, since time.Time) ([]domain.ReplicaSpan, error) {
	query := `SELECT r.id,r.created_at,CASE WHEN r.lifecycle_state='deleted' THEN r.updated_at END FROM replicas r JOIN deployments d ON d.id=r.deployment_id AND d.tenant_id=r.tenant_id WHERE r.tenant_id=? AND r.revision_id=? ORDER BY r.created_at`
	values := []any{tenant, revisionID}
	if revisionID == "" {
		query = `SELECT r.id,r.created_at,CASE WHEN r.lifecycle_state='deleted' THEN r.updated_at END FROM replicas r JOIN deployments d ON d.id=r.deployment_id AND d.tenant_id=r.tenant_id WHERE r.tenant_id=? AND d.name=? AND d.created_at>=? ORDER BY r.created_at`
		values = []any{tenant, deploymentName, since.UTC()}
	}
	rows, err := s.QueryContext(ctx, query, values...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.ReplicaSpan
	for rows.Next() {
		var span domain.ReplicaSpan
		var created string
		var ended sql.NullString
		if err = rows.Scan(&span.ReplicaID, &created, &ended); err != nil {
			return nil, err
		}
		span.CreatedAt = parseTime(created)
		if ended.Valid {
			value := parseTime(ended.String)
			span.DeletedAt = &value
		}
		out = append(out, span)
	}
	return out, rows.Err()
}
