package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/optimizationcampaign"
	"github.com/infercrane/infercrane/internal/workflows"
)

// The change report (internal/changereport) reads what was already recorded
// about the changes tried in a time window. Every reader below is read-only,
// filters by tenant, and is bounded by a limit or by maxEvidenceIDs. Each
// runs on an index that exists: none scans a table by a column without one.

// rolloutEventTypes are the deployment events that record a rollout decision.
var rolloutEventTypes = []string{domain.RolloutEventPromoted, domain.RolloutEventRejected, domain.RolloutEventRolledBack, domain.RolloutEventAutoRolledBack}

// undoEventTypes are the rollout decisions that take a revision out of
// service.
var undoEventTypes = []string{domain.RolloutEventRolledBack, domain.RolloutEventAutoRolledBack}

func changeReportLimit(limit int) int {
	if limit < 1 || limit > 1000 {
		return 200
	}
	return limit
}

// activityStates are the states whose entry is a moment in a setup's life
// that a change report places it by. Cleanup is left out: a run that was
// only cleaned up inside a window decided nothing in it.
var activityStates = []string{"provisioning", "ready", "measuring", "validating", "ranked", "qualified", "guarding", "guard_passed", "rejected", "inconclusive", "promoted", "observed", "failed", "cancelled"}

// OptimizationCampaignActivityBetween returns the tenant's optimization runs
// in which a setup entered a state inside the window, with the latest such
// moment, newest first. It orders runs by when their setups were decided,
// not by the run's last change: cleaning a run up changes the run and
// decides nothing. A setup with no recorded state history counts by its own
// last change. The read goes from the tenant's runs that changed since the
// window began (optimization_campaigns_tenant_created_idx) to their setups
// (optimization_candidate_runs_campaign_rank_idx).
func (s *Store) OptimizationCampaignActivityBetween(ctx context.Context, tenant string, since, until time.Time, limit int) ([]domain.CampaignActivity, error) {
	if tenant == "" {
		tenant = "global"
	}
	from, to := since.UTC().Format(time.RFC3339Nano), until.UTC().Format(time.RFC3339Nano)
	rows, err := s.QueryContext(ctx, `SELECT c.campaign_id,MAX(m.at) AS latest FROM optimization_campaigns p JOIN optimization_candidate_runs c ON c.tenant_id=p.tenant_id AND c.campaign_id=p.id CROSS JOIN LATERAL (SELECT (e.value)::timestamptz AS at FROM jsonb_each_text(c.state_entered_at) e WHERE e.key=ANY(?) UNION ALL SELECT c.updated_at WHERE c.state_entered_at='{}'::jsonb) m WHERE p.tenant_id=? AND p.updated_at>=? AND p.created_at<=? AND m.at>=? AND m.at<=? GROUP BY c.campaign_id ORDER BY latest DESC,c.campaign_id LIMIT ?`, activityStates, tenant, from, to, from, to, changeReportLimit(limit))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.CampaignActivity
	for rows.Next() {
		var row domain.CampaignActivity
		var at time.Time
		if err = rows.Scan(&row.CampaignID, &at); err != nil {
			return nil, err
		}
		row.At = at.UTC()
		out = append(out, row)
	}
	return out, rows.Err()
}

