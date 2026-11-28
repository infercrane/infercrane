package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/pricewithheld"
	"github.com/infercrane/infercrane/internal/releaseguard"
)

func (s *Store) ReleaseGuardPolicy(ctx context.Context, tenant, deploymentName string) (domain.ReleaseGuardPolicy, error) {
	if tenant == "" {
		tenant = "global"
	}
	var policy domain.ReleaseGuardPolicy
	err := s.QueryRowContext(ctx, `SELECT p.deployment_id,p.enabled,p.minimum_requests,p.max_ttft_regression_percent,p.max_latency_regression_percent,p.max_error_rate_increase,p.max_output_throughput_drop_percent,p.require_compatibility_evidence,p.require_synthetic_evidence,p.max_cost_regression_percent,p.auto_rollback_enabled,p.auto_rollback_window_seconds,p.validation_max_requests,p.validation_max_concurrency,p.require_quality_evidence,p.minimum_quality_score,p.max_quality_regression_percent,p.quality_comparison_mode,p.quality_bootstrap_alpha,p.quality_bootstrap_min_samples,p.quality_bootstrap_seed,p.quality_watch_regression_percent FROM release_guard_policies p JOIN deployments d ON d.id=p.deployment_id WHERE d.tenant_id=? AND d.name=? AND d.desired_state!='deleted'`, tenant, deploymentName).Scan(&policy.DeploymentID, &policy.Enabled, &policy.MinimumRequests, &policy.MaxTTFTRegressionPercent, &policy.MaxLatencyRegressionPercent, &policy.MaxErrorRateIncrease, &policy.MaxOutputThroughputDropPercent, &policy.RequireCompatibilityEvidence, &policy.RequireSyntheticEvidence, &policy.MaxCostRegressionPercent, &policy.AutoRollbackEnabled, &policy.AutoRollbackWindowSeconds, &policy.ValidationMaxRequests, &policy.ValidationMaxConcurrency, &policy.RequireQualityEvidence, &policy.MinimumQualityScore, &policy.MaxQualityRegressionPercent, &policy.QualityComparisonMode, &policy.QualityBootstrapAlpha, &policy.QualityBootstrapMinSamples, &policy.QualityBootstrapSeed, &policy.QualityWatchRegressionPercent)
	if errors.Is(err, sql.ErrNoRows) {
		return policy, ErrNotFound
	}
	return policy, err
}

