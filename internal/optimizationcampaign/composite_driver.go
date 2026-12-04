package optimizationcampaign

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/operations"
	"github.com/infercrane/infercrane/internal/optimizer"
	"github.com/infercrane/infercrane/internal/performanceprofile"
	"github.com/infercrane/infercrane/internal/pricing"
	"github.com/infercrane/infercrane/internal/qualitycheck"
	"github.com/infercrane/infercrane/internal/qualityevidence"
	"github.com/infercrane/infercrane/internal/releaseguard"
	"github.com/infercrane/infercrane/internal/replay"
	"github.com/infercrane/infercrane/internal/workflows"
)

// CompositeStore is the narrow persistence and child-operation boundary used
// by the real campaign driver. Provider mutations remain owned by the existing
// deployment and rollout handlers; this driver only submits and adopts their
// durable operations.
type CompositeStore interface {
	Repository
	SubmitCloudDeployment(context.Context, domain.Deployment, domain.Operation) (domain.Deployment, domain.Operation, bool, error)
	SubmitDeploymentDelete(context.Context, string, string, string, domain.Operation) (domain.Operation, bool, error)
	EnqueueOperation(context.Context, domain.Operation) (domain.Operation, bool, error)
	ActiveOperationForResource(context.Context, string, string, string) (domain.Operation, error)
	RequestOperationCancel(context.Context, string) error
	ResolveForTenant(context.Context, string, string) (domain.ResolvedDeployment, error)
	BenchmarksForDeployment(context.Context, string, string, int) ([]domain.BenchmarkResult, error)
	QualityEvidenceForDeployment(context.Context, string, string, int) ([]domain.QualityEvidence, error)
	ReleaseGuardEvaluations(context.Context, string, string, int) ([]domain.ReleaseGuardEvaluation, error)
	EvaluateReleaseGuard(context.Context, string, string, time.Duration) (domain.ReleaseGuardEvaluation, error)
}

type CostQuote struct {
	// HourlyUSD is the total sourced hourly rate for the exact maximum
	// replica count requested from CostAuthority, not a per-replica price.
	HourlyUSD, HardMaximumCostUSD float64
	Source                        string
	ObservedAt, ValidUntil        time.Time
	// Locked distinguishes a contractual rate from a fresh provider-native
	// pay-as-you-go observation. Unlocked quotes are revalidated immediately
	// before mutation and the approval deadline bounds their runtime.
	Locked bool
}

type CostAuthority interface {
	// Quote authorizes the exact execution tuple for one tenant. Tenant is an
	// explicit part of the authority boundary because a BYOC draft must resolve
	// and revalidate that tenant's selected compute connection; it must never
	// inherit a process-global provider credential.
	Quote(context.Context, string, optimizer.DeploymentDraft, time.Time) (CostQuote, error)
}

// A live provider quote is observed after authorization starts because its
// timestamp is recorded only after the network refresh returns. Bound that
// expected ordering gap while still rejecting materially future-dated
// evidence from a broken or untrusted authority.
const maximumCostQuoteObservationDelay = time.Minute

type CandidateBenchmark interface {
	Run(context.Context, domain.OptimizationCampaign, domain.OptimizationCandidateRun, performanceprofile.Profile) (domain.BenchmarkResult, error)
}

type CandidateRanker interface {
	Rank(context.Context, domain.OptimizationCandidateRun) (RankingResult, error)
}

// CompositeDriver composes existing lifecycle and proof primitives. It never
// promotes. Every child mutation uses a stable candidate-derived idempotency
// key, so a lost response is adopted rather than replayed as new work.
type CompositeDriver struct {
	Store     CompositeStore
	Costs     CostAuthority
	Benchmark CandidateBenchmark
	Ranker    CandidateRanker
	// Quality runs the built-in answer check when no customer evidence is
	// attached. Nil leaves every candidate waiting for customer evidence.
	Quality QualityChecker
	// Replays resolves a customer-observed campaign's bound trace. Provision
	// checks it before any provider mutation, so a campaign that cannot
	// replay its trace fails before it spends.
	Replays ReplayTraceSource
	// PromptCorpus is the same corpus the benchmark executor renders with, so
	// a trace it cannot render fails here too.
	PromptCorpus *replay.PromptCorpus
	// FitContext bounds a setup's context length to its GPU, as a plain deploy
	// does: vLLM and SGLang refuse to start when one request at the model's own
	// maximum does not fit beside the weights. It appends the bound to the
	// request's runtime arguments only when they set none. Nil leaves the
	// arguments as proposed.
	FitContext func(ctx context.Context, tenant string, request *workflows.CloudRequest)
	// Migration decides the candidates of a migration campaign against the
	// closed API they would replace.
	Migration MigrationChecker
	Now       func() time.Time
}