// OptimizationCampaignsByIDs returns the tenant's optimization runs with the
// given IDs and their setups, keyed by ID, in two reads whatever their
// number. An unknown ID, or another tenant's, is absent from the map.
func (s *Store) OptimizationCampaignsByIDs(ctx context.Context, tenant string, ids []string) (map[string]domain.OptimizationCampaign, error) {
	if tenant == "" {
		tenant = "global"
	}
	unique, err := evidenceIDs(ids, "optimization run")
	if err != nil {
		return nil, err
	}
	out := make(map[string]domain.OptimizationCampaign, len(unique))
	if len(unique) == 0 {
		return out, nil
	}
	rows, err := s.QueryContext(ctx, `SELECT `+optimizationCampaignColumns+` FROM optimization_campaigns WHERE tenant_id=? AND id=ANY(?)`, tenant, unique)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		row, scanErr := scanOptimizationCampaign(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out[row.ID] = row
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	candidateRows, err := s.QueryContext(ctx, `SELECT `+optimizationCandidateColumns+` FROM optimization_candidate_runs WHERE tenant_id=? AND campaign_id=ANY(?) ORDER BY campaign_id,rank`, tenant, unique)
	if err != nil {
		return nil, err
	}
	defer candidateRows.Close()
	candidates, err := scanOptimizationCandidates(candidateRows)
	if err != nil {
		return nil, err
	}
	for _, candidate := range candidates {
		if campaign, found := out[candidate.CampaignID]; found {
			campaign.Candidates = append(campaign.Candidates, candidate)
			out[candidate.CampaignID] = campaign
		}
	}
	return out, nil
}

// OptimizationCampaignsOfRevisions returns, by revision ID, the tenant's
// optimization run that measured a setup as that revision of one of the
// given deployments, so a rollout decision on a revision can be read with
// the run that proved it. Only a run that improves a deployment measures its
// setups as that deployment's revisions, so the read goes from those runs to
// their setups: it never scans setups by revision.
func (s *Store) OptimizationCampaignsOfRevisions(ctx context.Context, tenant string, deploymentNames, revisionIDs []string) (map[string]string, error) {
	if tenant == "" {
		tenant = "global"
	}
	names, err := evidenceIDs(deploymentNames, "deployment")
	if err != nil {
		return nil, err
	}
	revisions, err := evidenceIDs(revisionIDs, "revision")
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	if len(names) == 0 || len(revisions) == 0 {
		return out, nil
	}
	rows, err := s.QueryContext(ctx, `SELECT c.revision_id,c.campaign_id FROM optimization_campaigns p JOIN optimization_candidate_runs c ON c.tenant_id=p.tenant_id AND c.campaign_id=p.id WHERE p.tenant_id=? AND p.target_deployment_name=ANY(?) AND c.revision_id=ANY(?)`, tenant, names, revisions)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var revision, campaign string
		if err = rows.Scan(&revision, &campaign); err != nil {
			return nil, err
		}
		out[revision] = campaign
	}
	return out, rows.Err()
}

// RolloutEventsBetween returns the rollout decisions recorded on the tenant's
// deployments inside the window, newest first: promotions, rejections, and
// rollbacks by a person or by Release Guard. A deleted deployment's events
// stay readable while its rows exist.
func (s *Store) RolloutEventsBetween(ctx context.Context, tenant string, since, until time.Time, limit int) ([]domain.RolloutEvent, error) {
	if tenant == "" {
		tenant = "global"
	}
	rows, err := s.QueryContext(ctx, `SELECT e.id,e.deployment_id,d.name,e.event_type,e.payload_json::text,e.created_at FROM deployment_events e JOIN deployments d ON d.id=e.deployment_id WHERE d.tenant_id=? AND e.event_type=ANY(?) AND e.created_at>=? AND e.created_at<=? ORDER BY e.created_at DESC,e.id DESC LIMIT ?`, tenant, rolloutEventTypes, since.UTC().Format(time.RFC3339Nano), until.UTC().Format(time.RFC3339Nano), changeReportLimit(limit))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.RolloutEvent
	for rows.Next() {
		event, scanErr := scanRolloutEvent(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, event)
	}
	return out, rows.Err()
}

func scanRolloutEvent(row interface{ Scan(...any) error }, leading ...any) (domain.RolloutEvent, error) {
	var event domain.RolloutEvent
	var payload, created string
	if err := row.Scan(append(leading, &event.ID, &event.DeploymentID, &event.DeploymentName, &event.Type, &payload, &created)...); err != nil {
		return event, err
	}
	event.CreatedAt = parseTime(created)
	event.RevisionID, event.RestoredRevisionID, event.Reason = rolloutEventSubject(event.Type, payload)
	return event, nil
}

