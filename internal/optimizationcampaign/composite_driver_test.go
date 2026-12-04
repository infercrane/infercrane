package optimizationcampaign

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/operations"
	"github.com/infercrane/infercrane/internal/optimizer"
	"github.com/infercrane/infercrane/internal/performanceprofile"
	"github.com/infercrane/infercrane/internal/pricing"
	"github.com/infercrane/infercrane/internal/support"
	"github.com/infercrane/infercrane/internal/workflows"
)

type compositeStoreFixture struct {
	campaign        domain.OptimizationCampaign
	operations      map[string]domain.Operation
	resolved        domain.ResolvedDeployment
	benchmarks      []domain.BenchmarkResult
	quality         []domain.QualityEvidence
	guard           domain.ReleaseGuardEvaluation
	cloudSubmits    int
	rolloutSubmits  int
	deleteSubmits   int
	activeOperation *domain.Operation
	cancelledOps    []string
}

func (f *compositeStoreFixture) OptimizationCampaign(_ context.Context, tenant, id string) (domain.OptimizationCampaign, error) {
	if f.campaign.TenantID != tenant || f.campaign.ID != id {
		return domain.OptimizationCampaign{}, domain.ErrNotFound
	}
	return f.campaign, nil
}
func (f *compositeStoreFixture) TransitionOptimizationCandidate(context.Context, string, string, string, string, string, domain.OptimizationCandidateRun) (domain.OptimizationCandidateRun, error) {
	return domain.OptimizationCandidateRun{}, nil
}
func (f *compositeStoreFixture) SubmitCloudDeployment(_ context.Context, deployment domain.Deployment, operation domain.Operation) (domain.Deployment, domain.Operation, bool, error) {
	f.cloudSubmits++
	return deployment, f.operation(operation), f.cloudSubmits == 1, nil
}
func (f *compositeStoreFixture) SubmitDeploymentDelete(_ context.Context, _, _, _ string, operation domain.Operation) (domain.Operation, bool, error) {
	f.deleteSubmits++
	return f.operation(operation), f.deleteSubmits == 1, nil
}
func (f *compositeStoreFixture) EnqueueOperation(_ context.Context, operation domain.Operation) (domain.Operation, bool, error) {
	f.rolloutSubmits++
	return f.operation(operation), f.rolloutSubmits == 1, nil
}
func (f *compositeStoreFixture) ActiveOperationForResource(context.Context, string, string, string) (domain.Operation, error) {
	if f.activeOperation == nil {
		return domain.Operation{}, domain.ErrNotFound
	}
	return *f.activeOperation, nil
}
func (f *compositeStoreFixture) RequestOperationCancel(_ context.Context, id string) error {
	f.cancelledOps = append(f.cancelledOps, id)
	return nil
}
func (f *compositeStoreFixture) operation(operation domain.Operation) domain.Operation {
	if f.operations == nil {
		f.operations = map[string]domain.Operation{}
	}
	if existing, ok := f.operations[operation.IdempotencyKey]; ok {
		return existing
	}
	operation.ID, operation.Status = operation.IdempotencyKey, "pending"
	f.operations[operation.IdempotencyKey] = operation
	return operation
}
func (f *compositeStoreFixture) ResolveForTenant(context.Context, string, string) (domain.ResolvedDeployment, error) {
	if f.resolved.Deployment.ID == "" {
		return domain.ResolvedDeployment{}, domain.ErrNotFound
	}
	return f.resolved, nil
}
func (f *compositeStoreFixture) BenchmarksForDeployment(context.Context, string, string, int) ([]domain.BenchmarkResult, error) {
	return f.benchmarks, nil
}
func (f *compositeStoreFixture) QualityEvidenceForDeployment(context.Context, string, string, int) ([]domain.QualityEvidence, error) {
	return f.quality, nil
}
func (f *compositeStoreFixture) ReleaseGuardEvaluations(context.Context, string, string, int) ([]domain.ReleaseGuardEvaluation, error) {
	if f.guard.ID == "" {
		return nil, nil
	}
	return []domain.ReleaseGuardEvaluation{f.guard}, nil
}
func (f *compositeStoreFixture) EvaluateReleaseGuard(context.Context, string, string, time.Duration) (domain.ReleaseGuardEvaluation, error) {
	if f.guard.ID == "" {
		return domain.ReleaseGuardEvaluation{}, errors.New("guard unavailable")
	}
	return f.guard, nil
}