func (d CompositeDriver) Provision(ctx context.Context, candidateID string, candidate domain.OptimizationCandidateRun, budget Budget) (ProvisionResult, error) {
	ctx, cancel := d.budgetContext(ctx, budget)
	defer cancel()
	campaign, draft, err := d.inputs(ctx, candidateID, candidate)
	if err != nil {
		return ProvisionResult{}, err
	}
	if _, err = resolveBoundReplay(ctx, d.Replays, candidate.TenantID, campaignRequest(campaign), d.PromptCorpus); err != nil {
		var failure operations.Failure
		if errors.As(err, &failure) {
			return ProvisionResult{}, failure
		}
		return ProvisionResult{}, operations.Retryable("optimization_replay_lookup_failed", err)
	}
	if err = stoppedForLostControl(campaign, candidate); err != nil {
		return ProvisionResult{}, err
	}
	if err = d.authorizeCost(ctx, candidate, draft, budget); err != nil {
		return ProvisionResult{}, err
	}
	if campaign.Intent == IntentEvolveEndpoint {
		return d.provisionEvolution(ctx, campaign, candidate, draft)
	}
	return d.provisionNewEndpoint(ctx, campaign, candidate, draft)
}

func (d CompositeDriver) Measure(ctx context.Context, candidateID string, candidate domain.OptimizationCandidateRun, budget Budget) (MeasurementResult, error) {
	ctx, cancel := d.budgetContext(ctx, budget)
	defer cancel()
	campaign, _, err := d.inputs(ctx, candidateID, candidate)
	if err != nil {
		return MeasurementResult{}, err
	}
	if !budget.ExpiresAt.After(d.now()) {
		return MeasurementResult{}, ErrApprovalExpired
	}
	profileName, err := campaignProfile(campaign, candidate.ProposalCandidateID)
	if err != nil {
		return MeasurementResult{}, operations.Permanent("optimization_profile_invalid", err)
	}
	profile, err := performanceprofile.Get(profileName)
	if err != nil {
		return MeasurementResult{}, operations.Permanent("optimization_profile_invalid", err)
	}
	if benchmark, ok, lookupErr := d.adoptBenchmark(ctx, candidate, profile); lookupErr != nil {
		return MeasurementResult{}, operations.Retryable("optimization_benchmark_lookup_failed", lookupErr)
	} else if ok {
		return measuredResult(benchmark), nil
	}
	if d.Benchmark == nil {
		return MeasurementResult{}, operations.Permanent("optimization_benchmark_unavailable", errors.New("durable candidate benchmark executor is not configured"))
	}
	if err = stoppedForLostControl(campaign, candidate); err != nil {
		return MeasurementResult{}, err
	}
	// A measurement that stopped at a lost or failing machine resumes only
	// after that machine is recovered. Recovery runs its child operations
	// across attempts; each attempt continues where the last one stopped.
	if checkpoint, ok := DecodeMeasurementCheckpoint(candidate.MeasurementCheckpointJSON); ok && checkpoint.Pending() != nil {
		if err = d.recoverInterruption(ctx, campaign, candidate, &checkpoint, budget); err != nil {
			return MeasurementResult{}, err
		}
		encoded, _ := json.Marshal(checkpoint)
		candidate.MeasurementCheckpointJSON = string(encoded)
	}
	benchmark, err := d.Benchmark.Run(ctx, campaign, candidate, profile)
	if err != nil {
		var interrupted *MeasurementInterruptedError
		if errors.As(err, &interrupted) {
			// The checkpoint names the interruption; the next attempt
			// recovers the machine. When the checkpoint was not stored, the
			// next attempt resumes from the previous one.
			return MeasurementResult{}, operations.Retryable("optimization_measurement_interrupted", err)
		}
		var failure operations.Failure
		if errors.As(err, &failure) {
			return MeasurementResult{}, failure
		}
		return MeasurementResult{}, operations.Retryable("optimization_benchmark_failed", err)
	}
	if benchmark.ID == "" || benchmark.RevisionID != candidate.RevisionID {
		return MeasurementResult{}, operations.Permanent("optimization_benchmark_identity_mismatch", errors.New("candidate benchmark did not return exact revision-bound evidence"))
	}
	return measuredResult(benchmark), nil
}