// rolloutEventSubject reads the revision a rollout event is about from its
// payload. A promotion and a rejection name it as revision_id. A rollback
// names the revision it restored as revision_id and the one it took out of
// service as previous_revision_id (a person's rollback) or failed_revision_id
// (Release Guard's). A payload that cannot be read leaves the fields empty.
func rolloutEventSubject(eventType, payload string) (revisionID, restoredRevisionID, reason string) {
	var fields struct {
		RevisionID         string `json:"revision_id"`
		PreviousRevisionID string `json:"previous_revision_id"`
		FailedRevisionID   string `json:"failed_revision_id"`
		Reason             string `json:"reason"`
	}
	if json.Unmarshal([]byte(payload), &fields) != nil {
		return "", "", ""
	}
	switch eventType {
	case domain.RolloutEventRolledBack:
		return fields.PreviousRevisionID, fields.RevisionID, fields.Reason
	case domain.RolloutEventAutoRolledBack:
		return fields.FailedRevisionID, fields.RevisionID, fields.Reason
	}
	return fields.RevisionID, "", fields.Reason
}

// RevisionRollouts returns what is recorded about the rollout of each of the
// tenant's deployment revisions with the given IDs, keyed by revision ID,
// whether or not the deployment still exists. An unknown ID, or another
// tenant's, is absent from the map.
func (s *Store) RevisionRollouts(ctx context.Context, tenant string, revisionIDs []string) (map[string]domain.RevisionRollout, error) {
	if tenant == "" {
		tenant = "global"
	}
	unique, err := evidenceIDs(revisionIDs, "revision")
	if err != nil {
		return nil, err
	}
	out := make(map[string]domain.RevisionRollout, len(unique))
	if len(unique) == 0 {
		return out, nil
	}
	if err = s.revisionRolloutRevisions(ctx, tenant, unique, out); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return out, nil
	}
	if err = s.revisionRolloutEvaluations(ctx, tenant, unique, out); err != nil {
		return nil, err
	}
	if err = s.revisionRolloutMonitors(ctx, tenant, unique, out); err != nil {
		return nil, err
	}
	if err = s.revisionRolloutUndone(ctx, tenant, unique, out); err != nil {
		return nil, err
	}
	if err = s.revisionRolloutPromotions(ctx, tenant, out); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) revisionRolloutRevisions(ctx context.Context, tenant string, ids []string, out map[string]domain.RevisionRollout) error {
	rows, err := s.QueryContext(ctx, `SELECT `+revisionColumns+`,d.name,d.desired_state='deleted' FROM deployment_revisions r JOIN deployments d ON d.id=r.deployment_id WHERE d.tenant_id=? AND r.id=ANY(?)`, tenant, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var deleted bool
		revision, scanErr := scanRevision(appendScan{rows, []any{&name, &deleted}})
		if scanErr != nil {
			return scanErr
		}
		out[revision.ID] = domain.RevisionRollout{DeploymentName: name, DeploymentDeleted: deleted, Revision: revision}
	}
	return rows.Err()
}

// appendScan scans more trailing columns than its scanner's caller asks for,
// so a row reader can be reused with extra selected columns.
type appendScan struct {
	row   revisionScanner
	extra []any
}

func (a appendScan) Scan(destinations ...any) error {
	return a.row.Scan(append(destinations, a.extra...)...)
}

// revisionRolloutEvaluations attaches to each revision the latest Release
// Guard evaluation that judged it. Release Guard records one for every tick
// of its watch, so the read walks each revision's own deployment from the
// newest evaluation down (idx_guard_evaluations_deployment_created) and
// stops at the first that names the revision, never going back further than
// the revision itself.
func (s *Store) revisionRolloutEvaluations(ctx context.Context, tenant string, ids []string, out map[string]domain.RevisionRollout) error {
	rows, err := s.QueryContext(ctx, `SELECT e.id,e.deployment_id,e.active_revision_id,e.candidate_revision_id,e.decision,e.reason_codes_json::text,e.metrics_json::text,e.policy_json::text,e.created_at FROM deployment_revisions r JOIN deployments d ON d.id=r.deployment_id CROSS JOIN LATERAL (SELECT g.* FROM release_guard_evaluations g WHERE g.deployment_id=r.deployment_id AND g.created_at>=r.created_at - INTERVAL '1 hour' AND g.candidate_revision_id=r.id ORDER BY g.created_at DESC,g.id DESC LIMIT 1) e WHERE d.tenant_id=? AND r.id=ANY(?)`, tenant, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var value domain.ReleaseGuardEvaluation
		var created string
		if err = rows.Scan(&value.ID, &value.DeploymentID, &value.ActiveRevisionID, &value.CandidateRevisionID, &value.Decision, &value.ReasonCodesJSON, &value.MetricsJSON, &value.PolicyJSON, &created); err != nil {
			return err
		}
		value.CreatedAt = parseTime(created)
		if rollout, found := out[value.CandidateRevisionID]; found {
			rollout.Evaluation = &value
			out[value.CandidateRevisionID] = rollout
		}
	}
	return rows.Err()
}