func (s *Store) SetReleaseGuardPolicy(ctx context.Context, tenant, deploymentName string, policy domain.ReleaseGuardPolicy) (domain.ReleaseGuardPolicy, error) {
	if policy.AutoRollbackWindowSeconds == 0 {
		policy.AutoRollbackWindowSeconds = 300
	}
	if policy.ValidationMaxRequests == 0 {
		policy.ValidationMaxRequests = 100
	}
	if policy.ValidationMaxConcurrency == 0 {
		policy.ValidationMaxConcurrency = 4
	}
	if policy.QualityComparisonMode == "" {
		policy.QualityComparisonMode = "threshold"
	}
	if policy.QualityBootstrapAlpha == 0 {
		policy.QualityBootstrapAlpha = .05
	}
	if policy.QualityBootstrapMinSamples == 0 {
		policy.QualityBootstrapMinSamples = 30
	}
	if policy.QualityBootstrapSeed == 0 {
		policy.QualityBootstrapSeed = 20260827
	}
	bootstrapInvalid := policy.QualityComparisonMode == "bootstrap" && (!policy.RequireQualityEvidence || policy.MaxQualityRegressionPercent == nil)
	// A watch band only makes sense below a blocking regression limit.
	watchInvalid := policy.QualityWatchRegressionPercent != nil && (policy.MaxQualityRegressionPercent == nil || *policy.QualityWatchRegressionPercent < 0 || *policy.QualityWatchRegressionPercent > *policy.MaxQualityRegressionPercent)
	if policy.MinimumRequests < 1 || policy.MaxTTFTRegressionPercent < 0 || policy.MaxLatencyRegressionPercent < 0 || policy.MaxErrorRateIncrease < 0 || policy.MaxErrorRateIncrease > 1 || policy.MaxOutputThroughputDropPercent < 0 || policy.AutoRollbackWindowSeconds < 30 || policy.AutoRollbackWindowSeconds > 3600 || policy.ValidationMaxRequests < 1 || policy.ValidationMaxRequests > 10000 || policy.ValidationMaxConcurrency < 1 || policy.ValidationMaxConcurrency > 128 || (policy.MaxCostRegressionPercent != nil && *policy.MaxCostRegressionPercent < 0) || (policy.MinimumQualityScore != nil && (*policy.MinimumQualityScore < 0 || *policy.MinimumQualityScore > 1)) || (policy.MaxQualityRegressionPercent != nil && (*policy.MaxQualityRegressionPercent < 0 || *policy.MaxQualityRegressionPercent > 100)) || (policy.QualityComparisonMode != "threshold" && policy.QualityComparisonMode != "bootstrap") || policy.QualityBootstrapAlpha <= 0 || policy.QualityBootstrapAlpha >= .5 || policy.QualityBootstrapMinSamples < 2 || policy.QualityBootstrapMinSamples > 100000 || bootstrapInvalid || watchInvalid {
		return domain.ReleaseGuardPolicy{}, errors.New("invalid Release Guard policy")
	}
	current, err := s.ReleaseGuardPolicy(ctx, tenant, deploymentName)
	if err != nil {
		return domain.ReleaseGuardPolicy{}, err
	}
	_, err = s.ExecContext(ctx, `UPDATE release_guard_policies SET enabled=?,minimum_requests=?,max_ttft_regression_percent=?,max_latency_regression_percent=?,max_error_rate_increase=?,max_output_throughput_drop_percent=?,require_compatibility_evidence=?,require_synthetic_evidence=?,max_cost_regression_percent=?,auto_rollback_enabled=?,auto_rollback_window_seconds=?,validation_max_requests=?,validation_max_concurrency=?,require_quality_evidence=?,minimum_quality_score=?,max_quality_regression_percent=?,quality_comparison_mode=?,quality_bootstrap_alpha=?,quality_bootstrap_min_samples=?,quality_bootstrap_seed=?,quality_watch_regression_percent=?,updated_at=? WHERE deployment_id=?`, policy.Enabled, policy.MinimumRequests, policy.MaxTTFTRegressionPercent, policy.MaxLatencyRegressionPercent, policy.MaxErrorRateIncrease, policy.MaxOutputThroughputDropPercent, policy.RequireCompatibilityEvidence, policy.RequireSyntheticEvidence, policy.MaxCostRegressionPercent, policy.AutoRollbackEnabled, policy.AutoRollbackWindowSeconds, policy.ValidationMaxRequests, policy.ValidationMaxConcurrency, policy.RequireQualityEvidence, policy.MinimumQualityScore, policy.MaxQualityRegressionPercent, policy.QualityComparisonMode, policy.QualityBootstrapAlpha, policy.QualityBootstrapMinSamples, policy.QualityBootstrapSeed, policy.QualityWatchRegressionPercent, now(), current.DeploymentID)
	if err != nil {
		return domain.ReleaseGuardPolicy{}, err
	}
	return s.ReleaseGuardPolicy(ctx, tenant, deploymentName)
}

func (s *Store) RevisionMetrics(ctx context.Context, revisionID string, window time.Duration) (domain.RevisionMetrics, error) {
	if window <= 0 {
		return domain.RevisionMetrics{}, errors.New("metrics window must be positive")
	}
	metrics, err := s.revisionMetrics(ctx, revisionID, `started_at>=NOW()-(?*INTERVAL '1 second')`, window.Seconds())
	if err != nil {
		return metrics, err
	}
	metrics.EvidenceSource = "request_telemetry"
	return metrics, nil
}

func (s *Store) RevisionMetricsSince(ctx context.Context, revisionID string, since time.Time) (domain.RevisionMetrics, error) {
	if since.IsZero() || since.After(time.Now().UTC()) {
		return domain.RevisionMetrics{}, errors.New("metrics start must be a past timestamp")
	}
	metrics, err := s.revisionMetrics(ctx, revisionID, `started_at>=?`, since.Format(time.RFC3339Nano))
	if err != nil {
		return metrics, err
	}
	metrics.EvidenceSource = "post_promotion_request_telemetry"
	return metrics, nil
}