// Validate decides whether the candidate's answers are still good enough.
// Customer-signed evidence attached for the exact revision always wins. Without
// it, the built-in answer check compares the candidate with its reference and
// records InferCrane-run evidence, unless the campaign asked to wait for
// customer evidence.
func (d CompositeDriver) Validate(ctx context.Context, candidateID string, candidate domain.OptimizationCandidateRun) (ValidationResult, error) {
	campaign, _, err := d.inputs(ctx, candidateID, candidate)
	if err != nil {
		return ValidationResult{}, err
	}
	rows, err := d.Store.QualityEvidenceForDeployment(ctx, candidate.TenantID, candidate.DeploymentName, 100)
	if err != nil {
		return ValidationResult{}, operations.Retryable("optimization_quality_lookup_failed", err)
	}
	// A revision is immutable and signed quality evidence is bound to that
	// exact identity. Requiring it to be newer than the candidate state
	// transition incorrectly rejects evidence attached between measurement
	// and validation.
	customer := newestEvidence(rows, candidate.RevisionID, func(row domain.QualityEvidence) bool { return row.Source != domain.QualityEvidenceSourceInferCrane })
	if campaignRequest(campaign).Migration != nil {
		return d.validateMigration(ctx, campaign, candidate, customer)
	}
	if customer != nil {
		return evidenceResult(*customer), nil
	}
	if QualityWaitsForCustomer(campaign) || d.Quality == nil {
		return ValidationResult{}, operations.Retryable(retryQualityEvidencePending, errors.New("attach passing signed semantic quality evidence for the exact candidate revision"))
	}
	row, err := d.Quality.Check(ctx, campaign, candidate)
	switch {
	case errors.Is(err, ErrQualityEvalSetMissing):
		return ValidationResult{}, operations.Retryable(retryQualityEvalSetPending, err)
	case errors.Is(err, ErrQualityReferenceUnavailable):
		// Missing reference answers never pass. The candidate ends
		// inconclusive instead of waiting for the approval to expire.
		return ValidationResult{Inconclusive: true, FailureCode: FailureQualityReferenceUnavailable}, nil
	case errors.Is(err, ErrQualityReferenceUnanswered):
		// Greedy answers repeat, so retrying cannot help. Answers the
		// reference never gave never pass.
		return ValidationResult{Inconclusive: true, FailureCode: FailureQualityReferenceUnanswered}, nil
	case err != nil:
		return ValidationResult{}, operations.Retryable(retryQualityCheckFailed, err)
	}
	return evidenceResult(row), nil
}

// validateMigration decides a migration candidate by its signed verdict
// against the closed API: PASS qualifies, BLOCK rejects, and an undecided
// comparison ends inconclusive. Even a passing customer evaluation of the
// candidate alone does not qualify it; it must be compared with the closed
// API's.
func (d CompositeDriver) validateMigration(ctx context.Context, campaign domain.OptimizationCampaign, candidate domain.OptimizationCandidateRun, customer *domain.QualityEvidence) (ValidationResult, error) {
	if d.Migration == nil {
		return ValidationResult{}, operations.Retryable(retryQualityCheckFailed, errors.New("the migration quality check is not configured"))
	}
	result, err := d.Migration.CheckMigration(ctx, campaign, candidate, customer)
	switch {
	case errors.Is(err, ErrMigrationEvidencePending):
		return ValidationResult{}, operations.Retryable(retryQualityEvidencePending, err)
	case errors.Is(err, ErrQualityEvalSetMissing):
		return ValidationResult{}, operations.Retryable(retryQualityEvalSetPending, err)
	case errors.Is(err, ErrQualityReferenceUnavailable):
		return ValidationResult{Inconclusive: true, FailureCode: FailureQualityReferenceUnavailable}, nil
	case err != nil:
		var failure operations.Failure
		if errors.As(err, &failure) {
			return ValidationResult{}, err
		}
		return ValidationResult{}, operations.Retryable(retryQualityCheckFailed, err)
	}
	switch result.Verdict.Verdict {
	case releaseguard.QualityPass:
		return ValidationResult{QualityEvidenceID: result.Evidence.ID, Passed: true}, nil
	case releaseguard.QualityBlock:
		return ValidationResult{QualityEvidenceID: result.Evidence.ID, Passed: false, FailureCode: FailureQualityRejected}, nil
	default:
		return ValidationResult{QualityEvidenceID: result.Evidence.ID, Inconclusive: true, FailureCode: FailureMigrationQualityInconclusive}, nil
	}
}

func evidenceResult(row domain.QualityEvidence) ValidationResult {
	if !row.Passed {
		// A setup that changes answers and could not show them held within a
		// point is not worse; it is unknown, and unknown never qualifies.
		var distribution qualityevidence.Distribution
		if row.DistributionJSON != "" && json.Unmarshal([]byte(row.DistributionJSON), &distribution) == nil && distribution.TaskVerdict == qualitycheck.CodeTaskNotShownHeld {
			return ValidationResult{QualityEvidenceID: row.ID, Inconclusive: true, FailureCode: FailureQualityAnswersNotShownHeld}
		}
		return ValidationResult{QualityEvidenceID: row.ID, Passed: false, FailureCode: FailureQualityRejected}
	}
	return ValidationResult{QualityEvidenceID: row.ID, Passed: true}
}

