package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/authz"
	"github.com/infercrane/infercrane/internal/autoscale"
	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/operations"
	"github.com/infercrane/infercrane/internal/optimizationcampaign"
	"github.com/infercrane/infercrane/internal/optimizedartifact"
	"github.com/infercrane/infercrane/internal/overflow"
	"github.com/infercrane/infercrane/internal/passport"
	"github.com/infercrane/infercrane/internal/releaseguard"
	"github.com/infercrane/infercrane/internal/runtimecontract"
	"github.com/infercrane/infercrane/internal/servingcontract"
	"github.com/infercrane/infercrane/internal/support"
	"github.com/infercrane/infercrane/internal/workflows"
)

type storeCampaignDriver struct {
	deployment, revision, quality, lab string
}

func (d storeCampaignDriver) Provision(context.Context, string, domain.OptimizationCandidateRun, optimizationcampaign.Budget) (optimizationcampaign.ProvisionResult, error) {
	return optimizationcampaign.ProvisionResult{DeploymentName: d.deployment, RevisionID: d.revision}, nil
}
func (d storeCampaignDriver) Measure(context.Context, string, domain.OptimizationCandidateRun, optimizationcampaign.Budget) (optimizationcampaign.MeasurementResult, error) {
	return optimizationcampaign.MeasurementResult{BenchmarkID: "benchmark-fixture", ActualEvidenceJSON: `{"fixture":"measured"}`}, nil
}
func (d storeCampaignDriver) Validate(context.Context, string, domain.OptimizationCandidateRun) (optimizationcampaign.ValidationResult, error) {
	return optimizationcampaign.ValidationResult{QualityEvidenceID: d.quality, Passed: true}, nil
}
func (d storeCampaignDriver) Rank(context.Context, string, domain.OptimizationCandidateRun) (optimizationcampaign.RankingResult, error) {
	return optimizationcampaign.RankingResult{LabEvaluationID: d.lab, Decision: optimizationcampaign.RankSelect}, nil
}
func (storeCampaignDriver) Guard(context.Context, string, domain.OptimizationCandidateRun) (optimizationcampaign.GuardResult, error) {
	return optimizationcampaign.GuardResult{}, errors.New("new endpoint must not call Release Guard")
}
func (storeCampaignDriver) Cleanup(context.Context, string, domain.OptimizationCandidateRun) error {
	return nil
}

func TestTargetAndDeploymentLifecycle(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)

	first, err := s.AddTarget(ctx, domain.Target{
		Name: "worker-a", URL: "http://127.0.0.1:8001/", Provider: "existing",
		Runtime: "vllm", UpstreamModel: "Qwen/Qwen2.5-7B",
	})
	if err != nil {
		t.Fatalf("add target: %v", err)
	}
	if first.URL != "http://127.0.0.1:8001" {
		t.Fatalf("URL = %q, want normalized URL", first.URL)
	}
	if first.ID == "" || first.CreatedAt.IsZero() || first.UpdatedAt.IsZero() {
		t.Fatal("target identity and timestamps must be populated")
	}

	again, err := s.AddTarget(ctx, domain.Target{
		Name: "worker-a", URL: "http://127.0.0.1:8001", Provider: "existing",
		Runtime: "vllm", UpstreamModel: "Qwen/Qwen2.5-7B",
	})
	if err != nil || again.ID != first.ID {
		t.Fatalf("idempotent add = (%q, %v), want %q", again.ID, err, first.ID)
	}

	omittedMetadata, err := s.AddTarget(ctx, domain.Target{
		Name: "worker-a", URL: "http://127.0.0.1:8001", Provider: "existing",
		Runtime: "vllm",
	})
	if err != nil || omittedMetadata.ID != first.ID || omittedMetadata.UpstreamModel != first.UpstreamModel {
		t.Fatalf("metadata-omitting retry = (%#v, %v), want enriched target %#v", omittedMetadata, err, first)
	}
	if _, err = s.AddTarget(ctx, domain.Target{
		Name: "worker-a", URL: "http://127.0.0.1:8001", Provider: "existing",
		Runtime: "vllm", UpstreamModel: "different-model",
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("contradictory metadata error = %v, want conflict", err)
	}

	deployment, err := s.CreateDeployment(ctx, domain.Deployment{
		Name: "qwen-prod", Model: "qwen", RoutingStrategy: "round-robin",
	}, []string{"worker-a", "worker-a"})
	if err != nil {
		t.Fatalf("create deployment: %v", err)
	}
	if deployment.ID == "" || deployment.CreatedAt.IsZero() {
		t.Fatal("deployment identity and timestamps must be populated")
	}

	resolved, err := s.Resolve(ctx, "qwen-prod")
	if err != nil {
		t.Fatalf("resolve deployment: %v", err)
	}
	if len(resolved.Targets) != 1 || resolved.Targets[0].ID != first.ID {
		t.Fatalf("resolved targets = %#v", resolved.Targets)
	}

	events, err := s.Events(ctx, "qwen-prod")
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	if len(events) != 1 || events[0].Type != "deployment_created" || events[0].CreatedAt.IsZero() {
		t.Fatalf("events = %#v", events)
	}
}

func TestNativeSandboxMetadataOwnsIdentityAndUsageIsIdempotent(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	created, fresh, err := s.CreateNativeSandbox(ctx, domain.NativeSandbox{
		TenantID: "global", CreatedBy: "operator", DisplayName: "Agent workbench",
		Purpose: "coding_agent", SourceType: "empty_workspace", TemplateID: "coding-agent",
		Status: "creating_workspace", IdempotencyKey: "native-sandbox-" + suffix,
		InputDigest: strings.Repeat("a", 64), BrezelProjectID: "provider-project-" + suffix,
	})
	if err != nil || !fresh || created.ID == "" {
		t.Fatalf("create native sandbox=%#v fresh=%v err=%v", created, fresh, err)
	}
	replayed, fresh, err := s.CreateNativeSandbox(ctx, domain.NativeSandbox{
		TenantID: "global", CreatedBy: "operator", DisplayName: "Agent workbench",
		Purpose: "coding_agent", SourceType: "empty_workspace", TemplateID: "coding-agent",
		Status: "creating_workspace", IdempotencyKey: "native-sandbox-" + suffix,
		InputDigest: strings.Repeat("a", 64), BrezelProjectID: "provider-project-" + suffix,
	})
	if err != nil || fresh || replayed.ID != created.ID {
		t.Fatalf("replay=%#v fresh=%v err=%v", replayed, fresh, err)
	}
	if _, err = s.NativeSandbox(ctx, "another-tenant", created.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("cross-tenant lookup err=%v", err)
	}
	event := domain.SandboxUsageEvent{EventID: "usage-" + suffix, TenantID: "global", SandboxID: created.ID, ProviderOperationID: "execution-" + suffix, EventType: "command.completed", OccurredAt: time.Now().UTC(), TemplateID: created.TemplateID, RuntimeClass: "firecracker-cpu", CommandDurationMilliseconds: 12, CommandExitClass: "success", MetadataVersion: 1}
	inserted, err := s.AppendSandboxUsageEvent(ctx, event)
	if err != nil || !inserted {
		t.Fatalf("append usage inserted=%v err=%v", inserted, err)
	}
	inserted, err = s.AppendSandboxUsageEvent(ctx, event)
	if err != nil || inserted {
		t.Fatalf("duplicate usage inserted=%v err=%v", inserted, err)
	}
}

func TestOptimizationCampaignIsBoundedDurableFencedAndCleansRejectedCandidate(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	suffix := time.Now().UTC().Format("150405.000000000")
	target, err := s.AddTarget(ctx, domain.Target{Name: "optimization-target-" + suffix, URL: "http://optimization-" + suffix, Provider: "existing", Runtime: "vllm", UpstreamModel: "meta-llama/Llama-3.1-8B-Instruct"})
	if err != nil {
		t.Fatal(err)
	}
	deployment, err := s.ApplyDeployment(ctx, domain.Deployment{Name: "llama-interactive-" + suffix, Model: target.UpstreamModel}, []string{target.Name})
	if err != nil {
		t.Fatal(err)
	}
	campaign := domain.OptimizationCampaign{TenantID: "global", IdempotencyKey: "optimize-" + suffix, InputDigest: strings.Repeat("a", 64), ModelIdentity: "meta-llama/Llama-3.1-8B-Instruct", Objective: "interactive", Source: "catalog-candidate-planner-v1", Intent: optimizationcampaign.IntentEvolveEndpoint, TargetDeployment: deployment.Name, ProposalJSON: `{"schema_version":"infercrane.optimizer.proposal/v1"}`}
	candidates := []domain.OptimizationCandidateRun{{ProposalCandidateID: strings.Repeat("b", 64), Rank: 1, EvidenceState: "unmeasured", DeploymentSpecJSON: `{"name":"` + deployment.Name + `"}`, PredictedEvidenceJSON: `{}`, ActualEvidenceJSON: `{}`}}
	created, fresh, err := s.CreateOptimizationCampaign(ctx, campaign, candidates)
	if err != nil || !fresh || created.State != optimizationcampaign.CampaignAwaitingApproval || len(created.Candidates) != 1 {
		t.Fatalf("create=%+v fresh=%t err=%v", created, fresh, err)
	}
	replayed, fresh, err := s.CreateOptimizationCampaign(ctx, campaign, candidates)
	if err != nil || fresh || replayed.ID != created.ID {
		t.Fatalf("replay=%+v fresh=%t err=%v", replayed, fresh, err)
	}
	conflict := campaign
	conflict.InputDigest = strings.Repeat("c", 64)
	if _, _, err = s.CreateOptimizationCampaign(ctx, conflict, candidates); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("conflicting idempotency intent error=%v", err)
	}
	expiry := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	approved, err := s.ApproveOptimizationCampaign(ctx, "global", created.ID, "operator", 10, expiry)
	if err != nil || approved.State != optimizationcampaign.CampaignApproved || approved.ApprovedMaxCostUSD == nil || *approved.ApprovedMaxCostUSD != 10 {
		t.Fatalf("approved=%+v err=%v", approved, err)
	}
	retriedApproval, err := s.ApproveOptimizationCampaign(ctx, "global", created.ID, "operator", 10, expiry.Add(10*time.Second))
	if err != nil || retriedApproval.ApprovalExpiresAt == nil || !retriedApproval.ApprovalExpiresAt.Equal(expiry) {
		t.Fatalf("idempotent approval extended authority or failed: %+v err=%v", retriedApproval, err)
	}
	candidateID := approved.Candidates[0].ID
	if _, err = s.TransitionOptimizationCandidate(ctx, "global", approved.ID, candidateID, optimizationcampaign.CandidateProposed, optimizationcampaign.CandidateGuardPassed, domain.OptimizationCandidateRun{ReleaseGuardEvaluationID: "guard"}); err == nil {
		t.Fatal("worker skipped measurement and validation boundaries")
	}
	quality, _, err := s.RecordQualityEvidence(ctx, "global", deployment.Name, domain.QualityEvidence{RevisionID: deployment.ActiveRevisionID, Suite: "campaign-output", SuiteVersion: "git:abc", Evaluator: "offline-evaluator", EvaluatorVersion: "1.0.0", Score: .98, Passed: true, SampleCount: 100, ArtifactDigest: "sha256:" + strings.Repeat("a", 64), PayloadDigest: "sha256:" + strings.Repeat("b", 64), Signature: "signature", PublicKey: "public-key", Algorithm: "Ed25519-SHA256", KeyID: "sha256:key", EvaluatedAt: time.Now().UTC()})
	if err != nil {
		t.Fatal(err)
	}
	labRow, err := s.RecordLabEvaluation(ctx, "global", domain.LabEvaluation{ModelIdentity: campaign.ModelIdentity, AlgorithmVersion: "inference-lab-v3", InputJSON: `{"objective":"interactive"}`, ResultsJSON: `[{"selected":false}]`, InputDigest: strings.Repeat("c", 64)})
	if err != nil {
		t.Fatal(err)
	}
	state := optimizationcampaign.CandidateProposed
	steps := []struct {
		to      string
		updates domain.OptimizationCandidateRun
	}{
		{optimizationcampaign.CandidateProvisioning, domain.OptimizationCandidateRun{}},
		{optimizationcampaign.CandidateReady, domain.OptimizationCandidateRun{DeploymentName: deployment.Name, RevisionID: deployment.ActiveRevisionID}},
		{optimizationcampaign.CandidateMeasuring, domain.OptimizationCandidateRun{}},
		{optimizationcampaign.CandidateValidating, domain.OptimizationCandidateRun{BenchmarkID: "bench-1", ActualEvidenceJSON: `{"ttft_p95_ms":210}`}},
		{optimizationcampaign.CandidateRanked, domain.OptimizationCandidateRun{BenchmarkID: "bench-1", QualityEvidenceID: quality.ID}},
		{optimizationcampaign.CandidateRejected, domain.OptimizationCandidateRun{LabEvaluationID: labRow.ID, FailureCode: "slo_regression"}},
		{optimizationcampaign.CandidateCleaned, domain.OptimizationCandidateRun{}},
	}
	for _, step := range steps {
		row, transitionErr := s.TransitionOptimizationCandidate(ctx, "global", approved.ID, candidateID, state, step.to, step.updates)
		if transitionErr != nil || row.State != step.to {
			t.Fatalf("transition %s -> %s row=%+v err=%v", state, step.to, row, transitionErr)
		}
		state = step.to
	}
	if _, err = s.TransitionOptimizationCandidate(ctx, "global", approved.ID, candidateID, optimizationcampaign.CandidateProposed, optimizationcampaign.CandidateProvisioning, domain.OptimizationCandidateRun{}); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("stale worker transition error=%v", err)
	}
	loaded, err := s.OptimizationCampaign(ctx, "global", approved.ID)
	if err != nil || loaded.State != optimizationcampaign.CampaignCleaned || loaded.Candidates[0].EvidenceState != "stale" || loaded.Candidates[0].FailureCode != "slo_regression" || !strings.Contains(loaded.Candidates[0].ActualEvidenceJSON, "ttft_p95_ms") {
		t.Fatalf("loaded=%+v err=%v", loaded, err)
	}
	if _, err = s.CancelOptimizationCampaign(ctx, "global", "missing-campaign"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing cancellation error=%v", err)
	}
}

