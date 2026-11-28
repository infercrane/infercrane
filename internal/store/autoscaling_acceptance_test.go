package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/autoscale"
	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/integration"
	"github.com/infercrane/infercrane/internal/operations"
	"github.com/infercrane/infercrane/internal/provision"
	"github.com/infercrane/infercrane/internal/router"
	"github.com/infercrane/infercrane/internal/workercredential"
	"github.com/infercrane/infercrane/internal/workflows"
)

type acceptanceSignals struct{ waiting, running float64 }

func (s *acceptanceSignals) Signals(context.Context, string) (autoscale.Signals, error) {
	return autoscale.Signals{Waiting: s.waiting, Running: s.running}, nil
}

type acceptanceProvider struct{ existing map[string]bool }

func (p *acceptanceProvider) Handle(key string) provision.ProviderHandle {
	return provision.ProviderHandle{ExternalKey: key, ResourceID: "resource-" + key}
}
func (p *acceptanceProvider) EnsureReplica(_ context.Context, spec provision.ReplicaSpec) (provision.ProviderHandle, error) {
	p.existing[spec.ExternalKey] = true
	return provision.ProviderHandle{ExternalKey: spec.ExternalKey, ResourceID: "resource-" + spec.ExternalKey, RequestID: "request-" + spec.ExternalKey}, nil
}
func (p *acceptanceProvider) ObserveReplica(_ context.Context, handle provision.ProviderHandle, _ int) (provision.Observation, error) {
	if !p.existing[handle.ExternalKey] {
		return provision.Observation{}, nil
	}
	return provision.Observation{Exists: true, State: "ready", Endpoint: "http://runtime.invalid/" + handle.ExternalKey, Details: `{}`}, nil
}
func (p *acceptanceProvider) DeleteReplica(_ context.Context, handle provision.ProviderHandle) error {
	delete(p.existing, handle.ExternalKey)
	return nil
}

type acceptanceRuntime struct{}

func (acceptanceRuntime) Inspect(context.Context, string) (bool, map[string]struct{}) {
	return true, map[string]struct{}{"Qwen/Qwen3-8B": {}}
}

type acceptanceArtifactResolver struct{}

func (acceptanceArtifactResolver) Resolve(context.Context, string, string) (domain.ModelArtifact, error) {
	return domain.ModelArtifact{Source: "huggingface", Repository: "Qwen/Qwen3-8B", RequestedRevision: "main", ImmutableRevision: "0123456789abcdef0123456789abcdef01234567", ModelIdentity: "Qwen/Qwen3-8B@0123456789abcdef0123456789abcdef01234567", CacheState: "unknown", RuntimeCompatibilityJSON: `{}`}, nil
}

type acceptanceServerlessProvider struct {
	endpoints map[string]provision.ServerlessEndpoint
}

func (p *acceptanceServerlessProvider) EnsureEndpoint(_ context.Context, spec provision.ServerlessEndpointSpec) (provision.ServerlessEndpoint, error) {
	for _, endpoint := range p.endpoints {
		if endpoint.Name == spec.ExternalKey {
			return endpoint, nil
		}
	}
	endpoint := provision.ServerlessEndpoint{ID: "endpoint-1", Name: spec.ExternalKey, TemplateID: "template-qwen", GPUPools: []string{"ADA_48_PRO"}, WorkersMin: 0, WorkersMax: spec.WorkersMax}
	p.endpoints[endpoint.ID] = endpoint
	return endpoint, nil
}
func (p *acceptanceServerlessProvider) ListEndpoints(context.Context) ([]provision.ServerlessEndpoint, error) {
	out := make([]provision.ServerlessEndpoint, 0, len(p.endpoints))
	for _, endpoint := range p.endpoints {
		out = append(out, endpoint)
	}
	return out, nil
}
func (p *acceptanceServerlessProvider) DeleteEndpoint(_ context.Context, id string) error {
	delete(p.endpoints, id)
	return nil
}
func (*acceptanceServerlessProvider) EndpointURL(id string) string {
	return "https://api.runpod.invalid/v2/" + id + "/openai"
}