func (d CompositeDriver) Rank(ctx context.Context, candidateID string, candidate domain.OptimizationCandidateRun) (RankingResult, error) {
	if _, _, err := d.inputs(ctx, candidateID, candidate); err != nil {
		return RankingResult{}, err
	}
	if d.Ranker == nil {
		return RankingResult{}, operations.Permanent("optimization_ranker_unavailable", errors.New("measured campaign ranker is not configured"))
	}
	return d.Ranker.Rank(ctx, candidate)
}

func (d CompositeDriver) Guard(ctx context.Context, candidateID string, candidate domain.OptimizationCandidateRun) (GuardResult, error) {
	campaign, _, err := d.inputs(ctx, candidateID, candidate)
	if err != nil {
		return GuardResult{}, err
	}
	if campaign.Intent != IntentEvolveEndpoint || campaign.TargetDeployment == "" || candidate.DeploymentName != campaign.TargetDeployment {
		return GuardResult{}, operations.Permanent("optimization_guard_boundary_invalid", errors.New("Release Guard requires an evolve-endpoint campaign bound to its target deployment"))
	}
	rows, err := d.Store.ReleaseGuardEvaluations(ctx, candidate.TenantID, candidate.DeploymentName, 20)
	if err != nil {
		return GuardResult{}, operations.Retryable("optimization_release_guard_lookup_failed", err)
	}
	for _, row := range rows {
		if row.CandidateRevisionID == candidate.RevisionID && !row.CreatedAt.Before(candidate.UpdatedAt) {
			return guardResult(row)
		}
	}
	evaluation, err := d.Store.EvaluateReleaseGuard(ctx, candidate.TenantID, candidate.DeploymentName, 15*time.Minute)
	if err != nil {
		return GuardResult{}, operations.Retryable("optimization_release_guard_failed", err)
	}
	return guardResult(evaluation)
}

func guardResult(evaluation domain.ReleaseGuardEvaluation) (GuardResult, error) {
	decision := strings.ToUpper(strings.TrimSpace(evaluation.Decision))
	// Release Guard persists ACCEPT, REJECT, or WAIT (releaseguard.Result). ACCEPT is
	// the campaign's PASS; reading it as unknown left every guarded campaign inconclusive.
	if decision == "ACCEPT" {
		decision = "PASS"
	}
	if decision == "WAIT" {
		return GuardResult{}, operations.Retryable("optimization_release_guard_waiting", errors.New("Release Guard requires more fresh comparable evidence"))
	}
	if decision != "PASS" && decision != "REJECT" && decision != "INCONCLUSIVE" {
		decision = "INCONCLUSIVE"
	}
	return GuardResult{EvaluationID: evaluation.ID, Decision: decision}, nil
}

func (d CompositeDriver) Cleanup(ctx context.Context, candidateID string, candidate domain.OptimizationCandidateRun) error {
	campaign, draft, err := d.inputs(ctx, candidateID, candidate)
	if err != nil {
		return err
	}
	if campaign.Intent == IntentEvolveEndpoint {
		if candidate.DeploymentName == "" {
			return nil
		}
		request, _ := json.Marshal(workflows.RolloutRequest{Name: campaign.TargetDeployment, CandidateID: candidate.RevisionID, Reason: "optimization campaign cleanup", TenantID: candidate.TenantID, Actor: "optimization-campaign"})
		operation, _, enqueueErr := d.Store.EnqueueOperation(ctx, domain.Operation{TenantID: candidate.TenantID, Kind: workflows.RolloutRejectKind, ResourceType: "deployment", ResourceName: campaign.TargetDeployment, IdempotencyKey: childKey(candidate.ID, "cleanup"), RequestJSON: string(request), MaxAttempts: 120})
		if enqueueErr != nil {
			return enqueueErr
		}
		return childComplete(operation, "candidate cleanup")
	}
	// SubmitCloudDeployment persists the child deployment and operation in one
	// transaction, but the candidate does not record DeploymentName until that
	// child is ready. Cancellation can therefore race between those two durable
	// writes. Derive the same bounded name used by provisioning so cleanup can
	// always find and fence an in-flight child instead of leaking paid compute.
	deploymentName := candidate.DeploymentName
	if deploymentName == "" {
		deploymentName = candidateDeploymentName(draft.Name, candidate.ID)
	}
	resolved, resolveErr := d.Store.ResolveForTenant(ctx, candidate.TenantID, deploymentName)
	if errors.Is(resolveErr, domain.ErrNotFound) {
		return nil
	}
	if resolveErr != nil {
		return resolveErr
	}
	if active, activeErr := d.Store.ActiveOperationForResource(ctx, candidate.TenantID, "deployment", deploymentName); activeErr == nil {
		if active.Kind != workflows.DeleteKind && active.Kind != workflows.ServerlessDeleteKind {
			if cancelErr := d.Store.RequestOperationCancel(ctx, active.ID); cancelErr != nil && !errors.Is(cancelErr, domain.ErrNotFound) {
				return operations.Retryable("optimization_cleanup_child_cancel_failed", cancelErr)
			}
			return operations.Retryable("optimization_cleanup_child_pending", fmt.Errorf("waiting for in-flight deployment operation %s to cancel", active.ID))
		}
	} else if !errors.Is(activeErr, domain.ErrNotFound) {
		return operations.Retryable("optimization_cleanup_child_lookup_failed", activeErr)
	}
	request, _ := json.Marshal(workflows.DeleteRequest{DeploymentID: resolved.Deployment.ID, Name: deploymentName, Actor: "optimization-campaign", TenantID: candidate.TenantID})
	kind := workflows.DeleteKind
	if draft, draftErr := candidateDraft(candidate); draftErr == nil && draft.Compute.Mode == "serverless" {
		kind = workflows.ServerlessDeleteKind
	}
	operation, _, submitErr := d.Store.SubmitDeploymentDelete(ctx, candidate.TenantID, deploymentName, resolved.Deployment.ID, domain.Operation{TenantID: candidate.TenantID, Kind: kind, IdempotencyKey: childKey(candidate.ID, "cleanup"), RequestJSON: string(request), MaxAttempts: 120})
	if errors.Is(submitErr, domain.ErrConflict) && resolved.Deployment.DesiredState == "deleted" {
		return nil
	}
	if submitErr != nil {
		return submitErr
	}
	return childComplete(operation, "deployment cleanup")
}

