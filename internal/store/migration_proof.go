package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/infercrane/infercrane/internal/apibaseline"
	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/modelapicatalog"
)

// externalBinding resolves one external binding of an endpoint by name or ID.
func (s *Store) externalBinding(ctx context.Context, tenant, endpointName, binding string) (domain.ResolvedEndpoint, domain.BackendBinding, error) {
	resolved, err := s.ResolveEndpointForTenant(ctx, tenant, endpointName)
	if err != nil {
		return resolved, domain.BackendBinding{}, err
	}
	found, ok := endpointBinding(resolved, binding)
	if !ok || found.Kind != "external" {
		return resolved, domain.BackendBinding{}, domain.ErrNotFound
	}
	return resolved, found, nil
}

// ExternalBindingTarget returns an endpoint's external binding and the target
// it routes to.
func (s *Store) ExternalBindingTarget(ctx context.Context, tenant, endpointName, binding string) (domain.ResolvedEndpoint, domain.BackendBinding, domain.Target, error) {
	resolved, found, err := s.externalBinding(ctx, tenant, endpointName, binding)
	if err != nil {
		return resolved, found, domain.Target{}, err
	}
	target, err := s.TargetForTenantByID(ctx, tenant, found.TargetID)
	return resolved, found, target, err
}

// MigrationBaseline returns what a migration on an endpoint is measured
// against: the closed API behind an external binding, or the open model a
// deployment binding serves, with that deployment's active revision. Callers
// refuse a binding the agent serves: the control plane never dials it.
func (s *Store) MigrationBaseline(ctx context.Context, tenant, endpointName, binding string) (domain.MigrationBaseline, error) {
	resolved, err := s.ResolveEndpointForTenant(ctx, tenant, endpointName)
	if err != nil {
		return domain.MigrationBaseline{}, err
	}
	found, ok := endpointBinding(resolved, binding)
	if !ok {
		return domain.MigrationBaseline{}, domain.ErrNotFound
	}
	baseline := domain.MigrationBaseline{Endpoint: resolved, Binding: found}
	switch found.Kind {
	case "external":
		baseline.Target, err = s.TargetForTenantByID(ctx, tenant, found.TargetID)
		return baseline, err
	case "deployment":
		var created, updated, spec string
		deployment := &baseline.Deployment
		err = s.QueryRowContext(ctx, `SELECT d.id,d.tenant_id,d.name,d.model,d.runtime,d.routing_strategy,d.desired_state,d.observed_state,d.min_replicas,d.max_replicas,d.autoscaling_enabled,COALESCE(d.active_revision_id,''),COALESCE(d.candidate_revision_id,''),COALESCE(dc.compute_connection_id,''),d.created_at,d.updated_at,COALESCE(r.spec_json::text,'') FROM deployments d LEFT JOIN deployment_compute_connections dc ON dc.tenant_id=d.tenant_id AND dc.deployment_id=d.id LEFT JOIN deployment_revisions r ON r.id=d.active_revision_id WHERE d.tenant_id=? AND d.id=? AND d.desired_state<>'deleted'`, tenant, found.DeploymentID).Scan(&deployment.ID, &deployment.TenantID, &deployment.Name, &deployment.Model, &deployment.Runtime, &deployment.RoutingStrategy, &deployment.DesiredState, &deployment.ObservedState, &deployment.MinReplicas, &deployment.MaxReplicas, &deployment.AutoscalingEnabled, &deployment.ActiveRevisionID, &deployment.CandidateRevisionID, &deployment.ComputeConnectionID, &created, &updated, &spec)
		if errors.Is(err, sql.ErrNoRows) {
			return baseline, domain.ErrNotFound
		}
		if err != nil {
			return baseline, err
		}
		deployment.CreatedAt, deployment.UpdatedAt = parseTime(created), parseTime(updated)
		if spec != "" {
			if err = json.Unmarshal([]byte(spec), &baseline.Spec); err != nil {
				return baseline, fmt.Errorf("decode the active revision of %s: %w", deployment.Name, err)
			}
		}
		return baseline, nil
	}
	return baseline, domain.ErrNotFound
}

