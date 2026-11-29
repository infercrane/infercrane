package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/optimizationcampaign"
)

// The change report (internal/changereport) reads what was already recorded
// about the changes tried in a time window. Every reader below is read-only,
// filters by tenant, and is bounded by a limit or by maxEvidenceIDs.

// rolloutEventTypes are the deployment events that record a rollout decision.
var rolloutEventTypes = []string{domain.RolloutEventPromoted, domain.RolloutEventRejected, domain.RolloutEventRolledBack, domain.RolloutEventAutoRolledBack}

// undoEventTypes are the rollout decisions that take a revision out of
// service.
var undoEventTypes = []string{domain.RolloutEventRolledBack, domain.RolloutEventAutoRolledBack}

// maxUndoEvents bounds the rollbacks one read attaches to a batch of
// revisions. A batch that holds more fails the read: a report is never built
// from part of them.
const maxUndoEvents = 5000

func changeReportLimit(limit int) int {
	if limit < 1 || limit > 1000 {
		return 200
	}
	return limit
}

// OptimizationCampaignIDsUpdatedBetween returns the tenant's optimization
// runs that existed before until and changed at or after since, newest
// change first. A run whose setups were decided inside the window was
// updated at or after those decisions, so it is among them.
func (s *Store) OptimizationCampaignIDsUpdatedBetween(ctx context.Context, tenant string, since, until time.Time, limit int) ([]string, error) {
	if tenant == "" {
		tenant = "global"
	}
	rows, err := s.QueryContext(ctx, `SELECT id FROM optimization_campaigns WHERE tenant_id=? AND updated_at>=? AND created_at<=? ORDER BY updated_at DESC,id LIMIT ?`, tenant, since.UTC().Format(time.RFC3339Nano), until.UTC().Format(time.RFC3339Nano), changeReportLimit(limit))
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
	return ids, rows.Err()
}

// OptimizationCampaignIDsByRevisionIDs returns the tenant's optimization runs
// that measured a setup as one of the given deployment revisions, so a
// rollout decision on a revision can be read with the run that proved it.
func (s *Store) OptimizationCampaignIDsByRevisionIDs(ctx context.Context, tenant string, revisionIDs []string) ([]string, error) {
	if tenant == "" {
		tenant = "global"
	}
	unique, err := evidenceIDs(revisionIDs, "revision")
	if err != nil || len(unique) == 0 {
		return nil, err
	}
	rows, err := s.QueryContext(ctx, `SELECT DISTINCT campaign_id FROM optimization_candidate_runs WHERE tenant_id=? AND revision_id=ANY(?) ORDER BY campaign_id`, tenant, unique)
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
	return ids, rows.Err()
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
	return scanRolloutEvents(rows)
}

type rolloutEventRows interface {
	Next() bool
	Scan(...any) error
	Err() error
}

func scanRolloutEvents(rows rolloutEventRows) ([]domain.RolloutEvent, error) {
	var out []domain.RolloutEvent
	for rows.Next() {
		var event domain.RolloutEvent
		var payload, created string
		if err := rows.Scan(&event.ID, &event.DeploymentID, &event.DeploymentName, &event.Type, &payload, &created); err != nil {
			return nil, err
		}
		event.CreatedAt = parseTime(created)
		event.RevisionID, event.RestoredRevisionID, event.Reason = rolloutEventSubject(event.Type, payload)
		out = append(out, event)
	}
	return out, rows.Err()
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
	if err = s.revisionRolloutUndone(ctx, tenant, out); err != nil {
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

func (s *Store) revisionRolloutEvaluations(ctx context.Context, tenant string, ids []string, out map[string]domain.RevisionRollout) error {
	rows, err := s.QueryContext(ctx, `SELECT DISTINCT ON (e.candidate_revision_id) e.id,e.deployment_id,e.active_revision_id,e.candidate_revision_id,e.decision,e.reason_codes_json::text,e.metrics_json::text,e.policy_json::text,e.created_at FROM release_guard_evaluations e JOIN deployments d ON d.id=e.deployment_id WHERE d.tenant_id=? AND e.candidate_revision_id=ANY(?) ORDER BY e.candidate_revision_id,e.created_at DESC,e.id DESC`, tenant, ids)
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

func (s *Store) revisionRolloutMonitors(ctx context.Context, tenant string, ids []string, out map[string]domain.RevisionRollout) error {
	rows, err := s.QueryContext(ctx, `SELECT id,tenant_id,deployment_id,promoted_revision_id,rollback_revision_id,status,COALESCE(evaluation_id,''),reason,policy_json::text,deadline,created_at,updated_at FROM release_guard_monitors WHERE tenant_id=? AND promoted_revision_id=ANY(?)`, tenant, ids)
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
// latest rollback that took it out of service after it was last activated.
func (s *Store) revisionRolloutUndone(ctx context.Context, tenant string, out map[string]domain.RevisionRollout) error {
	var deployments, revisions []string
	seen := map[string]bool{}
	for id, rollout := range out {
		if rollout.Revision.Status == "active" {
			continue
		}
		revisions = append(revisions, id)
		if deployment := rollout.Revision.DeploymentID; !seen[deployment] {
			seen[deployment] = true
			deployments = append(deployments, deployment)
		}
	}
	if len(revisions) == 0 {
		return nil
	}
	// Only the rollbacks that name one of these revisions as the one taken
	// out of service are read, so a deployment's long history cannot crowd
	// them out.
	rows, err := s.QueryContext(ctx, `SELECT e.id,e.deployment_id,d.name,e.event_type,e.payload_json::text,e.created_at FROM deployment_events e JOIN deployments d ON d.id=e.deployment_id WHERE d.tenant_id=? AND e.deployment_id=ANY(?) AND e.event_type=ANY(?) AND (e.payload_json->>'previous_revision_id'=ANY(?) OR e.payload_json->>'failed_revision_id'=ANY(?)) ORDER BY e.created_at DESC,e.id DESC LIMIT ?`, tenant, deployments, undoEventTypes, revisions, revisions, maxUndoEvents+1)
	if err != nil {
		return err
	}
	defer rows.Close()
	events, err := scanRolloutEvents(rows)
	if err != nil {
		return err
	}
	if len(events) > maxUndoEvents {
		return fmt.Errorf("more than %d rollbacks are recorded for one batch of revisions", maxUndoEvents)
	}
	for index := range events {
		event := events[index]
		rollout, found := out[event.RevisionID]
		if !found || rollout.Undone != nil || rollout.Revision.Status == "active" || rollout.Revision.DeploymentID != event.DeploymentID {
			continue
		}
		if activated := rollout.Revision.ActivatedAt; activated != nil && event.CreatedAt.Before(*activated) {
			continue
		}
		rollout.Undone = &event
		out[event.RevisionID] = rollout
	}
	return nil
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