func (d CompositeDriver) provisionNewEndpoint(ctx context.Context, campaign domain.OptimizationCampaign, candidate domain.OptimizationCandidateRun, draft optimizer.DeploymentDraft) (ProvisionResult, error) {
	request := draftCloudRequest(draft)
	request.Name = candidateDeploymentName(draft.Name, candidate.ID)
	request.TenantID, request.Actor = candidate.TenantID, "optimization-campaign"
	request.RuntimeArgs = d.fittedArgs(ctx, candidate.TenantID, draft)
	// A candidate is measured directly against its replicas, so converge
	// publishes no endpoint for it. The endpoint row the deployment trigger
	// creates is left out of the customer's endpoint list; the customer sees
	// only the endpoint activation publishes for the winner.
	request.NoEndpoint = true
	encoded, _ := json.Marshal(request)
	kind := workflows.ConvergeKind
	if request.ComputeMode == "serverless" {
		kind = workflows.ServerlessConvergeKind
	}
	deployment, operation, _, err := d.Store.SubmitCloudDeployment(ctx, domain.Deployment{TenantID: candidate.TenantID, Name: request.Name, Model: request.Model, Runtime: request.Runtime, ComputeConnectionID: request.ComputeConnectionID, MinReplicas: request.MinReplicas, MaxReplicas: request.MaxReplicas, AutoscalingEnabled: request.MaxReplicas > request.MinReplicas}, domain.Operation{TenantID: candidate.TenantID, Kind: kind, IdempotencyKey: childKey(candidate.ID, "provision"), RequestJSON: string(encoded), MaxAttempts: 120})
	if err != nil {
		return ProvisionResult{}, err
	}
	if err = childComplete(operation, "new endpoint provisioning"); err != nil {
		return ProvisionResult{}, err
	}
	resolved, err := d.Store.ResolveForTenant(ctx, candidate.TenantID, deployment.Name)
	if err != nil || resolved.Deployment.ActiveRevisionID == "" {
		return ProvisionResult{}, operations.Retryable("optimization_candidate_not_ready", errors.New("provisioned deployment has no active immutable revision"))
	}
	return ProvisionResult{DeploymentName: deployment.Name, RevisionID: resolved.Deployment.ActiveRevisionID}, nil
}