func (s *Store) revisionMetrics(ctx context.Context, revisionID, window string, windowArgs ...any) (domain.RevisionMetrics, error) {
	metrics, err := s.requestMetrics(ctx, revisionRequests, revisionID, window, windowArgs...)
	if err != nil {
		return metrics, err
	}
	if err = s.QueryRowContext(ctx, `SELECT COUNT(*) FROM replicas WHERE revision_id=? AND lifecycle_state IN ('ready','active') AND health='healthy'`, revisionID).Scan(&metrics.ReadyReplicas); err != nil {
		return domain.RevisionMetrics{}, err
	}
	return metrics, nil
}

// requestSubject names the request_records columns that tie a request to a
// revision or a binding: served is the one that answered it, left the first
// one a failed-over request left (see gateway failover).
type requestSubject struct{ served, left string }

var (
	revisionRequests = requestSubject{served: "revision_id", left: "fallback_from_revision_id"}
	bindingRequests  = requestSubject{served: "binding_id", left: "fallback_from_binding_id"}
)

// requestMetricsSQL measures one revision or binding from request records;
// scope holds the further predicates, such as the window.
//
// A request the subject left is one of its requests and one of its errors,
// whichever binding then answered it. TTFT, latency and output speed come
// only from requests the subject served. Output speed is the median
// successful request's output tokens per second of request time. Release
// Guard compares subjects that serve very different shares of traffic, such
// as a 5% canary beside the active revision, so it compares how fast each
// served a request, never how many tokens each served in the window: that
// would measure demand, and a canary would always look 95% slower.
//
// The OR keeps an index on each side: the served column's index and the
// partial index on the left column. The first six arguments are the
// subject's ID.
func requestMetricsSQL(subject requestSubject, scope string) string {
	served, left := subject.served+"=?", subject.left+"=?"
	return `SELECT COUNT(*),` +
		`COALESCE(AVG(CASE WHEN ` + left + ` OR error_type IS NOT NULL OR status_code IS NULL OR status_code>=400 THEN 1.0 ELSE 0.0 END),0),` +
		`percentile_cont(0.95) WITHIN GROUP (ORDER BY ttft_ms) FILTER (WHERE ` + served + ` AND ttft_ms IS NOT NULL),` +
		`percentile_cont(0.95) WITHIN GROUP (ORDER BY latency_ms) FILTER (WHERE ` + served + ` AND latency_ms IS NOT NULL),` +
		`percentile_cont(0.5) WITHIN GROUP (ORDER BY output_tokens*1000.0/latency_ms) FILTER (WHERE ` + served + ` AND output_tokens>0 AND latency_ms>0 AND error_type IS NULL AND status_code<400) ` +
		`FROM request_records WHERE (` + served + ` OR ` + left + `) AND ` + scope
}

func (s *Store) requestMetrics(ctx context.Context, subject requestSubject, id, scope string, scopeArgs ...any) (domain.RevisionMetrics, error) {
	var metrics domain.RevisionMetrics
	var ttft, latency, output sql.NullFloat64
	args := append([]any{id, id, id, id, id, id}, scopeArgs...)
	if err := s.QueryRowContext(ctx, requestMetricsSQL(subject, scope), args...).Scan(&metrics.Requests, &metrics.ErrorRate, &ttft, &latency, &output); err != nil {
		return metrics, err
	}
	if ttft.Valid {
		metrics.P95TTFTMS = &ttft.Float64
	}
	if latency.Valid {
		metrics.P95LatencyMS = &latency.Float64
	}
	if output.Valid {
		metrics.OutputTokensPerSecond = &output.Float64
	}
	return metrics, nil
}

type guardBenchmarkWorkload struct {
	EndpointType             string `json:"endpoint_type"`
	Streaming                bool   `json:"streaming"`
	RequestCount             int    `json:"request_count"`
	Concurrency              int    `json:"concurrency"`
	RandomSeed               int64  `json:"random_seed"`
	ServerTokenCount         bool   `json:"server_token_count"`
	DirectRevisionValidation bool   `json:"direct_revision_validation"`
}

type guardCostMetadata struct {
	Available bool     `json:"available"`
	Hourly    *float64 `json:"hourly"`
	Source    string   `json:"source"`
}