type costAuthorityFixture struct{ quote CostQuote }

func (f costAuthorityFixture) Quote(context.Context, string, optimizer.DeploymentDraft, time.Time) (CostQuote, error) {
	return f.quote, nil
}

type benchmarkFixture struct {
	row   domain.BenchmarkResult
	calls int
}

func (f *benchmarkFixture) Run(context.Context, domain.OptimizationCampaign, domain.OptimizationCandidateRun, performanceprofile.Profile) (domain.BenchmarkResult, error) {
	f.calls++
	return f.row, nil
}

func TestCompositeDriverRequiresCostAuthorityBeforeAnyMutation(t *testing.T) {
	now := time.Now().UTC()
	store, candidate := compositeFixture(t, IntentNewEndpoint, now)
	driver := CompositeDriver{Store: store, Now: func() time.Time { return now }}
	_, err := driver.Provision(t.Context(), candidate.ID, candidate, Budget{MaxCostUSD: 10, ExpiresAt: now.Add(time.Hour)})
	var failure operations.Failure
	if !errors.As(err, &failure) || failure.Code != "optimization_cost_authority_unavailable" || store.cloudSubmits != 0 {
		t.Fatalf("missing cost authority reached mutation: err=%v submits=%d", err, store.cloudSubmits)
	}
}

func TestAuthorizeCostAcceptsQuoteObservedDuringLiveRefresh(t *testing.T) {
	now := time.Now().UTC()
	costs := costAuthorityFixture{quote: CostQuote{
		HourlyUSD:  2.18,
		Source:     "provider-native-live-price",
		ObservedAt: now.Add(5 * time.Second),
		ValidUntil: now.Add(2 * time.Minute),
	}}
	err := AuthorizeCost(t.Context(), costs, "tenant-1", optimizer.DeploymentDraft{}, Budget{MaxCostUSD: 2.20, ExpiresAt: now.Add(time.Hour)}, now)
	if err != nil {
		t.Fatalf("fresh quote observed after request start was rejected: %v", err)
	}
}

func TestAuthorizeCostRejectsMateriallyFutureDatedQuote(t *testing.T) {
	now := time.Now().UTC()
	costs := costAuthorityFixture{quote: CostQuote{
		HourlyUSD:  2.18,
		Source:     "future-price",
		ObservedAt: now.Add(maximumCostQuoteObservationDelay + time.Second),
		ValidUntil: now.Add(2 * time.Hour),
	}}
	err := AuthorizeCost(t.Context(), costs, "tenant-1", optimizer.DeploymentDraft{}, Budget{MaxCostUSD: 3, ExpiresAt: now.Add(time.Hour)}, now)
	var failure operations.Failure
	if !errors.As(err, &failure) || failure.Code != "optimization_cost_quote_invalid" {
		t.Fatalf("materially future quote was accepted: %v", err)
	}
}

func TestAuthorizeCostRetriesTransientMissingProviderOffer(t *testing.T) {
	err := AuthorizeCost(t.Context(), &recordingCostAuthority{err: pricing.ErrUnavailable}, "tenant-1", optimizer.DeploymentDraft{}, Budget{MaxCostUSD: 3, ExpiresAt: time.Now().Add(time.Hour)}, time.Now())
	var failure operations.Failure
	if !errors.As(err, &failure) || !failure.Retryable || failure.Code != "optimization_cost_quote_unavailable" {
		t.Fatalf("transient missing offer was not retryable: %#v", err)
	}
}

func TestCompositeDriverAdoptsNewEndpointChildAfterLostResponse(t *testing.T) {
	now := time.Now().UTC()
	store, candidate := compositeFixture(t, IntentNewEndpoint, now)
	driver := CompositeDriver{Store: store, Costs: freshCost(now), Now: func() time.Time { return now }}
	_, err := driver.Provision(t.Context(), candidate.ID, candidate, Budget{MaxCostUSD: 5, ExpiresAt: now.Add(time.Hour)})
	assertRetryableCode(t, err, "optimization_child_pending")
	key := childKey(candidate.ID, "provision")
	completed := store.operations[key]
	completed.Status, completed.ResultJSON = "succeeded", `{"ready":true}`
	store.operations[key] = completed
	name := candidateDeploymentName("qwen-interactive", candidate.ID)
	store.resolved = domain.ResolvedDeployment{Deployment: domain.Deployment{ID: "deployment-1", Name: name, ActiveRevisionID: "revision-1"}}
	result, err := driver.Provision(t.Context(), candidate.ID, candidate, Budget{MaxCostUSD: 5, ExpiresAt: now.Add(time.Hour)})
	if err != nil || result.DeploymentName != name || result.RevisionID != "revision-1" || store.cloudSubmits != 2 {
		t.Fatalf("lost response was not adopted: result=%+v err=%v submits=%d", result, err, store.cloudSubmits)
	}
}