func (d CompositeDriver) provisionEvolution(ctx context.Context, campaign domain.OptimizationCampaign, candidate domain.OptimizationCandidateRun, draft optimizer.DeploymentDraft) (ProvisionResult, error) {
	revision := draftRevisionSpec(draft)
	revision.RuntimeArgs = d.fittedArgs(ctx, candidate.TenantID, draft)
	spec, _ := json.Marshal(revision)
	createRequest, _ := json.Marshal(workflows.RolloutRequest{Name: campaign.TargetDeployment, Spec: spec, TenantID: candidate.TenantID, Actor: "optimization-campaign"})
	create, _, err := d.Store.EnqueueOperation(ctx, domain.Operation{TenantID: candidate.TenantID, Kind: workflows.RolloutCreateKind, ResourceType: "deployment", ResourceName: campaign.TargetDeployment, IdempotencyKey: childKey(candidate.ID, "create-revision"), RequestJSON: string(createRequest), MaxAttempts: 5})
	if err != nil {
		return ProvisionResult{}, err
	}
	if err = childComplete(create, "candidate revision creation"); err != nil {
		return ProvisionResult{}, err
	}
	var created struct {
		CandidateID string `json:"candidate_id"`
	}
	if json.Unmarshal([]byte(create.ResultJSON), &created) != nil || created.CandidateID == "" {
		return ProvisionResult{}, operations.Permanent("optimization_child_result_invalid", errors.New("candidate creation result omitted revision identity"))
	}
	provisionRequest, _ := json.Marshal(workflows.RolloutRequest{Name: campaign.TargetDeployment, CandidateID: created.CandidateID, TenantID: candidate.TenantID, Actor: "optimization-campaign"})
	provision, _, err := d.Store.EnqueueOperation(ctx, domain.Operation{TenantID: candidate.TenantID, Kind: workflows.RolloutProvisionKind, ResourceType: "deployment", ResourceName: campaign.TargetDeployment, IdempotencyKey: childKey(candidate.ID, "provision"), RequestJSON: string(provisionRequest), MaxAttempts: 120})
	if err != nil {
		return ProvisionResult{}, err
	}
	if err = childComplete(provision, "candidate revision provisioning"); err != nil {
		return ProvisionResult{}, err
	}
	return ProvisionResult{DeploymentName: campaign.TargetDeployment, RevisionID: created.CandidateID}, nil
}

func (d CompositeDriver) inputs(ctx context.Context, candidateID string, candidate domain.OptimizationCandidateRun) (domain.OptimizationCampaign, optimizer.DeploymentDraft, error) {
	if d.Store == nil || candidate.ID == "" || candidate.ID != candidateID || candidate.TenantID == "" || candidate.CampaignID == "" {
		return domain.OptimizationCampaign{}, optimizer.DeploymentDraft{}, operations.Permanent("optimization_driver_invalid", errors.New("composite driver requires store and exact candidate identity"))
	}
	campaign, err := d.Store.OptimizationCampaign(ctx, candidate.TenantID, candidate.CampaignID)
	if err != nil {
		return campaign, optimizer.DeploymentDraft{}, err
	}
	if campaign.Intent != IntentNewEndpoint && campaign.Intent != IntentEvolveEndpoint {
		return campaign, optimizer.DeploymentDraft{}, operations.Permanent("optimization_intent_invalid", errors.New("campaign intent is unsupported"))
	}
	draft, draftErr := candidateDraft(candidate)
	if draftErr != nil {
		return campaign, draft, operations.Permanent("optimization_candidate_spec_invalid", errors.New("candidate deployment spec is invalid"))
	}
	return campaign, draft, nil
}

// authorizeCost authorizes the provider mutation and keeps the quote that
// authorized it, so the run's spend can be estimated from the bound rate. A
// failed write only leaves spend unknown; it never blocks the mutation.
func (d CompositeDriver) authorizeCost(ctx context.Context, candidate domain.OptimizationCandidateRun, draft optimizer.DeploymentDraft, budget Budget) error {
	quote, err := authorizeQuote(ctx, d.Costs, candidate.TenantID, draft, budget, d.now())
	if err != nil {
		return err
	}
	recorder, ok := d.Store.(CostQuoteRecorder)
	if !ok {
		return nil
	}
	encoded, _ := json.Marshal(CostQuoteRecord{HourlyUSD: quote.HourlyUSD, MaxReplicas: max(draft.Scaling.MaxReplicas, 1), Source: quote.Source, ObservedAt: quote.ObservedAt.UTC(), Locked: quote.Locked})
	if recordErr := recorder.RecordOptimizationCandidateCostQuote(ctx, candidate.TenantID, candidate.CampaignID, candidate.ID, string(encoded)); recordErr != nil {
		slog.Warn("optimization candidate cost quote was not recorded", "campaign_id", candidate.CampaignID, "candidate_id", candidate.ID, "error", recordErr)
	}
	return nil
}

// AuthorizeCost proves that one candidate's exact maximum execution tuple is
// covered by both a fresh sourced price and the operator's bounded approval.
// The API calls this before approval; the durable driver repeats it immediately
// before every provider mutation so a stale preflight cannot become authority.
func AuthorizeCost(ctx context.Context, costs CostAuthority, tenant string, draft optimizer.DeploymentDraft, budget Budget, now time.Time) error {
	_, err := authorizeQuote(ctx, costs, tenant, draft, budget, now)
	return err
}