func benchmarkGuardMetrics(activeReady, candidateReady int, rows []domain.BenchmarkResult, activeRevisionID, candidateRevisionID string) (domain.RevisionMetrics, domain.RevisionMetrics, bool) {
	var active, candidate *domain.BenchmarkResult
	for i := range rows {
		row := &rows[i]
		if active == nil && row.RevisionID == activeRevisionID {
			active = row
		}
		if candidate == nil && row.RevisionID == candidateRevisionID {
			candidate = row
		}
	}
	if active == nil || candidate == nil || active.Tool != candidate.Tool || active.ToolVersion != candidate.ToolVersion {
		return domain.RevisionMetrics{}, domain.RevisionMetrics{}, false
	}
	var activeWorkload, candidateWorkload guardBenchmarkWorkload
	if json.Unmarshal([]byte(active.WorkloadJSON), &activeWorkload) != nil || json.Unmarshal([]byte(candidate.WorkloadJSON), &candidateWorkload) != nil {
		return domain.RevisionMetrics{}, domain.RevisionMetrics{}, false
	}
	directValidation := candidateWorkload.DirectRevisionValidation
	activeWorkload.DirectRevisionValidation, candidateWorkload.DirectRevisionValidation = false, false
	if activeWorkload != candidateWorkload {
		return domain.RevisionMetrics{}, domain.RevisionMetrics{}, false
	}
	convert := func(row *domain.BenchmarkResult, ready int) domain.RevisionMetrics {
		errorRate := 0.0
		if row.RequestCount > 0 {
			errorRate = float64(row.Failed) / float64(row.RequestCount)
		}
		metrics := domain.RevisionMetrics{EvidenceSource: "aiperf_benchmark", EvidenceID: row.ID, Requests: row.RequestCount, ReadyReplicas: ready, ErrorRate: errorRate, P95TTFTMS: row.TTFTP95MS, P95LatencyMS: row.LatencyP95MS, OutputTokensPerSecond: row.OutputTokenThroughput}
		metrics.SyntheticValidation = directValidation
		var cost guardCostMetadata
		if json.Unmarshal([]byte(row.CostMetadataJSON), &cost) == nil && cost.Available && cost.Hourly != nil && cost.Source != "" {
			metrics.SourcedHourlyCost, metrics.SourcedHourlyCostOrigin = cost.Hourly, pricewithheld.Origin(row.CostMetadataJSON)
		}
		return metrics
	}
	activeMetrics, candidateMetrics := convert(active, activeReady), convert(candidate, candidateReady)
	compatible := active.ModelIdentity != "" && candidate.ModelIdentity != "" && active.Runtime != "" && active.Runtime == candidate.Runtime && active.RuntimeVersion != "" && active.RuntimeVersion == candidate.RuntimeVersion && active.ComputeMode == candidate.ComputeMode
	activeMetrics.Compatible, candidateMetrics.Compatible = &compatible, &compatible
	activeMetrics.CompatibilityEvidence = "revision-scoped immutable model identities plus matching runtime, runtime version and compute mode"
	candidateMetrics.CompatibilityEvidence = activeMetrics.CompatibilityEvidence
	return activeMetrics, candidateMetrics, true
}