func TestCompositeDriverEvolutionUsesDurableCreateThenProvision(t *testing.T) {
	now := time.Now().UTC()
	store, candidate := compositeFixture(t, IntentEvolveEndpoint, now)
	driver := CompositeDriver{Store: store, Costs: freshCost(now), Now: func() time.Time { return now }}
	_, err := driver.Provision(t.Context(), candidate.ID, candidate, Budget{MaxCostUSD: 5, ExpiresAt: now.Add(time.Hour)})
	assertRetryableCode(t, err, "optimization_child_pending")
	createKey := childKey(candidate.ID, "create-revision")
	create := store.operations[createKey]
	create.Status, create.ResultJSON = "succeeded", `{"candidate_id":"revision-candidate"}`
	store.operations[createKey] = create
	_, err = driver.Provision(t.Context(), candidate.ID, candidate, Budget{MaxCostUSD: 5, ExpiresAt: now.Add(time.Hour)})
	assertRetryableCode(t, err, "optimization_child_pending")
	provisionKey := childKey(candidate.ID, "provision")
	provision := store.operations[provisionKey]
	provision.Status = "succeeded"
	store.operations[provisionKey] = provision
	result, err := driver.Provision(t.Context(), candidate.ID, candidate, Budget{MaxCostUSD: 5, ExpiresAt: now.Add(time.Hour)})
	if err != nil || result.DeploymentName != "production" || result.RevisionID != "revision-candidate" {
		t.Fatalf("evolution child operations did not converge: %+v err=%v", result, err)
	}
}

func TestCompositeDriverAdoptsExactBenchmarkAndQualityEvidence(t *testing.T) {
	now := time.Now().UTC()
	store, candidate := compositeFixture(t, IntentNewEndpoint, now)
	candidate.DeploymentName, candidate.RevisionID = "candidate", "revision-1"
	// A single-run row from an earlier campaign method is never adopted.
	legacy, _ := json.Marshal(map[string]any{"profile": "interactive", "profile_version": performanceprofile.Version})
	store.benchmarks = []domain.BenchmarkResult{{ID: "benchmark-legacy", RevisionID: candidate.RevisionID, WorkloadJSON: string(legacy), CostMetadataJSON: `{"available":true}`, RequestCount: 20, CreatedAt: now.Add(time.Second)}}
	benchmark := &benchmarkFixture{row: domain.BenchmarkResult{ID: "unexpected"}}
	driver := CompositeDriver{Store: store, Benchmark: benchmark, Costs: freshCost(now), Now: func() time.Time { return now }}
	if _, err := driver.Measure(t.Context(), candidate.ID, candidate, Budget{MaxCostUSD: 5, ExpiresAt: now.Add(time.Hour)}); err == nil || benchmark.calls != 1 {
		t.Fatalf("legacy single-run evidence was adopted: err=%v calls=%d", err, benchmark.calls)
	}
	benchmark.calls = 0
	workload, _ := json.Marshal(map[string]any{"profile": "interactive", "profile_version": performanceprofile.Version, "measurement_method": MeasurementMethod})
	store.benchmarks = []domain.BenchmarkResult{{ID: "benchmark-1", RevisionID: candidate.RevisionID, WorkloadJSON: string(workload), CostMetadataJSON: `{"available":true}`, RequestCount: 20, CreatedAt: now.Add(time.Second)}}
	measured, err := driver.Measure(t.Context(), candidate.ID, candidate, Budget{MaxCostUSD: 5, ExpiresAt: now.Add(time.Hour)})
	if err != nil || measured.BenchmarkID != "benchmark-1" || benchmark.calls != 0 {
		t.Fatalf("exact persisted benchmark was not adopted: %+v err=%v calls=%d", measured, err, benchmark.calls)
	}
	store.quality = []domain.QualityEvidence{{ID: "quality-old", RevisionID: candidate.RevisionID, Passed: true, EvaluatedAt: now.Add(-time.Second)}, {ID: "quality-1", RevisionID: candidate.RevisionID, Passed: true, EvaluatedAt: now.Add(time.Second)}}
	validated, err := driver.Validate(t.Context(), candidate.ID, candidate)
	if err != nil || !validated.Passed || validated.QualityEvidenceID != "quality-1" {
		t.Fatalf("exact fresh quality evidence was not selected: %+v err=%v", validated, err)
	}
}