func authorizeQuote(ctx context.Context, costs CostAuthority, tenant string, draft optimizer.DeploymentDraft, budget Budget, now time.Time) (CostQuote, error) {
	if costs == nil {
		return CostQuote{}, operations.Permanent("optimization_cost_authority_unavailable", errors.New("fresh sourced execution pricing is required before provider mutation"))
	}
	if strings.TrimSpace(tenant) == "" {
		return CostQuote{}, operations.Permanent("optimization_cost_authority_invalid", errors.New("tenant identity is required for execution pricing"))
	}
	now = now.UTC()
	quote, err := costs.Quote(ctx, tenant, draft, budget.ExpiresAt)
	if err != nil {
		if errors.Is(err, pricing.ErrUnavailable) {
			return CostQuote{}, operations.Retryable("optimization_cost_quote_unavailable", err)
		}
		return CostQuote{}, operations.Permanent("optimization_cost_quote_unavailable", err)
	}
	if quote.Source == "" || quote.ObservedAt.IsZero() || quote.ObservedAt.After(now.Add(maximumCostQuoteObservationDelay)) || quote.ValidUntil.Before(now) || quote.HourlyUSD <= 0 || math.IsNaN(quote.HourlyUSD) || math.IsInf(quote.HourlyUSD, 0) {
		return CostQuote{}, operations.Permanent("optimization_cost_quote_invalid", errors.New("execution cost quote must be fresh, sourced, finite, and positive"))
	}
	projected := quote.HourlyUSD * budget.ExpiresAt.Sub(now).Hours()
	if quote.HardMaximumCostUSD > 0 && quote.HardMaximumCostUSD < projected {
		projected = quote.HardMaximumCostUSD
	}
	if projected > budget.MaxCostUSD {
		return CostQuote{}, operations.Permanent("optimization_cost_cap_exceeded", fmt.Errorf("maximum authorized candidate spend $%.2f is below sourced worst-case $%.2f", budget.MaxCostUSD, projected))
	}
	return quote, nil
}

func (d CompositeDriver) budgetContext(ctx context.Context, budget Budget) (context.Context, context.CancelFunc) {
	if budget.ExpiresAt.IsZero() {
		return context.WithCancel(ctx)
	}
	remaining := budget.ExpiresAt.Sub(d.now())
	if remaining <= 0 {
		deadline := time.Now()
		return context.WithDeadline(ctx, deadline)
	}
	return context.WithDeadline(ctx, time.Now().Add(remaining))
}

func (d CompositeDriver) adoptBenchmark(ctx context.Context, candidate domain.OptimizationCandidateRun, profile performanceprofile.Profile) (domain.BenchmarkResult, bool, error) {
	rows, err := d.Store.BenchmarksForDeployment(ctx, candidate.TenantID, candidate.DeploymentName, 100)
	if err != nil {
		return domain.BenchmarkResult{}, false, err
	}
	for _, row := range rows {
		if row.RevisionID != candidate.RevisionID || row.CreatedAt.Before(candidate.UpdatedAt) {
			continue
		}
		// Only evidence produced by the current campaign method is adopted. A
		// single-run row from an older control plane must be measured again.
		var workload struct {
			Profile           string `json:"profile"`
			ProfileVersion    string `json:"profile_version"`
			MeasurementMethod string `json:"measurement_method"`
		}
		if json.Unmarshal([]byte(row.WorkloadJSON), &workload) == nil && workload.Profile == profile.Name && workload.ProfileVersion == performanceprofile.Version && workload.MeasurementMethod == MeasurementMethod {
			return row, true, nil
		}
	}
	return domain.BenchmarkResult{}, false, nil
}

func (d CompositeDriver) now() time.Time {
	if d.Now != nil {
		return d.Now().UTC()
	}
	return time.Now().UTC()
}

func campaignProfile(campaign domain.OptimizationCampaign, proposalCandidateID string) (string, error) {
	var proposal optimizer.Proposal
	if json.Unmarshal([]byte(campaign.ProposalJSON), &proposal) != nil {
		return "", errors.New("campaign proposal is invalid")
	}
	for _, candidate := range proposal.Candidates {
		if candidate.ID == proposalCandidateID && candidate.BenchmarkProfile != "" {
			return candidate.BenchmarkProfile, nil
		}
	}
	return "", errors.New("campaign proposal omitted candidate benchmark profile")
}

func childComplete(operation domain.Operation, label string) error {
	switch operation.Status {
	case "succeeded":
		return nil
	case "failed", "cancelled":
		message := operation.Message
		if message == "" {
			message = label + " failed"
		}
		if operation.Retryable {
			return operations.Retryable("optimization_child_retryable", errors.New(message))
		}
		code := strings.TrimSpace(operation.ErrorCode)
		if code == "" {
			code = "optimization_child_failed"
		}
		return operations.Permanent(code, errors.New(message))
	default:
		return operations.Retryable("optimization_child_pending", fmt.Errorf("%s is %s", label, operation.Status))
	}
}