func (s *Store) EvaluateReleaseGuard(ctx context.Context, tenant, deploymentName string, window time.Duration) (domain.ReleaseGuardEvaluation, error) {
	resolved, err := s.ResolveForTenant(ctx, tenant, deploymentName)
	if err != nil {
		return domain.ReleaseGuardEvaluation{}, err
	}
	if resolved.Deployment.CandidateRevisionID == "" {
		return domain.ReleaseGuardEvaluation{}, fmt.Errorf("%w: deployment has no candidate revision", ErrConflict)
	}
	policy, err := s.ReleaseGuardPolicy(ctx, tenant, deploymentName)
	if err != nil {
		return domain.ReleaseGuardEvaluation{}, err
	}
	active, err := s.RevisionMetrics(ctx, resolved.Deployment.ActiveRevisionID, window)
	if err != nil {
		return domain.ReleaseGuardEvaluation{}, err
	}
	candidate, err := s.RevisionMetrics(ctx, resolved.Deployment.CandidateRevisionID, window)
	if err != nil {
		return domain.ReleaseGuardEvaluation{}, err
	}
	if candidate.Requests < policy.MinimumRequests {
		benchmarks, benchmarkErr := s.BenchmarksForDeployment(ctx, tenant, deploymentName, 100)
		if benchmarkErr != nil {
			return domain.ReleaseGuardEvaluation{}, benchmarkErr
		}
		if benchmarkActive, benchmarkCandidate, ok := benchmarkGuardMetrics(active.ReadyReplicas, candidate.ReadyReplicas, benchmarks, resolved.Deployment.ActiveRevisionID, resolved.Deployment.CandidateRevisionID); ok {
			active, candidate = benchmarkActive, benchmarkCandidate
		}
	}
	// Request telemetry alone cannot prove immutable model/runtime compatibility.
	// A comparable AIPerf pair provides the persisted identity and workload proof.
	if policy.RequireCompatibilityEvidence && candidate.Compatible == nil {
		active.CompatibilityEvidence, candidate.CompatibilityEvidence = "comparable benchmark identity unavailable", "comparable benchmark identity unavailable"
	}
	qualityRows, qualityErr := s.QualityEvidenceForDeployment(ctx, tenant, deploymentName, 100)
	if qualityErr != nil {
		return domain.ReleaseGuardEvaluation{}, qualityErr
	}
	evals := qualityEvals(qualityRows, resolved.Deployment.ActiveRevisionID, resolved.Deployment.CandidateRevisionID)
	applyQualityEvidence(&active, &candidate, evals)
	result := releaseguard.Evaluate(releaseguard.Input{Policy: policy, Active: active, Candidate: candidate, QualityEvals: evals})
	if result.Quality != nil {
		if err = s.describeQualitySubjects(ctx, result.Quality, resolved.Deployment.ActiveRevisionID, resolved.Deployment.CandidateRevisionID); err != nil {
			return domain.ReleaseGuardEvaluation{}, err
		}
	}
	reasons, _ := json.Marshal(result.Reasons)
	metrics, _ := json.Marshal(guardMetricsRecord{Active: active, Candidate: candidate, Quality: result.Quality})
	policyJSON, _ := json.Marshal(policy)
	id, err := newID()
	if err != nil {
		return domain.ReleaseGuardEvaluation{}, err
	}
	evaluation := domain.ReleaseGuardEvaluation{ID: id, DeploymentID: resolved.Deployment.ID, ActiveRevisionID: resolved.Deployment.ActiveRevisionID, CandidateRevisionID: resolved.Deployment.CandidateRevisionID, Decision: result.Decision, ReasonCodesJSON: string(reasons), MetricsJSON: string(metrics), PolicyJSON: string(policyJSON), CreatedAt: time.Now().UTC()}
	tx, err := s.beginTx(ctx)
	if err != nil {
		return domain.ReleaseGuardEvaluation{}, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `INSERT INTO release_guard_evaluations(id,deployment_id,active_revision_id,candidate_revision_id,decision,reason_codes_json,metrics_json,policy_json,created_at) VALUES(?,?,?,?,?,?::jsonb,?::jsonb,?::jsonb,?)`, evaluation.ID, evaluation.DeploymentID, evaluation.ActiveRevisionID, evaluation.CandidateRevisionID, evaluation.Decision, evaluation.ReasonCodesJSON, evaluation.MetricsJSON, evaluation.PolicyJSON, evaluation.CreatedAt.Format(time.RFC3339Nano)); err != nil {
		return evaluation, err
	}
	if followUp, ok := qualityWatchFollowUp(evaluation, result); ok {
		auditID, idErr := newID()
		if idErr != nil {
			return evaluation, idErr
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO audit_events(id,tenant_id,actor,action,resource_type,resource_name,outcome,request_id,payload_json,created_at) VALUES(?,?,?,?,?,?,?,NULL,?::jsonb,?)`, auditID, resolved.Deployment.TenantID, "release-guard", "release_guard.quality_watch", "deployment", deploymentName, "follow_up_required", followUp, evaluation.CreatedAt.Format(time.RFC3339Nano)); err != nil {
			return evaluation, err
		}
	}
	return evaluation, tx.Commit()
}

// guardMetricsRecord is the persisted metrics_json shape of a Release Guard
// evaluation. Quality is present only when policy gates on semantic quality.
type guardMetricsRecord struct {
	Active    domain.RevisionMetrics      `json:"active"`
	Candidate domain.RevisionMetrics      `json:"candidate"`
	Quality   *releaseguard.QualityReport `json:"quality,omitempty"`
}

// qualityWatchFollowUp returns the audit payload for an accepted candidate
// with WATCH evals. The audit event is the durable follow-up an operator can
// list after the candidate is promoted.
func qualityWatchFollowUp(evaluation domain.ReleaseGuardEvaluation, result releaseguard.Result) (string, bool) {
	if evaluation.Decision != "ACCEPT" || result.Quality == nil || result.Quality.Verdict != releaseguard.QualityWatch {
		return "", false
	}
	type watchedEval struct {
		Eval              string   `json:"eval"`
		Evaluator         string   `json:"evaluator"`
		ReferenceScore    *float64 `json:"reference_score,omitempty"`
		CandidateScore    float64  `json:"candidate_score"`
		Delta             *float64 `json:"delta,omitempty"`
		RegressionPercent *float64 `json:"regression_percent,omitempty"`
		FollowUp          string   `json:"follow_up"`
	}
	payload := struct {
		EvaluationID        string        `json:"evaluation_id"`
		ReferenceRevisionID string        `json:"reference_revision_id"`
		CandidateRevisionID string        `json:"candidate_revision_id"`
		CandidateModel      string        `json:"candidate_model"`
		Evals               []watchedEval `json:"evals"`
	}{EvaluationID: evaluation.ID, ReferenceRevisionID: evaluation.ActiveRevisionID, CandidateRevisionID: evaluation.CandidateRevisionID, CandidateModel: result.Quality.Candidate.Model}
	for _, eval := range result.Quality.Evals {
		if eval.Verdict == releaseguard.QualityWatch {
			payload.Evals = append(payload.Evals, watchedEval{Eval: eval.Suite + "@" + eval.SuiteVersion, Evaluator: eval.Evaluator + "@" + eval.EvaluatorVersion, ReferenceScore: eval.ReferenceScore, CandidateScore: eval.CandidateScore, Delta: eval.Delta, RegressionPercent: eval.RegressionPercent, FollowUp: eval.FollowUp})
		}
	}
	encoded, _ := json.Marshal(payload)
	return string(encoded), true
}

func (s *Store) ReleaseGuardEvaluations(ctx context.Context, tenant, deploymentName string, limit int) ([]domain.ReleaseGuardEvaluation, error) {
	if limit < 1 || limit > 100 {
		limit = 20
	}
	rows, err := s.QueryContext(ctx, `SELECT e.id,e.deployment_id,e.active_revision_id,e.candidate_revision_id,e.decision,e.reason_codes_json::text,e.metrics_json::text,e.policy_json::text,e.created_at FROM release_guard_evaluations e JOIN deployments d ON d.id=e.deployment_id WHERE d.tenant_id=? AND d.name=? AND `+liveDeploymentD+` ORDER BY e.created_at DESC LIMIT ?`, tenant, deploymentName, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var evaluations []domain.ReleaseGuardEvaluation
	for rows.Next() {
		var value domain.ReleaseGuardEvaluation
		var created string
		if err = rows.Scan(&value.ID, &value.DeploymentID, &value.ActiveRevisionID, &value.CandidateRevisionID, &value.Decision, &value.ReasonCodesJSON, &value.MetricsJSON, &value.PolicyJSON, &created); err != nil {
			return nil, err
		}
		value.CreatedAt = parseTime(created)
		evaluations = append(evaluations, value)
	}
	return evaluations, rows.Err()
}

func (s *Store) ReleaseGuardAccepted(ctx context.Context, tenant, deploymentName, candidateID string) (bool, error) {
	var decision, currentCandidate, activeID, evaluatedActive string
	err := s.QueryRowContext(ctx, `SELECT e.decision,COALESCE(d.candidate_revision_id,''),d.active_revision_id,e.active_revision_id FROM deployments d JOIN release_guard_evaluations e ON e.deployment_id=d.id AND e.candidate_revision_id=? WHERE d.tenant_id=? AND d.name=? AND `+liveDeploymentD+` ORDER BY e.created_at DESC LIMIT 1`, candidateID, tenant, deploymentName).Scan(&decision, &currentCandidate, &activeID, &evaluatedActive)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return decision == "ACCEPT" && currentCandidate == candidateID && activeID == evaluatedActive, nil
}