// revisionRolloutMonitors attaches Release Guard's watch of each revision,
// read through the watch's own key (deployment, promoted revision).
func (s *Store) revisionRolloutMonitors(ctx context.Context, tenant string, ids []string, out map[string]domain.RevisionRollout) error {
	rows, err := s.QueryContext(ctx, `SELECT m.id,m.tenant_id,m.deployment_id,m.promoted_revision_id,m.rollback_revision_id,m.status,COALESCE(m.evaluation_id,''),m.reason,m.policy_json::text,m.deadline,m.created_at,m.updated_at FROM deployment_revisions r JOIN release_guard_monitors m ON m.deployment_id=r.deployment_id AND m.promoted_revision_id=r.id WHERE m.tenant_id=? AND r.id=ANY(?)`, tenant, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var value domain.ReleaseGuardMonitor
		var deadline, created, updated string
		if err = rows.Scan(&value.ID, &value.TenantID, &value.DeploymentID, &value.PromotedRevisionID, &value.RollbackRevisionID, &value.Status, &value.EvaluationID, &value.Reason, &value.PolicyJSON, &deadline, &created, &updated); err != nil {
			return err
		}
		value.Deadline, value.CreatedAt, value.UpdatedAt = parseTime(deadline), parseTime(created), parseTime(updated)
		if rollout, found := out[value.PromotedRevisionID]; found {
			rollout.Monitor = &value
			out[value.PromotedRevisionID] = rollout
		}
	}
	return rows.Err()
}

// revisionRolloutUndone attaches, to each revision that no longer serves, the
// latest rollback that took it out of service after it was last put into
// service. The read walks each revision's own deployment from its newest
// event down to that moment (idx_events_deployment_created), so a long
// history before it is never scanned.
func (s *Store) revisionRolloutUndone(ctx context.Context, tenant string, ids []string, out map[string]domain.RevisionRollout) error {
	rows, err := s.QueryContext(ctx, `SELECT r.id,e.id,e.deployment_id,d.name,e.event_type,e.payload_json::text,e.created_at FROM deployment_revisions r JOIN deployments d ON d.id=r.deployment_id CROSS JOIN LATERAL (SELECT v.* FROM deployment_events v WHERE v.deployment_id=r.deployment_id AND v.created_at>=COALESCE(r.activated_at,r.created_at) AND v.event_type=ANY(?) AND (v.payload_json->>'previous_revision_id'=r.id OR v.payload_json->>'failed_revision_id'=r.id) ORDER BY v.created_at DESC,v.id DESC LIMIT 1) e WHERE d.tenant_id=? AND r.id=ANY(?) AND r.status<>'active'`, undoEventTypes, tenant, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var revisionID string
		event, scanErr := scanRolloutEvent(rows, &revisionID)
		if scanErr != nil {
			return scanErr
		}
		if rollout, found := out[revisionID]; found && event.RevisionID == revisionID {
			rollout.Undone = &event
			out[revisionID] = rollout
		}
	}
	return rows.Err()
}