func draftCloudRequest(draft optimizer.DeploymentDraft) workflows.CloudRequest {
	return workflows.CloudRequest{Name: draft.Name, Model: draft.Model.ID, ModelRevision: draft.Model.Revision, ModelSecretReferenceID: draft.ModelSecretReferenceID, ModelAdapters: draft.Model.Adapters, Runtime: draft.Runtime.Engine, RuntimeVersion: draft.Runtime.Version, RuntimeArgs: draft.Runtime.Args, RuntimeEnv: draft.Runtime.Env, KernelConfigs: draft.Runtime.KernelConfigs, Workload: draft.Runtime.Workload, Cloud: draft.Provider.Cloud, ProviderAdapter: draft.Provider.Adapter, ComputeConnectionID: draft.ComputeConnectionID, ComputeMode: draft.Compute.Mode, GPU: draft.Resources.GPU, GPUCount: draft.Resources.GPUCount, Region: draft.Provider.Region, MinReplicas: draft.Scaling.MinReplicas, MaxReplicas: draft.Scaling.MaxReplicas, Serving: draft.Serving}
}

func draftRevisionSpec(draft optimizer.DeploymentDraft) domain.DeploymentRevisionSpec {
	return domain.DeploymentRevisionSpec{Model: draft.Model.ID, ModelRevision: draft.Model.Revision, ModelSecretReferenceID: draft.ModelSecretReferenceID, ModelAdapters: draft.Model.Adapters, Runtime: draft.Runtime.Engine, RuntimeVersion: draft.Runtime.Version, RuntimeArgs: draft.Runtime.Args, RuntimeEnv: draft.Runtime.Env, KernelConfigs: draft.Runtime.KernelConfigs, Workload: draft.Runtime.Workload, RoutingStrategy: draft.Routing.Strategy, MinReplicas: draft.Scaling.MinReplicas, MaxReplicas: draft.Scaling.MaxReplicas, AutoscalingEnabled: draft.Scaling.MaxReplicas > draft.Scaling.MinReplicas, ComputeMode: draft.Compute.Mode, Cloud: draft.Provider.Cloud, ProviderAdapter: draft.Provider.Adapter, ComputeConnectionID: draft.ComputeConnectionID, GPU: draft.Resources.GPU, GPUCount: draft.Resources.GPUCount, Region: draft.Provider.Region, Serving: draft.Serving}
}

// fittedArgs is a setup's runtime arguments with the context bound its GPU
// needs. 3 Dec 2026: a Qwen3 8B setup on a RunPod L4 ran vLLM at the model's
// 40960-token context and never started, while the plain deploy of the same
// model on the same card was bounded to 8192 and served.
func (d CompositeDriver) fittedArgs(ctx context.Context, tenant string, draft optimizer.DeploymentDraft) []string {
	request := draftCloudRequest(draft)
	request.RuntimeArgs = append([]string(nil), draft.Runtime.Args...)
	if d.FitContext != nil {
		d.FitContext(ctx, tenant, &request)
	}
	return request.RuntimeArgs
}

func childKey(candidateID, step string) string { return "optimization:" + candidateID + ":" + step }

func candidateDeploymentName(base, candidateID string) string {
	suffix := candidateID
	if len(suffix) > 8 {
		suffix = suffix[:8]
	}
	maximumBase := 63 - len("-opt-") - len(suffix)
	base = strings.Trim(strings.ToLower(base), "-")
	if base == "" {
		base = "candidate"
	}
	if len(base) > maximumBase {
		base = strings.TrimRight(base[:maximumBase], "-")
	}
	return base + "-opt-" + suffix
}

func candidateDraft(candidate domain.OptimizationCandidateRun) (optimizer.DeploymentDraft, error) {
	var draft optimizer.DeploymentDraft
	if json.Unmarshal([]byte(candidate.DeploymentSpecJSON), &draft) != nil || strings.TrimSpace(draft.Name) == "" || strings.TrimSpace(draft.Model.ID) == "" {
		return draft, errors.New("candidate deployment spec is invalid")
	}
	return draft, nil
}

func measuredResult(row domain.BenchmarkResult) MeasurementResult {
	evidence, _ := json.Marshal(map[string]any{"benchmark_id": row.ID, "revision_id": row.RevisionID, "workload": json.RawMessage(row.WorkloadJSON), "request_count": row.RequestCount, "failed": row.Failed, "ttft_p95_ms": row.TTFTP95MS, "tpot_p95_ms": row.TPOTP95MS, "latency_p95_ms": row.LatencyP95MS, "output_tokens_second": row.OutputTokenThroughput, "goodput": row.Goodput, "cost": json.RawMessage(row.CostMetadataJSON)})
	return MeasurementResult{BenchmarkID: row.ID, ActualEvidenceJSON: string(evidence)}
}