func TestCompositeDriverNeverGuardsNewEndpointAndPreservesGuardDecision(t *testing.T) {
	now := time.Now().UTC()
	store, candidate := compositeFixture(t, IntentNewEndpoint, now)
	candidate.DeploymentName, candidate.RevisionID = "candidate", "revision-1"
	driver := CompositeDriver{Store: store}
	if _, err := driver.Guard(t.Context(), candidate.ID, candidate); err == nil {
		t.Fatal("new endpoint campaign fabricated a Release Guard baseline")
	}
	store.campaign.Intent, store.campaign.TargetDeployment = IntentEvolveEndpoint, "production"
	candidate.DeploymentName = "production"
	store.guard = domain.ReleaseGuardEvaluation{ID: "guard-1", CandidateRevisionID: candidate.RevisionID, Decision: "REJECT", CreatedAt: now.Add(time.Second)}
	result, err := driver.Guard(t.Context(), candidate.ID, candidate)
	if err != nil || result.EvaluationID != "guard-1" || result.Decision != "REJECT" {
		t.Fatalf("guard evidence was not preserved: %+v err=%v", result, err)
	}
}

func TestGuardResultMapsPersistedReleaseGuardDecisions(t *testing.T) {
	for _, test := range []struct {
		decision string
		want     string
		waiting  bool
	}{
		{decision: "ACCEPT", want: "PASS"},
		{decision: " accept ", want: "PASS"},
		{decision: "REJECT", want: "REJECT"},
		{decision: "INCONCLUSIVE", want: "INCONCLUSIVE"},
		{decision: "WAIT", waiting: true},
		{decision: "NEW_UPSTREAM_ENUM", want: "INCONCLUSIVE"},
		{decision: "", want: "INCONCLUSIVE"},
	} {
		result, err := guardResult(domain.ReleaseGuardEvaluation{ID: "guard-1", Decision: test.decision})
		if test.waiting {
			if err == nil {
				t.Fatalf("decision %q must keep the candidate waiting for fresh evidence", test.decision)
			}
			continue
		}
		if err != nil || result.Decision != test.want || result.EvaluationID != "guard-1" {
			t.Fatalf("decision %q mapped to %+v err=%v, want %s", test.decision, result, err, test.want)
		}
	}
}

func TestCompositeDriverPassesCandidateWhenReleaseGuardAccepts(t *testing.T) {
	now := time.Now().UTC()
	store, candidate := compositeFixture(t, IntentEvolveEndpoint, now)
	store.campaign.TargetDeployment = "production"
	candidate.DeploymentName, candidate.RevisionID = "production", "revision-1"
	store.guard = domain.ReleaseGuardEvaluation{ID: "guard-accept", CandidateRevisionID: candidate.RevisionID, Decision: "ACCEPT", CreatedAt: now.Add(time.Second)}
	result, err := CompositeDriver{Store: store}.Guard(t.Context(), candidate.ID, candidate)
	if err != nil || result.EvaluationID != "guard-accept" || result.Decision != "PASS" {
		t.Fatalf("an accepting Release Guard evaluation did not pass the candidate: %+v err=%v", result, err)
	}
}

func TestCandidateProvisioningPreservesTenantComputeConnection(t *testing.T) {
	draft := optimizer.DeploymentDraft{Name: "qwen", ComputeConnectionID: "connection-1"}
	draft.Model.ID = "Qwen/Qwen3-8B"
	draft.Provider.Cloud, draft.Provider.Adapter = "runpod", "runpod-pods"
	draft.Compute.Mode, draft.Runtime.Engine = "elastic", "vllm"
	draft.Resources.GPU, draft.Resources.GPUCount = "L40S", 1
	draft.Scaling.MinReplicas, draft.Scaling.MaxReplicas = 1, 1

	request := draftCloudRequest(draft)
	spec := draftRevisionSpec(draft)
	if request.ComputeConnectionID != "connection-1" || spec.ComputeConnectionID != "connection-1" {
		t.Fatalf("tenant compute identity was lost: request=%+v spec=%+v", request, spec)
	}
}