func TestOptimizationCampaignIntentSeparatesNewEndpointQualificationFromEvolutionGuard(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	suffix := time.Now().UTC().Format("150405.000000000")
	model := "Qwen/Qwen3-8B"
	target, err := s.AddTarget(ctx, domain.Target{Name: "new-endpoint-target-" + suffix, URL: "http://new-endpoint-" + suffix, Provider: "existing", Runtime: "vllm", UpstreamModel: model})
	if err != nil {
		t.Fatal(err)
	}
	deployment, err := s.ApplyDeployment(ctx, domain.Deployment{Name: "new-endpoint-" + suffix, Model: model}, []string{target.Name})
	if err != nil {
		t.Fatal(err)
	}
	campaign, _, err := s.CreateOptimizationCampaign(ctx, domain.OptimizationCampaign{TenantID: "global", IdempotencyKey: "new-endpoint-campaign-" + suffix, InputDigest: strings.Repeat("1", 64), ModelIdentity: model, Objective: "interactive", Source: "catalog-candidate-planner-v1", Intent: optimizationcampaign.IntentNewEndpoint, ProposalJSON: `{"schema_version":"infercrane.optimizer.proposal/v1"}`}, []domain.OptimizationCandidateRun{{ProposalCandidateID: strings.Repeat("2", 64), Rank: 1, EvidenceState: "unmeasured", DeploymentSpecJSON: `{"name":"candidate"}`, PredictedEvidenceJSON: `{}`, ActualEvidenceJSON: `{}`}})
	if err != nil || campaign.Intent != optimizationcampaign.IntentNewEndpoint || campaign.TargetDeployment != "" {
		t.Fatalf("new endpoint campaign=%+v err=%v", campaign, err)
	}
	campaign, err = s.ApproveOptimizationCampaign(ctx, "global", campaign.ID, "operator", 5, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	quality, _, err := s.RecordQualityEvidence(ctx, "global", deployment.Name, domain.QualityEvidence{RevisionID: deployment.ActiveRevisionID, Suite: "new-endpoint", SuiteVersion: "git:abc", Evaluator: "offline-evaluator", EvaluatorVersion: "1.0.0", Score: .99, Passed: true, SampleCount: 50, ArtifactDigest: "sha256:" + strings.Repeat("3", 64), PayloadDigest: "sha256:" + strings.Repeat("4", 64), Signature: "signature", PublicKey: "public-key", Algorithm: "Ed25519-SHA256", KeyID: "sha256:key", EvaluatedAt: time.Now().UTC()})
	if err != nil {
		t.Fatal(err)
	}
	labRow, err := s.RecordLabEvaluation(ctx, "global", domain.LabEvaluation{ModelIdentity: model, AlgorithmVersion: "inference-lab-v3", InputJSON: `{"objective":"interactive"}`, ResultsJSON: `[{"selected":true}]`, InputDigest: strings.Repeat("5", 64)})
	if err != nil {
		t.Fatal(err)
	}
	candidateID, state := campaign.Candidates[0].ID, optimizationcampaign.CandidateProposed
	steps := []struct {
		to      string
		updates domain.OptimizationCandidateRun
	}{
		{optimizationcampaign.CandidateProvisioning, domain.OptimizationCandidateRun{}},
		{optimizationcampaign.CandidateReady, domain.OptimizationCandidateRun{DeploymentName: deployment.Name, RevisionID: deployment.ActiveRevisionID}},
		{optimizationcampaign.CandidateMeasuring, domain.OptimizationCandidateRun{}},
		{optimizationcampaign.CandidateValidating, domain.OptimizationCandidateRun{BenchmarkID: "bench-new"}},
		{optimizationcampaign.CandidateRanked, domain.OptimizationCandidateRun{BenchmarkID: "bench-new", QualityEvidenceID: quality.ID}},
		{optimizationcampaign.CandidateQualified, domain.OptimizationCandidateRun{LabEvaluationID: labRow.ID}},
	}
	for _, step := range steps {
		if _, err = s.TransitionOptimizationCandidate(ctx, "global", campaign.ID, candidateID, state, step.to, step.updates); err != nil {
			t.Fatalf("new endpoint transition %s -> %s: %v", state, step.to, err)
		}
		state = step.to
	}
	loaded, err := s.OptimizationCampaign(ctx, "global", campaign.ID)
	if err != nil || loaded.State != optimizationcampaign.CampaignQualified || loaded.Candidates[0].ReleaseGuardEvaluationID != "" {
		t.Fatalf("new endpoint invented a guard boundary: %+v err=%v", loaded, err)
	}
	if _, err = s.TransitionOptimizationCandidate(ctx, "global", campaign.ID, candidateID, optimizationcampaign.CandidateQualified, optimizationcampaign.CandidatePromoted, domain.OptimizationCandidateRun{}); err != nil {
		t.Fatalf("explicit new endpoint activation was rejected: %v", err)
	}
}

// A measurement can outlive its approval, for example when serving pods or
// the control plane stall. The coordinator then fails the candidate so its
// resources are cleaned. The store must accept that failure after expiry;
// otherwise every retry ends in a fence conflict and the paid deployment
// stays allocated.
func TestOptimizationCampaignExpiredApprovalFailsAndCleansMeasuringCandidate(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	suffix := time.Now().UTC().Format("150405.000000000")
	model := "Qwen/Qwen3-8B"
	target, err := s.AddTarget(ctx, domain.Target{Name: "campaign-expiry-target-" + suffix, URL: "http://campaign-expiry-" + suffix, Provider: "existing", Runtime: "vllm", UpstreamModel: model})
	if err != nil {
		t.Fatal(err)
	}
	deployment, err := s.ApplyDeployment(ctx, domain.Deployment{Name: "campaign-expiry-" + suffix, Model: model}, []string{target.Name})
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := s.ResolveForTenant(ctx, "global", deployment.Name)
	if err != nil {
		t.Fatal(err)
	}
	campaign, _, err := s.CreateOptimizationCampaign(ctx, domain.OptimizationCampaign{TenantID: "global", IdempotencyKey: "campaign-expiry-" + suffix, InputDigest: strings.Repeat("e", 64), ModelIdentity: model, Objective: "interactive", Source: "fixture", Intent: optimizationcampaign.IntentNewEndpoint, ProposalJSON: `{"schema_version":"infercrane.optimizer.proposal/v1"}`}, []domain.OptimizationCandidateRun{{ProposalCandidateID: strings.Repeat("f", 64), Rank: 1, EvidenceState: "unmeasured", DeploymentSpecJSON: `{"name":"candidate"}`, PredictedEvidenceJSON: `{}`, ActualEvidenceJSON: `{}`}})
	if err != nil {
		t.Fatal(err)
	}
	campaign, err = s.ApproveOptimizationCampaign(ctx, "global", campaign.ID, "operator", 1, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	candidateID, state := campaign.Candidates[0].ID, optimizationcampaign.CandidateProposed
	for _, step := range []struct {
		to      string
		updates domain.OptimizationCandidateRun
	}{
		{optimizationcampaign.CandidateProvisioning, domain.OptimizationCandidateRun{}},
		{optimizationcampaign.CandidateReady, domain.OptimizationCandidateRun{DeploymentName: deployment.Name, RevisionID: resolved.Deployment.ActiveRevisionID}},
		{optimizationcampaign.CandidateMeasuring, domain.OptimizationCandidateRun{}},
	} {
		if _, err = s.TransitionOptimizationCandidate(ctx, "global", campaign.ID, candidateID, state, step.to, step.updates); err != nil {
			t.Fatalf("transition %s -> %s: %v", state, step.to, err)
		}
		state = step.to
	}
	if _, err = s.ExecContext(ctx, `UPDATE optimization_campaigns SET approval_expires_at=NOW()-INTERVAL '1 second' WHERE tenant_id=? AND id=?`, "global", campaign.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.TransitionOptimizationCandidate(ctx, "global", campaign.ID, candidateID, optimizationcampaign.CandidateMeasuring, optimizationcampaign.CandidateValidating, domain.OptimizationCandidateRun{BenchmarkID: "benchmark-after-expiry"}); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("expired approval still recorded measured progress: %v", err)
	}

	request, _ := json.Marshal(optimizationcampaign.ExecuteRequest{TenantID: "global", CampaignID: campaign.ID, Candidates: []string{candidateID}})
	op, _, err := s.EnqueueOperation(ctx, domain.Operation{TenantID: "global", Kind: optimizationcampaign.ExecuteKind, ResourceType: "optimization_campaign", ResourceName: campaign.ID, IdempotencyKey: "execute:" + campaign.ID, RequestJSON: string(request), MaxAttempts: 10})
	if err != nil {
		t.Fatal(err)
	}
	driver := storeCampaignDriver{deployment: deployment.Name, revision: resolved.Deployment.ActiveRevisionID}
	worker := operations.Worker{Repository: s, Handlers: optimizationcampaign.Handlers(optimizationcampaign.Coordinator{Repository: s, Driver: driver}), Owner: "campaign-expiry-worker", Lease: 3 * time.Second, BaseBackoff: time.Hour, MaxBackoff: time.Hour, Jitter: func(delay time.Duration) time.Duration { return delay }}
	if worked, workerErr := worker.Once(ctx); workerErr != nil || !worked {
		t.Fatalf("worker worked=%t err=%v", worked, workerErr)
	}
	op, err = s.Operation(ctx, op.ID)
	if err != nil || op.Status != "succeeded" {
		t.Fatalf("expired campaign did not converge: status=%s error_code=%s message=%q err=%v", op.Status, op.ErrorCode, op.Message, err)
	}
	loaded, err := s.OptimizationCampaign(ctx, "global", campaign.ID)
	if err != nil || loaded.State != optimizationcampaign.CampaignCleaned || loaded.Candidates[0].State != optimizationcampaign.CandidateCleaned || loaded.Candidates[0].FailureCode != "approval_expired" || loaded.Candidates[0].BenchmarkID != "" {
		t.Fatalf("expired candidate was not failed and cleaned: campaign=%+v err=%v", loaded, err)
	}
}

func TestOptimizationCampaignDurableOperationRunsAndCleansThroughPostgres(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	suffix := time.Now().UTC().Format("150405.000000000")
	model := "Qwen/Qwen3-8B"
	target, err := s.AddTarget(ctx, domain.Target{Name: "campaign-worker-target-" + suffix, URL: "http://campaign-worker-" + suffix, Provider: "existing", Runtime: "vllm", UpstreamModel: model})
	if err != nil {
		t.Fatal(err)
	}
	deployment, err := s.ApplyDeployment(ctx, domain.Deployment{Name: "campaign-worker-" + suffix, Model: model}, []string{target.Name})
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := s.ResolveForTenant(ctx, "global", deployment.Name)
	if err != nil {
		t.Fatal(err)
	}
	quality, _, err := s.RecordQualityEvidence(ctx, "global", deployment.Name, domain.QualityEvidence{RevisionID: resolved.Deployment.ActiveRevisionID, Suite: "campaign-worker", SuiteVersion: "git:abc", Evaluator: "offline-evaluator", EvaluatorVersion: "1.0.0", Score: .99, Passed: true, SampleCount: 50, ArtifactDigest: "sha256:" + strings.Repeat("6", 64), PayloadDigest: "sha256:" + strings.Repeat("7", 64), Signature: "signature", PublicKey: "public-key", Algorithm: "Ed25519-SHA256", KeyID: "sha256:key", EvaluatedAt: time.Now().UTC()})
	if err != nil {
		t.Fatal(err)
	}
	lab, err := s.RecordLabEvaluation(ctx, "global", domain.LabEvaluation{ModelIdentity: model, AlgorithmVersion: "inference-lab-v3", InputJSON: `{"objective":"interactive"}`, ResultsJSON: `[{"selected":true}]`, InputDigest: strings.Repeat("8", 64)})
	if err != nil {
		t.Fatal(err)
	}
	campaign, _, err := s.CreateOptimizationCampaign(ctx, domain.OptimizationCampaign{TenantID: "global", IdempotencyKey: "campaign-worker-" + suffix, InputDigest: strings.Repeat("9", 64), ModelIdentity: model, Objective: "interactive", Source: "fixture", Intent: optimizationcampaign.IntentNewEndpoint, ProposalJSON: `{"schema_version":"infercrane.optimizer.proposal/v1"}`}, []domain.OptimizationCandidateRun{{ProposalCandidateID: strings.Repeat("a", 64), Rank: 1, EvidenceState: "unmeasured", DeploymentSpecJSON: `{"name":"candidate"}`, PredictedEvidenceJSON: `{}`, ActualEvidenceJSON: `{}`}})
	if err != nil {
		t.Fatal(err)
	}
	campaign, err = s.ApproveOptimizationCampaign(ctx, "global", campaign.ID, "operator", 1, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	request, _ := json.Marshal(optimizationcampaign.ExecuteRequest{TenantID: "global", CampaignID: campaign.ID, Candidates: []string{campaign.Candidates[0].ID}})
	op, created, err := s.EnqueueOperation(ctx, domain.Operation{TenantID: "global", Kind: optimizationcampaign.ExecuteKind, ResourceType: "optimization_campaign", ResourceName: campaign.ID, IdempotencyKey: "execute:" + campaign.ID, RequestJSON: string(request), MaxAttempts: 10})
	if err != nil || !created {
		t.Fatalf("enqueue=%+v created=%t err=%v", op, created, err)
	}
	driver := storeCampaignDriver{deployment: deployment.Name, revision: resolved.Deployment.ActiveRevisionID, quality: quality.ID, lab: lab.ID}
	worker := operations.Worker{Repository: s, Handlers: optimizationcampaign.Handlers(optimizationcampaign.Coordinator{Repository: s, Driver: driver}), Owner: "campaign-worker-a", Lease: 3 * time.Second, BaseBackoff: time.Hour, MaxBackoff: time.Hour, Jitter: func(delay time.Duration) time.Duration { return delay }}
	if worked, workerErr := worker.Once(ctx); workerErr != nil || !worked {
		t.Fatalf("worker worked=%t err=%v", worked, workerErr)
	}
	op, err = s.Operation(ctx, op.ID)
	campaign, campaignErr := s.OptimizationCampaign(ctx, "global", campaign.ID)
	if err != nil || campaignErr != nil || op.Status != "waiting" || !op.Retryable || campaign.State != optimizationcampaign.CampaignQualified || campaign.Candidates[0].State != optimizationcampaign.CandidateQualified {
		t.Fatalf("operation=%+v campaign=%+v err=%v campaign_err=%v", op, campaign, err, campaignErr)
	}
	if _, duplicate, enqueueErr := s.EnqueueOperation(ctx, domain.Operation{TenantID: "global", Kind: optimizationcampaign.ExecuteKind, ResourceType: "optimization_campaign", ResourceName: campaign.ID, IdempotencyKey: "execute:" + campaign.ID, RequestJSON: string(request), MaxAttempts: 10}); enqueueErr != nil || duplicate {
		t.Fatalf("duplicate execution created=%t err=%v", duplicate, enqueueErr)
	}
	campaign, err = s.CancelOptimizationCampaign(ctx, "global", campaign.ID)
	if err != nil {
		t.Fatal(err)
	}
	cleanup, _, err := s.EnqueueOperation(ctx, domain.Operation{TenantID: "global", Kind: optimizationcampaign.CleanupKind, ResourceType: "optimization_campaign", ResourceName: campaign.ID, IdempotencyKey: "cleanup:" + campaign.ID, RequestJSON: string(request), MaxAttempts: 10})
	if err != nil {
		t.Fatal(err)
	}
	worker.Owner = "campaign-worker-b"
	if worked, workerErr := worker.Once(ctx); workerErr != nil || !worked {
		t.Fatalf("cleanup worker worked=%t err=%v", worked, workerErr)
	}
	cleanup, _ = s.Operation(ctx, cleanup.ID)
	campaign, _ = s.OptimizationCampaign(ctx, "global", campaign.ID)
	if cleanup.Status != "succeeded" || campaign.State != optimizationcampaign.CampaignCleaned || campaign.Candidates[0].State != optimizationcampaign.CandidateCleaned {
		t.Fatalf("cleanup=%+v campaign=%+v", cleanup, campaign)
	}
}

func TestLabEvaluationDeterministicIdentityIsReplaySafe(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	suffix := time.Now().UTC().Format("150405.000000000")
	value := domain.LabEvaluation{ID: "lab-deterministic-" + suffix, ModelIdentity: "Qwen/Qwen3-8B@commit", AlgorithmVersion: "inference-lab-v3", InputJSON: `{"objective":"interactive"}`, ResultsJSON: `[{"selected":true}]`, InputDigest: strings.Repeat("8", 64)}
	created, err := s.RecordLabEvaluation(ctx, "global", value)
	if err != nil {
		t.Fatal(err)
	}
	replayed, err := s.RecordLabEvaluation(ctx, "global", value)
	if err != nil || replayed.ID != created.ID || !replayed.CreatedAt.Equal(created.CreatedAt) {
		t.Fatalf("deterministic Lab replay changed evidence: created=%+v replayed=%+v err=%v", created, replayed, err)
	}
	conflict := value
	conflict.ResultsJSON = `[{"selected":false}]`
	if _, err = s.RecordLabEvaluation(ctx, "global", conflict); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("conflicting deterministic Lab evidence was accepted: %v", err)
	}
	if _, err = s.RecordLabEvaluation(ctx, "another-tenant", value); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("cross-tenant deterministic Lab identity was not hidden as conflict: %v", err)
	}
}

func TestOptimizedArtifactRequiresExactBuilderCandidateRevisionAndQualityEvidence(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	suffix := time.Now().UTC().Format("150405.000000000")
	name := "optimized-" + suffix
	target, err := s.AddTarget(ctx, domain.Target{Name: name + "-target", URL: "http://" + name, Provider: "existing", Runtime: "vllm", UpstreamModel: "meta-llama/Llama-3.1-8B-Instruct"})
	if err != nil {
		t.Fatal(err)
	}
	deployment, err := s.ApplyDeployment(ctx, domain.Deployment{Name: name, Model: target.UpstreamModel}, []string{target.Name})
	if err != nil {
		t.Fatal(err)
	}
	base, err := s.AttachModelArtifact(ctx, "global", deployment.ActiveRevisionID, domain.ModelArtifact{Source: "huggingface", Repository: target.UpstreamModel, RequestedRevision: "main", ImmutableRevision: strings.Repeat("1", 40), ModelIdentity: target.UpstreamModel + "@" + strings.Repeat("1", 40), CacheState: "unknown", RuntimeCompatibilityJSON: `{}`})
	if err != nil {
		t.Fatal(err)
	}
	plan := optimizedartifact.Plan{BaseModelArtifactID: base.ID, Kind: optimizedartifact.KindQuantized, Format: "safetensors", Tool: "llm-compressor", ToolVersion: "0.9.0", Algorithm: "w8a8-fp8", BuilderImageDigest: "sha256:" + strings.Repeat("a", 64), CalibrationDigest: "sha256:" + strings.Repeat("b", 64), LicenseSPDX: "Apache-2.0", Configuration: json.RawMessage(`{"scheme":"FP8"}`), HardwareConstraints: json.RawMessage(`{"minimum_compute_capability":"8.9"}`), RequiresQualityReview: true}
	optimized, fresh, err := s.CreateOptimizedArtifact(ctx, "global", "optimized-build-"+suffix, plan)
	if err != nil || !fresh || optimized.State != optimizedartifact.StatePlanned {
		t.Fatalf("create=%+v fresh=%t err=%v", optimized, fresh, err)
	}
	replayed, fresh, err := s.CreateOptimizedArtifact(ctx, "global", "optimized-build-"+suffix, plan)
	if err != nil || fresh || replayed.ID != optimized.ID {
		t.Fatalf("replay=%+v fresh=%t err=%v", replayed, fresh, err)
	}
	if _, err = s.BeginOptimizedArtifactBuild(ctx, "global", optimized.ID); err != nil {
		t.Fatal(err)
	}
	attestation := optimizedartifact.Attestation{OutputRepository: "acme/llama-fp8", OutputImmutableRevision: strings.Repeat("2", 40), OutputDigest: "sha256:" + strings.Repeat("c", 64), BuildEvidence: json.RawMessage(`{"builder_job":"job-1","exit_code":0}`)}
	optimized, err = s.AttestOptimizedArtifact(ctx, "global", optimized.ID, optimizedartifact.StateReady, attestation)
	if err != nil || optimized.EvidenceState != "measured" {
		t.Fatalf("attest=%+v err=%v", optimized, err)
	}

	campaignInput := domain.OptimizationCampaign{TenantID: "global", IdempotencyKey: "optimized-campaign-" + suffix, InputDigest: strings.Repeat("d", 64), ModelIdentity: target.UpstreamModel, Objective: "interactive", Source: "catalog-candidate-planner-v1", Intent: optimizationcampaign.IntentEvolveEndpoint, TargetDeployment: deployment.Name, ProposalJSON: `{"schema_version":"infercrane.optimizer.proposal/v1"}`}
	candidateInput := []domain.OptimizationCandidateRun{{ProposalCandidateID: strings.Repeat("e", 64), Rank: 1, EvidenceState: "unmeasured", DeploymentSpecJSON: `{"name":"llama-fp8"}`, PredictedEvidenceJSON: `{}`, ActualEvidenceJSON: `{}`}}
	campaign, _, err := s.CreateOptimizationCampaign(ctx, campaignInput, candidateInput)
	if err != nil {
		t.Fatal(err)
	}
	campaign, err = s.ApproveOptimizationCampaign(ctx, "global", campaign.ID, "operator", 5, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	candidateID := campaign.Candidates[0].ID
	if _, err = s.TransitionOptimizationCandidate(ctx, "global", campaign.ID, candidateID, optimizationcampaign.CandidateProposed, optimizationcampaign.CandidateProvisioning, domain.OptimizationCandidateRun{}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.TransitionOptimizationCandidate(ctx, "global", campaign.ID, candidateID, optimizationcampaign.CandidateProvisioning, optimizationcampaign.CandidateReady, domain.OptimizationCandidateRun{DeploymentName: "wrong-deployment", RevisionID: deployment.ActiveRevisionID, OptimizedArtifactID: optimized.ID}); err == nil {
		t.Fatal("candidate accepted a revision belonging to another deployment identity")
	}
	otherTarget, err := s.AddTarget(ctx, domain.Target{Name: name + "-other-target", URL: "http://" + name + "-other", Provider: "existing", Runtime: "vllm", UpstreamModel: "Qwen/Qwen3-8B"})
	if err != nil {
		t.Fatal(err)
	}
	otherDeployment, err := s.ApplyDeployment(ctx, domain.Deployment{Name: name + "-other", Model: otherTarget.UpstreamModel}, []string{otherTarget.Name})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.AttachModelArtifact(ctx, "global", otherDeployment.ActiveRevisionID, domain.ModelArtifact{Source: "huggingface", Repository: otherTarget.UpstreamModel, RequestedRevision: "main", ImmutableRevision: strings.Repeat("3", 40), ModelIdentity: otherTarget.UpstreamModel + "@" + strings.Repeat("3", 40), CacheState: "unknown", RuntimeCompatibilityJSON: `{}`}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.TransitionOptimizationCandidate(ctx, "global", campaign.ID, candidateID, optimizationcampaign.CandidateProvisioning, optimizationcampaign.CandidateReady, domain.OptimizationCandidateRun{DeploymentName: otherDeployment.Name, RevisionID: otherDeployment.ActiveRevisionID, OptimizedArtifactID: optimized.ID}); err == nil {
		t.Fatal("candidate accepted an optimized artifact built from a different base model")
	}
	if _, err = s.TransitionOptimizationCandidate(ctx, "global", campaign.ID, candidateID, optimizationcampaign.CandidateProvisioning, optimizationcampaign.CandidateReady, domain.OptimizationCandidateRun{DeploymentName: name, RevisionID: deployment.ActiveRevisionID, OptimizedArtifactID: optimized.ID}); err != nil {
		t.Fatal(err)
	}

	evidence := domain.QualityEvidence{RevisionID: deployment.ActiveRevisionID, Suite: "output-regression", SuiteVersion: "git:abc", Evaluator: "offline-evaluator", EvaluatorVersion: "1.0.0", Score: .98, Passed: true, SampleCount: 100, ArtifactDigest: "sha256:" + strings.Repeat("f", 64), PayloadDigest: "sha256:" + strings.Repeat("0", 64), Signature: "signature", PublicKey: "public-key", Algorithm: "Ed25519-SHA256", KeyID: "sha256:key", EvaluatedAt: time.Now().UTC()}
	quality, _, err := s.RecordQualityEvidence(ctx, "global", name, evidence)
	if err != nil {
		t.Fatal(err)
	}
	labRow, err := s.RecordLabEvaluation(ctx, "global", domain.LabEvaluation{ModelIdentity: target.UpstreamModel, AlgorithmVersion: "inference-lab-v3", InputJSON: `{"objective":"interactive"}`, ResultsJSON: `[{"selected":true}]`, InputDigest: strings.Repeat("9", 64)})
	if err != nil {
		t.Fatal(err)
	}
	// A graded check row is decided by its migration verdict, not its passed
	// flag: an UNKNOWN row from evaluator version 2 read passed, and without
	// a PASS verdict for the candidate a graded row qualifies nothing.
	gradedRow := evidence
	gradedRow.Suite, gradedRow.Evaluator, gradedRow.EvaluatorVersion, gradedRow.PayloadDigest = "support-graded", releaseguard.GradedEvaluator, "2", "sha256:"+strings.Repeat("1", 64)
	graded, _, err := s.RecordQualityEvidence(ctx, "global", name, gradedRow)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.QualifyOptimizedArtifact(ctx, "global", optimized.ID, candidateID, graded.ID); !errors.Is(err, domain.ErrConflict) || !strings.Contains(err.Error(), "PASS migration verdict") {
		t.Fatalf("a graded row without its PASS verdict qualified the artifact: %v", err)
	}
	if _, err = s.QualifyOptimizedArtifact(ctx, "global", optimized.ID, "unrelated-candidate", quality.ID); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("unrelated candidate quality error=%v", err)
	}
	optimized, err = s.QualifyOptimizedArtifact(ctx, "global", optimized.ID, candidateID, quality.ID)
	if err != nil || optimized.EvidenceState != "qualified" || optimized.QualityEvidenceID != quality.ID {
		t.Fatalf("qualified=%+v err=%v", optimized, err)
	}

	steps := []struct {
		from, to string
		updates  domain.OptimizationCandidateRun
	}{
		{optimizationcampaign.CandidateReady, optimizationcampaign.CandidateMeasuring, domain.OptimizationCandidateRun{}},
		{optimizationcampaign.CandidateMeasuring, optimizationcampaign.CandidateValidating, domain.OptimizationCandidateRun{BenchmarkID: "bench-fp8", QualityEvidenceID: quality.ID}},
		{optimizationcampaign.CandidateValidating, optimizationcampaign.CandidateRanked, domain.OptimizationCandidateRun{BenchmarkID: "bench-fp8", QualityEvidenceID: quality.ID}},
		{optimizationcampaign.CandidateRanked, optimizationcampaign.CandidateGuarding, domain.OptimizationCandidateRun{LabEvaluationID: labRow.ID}},
		{optimizationcampaign.CandidateGuarding, optimizationcampaign.CandidateGuardPassed, domain.OptimizationCandidateRun{ReleaseGuardEvaluationID: "guard-fp8"}},
	}
	for _, step := range steps {
		if _, err = s.TransitionOptimizationCandidate(ctx, "global", campaign.ID, candidateID, step.from, step.to, step.updates); err != nil {
			t.Fatalf("transition %s -> %s: %v", step.from, step.to, err)
		}
	}
}

func TestEmptySecretReferenceListIsNonNil(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	items, err := s.SecretReferencesForTenant(ctx, "global")
	if err != nil || items == nil || len(items) != 0 {
		t.Fatalf("secret references=%#v err=%v, want non-nil empty collection", items, err)
	}
}

func TestDeploymentEventsAreInputAndReadBounded(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	target, err := s.AddTarget(ctx, domain.Target{Name: "event-bound-target", URL: "http://event-bound-target", Provider: "existing", Runtime: "vllm", UpstreamModel: "model"})
	if err != nil {
		t.Fatal(err)
	}
	deployment, err := s.CreateDeployment(ctx, domain.Deployment{Name: "event-bound", Model: "model"}, []string{target.Name})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Event(ctx, deployment.ID, target.ID, "oversized", strings.Repeat("x", 4097), `{}`); err == nil {
		t.Fatal("oversized event summary was persisted")
	}
	if err = s.Event(ctx, deployment.ID, target.ID, "invalid", "invalid JSON", `{`); err == nil {
		t.Fatal("invalid event payload was persisted")
	}
	if _, err = s.db.ExecContext(ctx, `INSERT INTO deployment_events(id,deployment_id,event_type,summary,payload_json,created_at) SELECT 'event-'||value,$1,'stress','stress','{}'::jsonb,NOW()+(value * INTERVAL '1 microsecond') FROM generate_series(1,1001) value`, deployment.ID); err != nil {
		t.Fatal(err)
	}
	events, err := s.EventsForTenant(ctx, "global", deployment.Name)
	if err != nil || len(events) != 1000 {
		t.Fatalf("events=%d err=%v", len(events), err)
	}
	if events[0].ID != "event-1001" || events[len(events)-1].ID != "event-2" {
		t.Fatalf("event window is not the latest deterministic 1000: first=%s last=%s", events[0].ID, events[len(events)-1].ID)
	}
}

func TestSubmitCloudDeploymentIsAtomicAndIdempotent(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	name := "cloud-" + time.Now().UTC().Format("150405.000000000")
	request := `{"name":"` + name + `","model":"Qwen/Qwen3-8B","cloud":"runpod","provider_adapter":"skypilot","gpu":"L40S","runtime_version":"0.10.2","workload":{"image":"registry.example/runtime@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","command":["serve"],"protocol":"openai","port":8000,"readiness_path":"/health","models_path":"/v1/models","metrics_path":"/metrics","cancellation":"http-disconnect","drain":"connection","shutdown_grace_seconds":30}}`
	deployment, operation, created, err := s.SubmitCloudDeployment(ctx,
		domain.Deployment{Name: name, Model: "Qwen/Qwen3-8B", MinReplicas: 1, MaxReplicas: 4, AutoscalingEnabled: true},
		domain.Operation{Kind: "deployment.converge", IdempotencyKey: "submit-" + name, RequestJSON: request},
	)
	if err != nil || !created {
		t.Fatalf("submit cloud deployment = (%t, %v)", created, err)
	}
	if deployment.ID == "" || operation.ID == "" || operation.Status != "pending" || operation.MaxAttempts != 120 {
		t.Fatalf("submission = %#v %#v", deployment, operation)
	}
	resolved, err := s.Resolve(ctx, name)
	if err != nil || len(resolved.Targets) != 0 {
		t.Fatalf("resolve targetless desired deployment = (%#v, %v)", resolved, err)
	}
	revision, err := s.Revision(ctx, "global", name, resolved.Deployment.ActiveRevisionID)
	if err != nil || !strings.Contains(revision.SpecJSON, `"compute_mode": "elastic"`) || !strings.Contains(revision.SpecJSON, `"cloud": "runpod"`) || !strings.Contains(revision.SpecJSON, `"provider_adapter": "skypilot"`) || !strings.Contains(revision.SpecJSON, `"gpu": "L40S"`) || !strings.Contains(revision.SpecJSON, `"image": "registry.example/runtime@sha256:aaaaaaaa`) {
		t.Fatalf("active revision spec=%s err=%v", revision.SpecJSON, err)
	}

	againDeployment, againOperation, againCreated, err := s.SubmitCloudDeployment(ctx,
		domain.Deployment{Name: name, Model: "Qwen/Qwen3-8B", MinReplicas: 1, MaxReplicas: 4, AutoscalingEnabled: true},
		domain.Operation{Kind: "deployment.converge", IdempotencyKey: "submit-" + name, RequestJSON: request},
	)
	if err != nil || againCreated || againDeployment.ID != deployment.ID || againOperation.ID != operation.ID {
		t.Fatalf("idempotent submission = (%#v, %#v, %t, %v)", againDeployment, againOperation, againCreated, err)
	}
	if _, _, _, err = s.SubmitCloudDeployment(ctx,
		domain.Deployment{Name: name, Model: "Qwen/Qwen3-8B", MinReplicas: 1, MaxReplicas: 4, AutoscalingEnabled: true},
		domain.Operation{Kind: "deployment.converge", IdempotencyKey: "submit-" + name, RequestJSON: strings.Replace(request, `"gpu":"L40S"`, `"gpu":"H100"`, 1)},
	); !errors.Is(err, ErrConflict) {
		t.Fatalf("conflicting cloud submission reused idempotency key: %v", err)
	}
}

func TestDynamoTopologyIsPreservedAcrossInitialAndCandidateRevisions(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	name := "dynamo-revisions-" + time.Now().UTC().Format("150405.000000000")
	initialServing := servingcontract.Topology{
		Backend: servingcontract.BackendDynamo, Profile: "baseline", Mode: servingcontract.ModeAggregated, Routing: servingcontract.RoutingDirect,
		Worker: servingcontract.Pool{Replicas: 1, TensorParallelism: 1}, Autoscaling: servingcontract.Autoscaling{Owner: servingcontract.AutoscalingDisabled}, Cache: servingcontract.Cache{Backend: servingcontract.CacheNone},
	}.Normalize()
	requestBytes, err := json.Marshal(workflows.CloudRequest{Name: name, Model: "meta-llama/Llama-3.1-8B-Instruct", Runtime: "vllm", Cloud: "kubernetes", ProviderAdapter: "kubernetes-dynamo", GPU: "nvidia.com/gpu", MinReplicas: 1, MaxReplicas: 1, Serving: initialServing})
	if err != nil {
		t.Fatal(err)
	}
	deployment, _, _, err := s.SubmitCloudDeployment(ctx, domain.Deployment{Name: name, Model: "meta-llama/Llama-3.1-8B-Instruct", Runtime: "vllm", MinReplicas: 1, MaxReplicas: 1}, domain.Operation{Kind: workflows.ConvergeKind, IdempotencyKey: "submit-" + name, RequestJSON: string(requestBytes)})
	if err != nil {
		t.Fatal(err)
	}
	active, err := s.Revision(ctx, "global", name, deployment.ID+"-rev-1")
	if err != nil {
		t.Fatal(err)
	}
	var activeSpec domain.DeploymentRevisionSpec
	if err = json.Unmarshal([]byte(active.SpecJSON), &activeSpec); err != nil {
		t.Fatal(err)
	}
	activeDigest, err := activeSpec.Serving.Digest()
	if err != nil {
		t.Fatal(err)
	}
	wantDigest, _ := initialServing.Digest()
	if activeDigest != wantDigest || activeSpec.ProviderAdapter != "kubernetes-dynamo" {
		t.Fatalf("active topology changed: spec=%s digest=%s want=%s", active.SpecJSON, activeDigest, wantDigest)
	}

	candidateTopology := initialServing
	candidateTopology.Profile = "custom"
	candidateTopology.Routing = servingcontract.RoutingKVAware
	candidateTopology.Cache = servingcontract.Cache{Backend: servingcontract.CacheKVBM, HostGiB: 16, MemoryGiB: 64, Metrics: true}
	candidateBytes, err := json.Marshal(domain.DeploymentRevisionSpec{Model: "meta-llama/Llama-3.1-8B-Instruct", Runtime: "vllm", RoutingStrategy: "round-robin", MinReplicas: 1, MaxReplicas: 1, ComputeMode: "elastic", Cloud: "kubernetes", ProviderAdapter: "kubernetes-dynamo", GPU: "nvidia.com/gpu", Serving: candidateTopology})
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := s.CreateCandidateRevision(ctx, "global", name, string(candidateBytes))
	if err != nil {
		t.Fatal(err)
	}
	var candidateSpec domain.DeploymentRevisionSpec
	if err = json.Unmarshal([]byte(candidate.SpecJSON), &candidateSpec); err != nil {
		t.Fatal(err)
	}
	candidateDigest, _ := candidateSpec.Serving.Digest()
	wantCandidateDigest, _ := candidateTopology.Digest()
	if candidateDigest != wantCandidateDigest || candidateDigest == activeDigest {
		t.Fatalf("candidate topology was not immutable and distinct: spec=%s", candidate.SpecJSON)
	}
}

func TestBenchmarkHistoryPersistsReproductionMetadata(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	name := "benchmark-" + time.Now().UTC().Format("150405.000000000")
	deployment, _, _, err := s.SubmitCloudDeployment(ctx, domain.Deployment{Name: name, Model: "Qwen/Qwen3-8B", MinReplicas: 1, MaxReplicas: 1}, domain.Operation{Kind: "deployment.converge", IdempotencyKey: "create-" + name, RequestJSON: `{"name":"` + name + `","model":"Qwen/Qwen3-8B","model_revision":"commit","cloud":"runpod","provider_adapter":"runpod","gpu":"L40S","runtime":"vllm","runtime_version":"0.10","runtime_args":[]}`})
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := s.Resolve(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	deployment = resolved.Deployment
	if _, err = s.AttachModelArtifact(ctx, "global", deployment.ActiveRevisionID, domain.ModelArtifact{Source: "huggingface", Repository: "Qwen/Qwen3-8B", RequestedRevision: "commit", ImmutableRevision: "commit", ModelIdentity: "Qwen/Qwen3-8B@commit", CacheState: "unknown", RuntimeCompatibilityJSON: `{}`}); err != nil {
		t.Fatal(err)
	}
	value := 12.5
	gpuCount := 1
	created, err := s.RecordBenchmark(ctx, domain.BenchmarkResult{TenantID: "global", DeploymentID: deployment.ID, DeploymentName: name, RevisionID: deployment.ActiveRevisionID, ModelIdentity: "Qwen/Qwen3-8B@commit", Runtime: "vllm", RuntimeVersion: "0.10", RuntimeConfigJSON: `{"args":[]}`, Provider: "runpod", GPU: "L40S", GPUCount: &gpuCount, ComputeMode: "elastic", Tool: "aiperf", ToolVersion: "0.9.0", WorkloadJSON: `{"request_count":10,"random_seed":17}`, ReproductionCommand: "aiperf profile --model qwen", RequestCount: 10, Succeeded: 10, DurationSeconds: 2, TTFTP95MS: &value, CostMetadataJSON: `{"available":false}`})
	if err != nil || created.ID == "" {
		t.Fatalf("record=%#v err=%v", created, err)
	}
	if _, err = s.RecordBenchmark(ctx, domain.BenchmarkResult{TenantID: "global", DeploymentID: deployment.ID, RevisionID: deployment.ActiveRevisionID, WorkloadJSON: `{}`, RequestCount: 1, Succeeded: 1, DurationSeconds: math.NaN()}); err == nil {
		t.Fatal("non-finite benchmark evidence was persisted")
	}
	rows, err := s.BenchmarksForDeployment(ctx, "global", name, 10)
	if err != nil || len(rows) != 1 || rows[0].Tool != "aiperf" || rows[0].GPUCount == nil || *rows[0].GPUCount != 1 || rows[0].TTFTP95MS == nil || *rows[0].TTFTP95MS != value || !strings.Contains(rows[0].WorkloadJSON, "random_seed") || !strings.Contains(rows[0].CostMetadataJSON, `"available"`) {
		t.Fatalf("rows=%#v err=%v", rows, err)
	}
	modelRows, err := s.BenchmarksForModel(ctx, "global", "Qwen/Qwen3-8B@commit", 10)
	if err != nil || len(modelRows) != 1 || modelRows[0].ID != created.ID {
		t.Fatalf("model rows=%#v err=%v", modelRows, err)
	}
	recipeValue := domain.ModelRecipe{Name: "balanced", Version: "1.0.0", Digest: strings.Repeat("a", 64), PayloadJSON: `{"schema_version":"infercrane.recipe/v1"}`, ProvenanceJSON: `{"evidence_class":"measured"}`}
	recipeRow, err := s.CreateModelRecipe(ctx, "global", recipeValue)
	if err != nil || recipeRow.ID == "" {
		t.Fatalf("recipe=%#v err=%v", recipeRow, err)
	}
	again, err := s.CreateModelRecipe(ctx, "global", recipeValue)
	if err != nil || again.ID != recipeRow.ID {
		t.Fatalf("idempotent recipe=%#v err=%v", again, err)
	}
	recipeValue.Digest = strings.Repeat("b", 64)
	if _, err = s.CreateModelRecipe(ctx, "global", recipeValue); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("immutable conflict=%v", err)
	}
	if other, err := s.ModelRecipes(ctx, "missing-tenant", "", 10); err != nil || len(other) != 0 {
		t.Fatalf("cross tenant recipes=%#v err=%v", other, err)
	}
	goodput := 2.5
	for index := 0; index < autoscale.MinimumSLOSamples; index++ {
		ttft := 100.0 + float64(index)
		if err = s.RecordRequest(ctx, domain.InferenceRecord{RequestID: fmt.Sprintf("autoscale-evidence-%s-%d", name, index), DeploymentID: deployment.ID, RevisionID: deployment.ActiveRevisionID, StartedAt: time.Now().UTC().Add(-time.Minute), StatusCode: 200, LatencyMS: 200, TTFTMS: &ttft, OperationName: "chat"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = s.RecordBenchmark(ctx, domain.BenchmarkResult{TenantID: "global", DeploymentID: deployment.ID, DeploymentName: name, RevisionID: deployment.ActiveRevisionID, ModelIdentity: "Qwen/Qwen3-8B@commit", Runtime: "vllm", RuntimeVersion: "0.10", RuntimeConfigJSON: `{"args":[]}`, Provider: "runpod", GPU: "L40S", GPUCount: &gpuCount, ComputeMode: "elastic", Tool: "aiperf", ToolVersion: "0.9.0", WorkloadJSON: `{"replicas":1}`, ReproductionCommand: "aiperf", RequestCount: autoscale.MinimumSLOSamples, Succeeded: autoscale.MinimumSLOSamples, DurationSeconds: 10, Goodput: &goodput, CostMetadataJSON: `{"available":false}`}); err != nil {
		t.Fatal(err)
	}
	sloEvidence, err := s.AutoscalingSLOEvidence(ctx, deployment.ID, time.Now().UTC())
	if err != nil || !sloEvidence.Comparable || sloEvidence.BenchmarkID == "" || sloEvidence.RequestSamples != autoscale.MinimumSLOSamples || sloEvidence.GoodputPerReplica == nil || *sloEvidence.GoodputPerReplica != goodput {
		t.Fatalf("autoscaling SLO evidence=%#v err=%v", sloEvidence, err)
	}
	labRow, err := s.RecordLabEvaluation(ctx, "global", domain.LabEvaluation{ModelIdentity: "Qwen/Qwen3-8B@commit", AlgorithmVersion: "inference-lab-v1", InputJSON: `{"model_identity":"Qwen/Qwen3-8B@commit"}`, ResultsJSON: `[{"evidence_class":"measured"}]`, InputDigest: strings.Repeat("c", 64)})
	if err != nil || labRow.ID == "" {
		t.Fatalf("lab=%#v err=%v", labRow, err)
	}
}

func TestInferenceDecisionPolicyEvidenceAndRecommendationsAreTenantSafe(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	name := "decision-" + time.Now().UTC().Format("150405.000000000")
	target := name + "-target"
	if _, err := s.AddTarget(ctx, domain.Target{Name: target, URL: "http://decision", Provider: "existing", Runtime: "vllm", UpstreamModel: "model"}); err != nil {
		t.Fatal(err)
	}
	deployment, err := s.ApplyDeployment(ctx, domain.Deployment{Name: name, Model: "model", MinReplicas: 1, MaxReplicas: 1}, []string{target})
	if err != nil {
		t.Fatal(err)
	}
	maxTTFT := 250.0
	policy, err := s.SetSLOPolicy(ctx, "global", name, domain.SLOPolicy{MaxTTFTP95MS: &maxTTFT})
	if err != nil || policy.DeploymentID != deployment.ID || policy.MaxTTFTP95MS == nil || *policy.MaxTTFTP95MS != maxTTFT {
		t.Fatalf("policy=%#v err=%v", policy, err)
	}
	row, err := s.RecordInferenceRecommendation(ctx, domain.InferenceRecommendation{TenantID: "global", DeploymentID: deployment.ID, Status: "unknown", AlgorithmVersion: "recommendation-v1", Reason: "missing benchmark", MissingJSON: `["benchmark_evidence"]`, CandidatesJSON: `[]`, InputSnapshotJSON: `{"evidence":[]}`})
	if err != nil || len(row.InputDigest) != 64 {
		t.Fatalf("recommendation=%#v err=%v", row, err)
	}
	if _, err = s.RecordInferenceRecommendation(ctx, domain.InferenceRecommendation{TenantID: "global", DeploymentID: deployment.ID, Status: "unknown", AlgorithmVersion: "recommendation-v1", Reason: "invalid", MissingJSON: `[]`, CandidatesJSON: `[]`, InputSnapshotJSON: `{not-json}`}); err == nil {
		t.Fatal("invalid recommendation evidence was persisted")
	}
	rows, err := s.InferenceRecommendations(ctx, "global", name, 10)
	if err != nil || len(rows) != 1 || rows[0].InputDigest != row.InputDigest {
		t.Fatalf("rows=%#v err=%v", rows, err)
	}
	if other, err := s.InferenceRecommendations(ctx, "missing-tenant", name, 10); err != nil || len(other) != 0 {
		t.Fatalf("cross-tenant rows=%#v err=%v", other, err)
	}
	observed := time.Now().UTC().Add(-time.Minute)
	evidence, err := s.RecordCapacityEvidence(ctx, domain.CapacityEvidence{TenantID: "global", Provider: "runpod", Runtime: "vllm", ComputeMode: "elastic", GPU: "L40S", State: "available", Source: "provider-api", EvidenceJSON: `{"stock":1}`, ObservedAt: observed, ExpiresAt: observed.Add(5 * time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	latest, err := s.LatestCapacityEvidence(ctx, "global", "runpod", "vllm", "elastic", "", "L40S", 1)
	if err != nil || latest.ID != evidence.ID || latest.State != "available" {
		t.Fatalf("capacity=%#v err=%v", latest, err)
	}
	if _, err = s.LatestCapacityEvidence(ctx, "global", "runpod", "vllm", "elastic", "", "L40S", 4); !errors.Is(err, ErrNotFound) {
		t.Fatalf("capacity evidence crossed GPU-count boundary: %v", err)
	}
	if _, err = s.RecordCapacityEvidence(ctx, domain.CapacityEvidence{TenantID: "global", Provider: "runpod", Runtime: "vllm", ComputeMode: "elastic", State: "available", Source: "provider-api", EvidenceJSON: `{}`, ObservedAt: observed, ExpiresAt: observed.Add(25 * time.Hour)}); err == nil {
		t.Fatal("unbounded capacity evidence was persisted")
	}
	if _, err = s.ExecContext(ctx, `UPDATE capacity_evidence SET expires_at=? WHERE id=?`, time.Now().UTC().Add(-time.Second).Format(time.RFC3339Nano), evidence.ID); err != nil {
		t.Fatal(err)
	}
	latest, err = s.LatestCapacityEvidence(ctx, "global", "runpod", "vllm", "elastic", "", "L40S", 1)
	if err != nil || latest.State != "unknown" {
		t.Fatalf("expired capacity remained live: %#v err=%v", latest, err)
	}
}

func TestContextPassportPersistsAndRestoresOnlyActiveTenantScopedHints(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	name := "passport-session-" + time.Now().UTC().Format("150405.000000000")
	target := name + "-target"
	if _, err := s.AddTarget(ctx, domain.Target{Name: target, URL: "http://session", Provider: "existing", Runtime: "vllm", UpstreamModel: "model"}); err != nil {
		t.Fatal(err)
	}
	deployment, err := s.ApplyDeployment(ctx, domain.Deployment{Name: name, Model: "model", MinReplicas: 1, MaxReplicas: 1}, []string{target})
	if err != nil {
		t.Fatal(err)
	}
	row, err := s.CreateContextPassport(ctx, "global", name, domain.ContextPassport{PreferredBindingID: "binding", PreferredTargetID: "target", CacheHintsJSON: `{"location":"worker"}`, MetadataJSON: `{"bounded":true}`, ExpiresAt: time.Now().UTC().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if row.DeploymentID != deployment.ID || row.DeploymentName != name || row.ID == "" {
		t.Fatalf("passport=%#v", row)
	}
	loaded, err := s.ContextPassport(ctx, "global", row.ID)
	if err != nil || loaded.DeploymentName != name || loaded.PreferredBindingID != "binding" {
		t.Fatalf("loaded=%#v err=%v", loaded, err)
	}
	if _, err = s.ContextPassport(ctx, "other", row.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("cross tenant err=%v", err)
	}
	active, err := s.ActiveContextPassports(ctx, time.Now().UTC(), 100)
	if err != nil || len(active) != 1 || active[0].ID != row.ID {
		t.Fatalf("active=%#v err=%v", active, err)
	}
	if _, err = s.ExecContext(ctx, `UPDATE context_passports SET status='expired',updated_at=? WHERE id=?`, time.Now().UTC(), row.ID); err != nil {
		t.Fatal(err)
	}
	active, err = s.ActiveContextPassports(ctx, time.Now().UTC(), 100)
	if err != nil || len(active) != 0 {
		t.Fatalf("expired active=%#v err=%v", active, err)
	}
}

func TestRevisionMetricsCountsHealthyActiveReplicas(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	name := "guard-active-" + time.Now().UTC().Format("150405.000000000")
	deployment, _, _, err := s.SubmitCloudDeployment(ctx,
		domain.Deployment{Name: name, Model: "Qwen/Qwen3-8B", MinReplicas: 1, MaxReplicas: 1},
		domain.Operation{Kind: "deployment.converge", IdempotencyKey: "create-" + name, RequestJSON: `{"name":"` + name + `","model":"Qwen/Qwen3-8B","cloud":"runpod","gpu":"L40S"}`},
	)
	if err != nil {
		t.Fatal(err)
	}
	replica, _, err := s.EnsureReplicaIntent(ctx, domain.Replica{TenantID: "global", DeploymentID: deployment.ID, RevisionID: deployment.ActiveRevisionID, Ordinal: 0, ExternalKey: deployment.ID + "-r0", Provider: "skypilot"})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.ObserveReplica(ctx, replica.ID, "active", "http://worker", "healthy", `{}`, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	metrics, err := s.RevisionMetrics(ctx, replica.RevisionID, time.Minute)
	if err != nil || metrics.ReadyReplicas != 1 {
		t.Fatalf("metrics=%+v err=%v", metrics, err)
	}
}

func TestSubmitDeploymentDeleteWithdrawsDesiredStateAndQueuesCleanup(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	name := "delete-cloud-" + time.Now().UTC().Format("150405.000000000")
	deployment, _, _, err := s.SubmitCloudDeployment(ctx,
		domain.Deployment{Name: name, Model: "Qwen/Qwen3-8B", MinReplicas: 1, MaxReplicas: 1},
		domain.Operation{Kind: "deployment.converge", IdempotencyKey: "create-" + name},
	)
	if err != nil {
		t.Fatal(err)
	}
	// Finish the create transition so serialization permits delete.
	if _, err = s.ExecContext(ctx, `UPDATE operations SET status='succeeded',completed_at=NOW() WHERE resource_name=?`, name); err != nil {
		t.Fatal(err)
	}
	request := `{"deployment_id":"` + deployment.ID + `","name":"` + name + `","tenant_id":"global"}`
	operation, created, err := s.SubmitDeploymentDelete(ctx, "global", name, deployment.ID, domain.Operation{Kind: "deployment.delete", IdempotencyKey: "delete-" + name, RequestJSON: request})
	if err != nil || !created || operation.Status != "pending" {
		t.Fatalf("delete submission=(%#v,%t,%v)", operation, created, err)
	}
	var desired, observed string
	if err = s.QueryRowContext(ctx, `SELECT desired_state,observed_state FROM deployments WHERE id=?`, deployment.ID).Scan(&desired, &observed); err != nil || desired != "deleted" || observed != "deleting" {
		t.Fatalf("state=(%s,%s,%v)", desired, observed, err)
	}
	again, againCreated, err := s.SubmitDeploymentDelete(ctx, "global", name, deployment.ID, domain.Operation{Kind: "deployment.delete", IdempotencyKey: "delete-" + name, RequestJSON: request})
	if err != nil || againCreated || again.ID != operation.ID {
		t.Fatalf("idempotent delete=(%#v,%t,%v)", again, againCreated, err)
	}
}

func TestTenantComputeConnectionBindsUntilProviderCleanupCompletes(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	connection, err := s.CreateComputeConnection(ctx, "global", domain.ComputeConnection{
		Name: "primary", Provider: "runpod", Adapter: "runpod-pods", Status: "verified",
		CredentialCiphertext: []byte("encrypted-provider-token"), CredentialNonce: []byte("twelve-bytes!"),
		CredentialKeyReference: "test-key-v1", VerifiedAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	name := "byoc-" + time.Now().UTC().Format("150405.000000000")
	requestJSON := `{"name":"` + name + `","model":"Qwen/Qwen3-8B","cloud":"runpod","provider_adapter":"runpod-pods","compute_connection_id":"` + connection.ID + `","gpu":"L40S"}`
	deployment, _, created, err := s.SubmitCloudDeployment(ctx,
		domain.Deployment{TenantID: "global", Name: name, Model: "Qwen/Qwen3-8B", Runtime: "vllm", ComputeConnectionID: connection.ID, MinReplicas: 1, MaxReplicas: 1},
		domain.Operation{Kind: "deployment.converge", IdempotencyKey: "create-" + name, RequestJSON: requestJSON},
	)
	if err != nil || !created || deployment.ComputeConnectionID != connection.ID {
		t.Fatalf("deployment=%#v created=%v err=%v", deployment, created, err)
	}
	resolved, err := s.ResolveForTenant(ctx, "global", name)
	if err != nil || resolved.Deployment.ComputeConnectionID != connection.ID {
		t.Fatalf("resolved=%#v err=%v", resolved.Deployment, err)
	}
	var revisionConnection string
	if err = s.QueryRowContext(ctx, `SELECT COALESCE(spec_json->>'compute_connection_id','') FROM deployment_revisions WHERE id=?`, deployment.ActiveRevisionID).Scan(&revisionConnection); err != nil || revisionConnection != connection.ID {
		t.Fatalf("revision connection=%q err=%v", revisionConnection, err)
	}
	if err = s.DeleteComputeConnectionForTenant(ctx, "global", connection.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("attached connection deletion error=%v", err)
	}
	if err = s.DeleteDeploymentForTenant(ctx, "global", name); err != nil {
		t.Fatal(err)
	}
	if err = s.DeleteComputeConnectionForTenant(ctx, "global", connection.ID); err != nil {
		t.Fatalf("connection remained pinned after provider cleanup: %v", err)
	}
}

func TestCreateDeploymentRejectsIncompatibleTargets(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	for _, target := range []domain.Target{
		{Name: "a", URL: "http://a", Provider: "existing", Runtime: "vllm", UpstreamModel: "model-a"},
		{Name: "b", URL: "http://b", Provider: "existing", Runtime: "vllm", UpstreamModel: "model-b"},
	} {
		if _, err := s.AddTarget(ctx, target); err != nil {
			t.Fatalf("add target %s: %v", target.Name, err)
		}
	}

	_, err := s.CreateDeployment(ctx, domain.Deployment{Name: "bad", Model: "alias"}, []string{"a", "b"})
	if err == nil {
		t.Fatal("expected incompatible upstream models to be rejected")
	}
	if _, resolveErr := s.Resolve(ctx, "bad"); !errors.Is(resolveErr, ErrNotFound) {
		t.Fatalf("rolled-back deployment resolve error = %v", resolveErr)
	}
}

func TestApplyDeploymentConvergesTargetMembership(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	for _, name := range []string{"a", "b"} {
		if _, err := s.AddTarget(ctx, domain.Target{Name: name, URL: "http://" + name + ":8000", Provider: "existing", Runtime: "vllm", UpstreamModel: "model"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.ApplyDeployment(ctx, domain.Deployment{Name: "prod", Model: "model", RoutingStrategy: "round-robin"}, []string{"a"}); err != nil {
		t.Fatal(err)
	}
	applied, err := s.ApplyDeployment(ctx, domain.Deployment{Name: "prod", Model: "model", RoutingStrategy: "power-of-two"}, []string{"b"})
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := s.Resolve(ctx, "prod")
	if err != nil {
		t.Fatal(err)
	}
	if applied.RoutingStrategy != "power-of-two" || len(resolved.Targets) != 1 || resolved.Targets[0].Name != "b" {
		t.Fatalf("deployment not converged: %#v %#v", applied, resolved.Targets)
	}
}

func TestTargetsMayShareAProviderURLWhenTheirIdentitiesDiffer(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	first, err := s.AddTarget(ctx, domain.Target{Name: "a", URL: "http://worker", Runtime: "vllm", UpstreamModel: "provider/model-a"})
	if err != nil {
		t.Fatalf("add target: %v", err)
	}
	second, err := s.AddTarget(ctx, domain.Target{Name: "b", URL: "http://worker/", Runtime: "vllm", UpstreamModel: "provider/model-b"})
	if err != nil {
		t.Fatalf("add second model at shared provider URL: %v", err)
	}
	if first.ID == second.ID || second.URL != first.URL {
		t.Fatalf("targets = (%#v, %#v), want distinct identities at one normalized URL", first, second)
	}
}

func TestOrphanedTargetsOnlyReturnsProvisionedUnusedTargets(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	target, err := s.AddTarget(ctx, domain.Target{Name: "orphan", URL: "http://orphan:8000", Provider: "skypilot", Runtime: "vllm"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateProvisionedTarget(ctx, target.ID, "cluster-orphan", `{}`); err != nil {
		t.Fatal(err)
	}
	orphans, err := s.OrphanedTargets(ctx)
	if err != nil || len(orphans) != 1 || orphans[0].ProviderResourceID != "cluster-orphan" {
		t.Fatalf("orphans = %#v, %v", orphans, err)
	}
}

func TestTenantQuotaRejectsDeploymentBeyondReplicaLimit(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	if err := s.SetTenantQuota(ctx, "global", 10, 1, 1000); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "b"} {
		if _, err := s.AddTarget(ctx, domain.Target{Name: name, URL: "http://quota-" + name, Provider: "existing", Runtime: "vllm"}); err != nil {
			t.Fatal(err)
		}
	}
	_, err := s.ApplyDeployment(ctx, domain.Deployment{Name: "too-large", Model: "model"}, []string{"a", "b"})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("error=%v, want quota conflict", err)
	}
}

func TestRequestQuotaReservationsAreDistributedAndWindowed(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	if err := s.SetTenantQuota(ctx, "global", 10, 10, 25); err != nil {
		t.Fatal(err)
	}
	window := time.Date(2026, 8, 11, 12, 0, 0, 0, time.UTC)
	const contenders = 20
	grants := make([]int, contenders)
	errs := make([]error, contenders)
	var group sync.WaitGroup
	group.Add(contenders)
	for i := range contenders {
		go func(index int) {
			defer group.Done()
			grants[index], errs[index] = s.ReserveRequestQuota(ctx, "global", window, 7)
		}(i)
	}
	group.Wait()
	total := 0
	for i, err := range errs {
		if err != nil {
			t.Fatalf("reservation %d: %v", i, err)
		}
		total += grants[i]
	}
	if total != 25 {
		t.Fatalf("distributed grants=%d want hard limit 25", total)
	}
	next, err := s.ReserveRequestQuota(ctx, "global", window.Add(time.Minute), 7)
	if err != nil || next != 7 {
		t.Fatalf("next window grant=%d err=%v", next, err)
	}
}

func TestOperationQueueLeasesAndRecoversExpiredWork(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	queued, created, err := s.EnqueueOperation(ctx, domain.Operation{Kind: "apply", ResourceType: "deployment", ResourceName: "leased", IdempotencyKey: "lease-1", MaxAttempts: 3})
	if err != nil || !created {
		t.Fatalf("enqueue=%#v created=%t err=%v", queued, created, err)
	}
	claimed, err := s.ClaimOperation(ctx, "worker-a", time.Minute)
	if err != nil || claimed.ID != queued.ID || claimed.Attempt != 1 || claimed.LeaseOwner != "worker-a" {
		t.Fatalf("claim=%#v err=%v", claimed, err)
	}
	var leaseSeconds float64
	if err = s.db.QueryRowContext(ctx, `SELECT EXTRACT(EPOCH FROM (lease_expires_at-clock_timestamp())) FROM operations WHERE id=$1`, claimed.ID).Scan(&leaseSeconds); err != nil || leaseSeconds < 55 || leaseSeconds > 61 {
		t.Fatalf("database-clock lease duration=%g err=%v", leaseSeconds, err)
	}
	if _, err = s.ClaimOperation(ctx, "worker-b", time.Minute); !errors.Is(err, ErrNotFound) {
		t.Fatalf("active lease was claimed twice: %v", err)
	}
	if _, err = s.ExecContext(ctx, `UPDATE operations SET lease_expires_at=NOW()-INTERVAL '1 second' WHERE id=?`, queued.ID); err != nil {
		t.Fatal(err)
	}
	recovered, err := s.ClaimOperation(ctx, "worker-b", time.Minute)
	if err != nil || recovered.Attempt != 2 || recovered.LeaseOwner != "worker-b" {
		t.Fatalf("recovered=%#v err=%v", recovered, err)
	}
	if err = s.StartClaimedOperation(ctx, recovered.ID, "worker-b", recovered.LeaseGeneration); err != nil {
		t.Fatal(err)
	}
	if err = s.CompleteClaimedOperation(ctx, recovered.ID, "worker-b", recovered.LeaseGeneration, `{"ok":true}`); err != nil {
		t.Fatal(err)
	}
}

func TestOperationSuccessClearsRetryFailureMetadata(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	queued, _, err := s.EnqueueOperation(ctx, domain.Operation{Kind: "apply", ResourceType: "deployment", ResourceName: "retry-success", MaxAttempts: 3})
	if err != nil {
		t.Fatal(err)
	}
	first, err := s.ClaimOperation(ctx, "worker-a", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.StartClaimedOperation(ctx, first.ID, "worker-a", first.LeaseGeneration); err != nil {
		t.Fatal(err)
	}
	if err = s.FailClaimedOperation(ctx, first.ID, "worker-a", first.LeaseGeneration, "provider_busy", "provider busy", true, time.Now()); err != nil {
		t.Fatal(err)
	}
	second, err := s.ClaimOperation(ctx, "worker-b", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.StartClaimedOperation(ctx, second.ID, "worker-b", second.LeaseGeneration); err != nil {
		t.Fatal(err)
	}
	if err = s.CompleteClaimedOperation(ctx, second.ID, "worker-b", second.LeaseGeneration, `{"ok":true}`); err != nil {
		t.Fatal(err)
	}
	completed, err := s.Operation(ctx, queued.ID)
	if err != nil {
		t.Fatal(err)
	}
	if completed.Status != "succeeded" || completed.ErrorCode != "" || completed.Retryable || completed.NextAttemptAt != nil {
		t.Fatalf("terminal success retained retry metadata: %#v", completed)
	}
}

func TestEnqueuedOperationIsImmediatelyClaimableByDatabaseClock(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	op, created, err := s.EnqueueOperation(ctx, domain.Operation{
		TenantID:       "global",
		Kind:           "test.immediate",
		ResourceType:   "deployment",
		ResourceName:   "immediate",
		IdempotencyKey: "immediate-claim",
	})
	if err != nil || !created {
		t.Fatalf("enqueue operation=%+v created=%t err=%v", op, created, err)
	}
	claimed, err := s.ClaimOperation(ctx, "immediate-worker", time.Minute)
	if err != nil {
		t.Fatalf("newly enqueued operation was not immediately claimable: %v", err)
	}
	if claimed.ID != op.ID {
		t.Fatalf("claimed operation %q, want %q", claimed.ID, op.ID)
	}
}

func TestConcurrentOperationClaimsAreExactlyOnce(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	const total = 64
	for index := 0; index < total; index++ {
		name := fmt.Sprintf("claim-%03d", index)
		if _, created, err := s.EnqueueOperation(ctx, domain.Operation{Kind: "apply", ResourceType: "deployment", ResourceName: name, IdempotencyKey: name, MaxAttempts: 3}); err != nil || !created {
			t.Fatalf("enqueue %d created=%t err=%v", index, created, err)
		}
	}
	claimed := make(chan string, total)
	errs := make(chan error, total)
	var group sync.WaitGroup
	for index := 0; index < total; index++ {
		group.Add(1)
		go func(index int) {
			defer group.Done()
			operation, err := s.ClaimOperation(ctx, fmt.Sprintf("worker-%03d", index), time.Minute)
			if err != nil {
				errs <- err
				return
			}
			claimed <- operation.ID
		}(index)
	}
	group.Wait()
	close(claimed)
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent claim: %v", err)
	}
	seen := make(map[string]struct{}, total)
	for id := range claimed {
		if _, duplicate := seen[id]; duplicate {
			t.Fatalf("operation %s was claimed more than once", id)
		}
		seen[id] = struct{}{}
	}
	if len(seen) != total {
		t.Fatalf("claimed=%d want=%d", len(seen), total)
	}
}

func TestStaleLeaseCannotCheckpointOrFinish(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	queued, _, err := s.EnqueueOperation(ctx, domain.Operation{Kind: "apply", ResourceType: "deployment", ResourceName: "fenced"})
	if err != nil {
		t.Fatal(err)
	}
	first, err := s.ClaimOperation(ctx, "worker-a", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.ExecContext(ctx, `UPDATE operations SET lease_expires_at=NOW()-INTERVAL '1 second' WHERE id=?`, queued.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.CheckpointClaimedOperation(ctx, first.ID, "worker-a", first.LeaseGeneration, "provision", "running", `{}`, 25, "expired"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired checkpoint error=%v, want ErrNotFound", err)
	}
	second, err := s.ClaimOperation(ctx, "worker-b", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if second.LeaseGeneration <= first.LeaseGeneration {
		t.Fatalf("lease generation did not advance: first=%d second=%d", first.LeaseGeneration, second.LeaseGeneration)
	}
	if err = s.CheckpointClaimedOperation(ctx, first.ID, "worker-a", first.LeaseGeneration, "provision", "running", `{}`, 50, "stale"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stale checkpoint error=%v, want ErrNotFound", err)
	}
	if err = s.CompleteClaimedOperation(ctx, first.ID, "worker-a", first.LeaseGeneration, `{}`); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stale completion error=%v, want ErrNotFound", err)
	}
	if err = s.StartClaimedOperation(ctx, second.ID, "worker-b", second.LeaseGeneration); err != nil {
		t.Fatal(err)
	}
	if err = s.CheckpointClaimedOperation(ctx, second.ID, "worker-b", second.LeaseGeneration, "provision", "succeeded", `{"resource_id":"gpu-1"}`, 50, "GPU provisioned"); err != nil {
		t.Fatal(err)
	}
	if err = s.CheckpointClaimedOperation(ctx, second.ID, "worker-b", second.LeaseGeneration, "intent", "succeeded", `{}`, 15, "Replica identity replayed"); err != nil {
		t.Fatal(err)
	}
	if err = s.CheckpointClaimedOperation(ctx, second.ID, "worker-b", second.LeaseGeneration, "runtime", "waiting", `{"state":"starting"}`, 70, "Runtime is starting"); err != nil {
		t.Fatal(err)
	}
	if err = s.CheckpointClaimedOperation(ctx, second.ID, "worker-b", second.LeaseGeneration, "intent", "succeeded", `{ }`, 15, "Replica identity replayed"); err != nil {
		t.Fatal(err)
	}
	persisted, err := s.Operation(ctx, second.ID)
	if err != nil || persisted.Progress != 70 || persisted.Message != "Runtime is starting" {
		t.Fatalf("operation regressed after replay: %#v err=%v", persisted, err)
	}
	events, err := s.OperationEvents(ctx, second.ID, 10)
	if err != nil || len(events) != 3 || events[0].Type != "step.waiting" || events[0].Message != "Runtime is starting" {
		t.Fatalf("events=%#v err=%v", events, err)
	}
	steps, err := s.OperationSteps(ctx, second.ID, 10)
	if err != nil || len(steps) != 3 || steps[0].Name != "runtime" || steps[1].Name != "intent" || steps[1].Attempt != 2 {
		t.Fatalf("steps=%#v err=%v", steps, err)
	}
}

func TestCancellingQueuedOperationPreventsClaim(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	queued, _, err := s.EnqueueOperation(ctx, domain.Operation{Kind: "apply", ResourceType: "deployment", ResourceName: "cancel"})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.RequestOperationCancel(ctx, queued.ID); err != nil {
		t.Fatal(err)
	}
	current, err := s.Operation(ctx, queued.ID)
	if err != nil || current.Status != "cancelled" {
		t.Fatalf("operation=%#v err=%v", current, err)
	}
	if _, err = s.ClaimOperation(ctx, "worker", time.Minute); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cancelled operation was claimable: %v", err)
	}
}

func TestCancellingWaitingOperationRequiresCleanupClaim(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	queued, _, err := s.EnqueueOperation(ctx, domain.Operation{Kind: "deployment.converge", ResourceType: "deployment", ResourceName: "cancel-waiting", MaxAttempts: 3})
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := s.ClaimOperation(ctx, "worker-a", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.StartClaimedOperation(ctx, claimed.ID, "worker-a", claimed.LeaseGeneration); err != nil {
		t.Fatal(err)
	}
	if err = s.FailClaimedOperation(ctx, claimed.ID, "worker-a", claimed.LeaseGeneration, "starting", "runtime starting", true, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err = s.RequestOperationCancel(ctx, queued.ID); err != nil {
		t.Fatal(err)
	}
	cleanup, err := s.ClaimOperation(ctx, "worker-b", time.Minute)
	if err != nil || !cleanup.CancelRequested {
		t.Fatalf("cleanup claim=%#v err=%v", cleanup, err)
	}
	if err = s.StartClaimedOperation(ctx, cleanup.ID, "worker-b", cleanup.LeaseGeneration); err != nil {
		t.Fatal(err)
	}
	if err = s.FailClaimedOperation(ctx, cleanup.ID, "worker-b", cleanup.LeaseGeneration, "cleanup_failed", "provider unavailable", true, time.Now()); err != nil {
		t.Fatal(err)
	}
	current, err := s.Operation(ctx, queued.ID)
	if err != nil || current.Status != "cancelling" || !current.CancelRequested {
		t.Fatalf("operation=%#v err=%v", current, err)
	}
}

func TestCancellationPersistedBeforeCompletionCannotBeOverwrittenBySuccess(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	queued, _, err := s.EnqueueOperation(ctx, domain.Operation{Kind: "apply", ResourceType: "deployment", ResourceName: "cancel-complete-race", MaxAttempts: 3})
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := s.ClaimOperation(ctx, "worker-a", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.StartClaimedOperation(ctx, claimed.ID, "worker-a", claimed.LeaseGeneration); err != nil {
		t.Fatal(err)
	}
	if err = s.RequestOperationCancel(ctx, queued.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.CompleteClaimedOperation(ctx, claimed.ID, "worker-a", claimed.LeaseGeneration, `{"ok":true}`); !errors.Is(err, ErrNotFound) {
		t.Fatalf("completion overwrote a persisted cancellation: %v", err)
	}
	current, err := s.Operation(ctx, queued.ID)
	if err != nil || current.Status != "cancelling" || !current.CancelRequested {
		t.Fatalf("operation=%#v err=%v", current, err)
	}
}

func TestDeploymentLifecycleMutationsAreSerialized(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	type result struct {
		op      domain.Operation
		created bool
		err     error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	for _, key := range []string{"release-a", "release-b"} {
		go func() {
			<-start
			op, created, err := s.EnqueueOperation(ctx, domain.Operation{Kind: "deployment.converge", ResourceType: "deployment", ResourceName: "prod", IdempotencyKey: key})
			results <- result{op: op, created: created, err: err}
		}()
	}
	close(start)
	var createdCount, conflicts int
	var winner domain.Operation
	for range 2 {
		item := <-results
		if item.created && item.err == nil {
			createdCount++
			winner = item.op
		}
		if errors.Is(item.err, ErrConflict) {
			conflicts++
		}
	}
	if createdCount != 1 || conflicts != 1 {
		t.Fatalf("created=%d conflicts=%d", createdCount, conflicts)
	}
	claimed, err := s.ClaimOperation(ctx, "worker", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.StartClaimedOperation(ctx, claimed.ID, "worker", claimed.LeaseGeneration); err != nil {
		t.Fatal(err)
	}
	if err = s.CompleteClaimedOperation(ctx, winner.ID, "worker", claimed.LeaseGeneration, `{}`); err != nil {
		t.Fatal(err)
	}
	if _, nextCreated, err := s.EnqueueOperation(ctx, domain.Operation{Kind: "deployment.delete", ResourceType: "deployment", ResourceName: "prod", IdempotencyKey: "delete-a"}); err != nil || !nextCreated {
		t.Fatalf("new transition after completion: created=%t err=%v", nextCreated, err)
	}
}

func TestOperationIdempotencyRejectsConflictingIntent(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	first, created, err := s.EnqueueOperation(ctx, domain.Operation{Kind: "deployment.converge", ResourceType: "deployment", ResourceName: "alpha", IdempotencyKey: "same-key", RequestJSON: `{"model":"one","replicas":1}`})
	if err != nil || !created {
		t.Fatalf("first=%#v created=%t err=%v", first, created, err)
	}
	replay, created, err := s.EnqueueOperation(ctx, domain.Operation{Kind: "deployment.converge", ResourceType: "deployment", ResourceName: "alpha", IdempotencyKey: "same-key", RequestJSON: `{ "replicas": 1, "model": "one" }`})
	if err != nil || created || replay.ID != first.ID {
		t.Fatalf("semantic replay=%#v created=%t err=%v", replay, created, err)
	}
	for _, conflicting := range []domain.Operation{
		{Kind: "deployment.converge", ResourceType: "deployment", ResourceName: "alpha", IdempotencyKey: "same-key", RequestJSON: `{"model":"two","replicas":1}`},
		{Kind: "deployment.converge", ResourceType: "deployment", ResourceName: "beta", IdempotencyKey: "same-key", RequestJSON: `{"model":"one","replicas":1}`},
	} {
		if _, _, err := s.EnqueueOperation(ctx, conflicting); !errors.Is(err, ErrConflict) {
			t.Fatalf("conflicting idempotency intent accepted: %#v err=%v", conflicting, err)
		}
	}
}

func TestPrincipalCredentialRotationAndRevocation(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	if err := s.CreateTenant(ctx, "tenant-a", "Tenant A"); err != nil {
		t.Fatal(err)
	}
	principal, token, err := s.CreatePrincipal(ctx, "tenant-a", "operator", authz.Operator)
	if err != nil {
		t.Fatal(err)
	}
	authenticated, err := s.AuthenticatePrincipal(ctx, token)
	if err != nil || authenticated.ID != principal.ID || authenticated.TenantID != "tenant-a" {
		t.Fatalf("authenticated=%#v err=%v", authenticated, err)
	}
	rotated, err := s.RotatePrincipal(ctx, principal.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.AuthenticatePrincipal(ctx, token); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old credential remained valid: %v", err)
	}
	if _, err = s.AuthenticatePrincipal(ctx, rotated); err != nil {
		t.Fatal(err)
	}
	if err = s.RevokePrincipal(ctx, principal.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.AuthenticatePrincipal(ctx, rotated); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoked credential remained valid: %v", err)
	}
}

func TestScopedPrincipalAndExternalBudgetAreTenantSafe(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	if err := s.CreateTenant(ctx, "external-a", "External A"); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateTenant(ctx, "external-b", "External B"); err != nil {
		t.Fatal(err)
	}
	principal, token, err := s.CreatePrincipalScoped(ctx, "external-a", "read-bot", authz.Operator, []authz.Action{authz.Read})
	if err != nil {
		t.Fatal(err)
	}
	authenticated, err := s.AuthenticatePrincipal(ctx, token)
	if err != nil || authenticated.Kind != "service_account" || len(authenticated.Scopes) != 1 || authenticated.Scopes[0] != "read" || authz.AllowedScoped(authz.Operator, authenticated.Scopes, authz.Deploy) {
		t.Fatalf("principal=%#v authenticated=%#v err=%v", principal, authenticated, err)
	}
	target, err := s.AddTargetForTenant(ctx, "external-a", domain.Target{Name: "openrouter", URL: "https://openrouter.ai/api", Provider: "openrouter", Runtime: "vllm", UpstreamModel: "provider/model"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.AddTargetForTenant(ctx, "external-a", domain.Target{Name: "primary", URL: "http://primary.internal:8000", Provider: "existing", Runtime: "vllm", UpstreamModel: "alias"}); err != nil {
		t.Fatal(err)
	}
	deployment, err := s.CreateDeploymentForTenant(ctx, "external-a", domain.Deployment{Name: "prod", Model: "alias", Runtime: "vllm", RoutingStrategy: "round-robin", MinReplicas: 1, MaxReplicas: 1}, []string{"primary"})
	if err != nil {
		t.Fatal(err)
	}
	secret, err := s.CreateSecretReference(ctx, "external-a", "openrouter", "env", "OPENROUTER_API_KEY")
	if err != nil {
		t.Fatal(err)
	}
	policy, err := s.SetExternalTargetPolicyForTenant(ctx, domain.ExternalTargetPolicy{TenantID: "external-a", DeploymentID: deployment.ID, TargetID: target.ID, Adapter: "openrouter", SecretReferenceID: secret.ID, Enabled: true, PrivacyAcknowledged: true, RequestLimit: 5, CostLimitMicrousd: 500, MaxRequestCostMicrousd: 100})
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := s.ResolveForTenant(ctx, "external-a", "prod")
	if err != nil || len(resolved.Targets) != 2 {
		t.Fatalf("external policy did not associate fallback target: targets=%#v err=%v", resolved.Targets, err)
	}
	evaluatedAt := time.Now().UTC()
	selected, err := s.EvaluateOverflow(ctx, "external-a", deployment.ID, overflow.Signal{PrimaryHealthy: false}, true, evaluatedAt)
	if err != nil || selected.Route != "external" || selected.Action != "overflow" {
		t.Fatalf("selected=%#v err=%v", selected, err)
	}
	heldForRecovery, err := s.EvaluateOverflow(ctx, "external-a", deployment.ID, overflow.Signal{PrimaryHealthy: true}, true, evaluatedAt.Add(2*time.Minute))
	if err != nil || heldForRecovery.Route != "external" || heldForRecovery.Action != "hold" {
		t.Fatalf("recovery hysteresis=%#v err=%v", heldForRecovery, err)
	}
	recovered, err := s.EvaluateOverflow(ctx, "external-a", deployment.ID, overflow.Signal{PrimaryHealthy: true}, true, evaluatedAt.Add(3*time.Minute))
	if err != nil || recovered.Route != "primary" || recovered.Action != "recover" {
		t.Fatalf("recovered=%#v err=%v", recovered, err)
	}
	for _, offset := range []time.Duration{4 * time.Minute, 5 * time.Minute} {
		if held, holdErr := s.EvaluateOverflow(ctx, "external-a", deployment.ID, overflow.Signal{PrimaryHealthy: true}, true, evaluatedAt.Add(offset)); holdErr != nil || held.Action != "hold" {
			t.Fatalf("steady hold=%#v err=%v", held, holdErr)
		}
	}
	var decisions int
	if err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM overflow_decisions WHERE tenant_id='external-a' AND deployment_id=$1`, deployment.ID).Scan(&decisions); err != nil || decisions != 4 {
		t.Fatalf("decisions=%d err=%v", decisions, err)
	}
	first, err := s.LeaseExternalBudget(ctx, "external-a", policy.ID, 4)
	if err != nil || first.Requests != 4 || first.ReservedCostMicrousd != 400 {
		t.Fatalf("first lease=%#v err=%v", first, err)
	}
	second, err := s.LeaseExternalBudget(ctx, "external-a", policy.ID, 4)
	if err != nil || second.Requests != 1 || second.ReservedCostMicrousd != 100 {
		t.Fatalf("second lease=%#v err=%v", second, err)
	}
	if _, err = s.LeaseExternalBudget(ctx, "external-a", policy.ID, 1); !errors.Is(err, ErrConflict) {
		t.Fatalf("exhausted budget was not enforced: %v", err)
	}
	if _, err = s.ExternalTargetPolicyForDeployment(ctx, "external-b", deployment.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-tenant policy was visible: %v", err)
	}
}

func TestSecretReferenceCreationIsRetrySafeButRejectsChangedIntent(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	tenant := "secret-retry"
	if err := s.CreateTenant(ctx, tenant, "Secret Retry"); err != nil {
		t.Fatal(err)
	}
	first, err := s.CreateSecretReference(ctx, tenant, "provider-openrouter", "env", "OPENROUTER_API_KEY")
	if err != nil {
		t.Fatal(err)
	}
	retried, err := s.CreateSecretReference(ctx, tenant, "provider-openrouter", "env", "OPENROUTER_API_KEY")
	if err != nil || retried.ID != first.ID {
		t.Fatalf("retried=%#v first=%#v err=%v", retried, first, err)
	}
	if _, err = s.CreateSecretReference(ctx, tenant, "provider-openrouter", "env", "DIFFERENT_API_KEY"); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed intent err=%v", err)
	}
}

func TestScaleToQueuesExactlyOneDurableOperation(t *testing.T) {
	s := openStore(t, context.Background())
	ctx := context.Background()
	name := "autoscale-operation"
	deployment, converge, _, err := s.SubmitCloudDeployment(ctx,
		domain.Deployment{Name: name, Model: "Qwen/Qwen3-8B", MinReplicas: 1, MaxReplicas: 3, AutoscalingEnabled: true},
		domain.Operation{Kind: workflows.ConvergeKind, IdempotencyKey: "converge-autoscale", RequestJSON: `{"name":"` + name + `","model":"Qwen/Qwen3-8B","cloud":"runpod","gpu":"L40S","tenant_id":"global","min_replicas":1,"max_replicas":3}`},
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.ExecContext(ctx, `UPDATE operations SET status='succeeded',completed_at=NOW() WHERE id=$1`, converge.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.ScaleTo(ctx, deployment.ID, 2); err != nil {
		t.Fatal(err)
	}
	if err = s.ScaleTo(ctx, deployment.ID, 2); err != nil {
		t.Fatal(err)
	}
	var count int
	var desired int
	if err = s.db.QueryRowContext(ctx, `SELECT COUNT(*),MAX((request_json->>'desired_replicas')::integer) FROM operations WHERE tenant_id='global' AND resource_name=$1 AND kind=$2`, name, workflows.ScaleKind).Scan(&count, &desired); err != nil {
		t.Fatal(err)
	}
	if count != 1 || desired != 2 {
		t.Fatalf("count=%d desired=%d", count, desired)
	}
}

func TestModelArtifactIsImmutablePerRevision(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	if _, err := s.AddTarget(ctx, domain.Target{Name: "artifact-target", URL: "http://artifact.invalid", Provider: "existing", Runtime: "vllm"}); err != nil {
		t.Fatal(err)
	}
	deployment, err := s.ApplyDeployment(ctx, domain.Deployment{Name: "artifact-deployment", Model: "Qwen/Qwen3-8B"}, []string{"artifact-target"})
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := s.Resolve(ctx, deployment.Name)
	if err != nil {
		t.Fatal(err)
	}
	deployment = resolved.Deployment
	size := int64(100)
	first, err := s.AttachModelArtifact(ctx, "global", deployment.ActiveRevisionID, domain.ModelArtifact{Source: "huggingface", Repository: "Qwen/Qwen3-8B", RequestedRevision: "main", ImmutableRevision: "0123456789abcdef0123456789abcdef01234567", ModelIdentity: "Qwen/Qwen3-8B@0123456789abcdef0123456789abcdef01234567", ApproximateSizeBytes: &size, CacheState: "unknown", RuntimeCompatibilityJSON: `{}`})
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.AttachModelArtifact(ctx, "global", deployment.ActiveRevisionID, domain.ModelArtifact{Source: "huggingface", Repository: "Qwen/Qwen3-8B", RequestedRevision: "main", ImmutableRevision: "ffffffffffffffffffffffffffffffffffffffff", ModelIdentity: "Qwen/Qwen3-8B@ffffffffffffffffffffffffffffffffffffffff", CacheState: "unknown", RuntimeCompatibilityJSON: `{}`})
	if err != nil || first.ID != second.ID || second.ImmutableRevision != first.ImmutableRevision {
		t.Fatalf("first=%#v second=%#v err=%v", first, second, err)
	}
}

func TestRequestTelemetryPersistsMeasurementsAndDimensions(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	if _, err := s.AddTarget(ctx, domain.Target{Name: "telemetry-target", URL: "http://telemetry.invalid", Provider: "runpod", Runtime: "vllm"}); err != nil {
		t.Fatal(err)
	}
	deployment, err := s.ApplyDeployment(ctx, domain.Deployment{Name: "telemetry-deployment", Model: "Qwen/Qwen3-8B"}, []string{"telemetry-target"})
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := s.Resolve(ctx, deployment.Name)
	if err != nil {
		t.Fatal(err)
	}
	resolvedEndpoint, err := s.ResolveEndpointForTenant(ctx, "global", deployment.Name)
	if err != nil {
		t.Fatal(err)
	}
	ttft := 123.4
	input, output := 17, 23
	cold, workers, capacityObservedAt := true, 0, time.Now().Add(-2*time.Second)
	record := domain.InferenceRecord{RequestID: "req-telemetry", DeploymentID: deployment.ID, RevisionID: resolved.Deployment.ActiveRevisionID, LogicalModelID: resolvedEndpoint.LogicalModel.ID, EnvironmentID: resolvedEndpoint.Environment.ID, EndpointID: resolvedEndpoint.Endpoint.ID, ServingPlanID: resolvedEndpoint.ActivePlan.ID, BindingID: resolvedEndpoint.Bindings[0].ID, Provider: "runpod", Runtime: "vllm", ComputeMode: "serverless", OperationName: "chat", RequestModel: "qwen-prod", ResponseModel: "Qwen/Qwen3-8B", SemanticConventionSchema: "https://opentelemetry.io/schemas/gen-ai/1.42.0", StartedAt: time.Now().Add(-time.Second), StatusCode: 200, LatencyMS: 456.7, TTFTMS: &ttft, InputTokens: &input, OutputTokens: &output, Streaming: true, ColdStart: &cold, ProviderWorkersAtArrival: &workers, ProviderCapacityObservedAt: &capacityObservedAt}
	if err = s.RecordRequest(ctx, record); err != nil {
		t.Fatal(err)
	}
	var revision, provider, runtime, mode, operation, requestModel, responseModel, schema string
	var storedTTFT, latency float64
	var storedInput, storedOutput int
	var streaming, storedCold bool
	var storedWorkers int
	var storedCapacityObservedAt time.Time
	var logicalModelID, environmentID, endpointID, servingPlanID, bindingID string
	if err = s.db.QueryRowContext(ctx, `SELECT revision_id,provider,runtime,compute_mode,operation_name,request_model,response_model,semantic_convention_schema,ttft_ms,latency_ms,input_tokens,output_tokens,streaming,cold_start,provider_workers_at_arrival,provider_capacity_observed_at,logical_model_id,environment_id,endpoint_id,serving_plan_id,binding_id FROM request_records WHERE request_id=$1`, record.RequestID).Scan(&revision, &provider, &runtime, &mode, &operation, &requestModel, &responseModel, &schema, &storedTTFT, &latency, &storedInput, &storedOutput, &streaming, &storedCold, &storedWorkers, &storedCapacityObservedAt, &logicalModelID, &environmentID, &endpointID, &servingPlanID, &bindingID); err != nil {
		t.Fatal(err)
	}
	if logicalModelID != record.LogicalModelID || environmentID != record.EnvironmentID || endpointID != record.EndpointID || servingPlanID != record.ServingPlanID || bindingID != record.BindingID {
		t.Fatalf("endpoint telemetry identity mismatch: %s %s %s %s %s", logicalModelID, environmentID, endpointID, servingPlanID, bindingID)
	}
	if revision != record.RevisionID || provider != "runpod" || runtime != "vllm" || mode != "serverless" || operation != "chat" || requestModel != "qwen-prod" || responseModel != "Qwen/Qwen3-8B" || schema != record.SemanticConventionSchema || storedTTFT != ttft || latency != record.LatencyMS || storedInput != input || storedOutput != output || !streaming || !storedCold || storedWorkers != 0 || storedCapacityObservedAt.IsZero() {
		t.Fatalf("stored telemetry mismatch: revision=%s provider=%s runtime=%s mode=%s operation=%s request_model=%s response_model=%s schema=%s ttft=%g latency=%g input=%d output=%d streaming=%t", revision, provider, runtime, mode, operation, requestModel, responseModel, schema, storedTTFT, latency, storedInput, storedOutput, streaming)
	}
	stats, err := s.RequestStats(ctx, deployment.ID, 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if stats.P50TTFTMS == nil || *stats.P50TTFTMS != ttft || stats.P95TTFTMS == nil || *stats.P95TTFTMS != ttft || stats.InputTokensPerSecond <= 0 || stats.OutputTokensPerSecond <= 0 {
		t.Fatalf("request stats=%+v", stats)
	}
	coldStats, err := s.ColdStartStats(ctx, deployment.ID, 5*time.Minute)
	if err != nil || coldStats.ClassifiedRequests != 1 || coldStats.ColdStarts != 1 || coldStats.WarmRequests != 0 || coldStats.ColdTTFTP50MS == nil || *coldStats.ColdTTFTP50MS != ttft || coldStats.ColdTTFTP95MS != nil || coldStats.BottleneckCode != "provider_capacity_or_worker_initialization" {
		t.Fatalf("cold-start stats=%+v err=%v", coldStats, err)
	}
}

func TestReplicaIntentAndProviderIdentityAreIdempotent(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	if _, err := s.AddTarget(ctx, domain.Target{Name: "seed", URL: "http://seed", Provider: "existing", Runtime: "vllm", UpstreamModel: "model"}); err != nil {
		t.Fatal(err)
	}
	deployment, err := s.ApplyDeployment(ctx, domain.Deployment{Name: "replicas", Model: "model"}, []string{"seed"})
	if err != nil {
		t.Fatal(err)
	}
	intent := domain.Replica{TenantID: "global", DeploymentID: deployment.ID, Ordinal: 0, ExternalKey: "infercrane-replicas-r0", Provider: "skypilot"}
	first, created, err := s.EnsureReplicaIntent(ctx, intent)
	if err != nil || !created || first.LifecycleState != "pending" {
		t.Fatalf("first=%#v created=%t err=%v", first, created, err)
	}
	again, created, err := s.EnsureReplicaIntent(ctx, intent)
	if err != nil || created || again.ID != first.ID {
		t.Fatalf("again=%#v created=%t err=%v", again, created, err)
	}
	if err = s.SetReplicaProviderIdentity(ctx, first.ID, "request-1", "resource-1"); err != nil {
		t.Fatal(err)
	}
	if err = s.SetReplicaProviderIdentity(ctx, first.ID, "request-1", "resource-1"); err != nil {
		t.Fatalf("repeating identical identity: %v", err)
	}
	if err = s.SetReplicaProviderIdentity(ctx, first.ID, "request-2", "resource-1"); err != nil {
		t.Fatalf("replace completed provider request: %v", err)
	}
	if err = s.SetReplicaProviderIdentity(ctx, first.ID, "request-3", ""); err != nil {
		t.Fatalf("replay preliminary handle without resource identity: %v", err)
	}
	if err = s.SetReplicaProviderIdentity(ctx, first.ID, "request-2", "resource-2"); !errors.Is(err, ErrConflict) {
		t.Fatalf("resource identity replacement error=%v, want conflict", err)
	}
	if err = s.ObserveReplica(ctx, first.ID, "ready", "https://worker.example", "healthy", `{"gpu":"L40S"}`, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	rows, err := s.ReplicasForDeployment(ctx, "global", deployment.ID)
	if err != nil || len(rows) != 1 || rows[0].ProviderRequestID != "request-3" || rows[0].ProviderResourceID != "resource-1" || rows[0].Endpoint != "https://worker.example" || rows[0].LastObservedAt == nil {
		t.Fatalf("replicas=%#v err=%v", rows, err)
	}
}

func TestDeploymentRevisionsAreImmutableAndPromoteExplicitly(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	if _, err := s.AddTarget(ctx, domain.Target{Name: "revision-seed", URL: "http://revision-seed", Provider: "existing", Runtime: "vllm", UpstreamModel: "model-v1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApplyDeployment(ctx, domain.Deployment{Name: "revision-prod", Model: "model-v1", MinReplicas: 1, MaxReplicas: 1}, []string{"revision-seed"}); err != nil {
		t.Fatal(err)
	}
	revisions, err := s.Revisions(ctx, "global", "revision-prod")
	if err != nil || len(revisions) != 1 || revisions[0].Number != 1 || revisions[0].Status != "active" {
		t.Fatalf("initial revisions=%#v err=%v", revisions, err)
	}
	initialSpec := revisions[0].SpecJSON
	candidate, err := s.CreateCandidateRevision(ctx, "global", "revision-prod", `{"model":"model-v2","runtime":"vllm","routing_strategy":"round-robin","min_replicas":1,"max_replicas":2,"autoscaling_enabled":true}`)
	if err != nil || candidate.Number != 2 || candidate.SourceRevisionID != revisions[0].ID {
		t.Fatalf("candidate=%#v err=%v", candidate, err)
	}
	if _, conflictErr := s.CreateCandidateRevision(ctx, "global", "revision-prod", `{"model":"other"}`); !errors.Is(conflictErr, ErrConflict) {
		t.Fatalf("second candidate error=%v, want conflict", conflictErr)
	}
	if err = s.RejectCandidateRevision(ctx, "global", "revision-prod", candidate.ID, "readiness failed"); err != nil {
		t.Fatal(err)
	}
	candidate, err = s.CreateCandidateRevision(ctx, "global", "revision-prod", `{"model":"model-v2","runtime":"vllm","routing_strategy":"round-robin","min_replicas":1,"max_replicas":2,"autoscaling_enabled":true}`)
	if err != nil || candidate.Number != 3 {
		t.Fatalf("replacement candidate=%#v err=%v", candidate, err)
	}
	if err = s.PromoteCandidateRevision(ctx, "global", "revision-prod", candidate.ID); err != nil {
		t.Fatal(err)
	}
	resolved, err := s.Resolve(ctx, "revision-prod")
	if err != nil || resolved.Deployment.Model != "model-v2" || resolved.Deployment.MaxReplicas != 2 || !resolved.Deployment.AutoscalingEnabled {
		t.Fatalf("promoted deployment=%#v err=%v", resolved.Deployment, err)
	}
	if err = s.RollbackRevision(ctx, "global", "revision-prod", revisions[0].ID, "operator rollback"); err != nil {
		t.Fatal(err)
	}
	resolved, err = s.Resolve(ctx, "revision-prod")
	if err != nil || resolved.Deployment.Model != "model-v1" {
		t.Fatalf("rolled back deployment=%#v err=%v", resolved.Deployment, err)
	}
	rows, err := s.Revisions(ctx, "global", "revision-prod")
	if err != nil || len(rows) != 3 || rows[2].SpecJSON != initialSpec || rows[2].Status != "active" {
		t.Fatalf("revision history=%#v err=%v", rows, err)
	}
}

func TestCandidateSGLangWorkloadIsCanonicalAndImmutable(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	name := "sglang-revision-" + time.Now().UTC().Format("150405.000000000")
	target := name + "-seed"
	if _, err := s.AddTarget(ctx, domain.Target{Name: target, URL: "http://sglang-seed", Provider: "existing", Runtime: "vllm", UpstreamModel: "model-v1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApplyDeployment(ctx, domain.Deployment{Name: name, Model: "model-v1", MinReplicas: 1, MaxReplicas: 1}, []string{target}); err != nil {
		t.Fatal(err)
	}
	candidate, err := s.CreateCandidateRevision(ctx, "global", name, `{"model":"model-v2","runtime":"sglang","routing_strategy":"round-robin","min_replicas":1,"max_replicas":1,"compute_mode":"elastic","cloud":"aws","region":"eu-central-1","gpu":"L40S"}`)
	if err != nil {
		t.Fatal(err)
	}
	var persisted struct {
		RuntimeVersion string                   `json:"runtime_version"`
		Workload       runtimecontract.Workload `json:"workload"`
	}
	if err := json.Unmarshal([]byte(candidate.SpecJSON), &persisted); err != nil {
		t.Fatalf("decode candidate spec: %v", err)
	}
	if persisted.RuntimeVersion != support.SGLangRuntimeVersion ||
		!strings.HasPrefix(persisted.Workload.Image, "lmsysorg/sglang:v"+support.SGLangRuntimeVersion+"@sha256:") ||
		persisted.Workload.ReadinessPath != "/health" {
		t.Fatalf("candidate spec was not canonicalized: %#v", persisted)
	}
}

func TestRevisionTransitionsAreReplaySafeForDurableOperation(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	if _, err := s.AddTarget(ctx, domain.Target{Name: "replay-target", URL: "http://replay-target", Provider: "existing", Runtime: "vllm", UpstreamModel: "model-v1"}); err != nil {
		t.Fatal(err)
	}
	deployment, err := s.ApplyDeployment(ctx, domain.Deployment{Name: "replay-rollout", Model: "model-v1"}, []string{"replay-target"})
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := s.Resolve(ctx, deployment.Name)
	if err != nil {
		t.Fatal(err)
	}
	initialRevisionID := resolved.Deployment.ActiveRevisionID
	operation, _, err := s.EnqueueOperation(ctx, domain.Operation{TenantID: "global", Kind: workflows.RolloutCreateKind, ResourceType: "deployment", ResourceName: deployment.Name, IdempotencyKey: "replay-candidate"})
	if err != nil {
		t.Fatal(err)
	}
	spec := `{"model":"model-v2","runtime":"vllm","routing_strategy":"round-robin","min_replicas":1,"max_replicas":1,"autoscaling_enabled":false}`
	first, err := s.EnsureCandidateRevision(ctx, "global", deployment.Name, spec, operation.ID)
	if err != nil {
		t.Fatal(err)
	}
	again, err := s.EnsureCandidateRevision(ctx, "global", deployment.Name, spec, operation.ID)
	if err != nil || again.ID != first.ID {
		t.Fatalf("replayed candidate=%#v first=%#v err=%v", again, first, err)
	}
	if err = s.PromoteCandidateRevision(ctx, "global", deployment.Name, first.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.PromoteCandidateRevision(ctx, "global", deployment.Name, first.ID); err != nil {
		t.Fatalf("replayed promotion: %v", err)
	}
	if err = s.RollbackRevision(ctx, "global", deployment.Name, initialRevisionID, "acceptance rollback"); err != nil {
		t.Fatal(err)
	}
	if err = s.RollbackRevision(ctx, "global", deployment.Name, initialRevisionID, "acceptance rollback"); err != nil {
		t.Fatalf("replayed rollback: %v", err)
	}
	var transitionEvents int
	if err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM deployment_events WHERE deployment_id=$1 AND event_type IN ('revision_candidate_created','revision_promoted','revision_rolled_back')`, deployment.ID).Scan(&transitionEvents); err != nil {
		t.Fatal(err)
	}
	if transitionEvents != 3 {
		t.Fatalf("transition events=%d, want exactly 3 after replays", transitionEvents)
	}
}

func TestReleaseGuardPersistsDeterministicCandidateDecision(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	if _, err := s.AddTarget(ctx, domain.Target{Name: "guard-target", URL: "http://guard-target", Provider: "existing", Runtime: "vllm", UpstreamModel: "model-v1"}); err != nil {
		t.Fatal(err)
	}
	deployment, err := s.ApplyDeployment(ctx, domain.Deployment{Name: "guard-prod", Model: "model-v1"}, []string{"guard-target"})
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := s.CreateCandidateRevision(ctx, "global", deployment.Name, `{"model":"model-v2"}`)
	if err != nil {
		t.Fatal(err)
	}
	policy, err := s.SetReleaseGuardPolicy(ctx, "global", deployment.Name, domain.ReleaseGuardPolicy{Enabled: true, MinimumRequests: 5, MaxTTFTRegressionPercent: 10, MaxLatencyRegressionPercent: 12, MaxErrorRateIncrease: .005, MaxOutputThroughputDropPercent: 15})
	if err != nil || policy.MinimumRequests != 5 || policy.MaxTTFTRegressionPercent != 10 {
		t.Fatalf("policy=%+v err=%v", policy, err)
	}
	invalidQualityRegression := 101.0
	invalidPolicy := policy
	invalidPolicy.MaxQualityRegressionPercent = &invalidQualityRegression
	if _, err = s.SetReleaseGuardPolicy(ctx, "global", deployment.Name, invalidPolicy); err == nil {
		t.Fatal("quality regression above 100 percent was accepted")
	}
	evaluation, err := s.EvaluateReleaseGuard(ctx, "global", deployment.Name, 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if evaluation.Decision != "REJECT" || evaluation.CandidateRevisionID != candidate.ID || !strings.Contains(evaluation.ReasonCodesJSON, "candidate_not_ready") || !strings.Contains(evaluation.PolicyJSON, `"minimum_requests":5`) {
		t.Fatalf("evaluation=%+v", evaluation)
	}
	rows, err := s.ReleaseGuardEvaluations(ctx, "global", deployment.Name, 10)
	if err != nil || len(rows) != 1 || rows[0].ID != evaluation.ID || rows[0].PolicyJSON == "" || rows[0].MetricsJSON == "" {
		t.Fatalf("evaluations=%+v err=%v", rows, err)
	}
}

func TestQualityEvidenceIsRevisionBoundTenantSafeAndIdempotent(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	suffix := time.Now().UTC().Format("150405.000000000")
	createDeployment := func(name string) domain.Deployment {
		target, err := s.AddTarget(ctx, domain.Target{Name: name + "-target", URL: "http://" + name, Provider: "existing", Runtime: "vllm", UpstreamModel: "model"})
		if err != nil {
			t.Fatal(err)
		}
		deployment, err := s.ApplyDeployment(ctx, domain.Deployment{Name: name, Model: "model"}, []string{target.Name})
		if err != nil {
			t.Fatal(err)
		}
		resolved, err := s.ResolveForTenant(ctx, "global", deployment.Name)
		if err != nil {
			t.Fatal(err)
		}
		return resolved.Deployment
	}
	deployment := createDeployment("quality-" + suffix)
	candidate, err := s.CreateCandidateRevision(ctx, "global", deployment.Name, `{"model":"model-v2"}`)
	if err != nil {
		t.Fatal(err)
	}
	evidence := domain.QualityEvidence{RevisionID: candidate.ID, Suite: "support-answers", SuiteVersion: "git:abc123", Evaluator: "offline-evaluator", EvaluatorVersion: "1.0.0", Score: .91, Passed: true, SampleCount: 200, ArtifactDigest: "sha256:" + strings.Repeat("a", 64), PayloadDigest: "sha256:" + strings.Repeat("b", 64), Signature: "signature", PublicKey: "public-key", Algorithm: "Ed25519-SHA256", KeyID: "sha256:key", EvaluatedAt: time.Now().UTC()}
	created, inserted, err := s.RecordQualityEvidence(ctx, "global", deployment.Name, evidence)
	if err != nil || !inserted || created.ID == "" {
		t.Fatalf("created=%+v inserted=%t err=%v", created, inserted, err)
	}
	replayed, inserted, err := s.RecordQualityEvidence(ctx, "global", deployment.Name, evidence)
	if err != nil || inserted || replayed.ID != created.ID {
		t.Fatalf("replayed=%+v inserted=%t err=%v", replayed, inserted, err)
	}
	conflict := evidence
	conflict.Signature = "different-signature"
	if _, _, err = s.RecordQualityEvidence(ctx, "global", deployment.Name, conflict); !errors.Is(err, ErrConflict) {
		t.Fatalf("digest conflict error=%v", err)
	}
	other := createDeployment("quality-other-" + suffix)
	if _, _, err = s.RecordQualityEvidence(ctx, "global", other.Name, evidence); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-deployment revision error=%v", err)
	}
	rows, err := s.QualityEvidenceForDeployment(ctx, "global", deployment.Name, 10)
	if err != nil || len(rows) != 1 || rows[0].ID != created.ID || rows[0].RevisionID != candidate.ID {
		t.Fatalf("rows=%+v err=%v", rows, err)
	}
	crossTenant, err := s.QualityEvidenceForDeployment(ctx, "another-tenant", deployment.Name, 10)
	if err != nil || len(crossTenant) != 0 {
		t.Fatalf("cross-tenant rows=%+v err=%v", crossTenant, err)
	}
}

func TestInferencePassportEvidenceIsTenantSafeAndBytePreserving(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	name := "passport-" + time.Now().UTC().Format("150405.000000000")
	target := name + "-target"
	if _, err := s.AddTarget(ctx, domain.Target{Name: target, URL: "http://passport-target", Provider: "existing", Runtime: "vllm", UpstreamModel: "model"}); err != nil {
		t.Fatal(err)
	}
	deployment, err := s.ApplyDeployment(ctx, domain.Deployment{Name: name, Model: "model"}, []string{target})
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := s.Resolve(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	deployment = resolved.Deployment
	payload, err := s.InferencePassportPayload(ctx, "global", name, deployment.ActiveRevisionID)
	if err != nil {
		t.Fatal(err)
	}
	_, key, err := passport.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	envelope, err := passport.Sign(payload, key)
	if err != nil {
		t.Fatal(err)
	}
	invalidSignature := domain.InferencePassport{TenantID: "global", DeploymentID: deployment.ID, RevisionID: deployment.ActiveRevisionID, PayloadJSON: envelope.PayloadJSON, PayloadDigest: envelope.Digest, Signature: envelope.Signature + "x", PublicKey: envelope.PublicKey, Algorithm: envelope.Algorithm, KeyID: envelope.KeyID}
	if _, err = s.RecordInferencePassport(ctx, invalidSignature); err == nil {
		t.Fatal("passport with invalid signature was persisted")
	}
	wrongPayload := payload
	wrongPayload.RevisionID = "different-revision"
	wrongEnvelope, signErr := passport.Sign(wrongPayload, key)
	if signErr != nil {
		t.Fatal(signErr)
	}
	if _, err = s.RecordInferencePassport(ctx, domain.InferencePassport{TenantID: "global", DeploymentID: deployment.ID, RevisionID: deployment.ActiveRevisionID, PayloadJSON: wrongEnvelope.PayloadJSON, PayloadDigest: wrongEnvelope.Digest, Signature: wrongEnvelope.Signature, PublicKey: wrongEnvelope.PublicKey, Algorithm: wrongEnvelope.Algorithm, KeyID: wrongEnvelope.KeyID}); err == nil {
		t.Fatal("signed passport for a different revision was persisted")
	}
	created, err := s.RecordInferencePassport(ctx, domain.InferencePassport{TenantID: "global", DeploymentID: deployment.ID, RevisionID: deployment.ActiveRevisionID, PayloadJSON: envelope.PayloadJSON, PayloadDigest: envelope.Digest, Signature: envelope.Signature, PublicKey: envelope.PublicKey, Algorithm: envelope.Algorithm, KeyID: envelope.KeyID})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := s.InferencePassports(ctx, "global", name, 10)
	if err != nil || len(rows) != 1 || rows[0].ID != created.ID || rows[0].PayloadJSON != envelope.PayloadJSON {
		t.Fatalf("rows=%#v err=%v", rows, err)
	}
	if err = passport.Verify(passport.Envelope{PayloadJSON: rows[0].PayloadJSON, Digest: rows[0].PayloadDigest, Signature: rows[0].Signature, PublicKey: rows[0].PublicKey, Algorithm: rows[0].Algorithm, KeyID: rows[0].KeyID}); err != nil {
		t.Fatal(err)
	}
	other, err := s.InferencePassports(ctx, "missing-tenant", name, 10)
	if err != nil || len(other) != 0 {
		t.Fatalf("cross tenant=%#v err=%v", other, err)
	}
}

func TestGuardedPromotionAtomicallySwitchesRevisionAndTargets(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	if _, err := s.AddTarget(ctx, domain.Target{Name: "guarded-old", URL: "http://guarded-old", Provider: "existing", Runtime: "vllm", UpstreamModel: "model-v1"}); err != nil {
		t.Fatal(err)
	}
	deployment, err := s.ApplyDeployment(ctx, domain.Deployment{Name: "guarded-prod", Model: "model-v1"}, []string{"guarded-old"})
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := s.Resolve(ctx, deployment.Name)
	if err != nil {
		t.Fatal(err)
	}
	activeRevisionID := resolved.Deployment.ActiveRevisionID
	candidate, err := s.CreateCandidateRevision(ctx, "global", deployment.Name, `{"model":"model-v2","runtime":"vllm","routing_strategy":"round-robin","min_replicas":1,"max_replicas":1,"compute_mode":"elastic","cloud":"runpod","gpu":"L40S"}`)
	if err != nil {
		t.Fatal(err)
	}
	target, err := s.AddTarget(ctx, domain.Target{Name: "guarded-prod-" + candidate.ID[:8] + "-r0", URL: "http://guarded-new", Provider: "skypilot", Runtime: "vllm", UpstreamModel: "model-v2"})
	if err != nil {
		t.Fatal(err)
	}
	replica, _, err := s.EnsureReplicaIntent(ctx, domain.Replica{TenantID: "global", DeploymentID: deployment.ID, RevisionID: candidate.ID, Ordinal: 0, ExternalKey: deployment.ID + "-" + candidate.ID + "-r0", Provider: "skypilot"})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.ObserveReplica(ctx, replica.ID, "ready", target.URL, "healthy", `{}`, time.Now()); err != nil {
		t.Fatal(err)
	}
	policy, err := s.SetReleaseGuardPolicy(ctx, "global", deployment.Name, domain.ReleaseGuardPolicy{Enabled: true, MinimumRequests: 1, MaxTTFTRegressionPercent: 15, MaxLatencyRegressionPercent: 15, MaxErrorRateIncrease: .01, MaxOutputThroughputDropPercent: 20})
	if err != nil {
		t.Fatal(err)
	}
	activeTTFT, candidateTTFT := 100.0, 105.0
	if err = s.RecordRequest(ctx, domain.InferenceRecord{RequestID: "guarded-active", DeploymentID: deployment.ID, RevisionID: activeRevisionID, OperationName: "chat", StartedAt: time.Now(), StatusCode: 200, LatencyMS: 200, TTFTMS: &activeTTFT}); err != nil {
		t.Fatal(err)
	}
	if err = s.RecordRequest(ctx, domain.InferenceRecord{RequestID: "guarded-candidate", DeploymentID: deployment.ID, RevisionID: candidate.ID, OperationName: "chat", StartedAt: time.Now(), StatusCode: 200, LatencyMS: 205, TTFTMS: &candidateTTFT}); err != nil {
		t.Fatal(err)
	}
	evaluation, err := s.EvaluateReleaseGuard(ctx, "global", deployment.Name, 5*time.Minute)
	if err != nil || evaluation.Decision != "ACCEPT" {
		t.Fatalf("evaluation=%+v err=%v", evaluation, err)
	}
	if err = s.PromoteGuardedCandidate(ctx, "global", deployment.Name, candidate.ID, []string{target.Name}); err != nil {
		t.Fatal(err)
	}
	if err = s.PromoteGuardedCandidate(ctx, "global", deployment.Name, candidate.ID, []string{target.Name}); err != nil {
		t.Fatalf("replayed promotion: %v", err)
	}
	resolved, err = s.Resolve(ctx, deployment.Name)
	if err != nil || resolved.Deployment.ActiveRevisionID != candidate.ID || resolved.Deployment.CandidateRevisionID != "" || resolved.Deployment.Model != "model-v2" || len(resolved.Targets) != 1 || resolved.Targets[0].ID != target.ID {
		t.Fatalf("resolved=%+v err=%v", resolved, err)
	}
	policy.AutoRollbackEnabled, policy.AutoRollbackWindowSeconds, policy.ValidationMaxRequests, policy.ValidationMaxConcurrency = true, 300, 100, 4
	if _, err = s.SetReleaseGuardPolicy(ctx, "global", deployment.Name, policy); err != nil {
		t.Fatal(err)
	}
	monitor, err := s.EnsureReleaseGuardMonitor(ctx, "global", deployment.Name, candidate.ID, activeRevisionID, 5*time.Minute)
	if err != nil || monitor.Status != "observing" {
		t.Fatalf("monitor=%+v err=%v", monitor, err)
	}
	var frozenPolicy domain.ReleaseGuardPolicy
	if err = json.Unmarshal([]byte(monitor.PolicyJSON), &frozenPolicy); err != nil || frozenPolicy.MaxTTFTRegressionPercent != 15 {
		t.Fatalf("frozen policy=%+v err=%v", frozenPolicy, err)
	}
	policy.MaxTTFTRegressionPercent = 0
	if _, err = s.SetReleaseGuardPolicy(ctx, "global", deployment.Name, policy); err != nil {
		t.Fatal(err)
	}
	postTTFT := 104.0
	if err = s.RecordRequest(ctx, domain.InferenceRecord{RequestID: "post-promotion-candidate", DeploymentID: deployment.ID, RevisionID: candidate.ID, OperationName: "chat", StartedAt: time.Now().UTC().Add(time.Millisecond), StatusCode: 200, LatencyMS: 204, TTFTMS: &postTTFT}); err != nil {
		t.Fatal(err)
	}
	postEvaluation, err := s.EvaluateReleaseGuardMonitor(ctx, "global", deployment.Name, candidate.ID, time.Hour)
	if err != nil || postEvaluation.Decision != "ACCEPT" {
		t.Fatalf("post evaluation=%+v err=%v", postEvaluation, err)
	}
	monitor, err = s.ReleaseGuardMonitor(ctx, "global", deployment.Name, candidate.ID)
	if err != nil || monitor.Status != "accepted" || monitor.EvaluationID != postEvaluation.ID {
		t.Fatalf("monitor=%+v err=%v", monitor, err)
	}
}

func TestTenantResourcesCanReuseNamesWithoutCrossTenantVisibility(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	for _, tenant := range []string{"tenant-a", "tenant-b"} {
		if err := s.CreateTenant(ctx, tenant, tenant); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AddTargetForTenant(ctx, tenant, domain.Target{Name: "gpu", URL: "http://gpu:8000", Provider: "existing", Runtime: "vllm", UpstreamModel: "model"}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ApplyDeploymentForTenant(ctx, tenant, domain.Deployment{Name: "prod", Model: "model"}, []string{"gpu"}); err != nil {
			t.Fatal(err)
		}
	}
	a, err := s.DeploymentsForTenant(ctx, "tenant-a")
	if err != nil || len(a) != 1 || a[0].TenantID != "tenant-a" {
		t.Fatalf("tenant a deployments=%#v err=%v", a, err)
	}
	b, err := s.ResolveForTenant(ctx, "tenant-b", "prod")
	if err != nil || b.Deployment.TenantID != "tenant-b" {
		t.Fatalf("tenant b deployment=%#v err=%v", b, err)
	}
}

func openStore(t *testing.T, ctx context.Context) *Store {
	t.Helper()
	url := os.Getenv("INFERCRANE_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("INFERCRANE_TEST_DATABASE_URL is required for PostgreSQL integration tests")
	}
	s, err := Open(ctx, url, Options{MaxOpenConns: 4, MaxIdleConns: 2})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	// Reset from the tenancy root so tables introduced by later migrations
	// cannot retain rows merely because this helper's explicit table list was
	// not updated. Control-plane membership is intentionally global and is the
	// only application table outside that ownership tree. The global tenant is
	// migration seed data required by legacy API compatibility paths, so
	// recreate only that root after the cascade.
	if _, err := s.db.ExecContext(ctx, `TRUNCATE marketplace_request_receipts,control_plane_instances,tenants CASCADE; INSERT INTO tenants(id,name,created_at) VALUES('global','global',NOW())`); err != nil {
		t.Fatalf("reset test database: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	return s
}

func TestRevisionsPersistOnlyReviewedEngineEnvironment(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	name := "engine-env-" + time.Now().UTC().Format("150405.000000000")
	if _, _, _, err := s.SubmitCloudDeployment(ctx, domain.Deployment{Name: name, Model: "Qwen/Qwen3-8B", MinReplicas: 1, MaxReplicas: 1}, domain.Operation{Kind: "deployment.converge", IdempotencyKey: "create-" + name, RequestJSON: `{"name":"` + name + `","model":"Qwen/Qwen3-8B","model_revision":"commit","cloud":"runpod","provider_adapter":"runpod-pods","gpu":"MI300X","runtime":"vllm","runtime_version":"0.22.1","runtime_args":[],"runtime_env":{"VLLM_ROCM_USE_AITER":"1"}}`}); err != nil {
		t.Fatal(err)
	}
	resolved, err := s.Resolve(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	active, err := s.Revision(ctx, "global", name, resolved.Deployment.ActiveRevisionID)
	if err != nil {
		t.Fatal(err)
	}
	var persisted domain.DeploymentRevisionSpec
	if err = json.Unmarshal([]byte(active.SpecJSON), &persisted); err != nil || persisted.RuntimeEnv["VLLM_ROCM_USE_AITER"] != "1" || len(persisted.RuntimeEnv) != 1 {
		t.Fatalf("active revision spec=%s err=%v", active.SpecJSON, err)
	}
	candidate := func(env string) string {
		return `{"model":"Qwen/Qwen3-8B","model_revision":"commit","runtime":"vllm","runtime_version":"0.22.1","cloud":"runpod","provider_adapter":"runpod-pods","gpu":"MI300X","compute_mode":"elastic","routing_strategy":"round-robin","min_replicas":1,"max_replicas":1,"runtime_env":` + env + `}`
	}
	off, err := s.CreateCandidateRevision(ctx, "global", name, candidate(`{"VLLM_ROCM_USE_AITER":"0"}`))
	if err != nil || !strings.Contains(off.SpecJSON, `"runtime_env": {"VLLM_ROCM_USE_AITER": "0"}`) && !strings.Contains(off.SpecJSON, `"runtime_env":{"VLLM_ROCM_USE_AITER":"0"}`) {
		t.Fatalf("candidate=%s err=%v", off.SpecJSON, err)
	}
	for _, env := range []string{`{"HF_TOKEN":"hf_pasted"}`, `{"VLLM_ROCM_USE_AITER":"true"}`} {
		if _, err = s.CreateCandidateRevision(ctx, "global", name, candidate(env)); err == nil || !strings.Contains(err.Error(), "runtime env") || strings.Contains(err.Error(), "hf_pasted") {
			t.Fatalf("candidate env %s err=%v", env, err)
		}
	}
}