// revisionRolloutPromotions attaches, to each revision Release Guard's watch
// rejected, the error code of the operation that rolled it out when that
// operation failed: it is where a failed automatic rollback is recorded.
func (s *Store) revisionRolloutPromotions(ctx context.Context, tenant string, out map[string]domain.RevisionRollout) error {
	var names, revisions []string
	seen := map[string]bool{}
	for id, rollout := range out {
		if rollout.Monitor == nil || rollout.Monitor.Status != "failed" {
			continue
		}
		revisions = append(revisions, id)
		if !seen[rollout.DeploymentName] {
			seen[rollout.DeploymentName] = true
			names = append(names, rollout.DeploymentName)
		}
	}
	if len(revisions) == 0 {
		return nil
	}
	rows, err := s.QueryContext(ctx, `SELECT request_json->>'candidate_id',COALESCE(error_code,'') FROM operations WHERE tenant_id=? AND kind=? AND resource_type='deployment' AND resource_name=ANY(?) AND status='failed' AND request_json->>'candidate_id'=ANY(?) ORDER BY created_at DESC,id DESC LIMIT ?`, tenant, workflows.RolloutPromoteKind, names, revisions, maxEvidenceIDs)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var revisionID, code string
		if err = rows.Scan(&revisionID, &code); err != nil {
			return err
		}
		// Newest first: the first failed operation seen for a revision is
		// its latest.
		if rollout, found := out[revisionID]; found && rollout.PromoteErrorCode == "" {
			rollout.PromoteErrorCode = code
			out[revisionID] = rollout
		}
	}
	return rows.Err()
}

// DeploymentEndpoints returns, by deployment name, the names of the tenant's
// endpoints that have a binding to that deployment, so a change recorded on a
// deployment can be shown and found under the endpoint it serves. A
// deployment no endpoint is bound to is absent from the map.
func (s *Store) DeploymentEndpoints(ctx context.Context, tenant string, deploymentNames []string) (map[string][]string, error) {
	if tenant == "" {
		tenant = "global"
	}
	names, err := evidenceIDs(deploymentNames, "deployment")
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	if len(names) == 0 {
		return out, nil
	}
	rows, err := s.QueryContext(ctx, `SELECT DISTINCT d.name,e.name FROM deployments d JOIN backend_bindings b ON b.deployment_id=d.id AND b.tenant_id=d.tenant_id JOIN endpoints e ON e.id=b.endpoint_id AND e.tenant_id=d.tenant_id WHERE d.tenant_id=? AND d.name=ANY(?) AND e.desired_state<>'deleted' ORDER BY d.name,e.name`, tenant, names)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var deployment, endpoint string
		if err = rows.Scan(&deployment, &endpoint); err != nil {
			return nil, err
		}
		out[deployment] = append(out[deployment], endpoint)
	}
	return out, rows.Err()
}

// OptimizationActivations returns the rollouts started for setups of the
// tenant's given optimization runs, newest first: each operation that
// activates a setup, with its status and error code. RequestJSON names the
// setup (optimizationcampaign.ActivateRequest).
func (s *Store) OptimizationActivations(ctx context.Context, tenant string, campaignIDs []string) ([]domain.Operation, error) {
	if tenant == "" {
		tenant = "global"
	}
	unique, err := evidenceIDs(campaignIDs, "optimization run")
	if err != nil || len(unique) == 0 {
		return nil, err
	}
	rows, err := s.QueryContext(ctx, `SELECT id,resource_name,status,COALESCE(error_code,''),request_json::text,created_at,updated_at,completed_at FROM operations WHERE tenant_id=? AND kind=? AND resource_type='optimization_campaign' AND resource_name=ANY(?) ORDER BY created_at DESC,id DESC LIMIT ?`, tenant, optimizationcampaign.ActivateKind, unique, maxEvidenceIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Operation
	for rows.Next() {
		operation := domain.Operation{TenantID: tenant, Kind: optimizationcampaign.ActivateKind, ResourceType: "optimization_campaign"}
		var created, updated string
		var completed sql.NullTime
		if err = rows.Scan(&operation.ID, &operation.ResourceName, &operation.Status, &operation.ErrorCode, &operation.RequestJSON, &created, &updated, &completed); err != nil {
			return nil, err
		}
		operation.CreatedAt, operation.UpdatedAt = parseTime(created), parseTime(updated)
		if completed.Valid {
			stamp := completed.Time.UTC()
			operation.CompletedAt = &stamp
		}
		out = append(out, operation)
	}
	return out, rows.Err()
}