func TestCompositeDriverCleanupFencesProvisioningChildBeforeCandidateNamePersists(t *testing.T) {
	now := time.Now().UTC()
	store, candidate := compositeFixture(t, IntentNewEndpoint, now)
	deploymentName := candidateDeploymentName("qwen-interactive", candidate.ID)
	store.resolved = domain.ResolvedDeployment{Deployment: domain.Deployment{ID: "deployment-1", Name: deploymentName}}
	active := domain.Operation{ID: "converge-1", Kind: workflows.ConvergeKind, Status: "waiting"}
	store.activeOperation = &active
	driver := CompositeDriver{Store: store}

	err := driver.Cleanup(t.Context(), candidate.ID, candidate)
	assertRetryableCode(t, err, "optimization_cleanup_child_pending")
	if len(store.cancelledOps) != 1 || store.cancelledOps[0] != active.ID || store.deleteSubmits != 0 {
		t.Fatalf("in-flight child was not fenced before deletion: cancelled=%v deletes=%d", store.cancelledOps, store.deleteSubmits)
	}

	store.activeOperation = nil
	err = driver.Cleanup(t.Context(), candidate.ID, candidate)
	assertRetryableCode(t, err, "optimization_child_pending")
	if store.deleteSubmits != 1 {
		t.Fatalf("cleanup deletion was not submitted after the child stopped: deletes=%d", store.deleteSubmits)
	}
}

func compositeFixture(t *testing.T, intent string, now time.Time) (*compositeStoreFixture, domain.OptimizationCandidateRun) {
	t.Helper()
	draft := optimizer.DeploymentDraft{APIVersion: "infercrane.dev/v1", Kind: "Deployment", Name: "qwen-interactive"}
	draft.Model.ID, draft.Model.Revision = "Qwen/Qwen3-8B", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	draft.Runtime.Engine, draft.Runtime.Version = "vllm", support.DefaultRuntimeVersion
	draft.Compute.Mode, draft.Resources.GPU = "elastic", "L40S"
	draft.Provider.Cloud, draft.Provider.Adapter, draft.Provider.Region = "aws", "aws-ec2", "eu-central-1"
	draft.Scaling.MinReplicas, draft.Scaling.MaxReplicas = 1, 1
	draft.Routing.Strategy = "round-robin"
	encodedDraft, _ := json.Marshal(draft)
	proposalCandidate := optimizer.Candidate{ID: "proposal-1", BenchmarkProfile: "interactive", Deployment: draft}
	proposalJSON, _ := json.Marshal(optimizer.Proposal{Candidates: []optimizer.Candidate{proposalCandidate}})
	campaign := domain.OptimizationCampaign{ID: "campaign-1", TenantID: "tenant", Intent: intent, TargetDeployment: "", ProposalJSON: string(proposalJSON)}
	if intent == IntentEvolveEndpoint {
		campaign.TargetDeployment = "production"
	}
	candidate := domain.OptimizationCandidateRun{ID: "candidate-12345678", TenantID: "tenant", CampaignID: campaign.ID, ProposalCandidateID: proposalCandidate.ID, DeploymentSpecJSON: string(encodedDraft), UpdatedAt: now}
	campaign.Candidates = []domain.OptimizationCandidateRun{candidate}
	return &compositeStoreFixture{campaign: campaign}, candidate
}

func freshCost(now time.Time) costAuthorityFixture {
	return costAuthorityFixture{quote: CostQuote{HourlyUSD: 1.5, Source: "provider-price-list", ObservedAt: now.Add(-time.Minute), ValidUntil: now.Add(time.Hour)}}
}

func assertRetryableCode(t *testing.T, err error, code string) {
	t.Helper()
	var failure operations.Failure
	if !errors.As(err, &failure) || !failure.Retryable || failure.Code != code {
		t.Fatalf("error=%v, want retryable %s", err, code)
	}
}