// RecordBindingRateCard records what a closed API behind an external binding
// charges per token. Rows are immutable; the newest is the binding's rate
// card.
func (s *Store) RecordBindingRateCard(ctx context.Context, tenant, endpointName, binding string, card apibaseline.RateCard) (apibaseline.RateCard, error) {
	_, found, err := s.externalBinding(ctx, tenant, endpointName, binding)
	if err != nil {
		return card, err
	}
	stamp := time.Now().UTC()
	if err = card.Validate(stamp); err != nil {
		return card, err
	}
	if card.ID, err = newID(); err != nil {
		return card, err
	}
	card.BindingID, card.CreatedAt = found.ID, stamp.Truncate(time.Microsecond)
	_, err = s.ExecContext(ctx, `INSERT INTO binding_rate_cards(id,tenant_id,binding_id,authority,currency,input_microusd_per_million,cached_input_microusd_per_million,output_microusd_per_million,source,valid_until,recorded_by,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, card.ID, tenant, card.BindingID, card.Authority, card.Pricing.Currency, card.Pricing.InputMicrousdPerMillion, card.Pricing.CachedInputMicrousdPerMillion, card.Pricing.OutputMicrousdPerMillion, card.Source, card.ValidUntil.UTC(), card.RecordedBy, card.CreatedAt)
	return card, err
}

// BindingRateCard returns a binding's newest rate card, or nil when it has
// none. An expired card is returned too: pricing decides it prices nothing.
func (s *Store) BindingRateCard(ctx context.Context, tenant, bindingID string) (*apibaseline.RateCard, error) {
	var card apibaseline.RateCard
	var input, output int64
	var cached sql.NullInt64
	var validUntil, created time.Time
	err := s.QueryRowContext(ctx, `SELECT id,binding_id,authority,currency,input_microusd_per_million,cached_input_microusd_per_million,output_microusd_per_million,source,valid_until,recorded_by,created_at FROM binding_rate_cards WHERE tenant_id=? AND binding_id=? ORDER BY created_at DESC,id DESC LIMIT 1`, tenant, bindingID).Scan(&card.ID, &card.BindingID, &card.Authority, &card.Pricing.Currency, &input, &cached, &output, &card.Source, &validUntil, &card.RecordedBy, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	card.Pricing = modelapicatalog.Pricing{Currency: card.Pricing.Currency, InputMicrousdPerMillion: &input, OutputMicrousdPerMillion: &output, Provenance: card.Authority}
	if cached.Valid {
		card.Pricing.CachedInputMicrousdPerMillion = &cached.Int64
	}
	card.ValidUntil, card.CreatedAt = validUntil.UTC(), created.UTC()
	card.Pricing.ValidUntil = card.ValidUntil.Format(time.RFC3339)
	return &card, nil
}

// BindingMetrics reads one binding's requests in a window, the way
// RevisionMetrics reads a revision's: a request that failed over away from
// the binding counts as one of its errors. ReadyReplicas is the binding's
// healthy routable targets: one for a healthy external target, the healthy
// targets of a deployment binding's deployment.
func (s *Store) BindingMetrics(ctx context.Context, tenant string, binding domain.BackendBinding, window time.Duration) (domain.RevisionMetrics, error) {
	if window <= 0 {
		return domain.RevisionMetrics{}, errors.New("metrics window must be positive")
	}
	metrics, err := s.requestMetrics(ctx, bindingRequests, binding.ID, `tenant_id=? AND started_at>=NOW()-(?*INTERVAL '1 second')`, tenant, window.Seconds())
	if err != nil {
		return metrics, err
	}
	switch binding.Kind {
	case "external":
		err = s.QueryRowContext(ctx, `SELECT COUNT(*) FROM targets WHERE id=? AND health='healthy'`, binding.TargetID).Scan(&metrics.ReadyReplicas)
	default:
		err = s.QueryRowContext(ctx, `SELECT COUNT(*) FROM deployment_targets dt JOIN targets t ON t.id=dt.target_id WHERE dt.deployment_id=? AND t.health='healthy'`, binding.DeploymentID).Scan(&metrics.ReadyReplicas)
	}
	if err != nil {
		return domain.RevisionMetrics{}, err
	}
	metrics.EvidenceSource = "binding_request_telemetry"
	return metrics, nil
}

const bindingQualityColumns = `id,tenant_id,endpoint_id,binding_id,source,suite,suite_version,evaluator,evaluator_version,score,sample_count,pairing_digest,payload_json,payload_digest,signature,public_key,algorithm,key_id,evaluated_at,created_at`

func scanBindingQuality(row interface{ Scan(...any) error }) (domain.BindingQualityEvidence, error) {
	var item domain.BindingQualityEvidence
	var evaluated, created time.Time
	err := row.Scan(&item.ID, &item.TenantID, &item.EndpointID, &item.BindingID, &item.Source, &item.Suite, &item.SuiteVersion, &item.Evaluator, &item.EvaluatorVersion, &item.Score, &item.SampleCount, &item.PairingDigest, &item.PayloadJSON, &item.PayloadDigest, &item.Signature, &item.PublicKey, &item.Algorithm, &item.KeyID, &evaluated, &created)
	item.EvaluatedAt, item.CreatedAt = evaluated.UTC(), created.UTC()
	return item, err
}

// RecordBindingQualityEvidence stores verified evidence for a migration
// baseline's binding: a closed API's, or a deployment's the customer already
// serves. Recording the same signed payload twice returns the first row.
func (s *Store) RecordBindingQualityEvidence(ctx context.Context, tenant, endpointName, binding string, evidence domain.BindingQualityEvidence) (domain.BindingQualityEvidence, bool, error) {
	resolved, err := s.ResolveEndpointForTenant(ctx, tenant, endpointName)
	if err != nil {
		return evidence, false, err
	}
	found, ok := endpointBinding(resolved, binding)
	if !ok {
		return evidence, false, domain.ErrNotFound
	}
	if evidence.Source != domain.QualityEvidenceSourceCustomer && evidence.Source != domain.QualityEvidenceSourceInferCrane {
		return evidence, false, errors.New("binding quality evidence needs a source")
	}
	if evidence.ID, err = newID(); err != nil {
		return evidence, false, err
	}
	evidence.TenantID, evidence.EndpointID, evidence.BindingID = tenant, resolved.Endpoint.ID, found.ID
	evidence.CreatedAt = time.Now().UTC().Truncate(time.Microsecond)
	result, err := s.ExecContext(ctx, `INSERT INTO binding_quality_evidence(id,tenant_id,endpoint_id,binding_id,source,suite,suite_version,evaluator,evaluator_version,score,sample_count,pairing_digest,payload_json,payload_digest,signature,public_key,algorithm,key_id,evaluated_at,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(tenant_id,payload_digest) DO NOTHING`, evidence.ID, tenant, evidence.EndpointID, evidence.BindingID, evidence.Source, evidence.Suite, evidence.SuiteVersion, evidence.Evaluator, evidence.EvaluatorVersion, evidence.Score, evidence.SampleCount, evidence.PairingDigest, evidence.PayloadJSON, evidence.PayloadDigest, evidence.Signature, evidence.PublicKey, evidence.Algorithm, evidence.KeyID, evidence.EvaluatedAt.UTC(), evidence.CreatedAt)
	if err != nil {
		return evidence, false, err
	}
	if count, _ := result.RowsAffected(); count == 1 {
		return evidence, true, nil
	}
	existing, err := scanBindingQuality(s.QueryRowContext(ctx, `SELECT `+bindingQualityColumns+` FROM binding_quality_evidence WHERE tenant_id=? AND payload_digest=?`, tenant, evidence.PayloadDigest))
	if err != nil {
		return evidence, false, err
	}
	if existing.BindingID != evidence.BindingID || existing.Source != evidence.Source {
		return existing, false, domain.ErrConflict
	}
	return existing, false, nil
}

// BindingQualityEvidence lists a binding's evidence, newest first.
func (s *Store) BindingQualityEvidence(ctx context.Context, tenant, bindingID string, limit int) ([]domain.BindingQualityEvidence, error) {
	if limit < 1 || limit > 100 {
		limit = 20
	}
	rows, err := s.QueryContext(ctx, `SELECT `+bindingQualityColumns+` FROM binding_quality_evidence WHERE tenant_id=? AND binding_id=? ORDER BY evaluated_at DESC,id DESC LIMIT ?`, tenant, bindingID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.BindingQualityEvidence, 0)
	for rows.Next() {
		item, scanErr := scanBindingQuality(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

const migrationVerdictColumns = `id,tenant_id,campaign_id,candidate_run_id,endpoint_id,binding_id,deployment_id,revision_id,verdict,code,margin_percent,payload_json,payload_digest,signature,public_key,algorithm,key_id,evaluated_at,created_at`

func scanMigrationVerdict(row interface{ Scan(...any) error }) (domain.MigrationQualityVerdict, error) {
	var item domain.MigrationQualityVerdict
	var evaluated, created time.Time
	err := row.Scan(&item.ID, &item.TenantID, &item.CampaignID, &item.CandidateRunID, &item.EndpointID, &item.BindingID, &item.DeploymentID, &item.RevisionID, &item.Verdict, &item.Code, &item.MarginPercent, &item.PayloadJSON, &item.PayloadDigest, &item.Signature, &item.PublicKey, &item.Algorithm, &item.KeyID, &evaluated, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return item, domain.ErrNotFound
	}
	item.EvaluatedAt, item.CreatedAt = evaluated.UTC(), created.UTC()
	return item, err
}

// RecordMigrationVerdict stores a signed migration verdict. The candidate
// deployment is resolved by name within the tenant; the baseline binding is
// an external binding of the endpoint, or a deployment binding of another
// deployment. The same signed payload recorded twice returns the first row.
//
// The write holds the endpoint row's lock, as a migration step's activation
// does when it reads the verdicts again (setEndpointPlan), and created_at is
// the database's clock read inside that locked insert: either the step sees
// this verdict, or this verdict is recorded after the step landed and its
// created_at says so, whatever the writer's own clock reads. Nothing signs
// created_at; the signed payload carries evaluated_at.
func (s *Store) RecordMigrationVerdict(ctx context.Context, tenant, deploymentName string, verdict domain.MigrationQualityVerdict) (domain.MigrationQualityVerdict, error) {
	resolved, err := s.ResolveForTenant(ctx, tenant, deploymentName)
	if err != nil {
		return verdict, err
	}
	if verdict.ID, err = newID(); err != nil {
		return verdict, err
	}
	verdict.TenantID, verdict.DeploymentID = tenant, resolved.Deployment.ID
	tx, err := s.beginTx(ctx)
	if err != nil {
		return verdict, err
	}
	defer tx.Rollback()
	var locked string
	if err = tx.QueryRowContext(ctx, `SELECT id FROM endpoints WHERE id=? AND tenant_id=? FOR UPDATE`, verdict.EndpointID, tenant).Scan(&locked); err != nil && !errors.Is(err, sql.ErrNoRows) {
		// Without the endpoint the insert below finds no binding of it and
		// records nothing.
		return verdict, err
	}
	var created time.Time
	err = tx.QueryRowContext(ctx, `INSERT INTO migration_quality_verdicts(id,tenant_id,campaign_id,candidate_run_id,endpoint_id,binding_id,deployment_id,revision_id,verdict,code,margin_percent,payload_json,payload_digest,signature,public_key,algorithm,key_id,evaluated_at,created_at) SELECT ?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,clock_timestamp() WHERE EXISTS(SELECT 1 FROM backend_bindings WHERE id=? AND tenant_id=? AND endpoint_id=? AND (kind='external' OR (kind='deployment' AND deployment_id<>?))) AND EXISTS(SELECT 1 FROM optimization_campaigns WHERE id=? AND tenant_id=?) ON CONFLICT(tenant_id,payload_digest) DO NOTHING RETURNING created_at`, verdict.ID, tenant, verdict.CampaignID, verdict.CandidateRunID, verdict.EndpointID, verdict.BindingID, verdict.DeploymentID, verdict.RevisionID, verdict.Verdict, verdict.Code, verdict.MarginPercent, verdict.PayloadJSON, verdict.PayloadDigest, verdict.Signature, verdict.PublicKey, verdict.Algorithm, verdict.KeyID, verdict.EvaluatedAt.UTC(), verdict.BindingID, tenant, verdict.EndpointID, verdict.DeploymentID, verdict.CampaignID, tenant).Scan(&created)
	if err == nil {
		verdict.CreatedAt = created.UTC()
		return verdict, tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return verdict, err
	}
	if err = tx.Commit(); err != nil {
		return verdict, err
	}
	existing, err := scanMigrationVerdict(s.QueryRowContext(ctx, `SELECT `+migrationVerdictColumns+` FROM migration_quality_verdicts WHERE tenant_id=? AND payload_digest=?`, tenant, verdict.PayloadDigest))
	if errors.Is(err, domain.ErrNotFound) {
		// Nothing was inserted and no row has this digest: the binding or the
		// campaign is not this tenant's, or the binding is not a baseline (the
		// candidate's own deployment).
		return verdict, domain.ErrNotFound
	}
	return existing, err
}

// MigrationVerdict reads one verdict by ID.
func (s *Store) MigrationVerdict(ctx context.Context, tenant, id string) (domain.MigrationQualityVerdict, error) {
	return scanMigrationVerdict(s.QueryRowContext(ctx, `SELECT `+migrationVerdictColumns+` FROM migration_quality_verdicts WHERE tenant_id=? AND id=?`, tenant, id))
}

// MigrationVerdictsNamingEvidence lists the verdicts whose signed payload
// names one of these candidate evidence digests (candidate_evidence_digest),
// newest first: the verdict a graded check recorded with each row. It reads
// the expression index migration_quality_verdicts_candidate_evidence_idx and
// is not cut: a graded check records one verdict with each row it writes, so
// a page of evidence rows names a page of verdicts.
func (s *Store) MigrationVerdictsNamingEvidence(ctx context.Context, tenant string, digests []string) ([]domain.MigrationQualityVerdict, error) {
	out := make([]domain.MigrationQualityVerdict, 0)
	if len(digests) == 0 {
		return out, nil
	}
	rows, err := s.QueryContext(ctx, `SELECT `+migrationVerdictColumns+` FROM migration_quality_verdicts WHERE tenant_id=? AND (payload_json::jsonb->>'candidate_evidence_digest')=ANY(?) ORDER BY created_at DESC,id DESC`, tenant, digests)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		item, scanErr := scanMigrationVerdict(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// MigrationVerdictsForCampaign lists a campaign's verdicts, newest first.
func (s *Store) MigrationVerdictsForCampaign(ctx context.Context, tenant, campaignID string) ([]domain.MigrationQualityVerdict, error) {
	rows, err := s.QueryContext(ctx, `SELECT `+migrationVerdictColumns+` FROM migration_quality_verdicts WHERE tenant_id=? AND campaign_id=? ORDER BY created_at DESC,id DESC LIMIT 100`, tenant, campaignID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.MigrationQualityVerdict, 0)
	for rows.Next() {
		item, scanErr := scanMigrationVerdict(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, item)
	}
	return out, rows.Err()
}