func TestDurableAutoscalingAcceptanceOneToTwoToOne(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	name := "autoscale-acceptance"
	requestJSON := fmt.Sprintf(`{"name":%q,"model":"Qwen/Qwen3-8B","cloud":"runpod","gpu":"L40S","tenant_id":"global","min_replicas":1,"max_replicas":2}`, name)
	deployment, _, _, err := s.SubmitCloudDeployment(ctx,
		domain.Deployment{Name: name, Model: "Qwen/Qwen3-8B", MinReplicas: 1, MaxReplicas: 2, AutoscalingEnabled: true},
		domain.Operation{Kind: workflows.ConvergeKind, IdempotencyKey: "initial", RequestJSON: requestJSON},
	)
	if err != nil {
		t.Fatal(err)
	}
	provider := &acceptanceProvider{existing: map[string]bool{}}
	handlers := workflows.QualifiedCloudHandlers(s, provider, acceptanceRuntime{}, acceptanceArtifactResolver{})
	worker := operations.Worker{Repository: s, Handlers: handlers, Owner: "acceptance-worker", Lease: time.Second, BaseBackoff: time.Millisecond, MaxBackoff: time.Millisecond, Jitter: func(d time.Duration) time.Duration { return d }}
	if worked, workerErr := worker.Once(ctx); workerErr != nil || !worked {
		t.Fatalf("initial converge worked=%t err=%v", worked, workerErr)
	}
	assertReplicaCount(t, s, deployment.ID, 1)
	if err = s.SetDeploymentState(ctx, deployment.ID, "healthy"); err != nil {
		t.Fatal(err)
	}
	if err = s.SetScalingPolicy(ctx, deployment.ID, autoscale.Policy{Enabled: true, MinReplicas: 1, MaxReplicas: 2, QueueThreshold: 1, LowLoadThreshold: 0, ScaleUpIntervals: 1, ScaleDownIntervals: 1}); err != nil {
		t.Fatal(err)
	}
	signals := &acceptanceSignals{waiting: 2}
	controller := autoscale.Controller{Repository: s, Signals: signals, Fleet: s, Now: func() time.Time { return time.Unix(100, 0) }}
	if err = controller.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if worked, workerErr := worker.Once(ctx); workerErr != nil || !worked {
		t.Fatalf("scale up worked=%t err=%v", worked, workerErr)
	}
	assertReplicaCount(t, s, deployment.ID, 2)

	if err = s.SetDeploymentState(ctx, deployment.ID, "healthy"); err != nil {
		t.Fatal(err)
	}
	signals.waiting = 0
	controller.Now = func() time.Time { return time.Unix(200, 0) }
	if err = controller.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if worked, workerErr := worker.Once(ctx); workerErr != nil || !worked {
		t.Fatalf("drain pass worked=%t err=%v", worked, workerErr)
	}
	if !provider.existing[deployment.ID+"-r1"] {
		t.Fatal("provider resource was deleted before router withdrawal was proven")
	}
	resolved, err := s.Resolve(ctx, name)
	if err != nil || len(resolved.Targets) != 1 {
		t.Fatalf("reduced target set=%#v err=%v", resolved.Targets, err)
	}
	hash := router.WorkerSetHash("round-robin", []string{resolved.Targets[0].URL})
	if _, err = s.RecordGeneration(ctx, domain.RouterGeneration{DeploymentID: deployment.ID, OwnerID: "acceptance-router", Generation: 1, Strategy: "round-robin", WorkerSetHash: hash, InternalEndpoint: "http://router.invalid"}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.ExecContext(ctx, `UPDATE operations SET next_attempt_at=NOW() WHERE kind=$1 AND status='waiting'`, workflows.ScaleKind); err != nil {
		t.Fatal(err)
	}
	if worked, workerErr := worker.Once(ctx); workerErr != nil || !worked {
		t.Fatalf("scale down worked=%t err=%v", worked, workerErr)
	}
	assertReplicaCount(t, s, deployment.ID, 1)
	if provider.existing[deployment.ID+"-r1"] {
		t.Fatal("drained provider resource still exists")
	}
	decisions, err := s.ScalingDecisionsForTenant(ctx, "global", name, 10)
	if err != nil || len(decisions) < 2 || decisions[0].Action != "scale_down" {
		t.Fatalf("decisions=%#v err=%v", decisions, err)
	}
}

// scopedAcceptanceProvider records, as the RunPod adapter does, that its
// workers were started with a tenant-and-deployment-scoped credential.
type scopedAcceptanceProvider struct{ *acceptanceProvider }

func (p scopedAcceptanceProvider) ObserveReplica(ctx context.Context, handle provision.ProviderHandle, port int) (provision.Observation, error) {
	observation, err := p.acceptanceProvider.ObserveReplica(ctx, handle, port)
	if observation.Exists {
		observation.Details = `{"worker_credential_version":"` + workercredential.Version + `"}`
	}
	return observation, err
}

// The engine scrape asks which credential each routed worker was started
// with, so the store must hand it the worker's workspace, compute connection
// and recorded credential version together with its address.
func TestAutoscalingTargetsCarryWhatDecidesEachWorkersCredential(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	name := "autoscale-credential"
	requestJSON := fmt.Sprintf(`{"name":%q,"model":"Qwen/Qwen3-8B","cloud":"runpod","gpu":"L40S","tenant_id":"global","min_replicas":1,"max_replicas":1}`, name)
	deployment, _, _, err := s.SubmitCloudDeployment(ctx,
		domain.Deployment{Name: name, Model: "Qwen/Qwen3-8B", MinReplicas: 1, MaxReplicas: 1},
		domain.Operation{Kind: workflows.ConvergeKind, IdempotencyKey: "initial", RequestJSON: requestJSON},
	)
	if err != nil {
		t.Fatal(err)
	}
	provider := scopedAcceptanceProvider{&acceptanceProvider{existing: map[string]bool{}}}
	handlers := workflows.QualifiedCloudHandlers(s, provider, acceptanceRuntime{}, acceptanceArtifactResolver{})
	worker := operations.Worker{Repository: s, Handlers: handlers, Owner: "acceptance-worker", Lease: time.Second, BaseBackoff: time.Millisecond, MaxBackoff: time.Millisecond, Jitter: func(d time.Duration) time.Duration { return d }}
	if worked, workerErr := worker.Once(ctx); workerErr != nil || !worked {
		t.Fatalf("initial converge worked=%t err=%v", worked, workerErr)
	}
	assertReplicaCount(t, s, deployment.ID, 1)
	// Only workers the reconciler found healthy are scraped.
	if starting, startingErr := s.AutoscalingTargets(ctx, deployment.ID); startingErr != nil || len(starting) != 0 {
		t.Fatalf("a worker that is not yet healthy was listed: %#v err=%v", starting, startingErr)
	}
	resolved, err := s.Resolve(ctx, name)
	if err != nil || len(resolved.Targets) != 1 {
		t.Fatalf("routed targets=%#v err=%v", resolved.Targets, err)
	}
	if err = s.SetTargetHealth(ctx, resolved.Targets[0].ID, "healthy"); err != nil {
		t.Fatal(err)
	}

	targets, err := s.AutoscalingTargets(ctx, deployment.ID)
	if err != nil || len(targets) != 1 {
		t.Fatalf("targets=%#v err=%v", targets, err)
	}
	target := targets[0]
	if !strings.HasPrefix(target.URL, "http://runtime.invalid/") || target.TenantID != "global" || target.ComputeConnectionID != "" || workercredential.VersionOf(target.ProviderDetails) != workercredential.Version {
		t.Fatalf("target=%#v", target)
	}
	source := workercredential.Source{Master: "worker-credential-master-0123456789ab", Shared: "control-plane-api-key"}
	if got, want := source.Credential(target.TenantID, deployment.ID, target.ComputeConnectionID, target.ProviderDetails), workercredential.Derive(source.Master, "global", deployment.ID); got != want || got == source.Shared {
		t.Fatalf("scrape credential=%q, want the worker's own %q", got, want)
	}
	if other, otherErr := s.AutoscalingTargets(ctx, "no-such-deployment"); otherErr != nil || len(other) != 0 {
		t.Fatalf("targets of another deployment=%#v err=%v", other, otherErr)
	}
}

func TestGuardedRolloutAcceptanceResumesAfterCutoverRestart(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	name := "rollout-acceptance"
	requestJSON := fmt.Sprintf(`{"name":%q,"model":"Qwen/Qwen3-8B","cloud":"runpod","gpu":"L40S","tenant_id":"global","min_replicas":1,"max_replicas":1}`, name)
	deployment, _, _, err := s.SubmitCloudDeployment(ctx, domain.Deployment{Name: name, Model: "Qwen/Qwen3-8B", MinReplicas: 1, MaxReplicas: 1}, domain.Operation{Kind: workflows.ConvergeKind, IdempotencyKey: "rollout-initial", RequestJSON: requestJSON})
	if err != nil {
		t.Fatal(err)
	}
	provider := &acceptanceProvider{existing: map[string]bool{}}
	handlers := workflows.RolloutHandlers(s)
	for kind, handler := range workflows.ReleaseGuardHandlers(s, false) {
		handlers[kind] = handler
	}
	for kind, handler := range workflows.QualifiedCloudHandlers(s, provider, acceptanceRuntime{}, acceptanceArtifactResolver{}) {
		handlers[kind] = handler
	}
	worker := operations.Worker{Repository: s, Handlers: handlers, Owner: "rollout-worker-before-restart", Lease: time.Second, BaseBackoff: time.Millisecond, MaxBackoff: time.Millisecond, Jitter: func(d time.Duration) time.Duration { return d }}
	if worked, workerErr := worker.Once(ctx); workerErr != nil || !worked {
		t.Fatalf("initial converge worked=%t err=%v", worked, workerErr)
	}
	resolved, err := s.Resolve(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	activeRevisionID := resolved.Deployment.ActiveRevisionID
	candidate, err := s.CreateCandidateRevision(ctx, "global", name, `{"model":"Qwen/Qwen3-8B","runtime":"vllm","routing_strategy":"round-robin","min_replicas":1,"max_replicas":1,"compute_mode":"elastic","cloud":"runpod","gpu":"H100"}`)
	if err != nil {
		t.Fatal(err)
	}
	provisionRequest := workflows.RolloutRequest{Name: name, CandidateID: candidate.ID, TenantID: "global", Actor: "acceptance"}
	provisionJSON, _ := json.Marshal(provisionRequest)
	if _, _, err = s.EnqueueOperation(ctx, domain.Operation{TenantID: "global", Kind: workflows.RolloutProvisionKind, ResourceType: "deployment", ResourceName: name, IdempotencyKey: "rollout-provision", RequestJSON: string(provisionJSON), MaxAttempts: 120}); err != nil {
		t.Fatal(err)
	}
	if worked, workerErr := worker.Once(ctx); workerErr != nil || !worked {
		t.Fatalf("candidate provision worked=%t err=%v", worked, workerErr)
	}
	if _, err = s.SetReleaseGuardPolicy(ctx, "global", name, domain.ReleaseGuardPolicy{Enabled: true, MinimumRequests: 1, MaxTTFTRegressionPercent: 15, MaxLatencyRegressionPercent: 15, MaxErrorRateIncrease: .01, MaxOutputThroughputDropPercent: 20}); err != nil {
		t.Fatal(err)
	}
	activeTTFT, candidateTTFT := 100.0, 105.0
	for _, record := range []domain.InferenceRecord{
		{RequestID: "rollout-active-request", DeploymentID: deployment.ID, RevisionID: activeRevisionID, OperationName: "chat", StartedAt: time.Now(), StatusCode: 200, LatencyMS: 200, TTFTMS: &activeTTFT},
		{RequestID: "rollout-candidate-request", DeploymentID: deployment.ID, RevisionID: candidate.ID, OperationName: "chat", StartedAt: time.Now(), StatusCode: 200, LatencyMS: 205, TTFTMS: &candidateTTFT},
	} {
		if err = s.RecordRequest(ctx, record); err != nil {
			t.Fatal(err)
		}
	}
	evaluation, err := s.EvaluateReleaseGuard(ctx, "global", name, 5*time.Minute)
	if err != nil || evaluation.Decision != "ACCEPT" {
		t.Fatalf("evaluation=%+v err=%v", evaluation, err)
	}
	promoteJSON, _ := json.Marshal(workflows.RolloutRequest{Name: name, CandidateID: candidate.ID, TenantID: "global", Actor: "acceptance"})
	promote, _, err := s.EnqueueOperation(ctx, domain.Operation{TenantID: "global", Kind: workflows.RolloutPromoteKind, ResourceType: "deployment", ResourceName: name, IdempotencyKey: "rollout-promote", RequestJSON: string(promoteJSON), MaxAttempts: 120})
	if err != nil {
		t.Fatal(err)
	}
	if worked, workerErr := worker.Once(ctx); workerErr != nil || !worked {
		t.Fatalf("cutover pass worked=%t err=%v", worked, workerErr)
	}
	current, err := s.Operation(ctx, promote.ID)
	if err != nil || current.Status != "waiting" || current.ErrorCode != "router_cutover_pending" {
		t.Fatalf("promotion operation=%+v err=%v", current, err)
	}
	if !provider.existing[deployment.ID+"-r0"] {
		t.Fatal("old provider resource was deleted before candidate router generation")
	}
	resolved, err = s.Resolve(ctx, name)
	if err != nil || resolved.Deployment.ActiveRevisionID != candidate.ID || len(resolved.Targets) != 1 {
		t.Fatalf("cutover desired state=%+v err=%v", resolved, err)
	}
	hash := router.WorkerSetHash("round-robin", []string{resolved.Targets[0].URL})
	if _, err = s.RecordGeneration(ctx, domain.RouterGeneration{DeploymentID: deployment.ID, OwnerID: "rollout-router", Generation: 1, Strategy: "round-robin", WorkerSetHash: hash, InternalEndpoint: "http://candidate-router.invalid"}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.ExecContext(ctx, `UPDATE operations SET next_attempt_at=NOW() WHERE id=$1`, promote.ID); err != nil {
		t.Fatal(err)
	}
	restartedWorker := operations.Worker{Repository: s, Handlers: handlers, Owner: "rollout-worker-after-restart", Lease: time.Second, BaseBackoff: time.Millisecond, MaxBackoff: time.Millisecond, Jitter: func(d time.Duration) time.Duration { return d }}
	if worked, workerErr := restartedWorker.Once(ctx); workerErr != nil || !worked {
		t.Fatalf("post-restart drain worked=%t err=%v", worked, workerErr)
	}
	current, err = s.Operation(ctx, promote.ID)
	if err != nil || current.Status != "succeeded" {
		t.Fatalf("completed promotion=%+v err=%v", current, err)
	}
	if provider.existing[deployment.ID+"-r0"] || !provider.existing[deployment.ID+"-"+candidate.ID+"-r0"] {
		t.Fatalf("provider resources=%#v", provider.existing)
	}
	assertReplicaCount(t, s, deployment.ID, 1)
}

func TestBadCandidateAcceptanceRejectsRevisionAndDeletesCapacity(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	name := "bad-rollout-acceptance"
	requestJSON := fmt.Sprintf(`{"name":%q,"model":"Qwen/Qwen3-8B","cloud":"runpod","gpu":"L40S","tenant_id":"global","min_replicas":1,"max_replicas":1}`, name)
	deployment, _, _, err := s.SubmitCloudDeployment(ctx, domain.Deployment{Name: name, Model: "Qwen/Qwen3-8B", MinReplicas: 1, MaxReplicas: 1}, domain.Operation{Kind: workflows.ConvergeKind, IdempotencyKey: "bad-rollout-initial", RequestJSON: requestJSON})
	if err != nil {
		t.Fatal(err)
	}
	provider := &acceptanceProvider{existing: map[string]bool{}}
	handlers := workflows.QualifiedCloudHandlers(s, provider, acceptanceRuntime{}, acceptanceArtifactResolver{})
	worker := operations.Worker{Repository: s, Handlers: handlers, Owner: "bad-rollout-worker", Lease: time.Second, BaseBackoff: time.Millisecond, MaxBackoff: time.Millisecond, Jitter: func(d time.Duration) time.Duration { return d }}
	if worked, workerErr := worker.Once(ctx); workerErr != nil || !worked {
		t.Fatalf("initial converge worked=%t err=%v", worked, workerErr)
	}
	resolved, err := s.Resolve(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	activeRevisionID := resolved.Deployment.ActiveRevisionID
	candidate, err := s.CreateCandidateRevision(ctx, "global", name, `{"model":"Bad/Model","runtime":"vllm","routing_strategy":"round-robin","min_replicas":1,"max_replicas":1,"compute_mode":"elastic","cloud":"runpod","gpu":"H100"}`)
	if err != nil {
		t.Fatal(err)
	}
	request, _ := json.Marshal(workflows.RolloutRequest{Name: name, CandidateID: candidate.ID, TenantID: "global", Actor: "acceptance"})
	operation, _, err := s.EnqueueOperation(ctx, domain.Operation{TenantID: "global", Kind: workflows.RolloutProvisionKind, ResourceType: "deployment", ResourceName: name, IdempotencyKey: "bad-rollout-provision", RequestJSON: string(request), MaxAttempts: 120})
	if err != nil {
		t.Fatal(err)
	}
	if worked, workerErr := worker.Once(ctx); workerErr != nil || !worked {
		t.Fatalf("candidate validation worked=%t err=%v", worked, workerErr)
	}
	current, err := s.Operation(ctx, operation.ID)
	if err != nil || current.Status != "failed" || current.ErrorCode != "runtime_model_mismatch" {
		t.Fatalf("operation=%+v err=%v", current, err)
	}
	revision, err := s.Revision(ctx, "global", name, candidate.ID)
	if err != nil || revision.Status != "rejected" || revision.Reason == "" {
		t.Fatalf("revision=%+v err=%v", revision, err)
	}
	resolved, err = s.Resolve(ctx, name)
	if err != nil || resolved.Deployment.ActiveRevisionID != activeRevisionID || resolved.Deployment.CandidateRevisionID != "" {
		t.Fatalf("deployment=%+v err=%v", resolved.Deployment, err)
	}
	activeKey := deployment.ID + "-r0"
	candidateKey := deployment.ID + "-" + candidate.ID + "-r0"
	if !provider.existing[activeKey] || provider.existing[candidateKey] || len(provider.existing) != 1 {
		t.Fatalf("provider resources=%#v", provider.existing)
	}
	assertReplicaCount(t, s, deployment.ID, 1)
}

func TestRunPodServerlessAcceptanceConvergesAtZeroAndDeletesEndpoint(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	name := "serverless-acceptance"
	requestJSON := fmt.Sprintf(`{"name":%q,"model":"Qwen/Qwen3-8B","compute_mode":"serverless","cloud":"runpod","gpu":"L40S","tenant_id":"global","min_replicas":0,"max_replicas":4}`, name)
	deployment, _, _, err := s.SubmitCloudDeployment(ctx, domain.Deployment{Name: name, Model: "Qwen/Qwen3-8B", MinReplicas: 0, MaxReplicas: 4}, domain.Operation{Kind: workflows.ServerlessConvergeKind, IdempotencyKey: "serverless-initial", RequestJSON: requestJSON})
	if err != nil {
		t.Fatal(err)
	}
	provider := &acceptanceServerlessProvider{endpoints: map[string]provision.ServerlessEndpoint{}}
	profile := integration.ProviderProfile{Adapter: "runpod-serverless", Cloud: "runpod", ContractVersion: integration.ProviderContractV1, AdapterVersion: "test", Modes: []integration.ComputeMode{integration.ServerlessMode}, Qualification: []integration.Qualification{{State: integration.QualificationSimulated, Environment: "hermetic"}}}
	handlers := workflows.ServerlessHandlers(s, workflows.ServerlessBackend{Name: "runpod-serverless", Cloud: "runpod", Runtime: "vllm", Profile: profile, Provider: provider}, acceptanceArtifactResolver{})
	worker := operations.Worker{Repository: s, Handlers: handlers, Owner: "serverless-worker", Lease: time.Second, BaseBackoff: time.Millisecond, MaxBackoff: time.Millisecond, Jitter: func(d time.Duration) time.Duration { return d }}
	if worked, workerErr := worker.Once(ctx); workerErr != nil || !worked {
		t.Fatalf("serverless converge worked=%t err=%v", worked, workerErr)
	}
	resolved, err := s.Resolve(ctx, name)
	if err != nil || len(resolved.Targets) != 1 || resolved.Targets[0].Provider != "runpod-serverless" || resolved.Deployment.MinReplicas != 0 || resolved.Deployment.MaxReplicas != 4 || resolved.Deployment.AutoscalingEnabled || len(provider.endpoints) != 1 {
		t.Fatalf("resolved=%+v endpoints=%#v err=%v", resolved, provider.endpoints, err)
	}
	revision, err := s.Revision(ctx, "global", name, resolved.Deployment.ActiveRevisionID)
	if err != nil || !containsJSON(revision.SpecJSON, `"compute_mode":"serverless"`) {
		t.Fatalf("revision=%+v err=%v", revision, err)
	}
	replicasBeforeDelete, err := s.ReplicasForDeployment(ctx, "global", deployment.ID)
	if err != nil || len(replicasBeforeDelete) != 1 || replicasBeforeDelete[0].Provider != "runpod-serverless" || replicasBeforeDelete[0].ProviderResourceID != "endpoint-1" {
		t.Fatalf("replicas before delete=%+v err=%v", replicasBeforeDelete, err)
	}
	deleteRequest, _ := json.Marshal(workflows.DeleteRequest{DeploymentID: deployment.ID, Name: name, TenantID: "global"})
	deleteOperation, _, err := s.SubmitDeploymentDelete(ctx, "global", name, deployment.ID, domain.Operation{Kind: workflows.ServerlessDeleteKind, IdempotencyKey: "serverless-delete", RequestJSON: string(deleteRequest)})
	if err != nil {
		t.Fatal(err)
	}
	if worked, workerErr := worker.Once(ctx); workerErr != nil || !worked {
		t.Fatalf("serverless delete worked=%t err=%v", worked, workerErr)
	}
	if len(provider.endpoints) != 0 {
		current, operationErr := s.Operation(ctx, deleteOperation.ID)
		t.Fatalf("leaked endpoints=%#v delete_operation=%+v operation_err=%v", provider.endpoints, current, operationErr)
	}
	var desired, observed string
	var replicas, targets int
	if err = s.db.QueryRowContext(ctx, `SELECT desired_state,observed_state FROM deployments WHERE id=$1`, deployment.ID).Scan(&desired, &observed); err != nil {
		t.Fatal(err)
	}
	if err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM replicas WHERE deployment_id=$1 AND lifecycle_state!='deleted'`, deployment.ID).Scan(&replicas); err != nil {
		t.Fatal(err)
	}
	if err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM targets WHERE provider_resource_id='endpoint-1'`).Scan(&targets); err != nil {
		t.Fatal(err)
	}
	if desired != "deleted" || observed != "deleted" || replicas != 0 || targets != 0 {
		t.Fatalf("deployment=%s/%s replicas=%d targets=%d", desired, observed, replicas, targets)
	}
}

func containsJSON(value, fragment string) bool {
	var compact map[string]any
	if json.Unmarshal([]byte(value), &compact) != nil {
		return false
	}
	encoded, _ := json.Marshal(compact)
	return strings.Contains(string(encoded), fragment)
}

func assertReplicaCount(t *testing.T, s *Store, deploymentID string, want int) {
	t.Helper()
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM replicas WHERE deployment_id=$1 AND lifecycle_state!='deleted'`, deploymentID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != want {
		t.Fatalf("replica count=%d want=%d", count, want)
	}
}