func TestCompositeDriverRefusesUnreplayableBindingBeforeProviderMutation(t *testing.T) {
	now := time.Now().UTC()
	store, candidate := compositeFixture(t, IntentNewEndpoint, now)
	var proposal optimizer.Proposal
	if err := json.Unmarshal([]byte(store.campaign.ProposalJSON), &proposal); err != nil {
		t.Fatal(err)
	}
	proposal.Input.WorkloadSource, proposal.Input.WorkloadFingerprint = optimizer.WorkloadSourceCustomerObserved, "sha256:"+strings.Repeat("e", 64)
	encoded, _ := json.Marshal(proposal)
	store.campaign.ProposalJSON = string(encoded)
	budget := Budget{MaxCostUSD: 5, ExpiresAt: now.Add(time.Hour)}
	driver := CompositeDriver{Store: store, Costs: freshCost(now), Replays: replaySourceFixture{err: domain.ErrNotFound}, Now: func() time.Time { return now }}
	_, err := driver.Provision(t.Context(), candidate.ID, candidate, budget)
	var failure operations.Failure
	if !errors.As(err, &failure) || failure.Retryable || failure.Code != "optimization_replay_unavailable" || store.cloudSubmits != 0 {
		t.Fatalf("an unreplayable campaign reached provider mutation: err=%v submits=%d", err, store.cloudSubmits)
	}
	driver.Replays = replaySourceFixture{err: errors.New("database unavailable")}
	_, err = driver.Provision(t.Context(), candidate.ID, candidate, budget)
	assertRetryableCode(t, err, "optimization_replay_lookup_failed")
	if store.cloudSubmits != 0 {
		t.Fatalf("a transient replay lookup failure reached provider mutation: submits=%d", store.cloudSubmits)
	}
}

func TestChildCompleteKeepsThePermanentChildFailureCode(t *testing.T) {
	var failure operations.Failure
	err := childComplete(domain.Operation{Status: "failed", ErrorCode: " unsupported_tuple ", Message: "engine rejected the tuple"}, "candidate deployment")
	if !errors.As(err, &failure) || failure.Retryable || failure.Code != "unsupported_tuple" {
		t.Fatalf("permanent child failure lost its code: %#v", err)
	}
	err = childComplete(domain.Operation{Status: "failed"}, "candidate deployment")
	if !errors.As(err, &failure) || failure.Retryable || failure.Code != "optimization_child_failed" {
		t.Fatalf("a child failure without a code did not use the generic code: %#v", err)
	}
	err = childComplete(domain.Operation{Status: "failed", ErrorCode: "unsupported_tuple", Retryable: true}, "candidate deployment")
	if !errors.As(err, &failure) || !failure.Retryable || failure.Code != "optimization_child_retryable" {
		t.Fatalf("a retryable child failure became permanent: %#v", err)
	}
}

func TestCandidateSetupsGetTheContextBoundTheirGPUNeeds(t *testing.T) {
	draft := optimizer.DeploymentDraft{Name: "qwen"}
	draft.Model.ID = "Qwen/Qwen3-8B"
	draft.Runtime.Engine = "vllm"
	draft.Runtime.Args = []string{"--enable-prefix-caching", "--max-num-batched-tokens", "16384"}
	draft.Resources.GPU = "L4"
	var tenants []string
	driver := CompositeDriver{FitContext: func(_ context.Context, tenant string, request *workflows.CloudRequest) {
		tenants = append(tenants, tenant)
		if request.GPU == "L4" {
			request.RuntimeArgs = append(request.RuntimeArgs, "--max-model-len", "8192")
		}
	}}
	args := driver.fittedArgs(t.Context(), "tenant-1", draft)
	if strings.Join(args, " ") != "--enable-prefix-caching --max-num-batched-tokens 16384 --max-model-len 8192" || len(tenants) != 1 || tenants[0] != "tenant-1" {
		t.Fatalf("fitted args=%v tenants=%v", args, tenants)
	}
	if len(draft.Runtime.Args) != 3 {
		t.Fatalf("fitting changed the stored proposal's arguments: %v", draft.Runtime.Args)
	}
	revision := draftRevisionSpec(draft)
	revision.RuntimeArgs = driver.fittedArgs(t.Context(), "tenant-1", draft)
	if strings.Join(revision.RuntimeArgs, " ") != strings.Join(args, " ") {
		t.Fatalf("an evolution revision must be bounded the same way: %v", revision.RuntimeArgs)
	}
	if got := (CompositeDriver{}).fittedArgs(t.Context(), "tenant-1", draft); strings.Join(got, " ") != "--enable-prefix-caching --max-num-batched-tokens 16384" {
		t.Fatalf("without a fit the proposal's arguments stay: %v", got)
	}
}
