package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/integration"
	"github.com/infercrane/infercrane/internal/operations"
	"github.com/infercrane/infercrane/internal/provision"
	"github.com/infercrane/infercrane/internal/servingcontract"
	"github.com/infercrane/infercrane/internal/support"
)

type fakeCloudStore struct {
	deployment     domain.Deployment
	replica        domain.Replica
	replicas       map[string]domain.Replica
	checkpoints    []string
	target         domain.Target
	targetNames    []string
	deleted        bool
	revision       domain.DeploymentRevision
	applied        bool
	rejectedReason string
	capacity       domain.CapacityEvidence
	appliedRuntime string
	published      domain.ResolvedEndpoint
	publishCalls   int
	publishErr     error
	released       []string
}

func (f *fakeCloudStore) RecordCapacityEvidence(_ context.Context, row domain.CapacityEvidence) (domain.CapacityEvidence, error) {
	f.capacity = row
	return row, nil
}

func testElasticProfile(adapter, cloud string) integration.ProviderProfile {
	return integration.ProviderProfile{Adapter: adapter, Cloud: cloud, ContractVersion: integration.ProviderContractV1, AdapterVersion: "test", Modes: []integration.ComputeMode{integration.ElasticMode}, Qualification: []integration.Qualification{{State: integration.QualificationSimulated, Environment: "hermetic"}}}
}

func testRuntimeBackends(t *testing.T, inspector integration.RuntimeInspector) integration.RuntimeBackends {
	t.Helper()
	backends, err := integration.NewRuntimeBackends(integration.RuntimeBackend{
		Profile:   integration.RuntimeProfile{Runtime: "vllm", ContractVersion: integration.RuntimeContractV1, AdapterVersion: "test", Protocol: "openai", Qualification: []integration.Qualification{{State: integration.QualificationSimulated, Environment: "hermetic"}}},
		Inspector: inspector,
	})
	if err != nil {
		t.Fatal(err)
	}
	return backends
}

func (f *fakeCloudStore) ResolveForTenant(context.Context, string, string) (domain.ResolvedDeployment, error) {
	return domain.ResolvedDeployment{Deployment: f.deployment}, nil
}
func (f *fakeCloudStore) EnsureReplicaIntent(_ context.Context, replica domain.Replica) (domain.Replica, bool, error) {
	if f.replicas == nil {
		f.replicas = map[string]domain.Replica{}
		if f.replica.ID != "" {
			f.replicas[f.replica.ID] = f.replica
		}
	}
	for _, existing := range f.replicas {
		if existing.ExternalKey == replica.ExternalKey {
			f.replica = existing
			return existing, false, nil
		}
	}
	replica.ID, replica.LifecycleState = fmt.Sprintf("replica-%d", len(f.replicas)+1), "pending"
	f.replicas[replica.ID] = replica
	f.replica = replica
	return replica, true, nil
}
func (f *fakeCloudStore) ReplicasForDeployment(context.Context, string, string) ([]domain.Replica, error) {
	if len(f.replicas) > 0 {
		out := make([]domain.Replica, 0, len(f.replicas))
		for _, replica := range f.replicas {
			out = append(out, replica)
		}
		return out, nil
	}
	if f.replica.ID != "" {
		return []domain.Replica{f.replica}, nil
	}
	return nil, nil
}
func (f *fakeCloudStore) SetReplicaProviderIdentity(_ context.Context, id, requestID, resourceID string) error {
	if f.replica.ProviderResourceID != "" && f.replica.ProviderResourceID != resourceID {
		return domain.ErrConflict
	}
	if requestID != "" {
		f.replica.ProviderRequestID = requestID
	}
	f.replica.ProviderResourceID = resourceID
	if f.replicas != nil {
		f.replicas[id] = f.replica
	}
	return nil
}
func (f *fakeCloudStore) ObserveReplica(_ context.Context, id, lifecycle, endpoint, health, details string, observed time.Time) error {
	// The store keeps replica details in a JSONB column, and PostgreSQL
	// refuses anything else. The fake refuses it too, so a caller that passes
	// a plain sentence fails here instead of only against a real database.
	if details != "" && !json.Valid([]byte(details)) {
		return fmt.Errorf("ERROR: invalid input syntax for type json (SQLSTATE 22P02): %q", details)
	}
	if replica, ok := f.replicas[id]; ok {
		f.replica = replica
	}
	f.replica.LifecycleState, f.replica.Endpoint, f.replica.Health, f.replica.ProviderDetails = lifecycle, endpoint, health, details
	f.replica.LastObservedAt = &observed
	if f.replicas != nil {
		f.replicas[id] = f.replica
	}
	return nil
}
func (f *fakeCloudStore) MarkReplicaDeleted(_ context.Context, id string) error {
	if replica, ok := f.replicas[id]; ok {
		f.replica = replica
	}
	f.replica.LifecycleState = "deleted"
	if f.replicas != nil {
		f.replicas[id] = f.replica
	}
	return nil
}
func (f *fakeCloudStore) CheckpointClaimedOperation(_ context.Context, _, _ string, _ int64, step, _, _ string, _ int, _ string) error {
	f.checkpoints = append(f.checkpoints, step)
	return nil
}
func (f *fakeCloudStore) AddTargetForTenant(_ context.Context, _ string, target domain.Target) (domain.Target, error) {
	for i, name := range f.targetNames {
		if name == target.Name {
			target.ID = fmt.Sprintf("target-%d", i+1)
			f.target = target
			return target, nil
		}
	}
	target.ID = fmt.Sprintf("target-%d", len(f.targetNames)+1)
	f.target = target
	f.targetNames = append(f.targetNames, target.Name)
	return target, nil
}
func (f *fakeCloudStore) UpdateProvisionedTarget(_ context.Context, _, resourceID, details string) error {
	f.target.ProviderResourceID, f.target.ProviderDetails = resourceID, details
	return nil
}
func (f *fakeCloudStore) ApplyDeploymentForTenant(_ context.Context, _ string, deployment domain.Deployment, targets []string) (domain.Deployment, error) {
	if len(targets) != len(f.targetNames) {
		return domain.Deployment{}, errors.New("target was not registered")
	}
	deployment.ID = f.deployment.ID
	f.applied = true
	f.appliedRuntime = deployment.Runtime
	return deployment, nil
}
func (f *fakeCloudStore) PublishDeploymentEndpoint(_ context.Context, _, endpointName, deploymentName string) (domain.ResolvedEndpoint, error) {
	f.publishCalls++
	if f.publishErr != nil {
		return domain.ResolvedEndpoint{}, f.publishErr
	}
	if f.published.Endpoint.ID != "" && (f.published.Endpoint.Name != endpointName || len(f.published.Bindings) != 1 || f.published.Bindings[0].DeploymentID != f.deployment.ID) {
		return domain.ResolvedEndpoint{}, domain.ErrConflict
	}
	if f.published.Endpoint.ID == "" {
		f.published = domain.ResolvedEndpoint{
			Endpoint: domain.Endpoint{ID: "endpoint-1", Name: endpointName},
			Bindings: []domain.BackendBinding{{ID: "binding-1", DeploymentID: f.deployment.ID, Name: deploymentName}},
		}
	}
	return f.published, nil
}

func TestConvergeCreatesExactlyOneResourcePerMinimumReplica(t *testing.T) {
	store := &fakeCloudStore{deployment: domain.Deployment{ID: "deployment-1", Name: "qwen", Model: "Qwen/Qwen3-8B", RoutingStrategy: "round-robin", MinReplicas: 2, MaxReplicas: 4}}
	provider := &fakeReplicaProvider{observation: provision.Observation{Exists: true, State: "ready", Endpoint: "http://gpu:8000", Details: `{}`}}
	operation := domain.Operation{ID: "operation-1", LeaseOwner: "worker", LeaseGeneration: 1, RequestJSON: `{"deployment_id":"deployment-1","name":"qwen","model":"Qwen/Qwen3-8B","cloud":"runpod","gpu":"L40S","tenant_id":"global","min_replicas":2,"max_replicas":4}`}
	_, err := QualifiedCloudHandlers(store, provider, fakeInspector{ready: true})[ConvergeKind](context.Background(), operation)
	if err != nil || provider.ensureCalls != 2 || len(store.replicas) != 2 || len(store.targetNames) != 2 || store.publishCalls != 1 || store.published.Endpoint.Name != "qwen" {
		t.Fatalf("ensure_calls=%d replicas=%d targets=%v publish_calls=%d endpoint=%q err=%v", provider.ensureCalls, len(store.replicas), store.targetNames, store.publishCalls, store.published.Endpoint.Name, err)
	}
}

func TestConvergeAndScaleWithoutEndpointPublishNothing(t *testing.T) {
	store := &fakeCloudStore{deployment: domain.Deployment{ID: "deployment-1", Name: "qwen-opt-12345678", Model: "Qwen/Qwen3-8B", RoutingStrategy: "round-robin", MinReplicas: 1, MaxReplicas: 2}}
	provider := &fakeReplicaProvider{observation: provision.Observation{Exists: true, State: "ready", Endpoint: "http://gpu:8000", Details: `{}`}}
	handlers := QualifiedCloudHandlers(store, provider, fakeInspector{ready: true})
	request := `{"deployment_id":"deployment-1","name":"qwen-opt-12345678","no_endpoint":true,"model":"Qwen/Qwen3-8B","cloud":"runpod","gpu":"L40S","tenant_id":"global","min_replicas":1,"max_replicas":2}`

	result, err := handlers[ConvergeKind](context.Background(), domain.Operation{ID: "converge-1", LeaseOwner: "worker", LeaseGeneration: 1, RequestJSON: request})
	if err != nil || !store.applied || len(store.targetNames) != 1 || store.publishCalls != 0 || strings.Contains(result, "endpoint_name") {
		t.Fatalf("converge result=%s applied=%t targets=%v publish_calls=%d err=%v", result, store.applied, store.targetNames, store.publishCalls, err)
	}
	// Autoscaling copies the converge request, so a scale keeps the flag.
	scale := strings.Replace(request, `"max_replicas":2`, `"max_replicas":2,"desired_replicas":2,"previous_replicas":1`, 1)
	if _, err = handlers[ScaleKind](context.Background(), domain.Operation{ID: "scale-1", LeaseOwner: "worker", LeaseGeneration: 1, RequestJSON: scale}); err != nil || len(store.replicas) != 2 || store.publishCalls != 0 {
		t.Fatalf("scale replicas=%d publish_calls=%d err=%v", len(store.replicas), store.publishCalls, err)
	}
}

func TestConvergePreservesNonVLLMRuntimeWhenPublishingTargets(t *testing.T) {
	store := &fakeCloudStore{deployment: domain.Deployment{ID: "deployment-1", Name: "qwen", Model: "Qwen/Qwen3-8B", Runtime: "sglang", RoutingStrategy: "round-robin", MinReplicas: 1, MaxReplicas: 1}}
	provider := &fakeReplicaProvider{observation: provision.Observation{Exists: true, State: "ready", Endpoint: "http://gpu:8000", Details: `{}`}}
	providers, err := NewReplicaBackends(ReplicaBackend{Name: "fixture", Cloud: "aws", Runtime: "sglang", Profile: testElasticProfile("fixture", "aws"), Provider: provider})
	if err != nil {
		t.Fatal(err)
	}
	runtimes, err := integration.NewRuntimeBackends(integration.RuntimeBackend{
		Profile:   integration.RuntimeProfile{Runtime: "sglang", ContractVersion: integration.RuntimeContractV1, AdapterVersion: "test", Protocol: "openai", Qualification: []integration.Qualification{{State: integration.QualificationSimulated, Environment: "hermetic"}}},
		Inspector: fakeInspector{ready: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	operation := domain.Operation{ID: "operation-1", LeaseOwner: "worker", LeaseGeneration: 1, RequestJSON: `{"deployment_id":"deployment-1","name":"qwen","model":"Qwen/Qwen3-8B","cloud":"aws","region":"eu-central-1","gpu":"L40S","runtime":"sglang","tenant_id":"global","min_replicas":1,"max_replicas":1}`}

	if _, err = CloudHandlersWithBackends(store, providers, runtimes)[ConvergeKind](context.Background(), operation); err != nil {
		t.Fatalf("converge sglang deployment: %v", err)
	}
	if store.appliedRuntime != "sglang" || store.target.Runtime != "sglang" {
		t.Fatalf("applied runtime=%q target runtime=%q", store.appliedRuntime, store.target.Runtime)
	}
}

func TestConvergeServesTheImagePinnedForTheGPUPlatform(t *testing.T) {
	registry, err := integration.KubernetesCatalog()
	if err != nil {
		t.Fatal(err)
	}
	profile, err := registry.Runtime(support.DefaultRuntime)
	if err != nil {
		t.Fatal(err)
	}
	converge := func(t *testing.T, profile integration.RuntimeProfile, gpu string) (*fakeReplicaProvider, error) {
		t.Helper()
		store := &fakeCloudStore{deployment: domain.Deployment{ID: "deployment-1", Name: "qwen", Model: "Qwen/Qwen3-8B", RoutingStrategy: "round-robin", MinReplicas: 1, MaxReplicas: 1}}
		provider := &fakeReplicaProvider{observation: provision.Observation{Exists: true, State: "ready", Endpoint: "http://gpu:8000", Details: `{}`}}
		backends, err := NewReplicaBackends(ReplicaBackend{Name: "runpod-pods", Cloud: "runpod", Runtime: "vllm", Profile: testElasticProfile("runpod-pods", "runpod"), Provider: provider})
		if err != nil {
			t.Fatal(err)
		}
		runtimes, err := integration.NewRuntimeBackends(integration.RuntimeBackend{Profile: profile, Inspector: fakeInspector{ready: true}})
		if err != nil {
			t.Fatal(err)
		}
		operation := domain.Operation{ID: "operation-1", LeaseOwner: "worker", LeaseGeneration: 1, RequestJSON: `{"deployment_id":"deployment-1","name":"qwen","model":"Qwen/Qwen3-8B","cloud":"runpod","gpu":"` + gpu + `","tenant_id":"global","min_replicas":1,"max_replicas":1}`}
		_, err = CloudHandlersWithBackendsAndDrain(store, backends, runtimes, &fakeDrainTracker{current: true})[ConvergeKind](context.Background(), operation)
		return provider, err
	}
	for gpu, platform := range map[string]string{"MI300X": "rocm-gfx942", "AMD Instinct MI300X OAM": "rocm-gfx942", "MI350X": "rocm-gfx950", "L40S": "cuda"} {
		provider, err := converge(t, profile, gpu)
		want, _ := support.RuntimeWorkload("vllm", platform)
		if err != nil || provider.lastSpec.Workload.Image != want.Image || provider.lastSpec.Port != want.Port {
			t.Fatalf("%s: image=%q want %q err=%v", gpu, provider.lastSpec.Workload.Image, want.Image, err)
		}
	}
	// A runtime without an image for the GPU's platform fails permanently and
	// never starts the CUDA image on an AMD GPU.
	cudaOnly := profile
	cudaOnly.Images = profile.Images[:1]
	provider, err := converge(t, cudaOnly, "MI300X")
	var failure operations.Failure
	if !errors.As(err, &failure) || failure.Code != "runtime_platform_unsupported" || failure.Retryable || provider.ensureCalls != 0 {
		t.Fatalf("failure=%+v ensure_calls=%d err=%v", failure, provider.ensureCalls, err)
	}
}

func TestConvergeForwardsRequestIdentityWhenResourceIDIsAssignedAfterCreate(t *testing.T) {
	store := &fakeCloudStore{deployment: domain.Deployment{ID: "deployment-1", Name: "qwen", Model: "Qwen/Qwen3-8B", RoutingStrategy: "round-robin", MinReplicas: 1, MaxReplicas: 1}}
	provider := &fakeReplicaProvider{deferredID: true, observation: provision.Observation{Exists: true, State: "ready", Endpoint: "http://gpu:8000", Details: `{}`}}
	operation := domain.Operation{ID: "operation-1", LeaseOwner: "worker", LeaseGeneration: 1, RequestJSON: `{"deployment_id":"deployment-1","name":"qwen","model":"Qwen/Qwen3-8B","cloud":"runpod","gpu":"L40S","tenant_id":"global","min_replicas":1,"max_replicas":1}`}

	_, err := QualifiedCloudHandlers(store, provider, fakeInspector{ready: true})[ConvergeKind](context.Background(), operation)
	if err != nil || provider.ensureCalls != 1 || provider.requestIDSeen != "request-before-create" || store.replica.ProviderResourceID != "resource-after-create" {
		t.Fatalf("ensure_calls=%d request_id=%q replica=%#v err=%v", provider.ensureCalls, provider.requestIDSeen, store.replica, err)
	}
}

func TestConvergeDoesNotCompleteBeforeStableEndpointIsCallable(t *testing.T) {
	store := &fakeCloudStore{deployment: domain.Deployment{ID: "deployment-1", Name: "qwen", Model: "Qwen/Qwen3-8B", RoutingStrategy: "round-robin", MinReplicas: 1, MaxReplicas: 1}}
	provider := &fakeReplicaProvider{observation: provision.Observation{Exists: true, State: "ready", Endpoint: "http://gpu:8000", Details: `{}`}}
	backends, err := NewReplicaBackends(ReplicaBackend{Name: "skypilot", Cloud: "runpod", Runtime: "vllm", Profile: testElasticProfile("skypilot", "runpod"), Provider: provider})
	if err != nil {
		t.Fatal(err)
	}
	drain := &fakeDrainTracker{}
	handler := CloudHandlersWithBackendsAndDrain(store, backends, testRuntimeBackends(t, fakeInspector{ready: true}), drain)[ConvergeKind]
	operation := domain.Operation{ID: "operation-1", LeaseOwner: "worker", LeaseGeneration: 1, RequestJSON: `{"deployment_id":"deployment-1","name":"qwen","model":"Qwen/Qwen3-8B","cloud":"runpod","gpu":"L40S","tenant_id":"global","min_replicas":1,"max_replicas":1}`}

	_, err = handler(context.Background(), operation)
	var failure operations.Failure
	if !errors.As(err, &failure) || failure.Code != "router_generation_pending" || !failure.Retryable || !store.applied {
		t.Fatalf("failure=%+v applied=%t err=%v", failure, store.applied, err)
	}
	drain.current = true
	if _, err = handler(context.Background(), operation); err != nil {
		t.Fatalf("converge did not complete after route publication: %v", err)
	}
}

func TestConvergeRejectsProviderWithoutMatchingRuntimeBackend(t *testing.T) {
	store := &fakeCloudStore{deployment: domain.Deployment{ID: "deployment-1", Name: "qwen", Model: "Qwen/Qwen3-8B", MinReplicas: 1, MaxReplicas: 1}}
	provider := &fakeReplicaProvider{}
	backends, err := NewReplicaBackends(ReplicaBackend{Name: "fixture", Cloud: "runpod", Runtime: "vllm", Profile: testElasticProfile("fixture", "runpod"), Provider: provider})
	if err != nil {
		t.Fatal(err)
	}
	operation := domain.Operation{RequestJSON: `{"deployment_id":"deployment-1","name":"qwen","model":"Qwen/Qwen3-8B","cloud":"runpod","gpu":"L40S","runtime":"vllm","tenant_id":"global","min_replicas":1,"max_replicas":1}`}
	emptyRuntimeBackends, runtimeErr := integration.NewRuntimeBackends()
	if runtimeErr != nil {
		t.Fatal(runtimeErr)
	}
	_, err = CloudHandlersWithBackends(store, backends, emptyRuntimeBackends)[ConvergeKind](context.Background(), operation)
	var failure operations.Failure
	if !errors.As(err, &failure) || failure.Code != "runtime_backend_unavailable" || provider.ensureCalls != 0 {
		t.Fatalf("failure=%+v ensure_calls=%d err=%v", failure, provider.ensureCalls, err)
	}
}

func TestCandidateProvisioningCreatesIsolatedRevisionCapacity(t *testing.T) {
	spec := domain.DeploymentRevisionSpec{Model: "Qwen/Qwen3-8B", Runtime: "vllm", RoutingStrategy: "round-robin", MinReplicas: 1, MaxReplicas: 1, ComputeMode: "elastic", Cloud: "runpod", GPU: "L40S"}
	encoded, _ := json.Marshal(spec)
	store := &fakeCloudStore{deployment: domain.Deployment{ID: "deployment-1", Name: "qwen", ActiveRevisionID: "rev-1"}, revision: domain.DeploymentRevision{ID: "rev-2", Status: "candidate", SpecJSON: string(encoded)}}
	provider := &fakeReplicaProvider{observation: provision.Observation{Exists: true, State: "ready", Endpoint: "http://candidate:8000", Details: `{}`}}
	operation := domain.Operation{ID: "operation-candidate", LeaseOwner: "worker", LeaseGeneration: 1, RequestJSON: `{"name":"qwen","candidate_id":"rev-2","tenant_id":"global"}`}
	result, err := QualifiedCloudHandlers(store, provider, fakeInspector{ready: true})[RolloutProvisionKind](context.Background(), operation)
	if err != nil || result == "" || provider.ensureCalls != 1 || store.replica.RevisionID != "rev-2" || store.replica.LifecycleState != "ready" || store.applied {
		t.Fatalf("result=%s replica=%#v applied=%t ensure_calls=%d err=%v", result, store.replica, store.applied, provider.ensureCalls, err)
	}
	if store.replica.ExternalKey != "deployment-1-rev-2-r0" || store.target.Name != "qwen-rev-2-r0" {
		t.Fatalf("replica=%#v target=%#v", store.replica, store.target)
	}
}

func TestBadCandidateIsRejectedAndCapacityIsDeleted(t *testing.T) {
	spec := domain.DeploymentRevisionSpec{Model: "Bad/Model", Runtime: "vllm", RoutingStrategy: "round-robin", MinReplicas: 1, MaxReplicas: 1, ComputeMode: "elastic", Cloud: "runpod", GPU: "L40S"}
	encoded, _ := json.Marshal(spec)
	store := &fakeCloudStore{deployment: domain.Deployment{ID: "deployment-1", Name: "qwen", ActiveRevisionID: "rev-1", CandidateRevisionID: "rev-bad"}, revision: domain.DeploymentRevision{ID: "rev-bad", Status: "candidate", SpecJSON: string(encoded)}}
	provider := &fakeReplicaProvider{observation: provision.Observation{Exists: true, State: "ready", Endpoint: "http://bad:8000", Details: `{}`}}
	operation := domain.Operation{ID: "operation-bad", LeaseOwner: "worker", LeaseGeneration: 1, RequestJSON: `{"name":"qwen","candidate_id":"rev-bad","tenant_id":"global"}`}
	_, err := QualifiedCloudHandlers(store, provider, fakeInspector{ready: true})[RolloutProvisionKind](context.Background(), operation)
	var failure operations.Failure
	if !errors.As(err, &failure) || failure.Code != "runtime_model_mismatch" || failure.Retryable || provider.deleteCalls != 1 || store.replica.LifecycleState != "deleted" || store.revision.Status != "rejected" || store.rejectedReason == "" || store.deployment.ActiveRevisionID != "rev-1" {
		t.Fatalf("failure=%+v delete_calls=%d replica=%#v revision=%#v reason=%q active=%s err=%v", failure, provider.deleteCalls, store.replica, store.revision, store.rejectedReason, store.deployment.ActiveRevisionID, err)
	}
}

func TestRejectedCandidateProvisionRetryOnlyResumesCleanup(t *testing.T) {
	store := &fakeCloudStore{
		deployment: domain.Deployment{ID: "deployment-1", Name: "qwen", ActiveRevisionID: "rev-1"},
		revision:   domain.DeploymentRevision{ID: "rev-bad", Status: "rejected", Reason: "candidate validation failed"},
		replicas: map[string]domain.Replica{
			"candidate": {ID: "candidate", DeploymentID: "deployment-1", RevisionID: "rev-bad", ExternalKey: "deployment-1-rev-bad-r0", LifecycleState: "failed", ProviderResourceID: "bad-resource"},
		},
	}
	provider := &fakeReplicaProvider{observation: provision.Observation{Exists: true, State: "ready"}}
	operation := domain.Operation{ID: "operation-bad", LeaseOwner: "worker", LeaseGeneration: 2, RequestJSON: `{"name":"qwen","candidate_id":"rev-bad","tenant_id":"global"}`}
	_, err := QualifiedCloudHandlers(store, provider, fakeInspector{ready: true})[RolloutProvisionKind](context.Background(), operation)
	var failure operations.Failure
	if !errors.As(err, &failure) || failure.Code != "candidate_rejected" || failure.Retryable || provider.ensureCalls != 0 || provider.deleteCalls != 1 || store.replicas["candidate"].LifecycleState != "deleted" {
		t.Fatalf("failure=%+v ensure_calls=%d delete_calls=%d replicas=%#v err=%v", failure, provider.ensureCalls, provider.deleteCalls, store.replicas, err)
	}
}

func TestCandidateCancellationDeletesOnlyCandidateCapacity(t *testing.T) {
	replicas := map[string]domain.Replica{
		"active":    {ID: "active", DeploymentID: "deployment-1", RevisionID: "rev-1", ExternalKey: "deployment-1-r0", LifecycleState: "active", ProviderResourceID: "active-resource"},
		"candidate": {ID: "candidate", DeploymentID: "deployment-1", RevisionID: "rev-2", ExternalKey: "deployment-1-rev-2-r0", LifecycleState: "ready", ProviderResourceID: "candidate-resource"},
	}
	store := &fakeCloudStore{deployment: domain.Deployment{ID: "deployment-1", Name: "qwen", ActiveRevisionID: "rev-1", CandidateRevisionID: "rev-2"}, replicas: replicas}
	provider := &fakeReplicaProvider{observation: provision.Observation{Exists: true, State: "ready"}}
	operation := domain.Operation{RequestJSON: `{"name":"qwen","candidate_id":"rev-2","tenant_id":"global"}`}
	_, err := QualifiedCloudHandlers(store, provider, fakeInspector{})[RolloutProvisionKind+".cancel"](context.Background(), operation)
	if err != nil || provider.deleteCalls != 1 || store.replicas["candidate"].LifecycleState != "deleted" || store.replicas["active"].LifecycleState != "active" || store.deleted {
		t.Fatalf("replicas=%#v delete_calls=%d deployment_deleted=%t err=%v", store.replicas, provider.deleteCalls, store.deleted, err)
	}
}

func TestGuardedPromotionCutsOverBeforeDeletingOldCapacity(t *testing.T) {
	spec := domain.DeploymentRevisionSpec{Model: "Qwen/Qwen3-8B", Runtime: "vllm", RoutingStrategy: "round-robin", MinReplicas: 1, MaxReplicas: 1, ComputeMode: "elastic", Cloud: "runpod", GPU: "H100"}
	encoded, _ := json.Marshal(spec)
	replicas := map[string]domain.Replica{
		"old": {ID: "old", DeploymentID: "deployment-1", RevisionID: "rev-1", ExternalKey: "deployment-1-r0", LifecycleState: "active", ProviderResourceID: "old-resource", Endpoint: "http://old:8000", Health: "healthy"},
		"new": {ID: "new", DeploymentID: "deployment-1", RevisionID: "rev-2", ExternalKey: "deployment-1-rev-2-r0", LifecycleState: "ready", ProviderResourceID: "new-resource", Endpoint: "http://new:8000", Health: "healthy"},
	}
	store := &fakeCloudStore{deployment: domain.Deployment{ID: "deployment-1", Name: "qwen", ActiveRevisionID: "rev-1", CandidateRevisionID: "rev-2"}, revision: domain.DeploymentRevision{ID: "rev-2", Status: "candidate", SpecJSON: string(encoded)}, replicas: replicas}
	provider := &fakeReplicaProvider{observation: provision.Observation{Exists: true, State: "ready"}}
	operation := domain.Operation{ID: "promote", LeaseOwner: "worker", LeaseGeneration: 1, RequestJSON: `{"name":"qwen","candidate_id":"rev-2","tenant_id":"global"}`}
	result, err := QualifiedCloudHandlers(store, provider, fakeInspector{})[RolloutPromoteKind](context.Background(), operation)
	if err != nil || result == "" || store.deployment.ActiveRevisionID != "rev-2" || store.replicas["new"].LifecycleState != "active" || store.replicas["old"].LifecycleState != "deleted" || provider.deleteCalls != 1 {
		t.Fatalf("result=%s deployment=%#v replicas=%#v delete_calls=%d err=%v", result, store.deployment, store.replicas, provider.deleteCalls, err)
	}
}

type fakeDrainTracker struct {
	active  int
	current bool
}

func (f *fakeDrainTracker) RetiringInFlight(string) int      { return f.active }
func (f *fakeDrainTracker) HasCurrentDeployment(string) bool { return f.current }

func TestGuardedPromotionWaitsForRetiringRequests(t *testing.T) {
	spec := domain.DeploymentRevisionSpec{Model: "Qwen/Qwen3-8B", Runtime: "vllm", RoutingStrategy: "round-robin", MinReplicas: 1, MaxReplicas: 1, ComputeMode: "elastic", Cloud: "runpod", GPU: "H100"}
	encoded, _ := json.Marshal(spec)
	replicas := map[string]domain.Replica{
		"old": {ID: "old", DeploymentID: "deployment-1", RevisionID: "rev-1", ExternalKey: "deployment-1-r0", LifecycleState: "active", ProviderResourceID: "old-resource", Endpoint: "http://old:8000", Health: "healthy"},
		"new": {ID: "new", DeploymentID: "deployment-1", RevisionID: "rev-2", ExternalKey: "deployment-1-rev-2-r0", LifecycleState: "ready", ProviderResourceID: "new-resource", Endpoint: "http://new:8000", Health: "healthy"},
	}
	store := &fakeCloudStore{deployment: domain.Deployment{ID: "deployment-1", Name: "qwen", ActiveRevisionID: "rev-1", CandidateRevisionID: "rev-2"}, revision: domain.DeploymentRevision{ID: "rev-2", Status: "candidate", SpecJSON: string(encoded)}, replicas: replicas}
	provider := &fakeReplicaProvider{observation: provision.Observation{Exists: true, State: "ready"}}
	backends, err := NewReplicaBackends(ReplicaBackend{Name: "skypilot", Cloud: "runpod", Runtime: "vllm", Profile: testElasticProfile("skypilot", "runpod"), Provider: provider})
	if err != nil {
		t.Fatal(err)
	}
	drain := &fakeDrainTracker{active: 1}
	handler := CloudHandlersWithBackendsAndDrain(store, backends, testRuntimeBackends(t, fakeInspector{}), drain)[RolloutPromoteKind]
	operation := domain.Operation{ID: "promote", LeaseOwner: "worker", LeaseGeneration: 1, RequestJSON: `{"name":"qwen","candidate_id":"rev-2","tenant_id":"global"}`}
	_, err = handler(context.Background(), operation)
	var failure operations.Failure
	if !errors.As(err, &failure) || failure.Code != "active_requests_draining" || !failure.Retryable || provider.deleteCalls != 0 {
		t.Fatalf("failure=%+v deletes=%d err=%v", failure, provider.deleteCalls, err)
	}
	drain.active = 0
	if _, err = handler(context.Background(), operation); err != nil || provider.deleteCalls != 1 {
		t.Fatalf("deletes=%d err=%v", provider.deleteCalls, err)
	}
}

type fakeReleaseV2Store struct {
	*fakeCloudStore
	monitor      domain.ReleaseGuardMonitor
	evaluation   domain.ReleaseGuardEvaluation
	rolledBack   bool
	routeMatches []bool
}

func (f *fakeReleaseV2Store) RoutingGenerationMatches(context.Context, string, string) (bool, error) {
	if len(f.routeMatches) == 0 {
		return true, nil
	}
	value := f.routeMatches[0]
	f.routeMatches = f.routeMatches[1:]
	return value, nil
}

func (f *fakeReleaseV2Store) ReleaseGuardPolicy(context.Context, string, string) (domain.ReleaseGuardPolicy, error) {
	return domain.ReleaseGuardPolicy{Enabled: true, AutoRollbackEnabled: true, AutoRollbackWindowSeconds: 300}, nil
}
func (f *fakeReleaseV2Store) EnsureReleaseGuardMonitor(_ context.Context, _, _, promoted, rollback string, _ time.Duration) (domain.ReleaseGuardMonitor, error) {
	if f.monitor.ID == "" {
		f.monitor = domain.ReleaseGuardMonitor{ID: "monitor", PromotedRevisionID: promoted, RollbackRevisionID: rollback, Status: "observing", Deadline: time.Now().Add(time.Minute)}
	}
	return f.monitor, nil
}
func (f *fakeReleaseV2Store) ReleaseGuardMonitor(context.Context, string, string, string) (domain.ReleaseGuardMonitor, error) {
	if f.monitor.ID == "" {
		return domain.ReleaseGuardMonitor{}, domain.ErrNotFound
	}
	return f.monitor, nil
}
func (f *fakeReleaseV2Store) EvaluateReleaseGuardMonitor(context.Context, string, string, string, time.Duration) (domain.ReleaseGuardEvaluation, error) {
	return f.evaluation, nil
}
func (f *fakeReleaseV2Store) RollbackGuardedPromotion(_ context.Context, _, _, promoted, rollback, _ string, _ []string) error {
	f.deployment.ActiveRevisionID = rollback
	if f.revision.ID == promoted {
		f.revision.Status = "superseded"
	}
	for id, replica := range f.replicas {
		if replica.RevisionID == rollback {
			replica.LifecycleState = "active"
		}
		if replica.RevisionID == promoted {
			replica.LifecycleState = "draining"
		}
		f.replicas[id] = replica
	}
	f.rolledBack = true
	return nil
}
func (f *fakeReleaseV2Store) MarkReleaseGuardMonitorRolledBack(context.Context, string, string, string) error {
	f.monitor.Status = "rolled_back"
	return nil
}
func (f *fakeReleaseV2Store) PreviousRevisionID(context.Context, string, string, string) (string, error) {
	return "rev-1", nil
}

func TestPostPromotionGuardAutomaticallyRollsBackBeforeDeletingRetainedCapacity(t *testing.T) {
	spec := domain.DeploymentRevisionSpec{Model: "Qwen/Qwen3-8B", Runtime: "vllm", RoutingStrategy: "round-robin", MinReplicas: 1, MaxReplicas: 1, ComputeMode: "elastic", Cloud: "runpod", GPU: "H100"}
	encoded, _ := json.Marshal(spec)
	base := &fakeCloudStore{deployment: domain.Deployment{ID: "deployment-1", Name: "qwen", ActiveRevisionID: "rev-1", CandidateRevisionID: "rev-2"}, revision: domain.DeploymentRevision{ID: "rev-2", Status: "candidate", SpecJSON: string(encoded)}, replicas: map[string]domain.Replica{"old": {ID: "old", DeploymentID: "deployment-1", RevisionID: "rev-1", ExternalKey: "deployment-1-r0", LifecycleState: "active", ProviderResourceID: "old-resource", Endpoint: "http://old:8000", Health: "healthy"}, "new": {ID: "new", DeploymentID: "deployment-1", RevisionID: "rev-2", ExternalKey: "deployment-1-rev-2-r0", LifecycleState: "ready", ProviderResourceID: "new-resource", Endpoint: "http://new:8000", Health: "healthy"}}}
	store := &fakeReleaseV2Store{fakeCloudStore: base, evaluation: domain.ReleaseGuardEvaluation{ID: "evaluation", Decision: "REJECT"}}
	provider := &fakeReplicaProvider{observation: provision.Observation{Exists: true, State: "ready"}}
	operation := domain.Operation{ID: "promote", LeaseOwner: "worker", LeaseGeneration: 1, RequestJSON: `{"name":"qwen","candidate_id":"rev-2","tenant_id":"global"}`}
	result, err := QualifiedCloudHandlers(store, provider, fakeInspector{})[RolloutPromoteKind](context.Background(), operation)
	if err != nil || !store.rolledBack || store.deployment.ActiveRevisionID != "rev-1" || store.replicas["old"].LifecycleState != "active" || store.replicas["new"].LifecycleState != "deleted" || provider.deleteCalls != 1 || !strings.Contains(result, `"auto_rolled_back":true`) {
		t.Fatalf("result=%s deployment=%#v replicas=%#v deletes=%d rollback=%t err=%v", result, store.deployment, store.replicas, provider.deleteCalls, store.rolledBack, err)
	}
}

func TestAutomaticRollbackResumesCleanupAfterRouterRestartBoundary(t *testing.T) {
	spec := domain.DeploymentRevisionSpec{Model: "model", Runtime: "vllm", RoutingStrategy: "round-robin", MinReplicas: 1, MaxReplicas: 1, ComputeMode: "elastic", Cloud: "runpod", GPU: "H100"}
	encoded, _ := json.Marshal(spec)
	base := &fakeCloudStore{deployment: domain.Deployment{ID: "deployment-1", Name: "prod", ActiveRevisionID: "rev-1", CandidateRevisionID: "rev-2"}, revision: domain.DeploymentRevision{ID: "rev-2", Status: "candidate", SpecJSON: string(encoded)}, replicas: map[string]domain.Replica{"old": {ID: "old", DeploymentID: "deployment-1", RevisionID: "rev-1", ExternalKey: "old", Provider: "skypilot", LifecycleState: "active", Endpoint: "http://old", Health: "healthy"}, "new": {ID: "new", DeploymentID: "deployment-1", RevisionID: "rev-2", ExternalKey: "new", Provider: "skypilot", LifecycleState: "ready", Endpoint: "http://new", Health: "healthy"}}}
	store := &fakeReleaseV2Store{fakeCloudStore: base, evaluation: domain.ReleaseGuardEvaluation{Decision: "REJECT"}, routeMatches: []bool{true, false}}
	provider := &fakeReplicaProvider{observation: provision.Observation{Exists: true, State: "ready"}}
	handler := QualifiedCloudHandlers(store, provider, fakeInspector{})[RolloutPromoteKind]
	op := domain.Operation{ID: "promote", LeaseOwner: "worker", LeaseGeneration: 1, RequestJSON: `{"name":"prod","candidate_id":"rev-2","tenant_id":"global"}`}
	if _, err := handler(context.Background(), op); err == nil || store.deployment.ActiveRevisionID != "rev-1" || provider.deleteCalls != 0 {
		t.Fatalf("first err=%v active=%s deletes=%d", err, store.deployment.ActiveRevisionID, provider.deleteCalls)
	}
	store.revision.Status = "superseded"
	store.routeMatches = []bool{true}
	result, err := handler(context.Background(), op)
	if err != nil || provider.deleteCalls != 1 || store.replicas["new"].LifecycleState != "deleted" || !strings.Contains(result, `"auto_rolled_back":true`) {
		t.Fatalf("result=%s err=%v deletes=%d replicas=%#v", result, err, provider.deleteCalls, store.replicas)
	}
}

func TestCanceledObservationResumesRollbackBeforeDeletingCandidate(t *testing.T) {
	spec := domain.DeploymentRevisionSpec{Model: "model", Runtime: "vllm", RoutingStrategy: "round-robin", MinReplicas: 1, MaxReplicas: 1, ComputeMode: "elastic", Cloud: "runpod", GPU: "H100"}
	encoded, _ := json.Marshal(spec)
	base := &fakeCloudStore{deployment: domain.Deployment{ID: "deployment-1", Name: "prod", ActiveRevisionID: "rev-2"}, revision: domain.DeploymentRevision{ID: "rev-2", Status: "active", SpecJSON: string(encoded)}, replicas: map[string]domain.Replica{
		"old": {ID: "old", DeploymentID: "deployment-1", RevisionID: "rev-1", ExternalKey: "old", Provider: "skypilot", LifecycleState: "draining", Endpoint: "http://old", Health: "healthy"},
		"new": {ID: "new", DeploymentID: "deployment-1", RevisionID: "rev-2", ExternalKey: "new", Provider: "skypilot", LifecycleState: "active", Endpoint: "http://new", Health: "healthy"},
	}}
	store := &fakeReleaseV2Store{fakeCloudStore: base, monitor: domain.ReleaseGuardMonitor{ID: "monitor", PromotedRevisionID: "rev-2", RollbackRevisionID: "rev-1", Status: "observing"}, routeMatches: []bool{false}}
	provider := &fakeReplicaProvider{observation: provision.Observation{Exists: true, State: "ready"}}
	handler := QualifiedCloudHandlers(store, provider, fakeInspector{})[RolloutPromoteKind+".cancel"]
	op := domain.Operation{ID: "promote", LeaseOwner: "worker", LeaseGeneration: 1, RequestJSON: `{"name":"prod","candidate_id":"rev-2","tenant_id":"global"}`}
	if _, err := handler(context.Background(), op); err == nil || store.deployment.ActiveRevisionID != "rev-1" || provider.deleteCalls != 0 {
		t.Fatalf("first err=%v active=%s deletes=%d", err, store.deployment.ActiveRevisionID, provider.deleteCalls)
	}
	store.routeMatches = []bool{true}
	result, err := handler(context.Background(), op)
	if err != nil || provider.deleteCalls != 1 || store.replicas["new"].LifecycleState != "deleted" || store.monitor.Status != "rolled_back" || !strings.Contains(result, `"auto_rolled_back":true`) {
		t.Fatalf("result=%s err=%v deletes=%d monitor=%#v replicas=%#v", result, err, provider.deleteCalls, store.monitor, store.replicas)
	}
}

func TestScaleDownWithdrawsRouterBeforeDeletingReplica(t *testing.T) {
	replicas := map[string]domain.Replica{
		"replica-1": {ID: "replica-1", DeploymentID: "deployment-1", ExternalKey: "deployment-1-r0", Ordinal: 0, LifecycleState: "active", ProviderResourceID: "infercrane-deployment-1-r0"},
		"replica-2": {ID: "replica-2", DeploymentID: "deployment-1", ExternalKey: "deployment-1-r1", Ordinal: 1, LifecycleState: "active", ProviderResourceID: "infercrane-deployment-1-r1"},
	}
	store := &fakeCloudStore{deployment: domain.Deployment{ID: "deployment-1", Name: "qwen", Model: "Qwen/Qwen3-8B", RoutingStrategy: "round-robin", MinReplicas: 1, MaxReplicas: 2}, replicas: replicas}
	provider := &fakeReplicaProvider{observation: provision.Observation{Exists: true, State: "ready", Endpoint: "http://gpu:8000", Details: `{}`}}
	operation := domain.Operation{ID: "operation-1", LeaseOwner: "worker", LeaseGeneration: 1, RequestJSON: `{"deployment_id":"deployment-1","name":"qwen","model":"Qwen/Qwen3-8B","cloud":"runpod","gpu":"L40S","tenant_id":"global","desired_replicas":1}`}
	_, err := QualifiedCloudHandlers(store, provider, fakeInspector{ready: true})[ReplicaDeleteKind](context.Background(), operation)
	if err != nil || provider.deleteCalls != 1 || store.replicas["replica-2"].LifecycleState != "deleted" {
		t.Fatalf("delete_calls=%d replica=%#v err=%v", provider.deleteCalls, store.replicas["replica-2"], err)
	}
}
func (f *fakeCloudStore) DeleteDeploymentForTenant(context.Context, string, string) error {
	f.deleted = true
	return nil
}
func (f *fakeCloudStore) RoutingGenerationMatches(context.Context, string, string) (bool, error) {
	return true, nil
}
func (f *fakeCloudStore) DeleteProvisionedTarget(context.Context, string, string, string) error {
	return nil
}
func (f *fakeCloudStore) DeleteProvisionedTargetByURL(context.Context, string, string, string) error {
	return nil
}
func (f *fakeCloudStore) ModelArtifactForRevision(context.Context, string, string) (domain.ModelArtifact, error) {
	return domain.ModelArtifact{Repository: "Qwen/Qwen3-8B", ImmutableRevision: "0123456789abcdef0123456789abcdef01234567", ModelIdentity: "Qwen/Qwen3-8B@0123456789abcdef0123456789abcdef01234567", CacheState: "unknown"}, nil
}
func (f *fakeCloudStore) Revision(context.Context, string, string, string) (domain.DeploymentRevision, error) {
	if f.revision.ID == "" {
		return domain.DeploymentRevision{}, domain.ErrNotFound
	}
	return f.revision, nil
}

func (f *fakeCloudStore) RejectCandidateRevision(_ context.Context, _, _ string, candidateID, reason string) error {
	if f.revision.ID == candidateID {
		f.revision.Status = "rejected"
	}
	f.rejectedReason = reason
	return nil
}
func (f *fakeCloudStore) PromoteGuardedCandidate(_ context.Context, _, _ string, candidateID string, _ []string) error {
	f.deployment.ActiveRevisionID, f.deployment.CandidateRevisionID = candidateID, ""
	for id, replica := range f.replicas {
		if replica.RevisionID == candidateID {
			replica.LifecycleState = "active"
		} else if replica.LifecycleState == "active" {
			replica.LifecycleState = "draining"
		}
		f.replicas[id] = replica
	}
	return nil
}
func (f *fakeCloudStore) AttachModelArtifact(_ context.Context, _, _ string, artifact domain.ModelArtifact) (domain.ModelArtifact, error) {
	return artifact, nil
}
func (f *fakeCloudStore) Audit(context.Context, domain.AuditEvent) error { return nil }

type fakeReplicaProvider struct {
	observation   provision.Observation
	ensureErr     error
	ensureCalls   int
	deleteCalls   int
	deleteLingers int
	deferredID    bool
	requestIDSeen string
	lastSpec      provision.ReplicaSpec
}

type capacityRecordingStore struct {
	*fakeCloudStore
	operations []domain.CapacityOperation
}

func (s *capacityRecordingStore) RecordCapacityOperation(_ context.Context, row domain.CapacityOperation) (domain.CapacityOperation, error) {
	if row.CompletedAt.IsZero() {
		row.CompletedAt = time.Now().UTC()
	}
	s.operations = append(s.operations, row)
	return row, nil
}

// Operator compute is resolved per deployment when the adapter can start each
// deployment's workers with their own credential, so the worker key that
// comes back is the one those workers hold.
func TestReplicaBackendResolvesOperatorComputePerDeployment(t *testing.T) {
	shared, scoped, tenantOwned := &fakeReplicaProvider{}, &fakeReplicaProvider{}, &fakeReplicaProvider{}
	backend := ReplicaBackend{Provider: shared}
	if provider, _, key, err := backend.resolveProvider(context.Background(), "tenant-a", "", "deployment-a"); err != nil || provider != ReplicaProvider(shared) || key != "" {
		t.Fatalf("adapter without per-deployment credentials: provider=%v key=%q err=%v", provider, key, err)
	}

	var seenTenant, seenDeployment string
	backend.ResolveOperatorProvider = func(_ context.Context, tenant, deploymentID string) (ReplicaProvider, CapacityAdvisor, string, error) {
		seenTenant, seenDeployment = tenant, deploymentID
		return scoped, nil, "key-of-" + tenant + "-" + deploymentID, nil
	}
	backend.ResolveProvider = func(context.Context, string, string, string) (ReplicaProvider, CapacityAdvisor, string, error) {
		return tenantOwned, nil, "tenant-account-key", nil
	}
	provider, _, key, err := backend.resolveProvider(context.Background(), "tenant-a", "", "deployment-a")
	if err != nil || provider != ReplicaProvider(scoped) || key != "key-of-tenant-a-deployment-a" || seenTenant != "tenant-a" || seenDeployment != "deployment-a" {
		t.Fatalf("operator compute: provider=%v key=%q err=%v seen=%q/%q", provider, key, err, seenTenant, seenDeployment)
	}
	if provider, _, key, err = backend.resolveProvider(context.Background(), "tenant-a", "connection-a", "deployment-a"); err != nil || provider != ReplicaProvider(tenantOwned) || key != "tenant-account-key" {
		t.Fatalf("tenant compute connection: provider=%v key=%q err=%v", provider, key, err)
	}

	refused := errors.New("no scoped credential can be derived")
	backend.ResolveOperatorProvider = func(context.Context, string, string) (ReplicaProvider, CapacityAdvisor, string, error) {
		return nil, nil, "", refused
	}
	if provider, _, _, err = backend.resolveProvider(context.Background(), "tenant-a", "", "deployment-a"); !errors.Is(err, refused) || provider != nil {
		t.Fatalf("a refused deployment fell back to the shared provider: provider=%v err=%v", provider, err)
	}
}

func TestReplicaBackendsResolveByCloudRuntimeAndDurableName(t *testing.T) {
	first, second := &fakeReplicaProvider{}, &fakeReplicaProvider{}
	registry, err := NewReplicaBackends(
		ReplicaBackend{Name: "adapter-a", Cloud: "cloud-a", Runtime: "runtime-a", Profile: testElasticProfile("adapter-a", "cloud-a"), Provider: first},
		ReplicaBackend{Name: "adapter-b", Cloud: "cloud-a", Runtime: "runtime-b", Profile: testElasticProfile("adapter-b", "cloud-a"), Provider: second},
	)
	if err != nil {
		t.Fatal(err)
	}
	byCloud, err := registry.ForCloud("cloud-a", "runtime-b")
	if err != nil || byCloud.Provider != second {
		t.Fatalf("by cloud=%#v err=%v", byCloud, err)
	}
	byName, err := registry.ForProvider("adapter-a")
	if err != nil || byName.Provider != first {
		t.Fatalf("by name=%#v err=%v", byName, err)
	}
}

func TestReplicaBackendsAllowOneProviderAdapterToLaunchMultipleRuntimes(t *testing.T) {
	provider := &fakeReplicaProvider{}
	registry, err := NewReplicaBackends(
		ReplicaBackend{Name: "adapter-a", Cloud: "cloud-a", Runtime: "vllm", Profile: testElasticProfile("adapter-a", "cloud-a"), Provider: provider},
		ReplicaBackend{Name: "adapter-a", Cloud: "cloud-a", Runtime: "sglang", Profile: testElasticProfile("adapter-a", "cloud-a"), Provider: provider},
	)
	if err != nil {
		t.Fatal(err)
	}
	if backend, lookupErr := registry.ForCloud("cloud-a", "sglang"); lookupErr != nil || backend.Provider != provider {
		t.Fatalf("backend=%#v err=%v", backend, lookupErr)
	}
}

func TestReplicaBackendsRequireExplicitSelectionForAmbiguousRegistrations(t *testing.T) {
	provider := &fakeReplicaProvider{}
	registry, err := NewReplicaBackends(
		ReplicaBackend{Name: "adapter-a", Cloud: "cloud-a", Runtime: "runtime-a", Profile: testElasticProfile("adapter-a", "cloud-a"), Provider: provider},
		ReplicaBackend{Name: "adapter-b", Cloud: "cloud-a", Runtime: "runtime-a", Profile: testElasticProfile("adapter-b", "cloud-a"), Provider: provider},
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = registry.ForCloud("cloud-a", "runtime-a"); err == nil {
		t.Fatal("expected ambiguous lookup to require provider adapter")
	}
	selected, err := registry.ForAdapter("cloud-a", "runtime-a", "adapter-b")
	if err != nil || selected.Name != "adapter-b" {
		t.Fatalf("selected=%#v err=%v", selected, err)
	}
	_, err = NewReplicaBackends(
		ReplicaBackend{Name: "adapter-a", Cloud: "cloud-a", Runtime: "runtime-a", Profile: testElasticProfile("adapter-a", "cloud-a"), Provider: provider},
		ReplicaBackend{Name: "adapter-a", Cloud: "cloud-b", Runtime: "runtime-a", Profile: testElasticProfile("adapter-a", "cloud-b"), Provider: provider},
	)
	if err == nil {
		t.Fatal("expected duplicate durable adapter name to fail")
	}
}

func (f *fakeReplicaProvider) Handle(key string) provision.ProviderHandle {
	if f.deferredID {
		return provision.ProviderHandle{ExternalKey: key, RequestID: "request-before-create"}
	}
	return provision.ProviderHandle{ExternalKey: key, ResourceID: "infercrane-" + key}
}
func (f *fakeReplicaProvider) EnsureReplica(_ context.Context, spec provision.ReplicaSpec) (provision.ProviderHandle, error) {
	f.ensureCalls++
	f.requestIDSeen = spec.RequestID
	f.lastSpec = spec
	if f.ensureErr != nil {
		return provision.ProviderHandle{}, f.ensureErr
	}
	if f.deferredID {
		return provision.ProviderHandle{ExternalKey: spec.ExternalKey, ResourceID: "resource-after-create", RequestID: spec.RequestID}, nil
	}
	return provision.ProviderHandle{ExternalKey: spec.ExternalKey, ResourceID: "infercrane-" + spec.ExternalKey, RequestID: "request-1"}, nil
}

func TestDeferredDynamoServingTopologyFailsBeforeProviderMutation(t *testing.T) {
	provider := &fakeReplicaProvider{observation: provision.Observation{Exists: true, State: "ready", Endpoint: "http://dynamo:8000", Details: `{}`}}
	topology := servingcontract.Topology{
		Backend: servingcontract.BackendDynamo, Profile: "custom", Mode: servingcontract.ModeDisaggregated, Routing: servingcontract.RoutingKVAware,
		Prefill: servingcontract.Pool{Replicas: 1, TensorParallelism: 1}, Decode: servingcontract.Pool{Replicas: 2, TensorParallelism: 1},
	}
	request := CloudRequest{TenantID: "global", DeploymentID: "deployment-1", RevisionID: "revision-1", Name: "llama", Model: "meta-llama/Llama-3.1-8B-Instruct", Cloud: "kubernetes", ProviderAdapter: "kubernetes-dynamo", GPU: "NVIDIA-L40S", Runtime: "vllm", ComputeMode: "elastic", Port: 8000, MinReplicas: 1, MaxReplicas: 1, Serving: topology}
	if err := request.Validate(); err == nil || !strings.Contains(err.Error(), "registered for argument translation") {
		t.Fatalf("deferred topology was accepted: %v", err)
	}
	if provider.ensureCalls != 0 {
		t.Fatalf("provider mutated for deferred topology: ensure_calls=%d", provider.ensureCalls)
	}
}
func (f *fakeReplicaProvider) ObserveReplica(context.Context, provision.ProviderHandle, int) (provision.Observation, error) {
	return f.observation, nil
}
func (f *fakeReplicaProvider) DeleteReplica(context.Context, provision.ProviderHandle) error {
	f.deleteCalls++
	if f.deleteLingers > 0 {
		f.deleteLingers--
		return nil
	}
	f.observation = provision.Observation{}
	return nil
}

type fakeInspector struct{ ready bool }

type credentialRecordingInspector struct {
	credential string
	endpoint   string
}

type fakeCapacityAdvisor struct {
	availability provision.Availability
	calls        int
	lastRequest  provision.AvailabilityRequest
}

func (f *fakeCapacityAdvisor) Availability(_ context.Context, request provision.AvailabilityRequest) (provision.Availability, error) {
	f.calls++
	f.lastRequest = request
	return f.availability, nil
}

func (f fakeInspector) Inspect(context.Context, string) (bool, map[string]struct{}) {
	if !f.ready {
		return false, nil
	}
	return true, map[string]struct{}{"Qwen/Qwen3-8B": {}}
}

func (f *credentialRecordingInspector) Inspect(context.Context, string) (bool, map[string]struct{}) {
	return false, nil
}

func (f *credentialRecordingInspector) InspectWithCredential(_ context.Context, endpoint, credential string) (bool, map[string]struct{}) {
	f.endpoint, f.credential = endpoint, credential
	return true, map[string]struct{}{"Qwen/Qwen3-8B": {}}
}

func TestTenantComputeConnectionOwnsProviderAndWorkerCredential(t *testing.T) {
	store := &fakeCloudStore{deployment: domain.Deployment{ID: "deployment-1", TenantID: "tenant-1", Name: "qwen", Model: "Qwen/Qwen3-8B", Runtime: "vllm", MinReplicas: 1, MaxReplicas: 1}}
	staticProvider := &fakeReplicaProvider{ensureErr: errors.New("static provider must not be used")}
	tenantProvider := &fakeReplicaProvider{observation: provision.Observation{Exists: true, State: "ready", Endpoint: "http://tenant-gpu:8000", Details: `{"worker_credential_version":"tenant-hmac-v1"}`}}
	inspector := &credentialRecordingInspector{}
	resolved := false
	backend := ReplicaBackend{
		Name: "runpod-pods", Cloud: "runpod", Runtime: "vllm", Provider: staticProvider,
		ResolveProvider: func(_ context.Context, tenant, connectionID, deploymentID string) (ReplicaProvider, CapacityAdvisor, string, error) {
			resolved = true
			if tenant != "tenant-1" || connectionID != "connection-1" || deploymentID != "deployment-1" {
				t.Fatalf("unexpected resolver input: %q %q %q", tenant, connectionID, deploymentID)
			}
			return tenantProvider, nil, "tenant-worker-key", nil
		},
	}
	request := CloudRequest{TenantID: "tenant-1", DeploymentID: "deployment-1", RevisionID: "revision-1", Name: "qwen", Model: "Qwen/Qwen3-8B", Cloud: "runpod", ProviderAdapter: "runpod-pods", ComputeConnectionID: "connection-1", GPU: "L40S", GPUCount: 1, Runtime: "vllm", Port: 8000}
	_, endpoint, _, err := ensureCloudReplica(context.Background(), store, backend, inspector, domain.Operation{ID: "operation-1"}, request, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !resolved || staticProvider.ensureCalls != 0 || tenantProvider.ensureCalls != 1 {
		t.Fatalf("resolved=%v static_calls=%d tenant_calls=%d", resolved, staticProvider.ensureCalls, tenantProvider.ensureCalls)
	}
	if tenantProvider.lastSpec.TenantID != "tenant-1" || tenantProvider.lastSpec.DeploymentID != "deployment-1" || tenantProvider.lastSpec.ComputeConnectionID != "connection-1" {
		t.Fatalf("tenant provider spec=%#v", tenantProvider.lastSpec)
	}
	if endpoint != "http://tenant-gpu:8000" || inspector.endpoint != endpoint || inspector.credential != "tenant-worker-key" {
		t.Fatalf("endpoint=%q inspected=%q credential=%q", endpoint, inspector.endpoint, inspector.credential)
	}
}

// Managed capacity puts a workspace's own workload on the operator's account.
// An adapter whose workers all share the operator's credential must never
// serve it, whichever path submitted the deployment.
func TestManagedCapacityNeedsAnAdapterThatScopesWorkerCredentials(t *testing.T) {
	request := CloudRequest{TenantID: "tenant-a", DeploymentID: "deployment-1", RevisionID: "revision-1", Name: "qwen", Model: "Qwen/Qwen3-8B", Cloud: "runpod", GPU: "L40S", GPUCount: 1, BillingMode: "customer_wallet"}
	shared := &fakeReplicaProvider{}
	_, _, _, err := ensureCloudReplica(context.Background(), &fakeCloudStore{}, ReplicaBackend{Name: "sky", Cloud: "runpod", Runtime: "vllm", Provider: shared}, fakeInspector{}, domain.Operation{ID: "operation-1"}, request, 0)
	var failure operations.Failure
	if !errors.As(err, &failure) || failure.Code != "managed_worker_credential_unavailable" || failure.Retryable || shared.ensureCalls != 0 {
		t.Fatalf("a shared-credential adapter served managed capacity: err=%v ensure_calls=%d", err, shared.ensureCalls)
	}

	// The same adapter still serves the operator's own provider-account work.
	request.BillingMode = "provider_account"
	if _, _, _, err = ensureCloudReplica(context.Background(), &fakeCloudStore{}, ReplicaBackend{Name: "sky", Cloud: "runpod", Runtime: "vllm", Provider: shared}, fakeInspector{}, domain.Operation{ID: "operation-1"}, request, 0); errors.As(err, &failure) && failure.Code == "managed_worker_credential_unavailable" {
		t.Fatalf("provider-account work was refused as managed capacity: %v", err)
	}
	if shared.ensureCalls == 0 {
		t.Fatal("provider-account work never reached the provider")
	}

	// An adapter that scopes credentials serves managed capacity through its hook.
	scoped := &fakeReplicaProvider{}
	request.BillingMode = "customer_wallet"
	backend := ReplicaBackend{Name: "runpod-pods", Cloud: "runpod", Runtime: "vllm", Provider: shared, ResolveOperatorProvider: func(_ context.Context, tenant, deploymentID string) (ReplicaProvider, CapacityAdvisor, string, error) {
		if tenant != "tenant-a" || deploymentID != "deployment-1" {
			t.Fatalf("credential scope=%q/%q", tenant, deploymentID)
		}
		return scoped, nil, "scoped-key", nil
	}}
	before := shared.ensureCalls
	if _, _, _, err = ensureCloudReplica(context.Background(), &fakeCloudStore{}, backend, fakeInspector{}, domain.Operation{ID: "operation-1"}, request, 0); errors.As(err, &failure) && failure.Code == "managed_worker_credential_unavailable" {
		t.Fatalf("a scoping adapter was refused: %v", err)
	}
	if scoped.ensureCalls == 0 || shared.ensureCalls != before {
		t.Fatalf("managed work ran on the shared provider: scoped=%d shared=%d", scoped.ensureCalls, shared.ensureCalls-before)
	}
}

func TestEnsureCloudReplicaClassifiesFailedProviderRequest(t *testing.T) {
	store := &fakeCloudStore{}
	provider := &fakeReplicaProvider{ensureErr: fmt.Errorf("%w: no requested capacity", provision.ErrRequestFailed)}
	_, _, _, err := ensureCloudReplica(context.Background(), store, ReplicaBackend{Name: "sky", Cloud: "runpod", Runtime: "vllm", Provider: provider}, fakeInspector{}, domain.Operation{ID: "operation-1"}, CloudRequest{TenantID: "global", DeploymentID: "deployment-1", RevisionID: "revision-1", Name: "qwen", Model: "Qwen/Qwen3-8B", Cloud: "runpod", GPU: "L40S", Runtime: "vllm", Port: 8000}, 0)
	var failure operations.Failure
	if !errors.As(err, &failure) || failure.Code != "provider_request_failed" || !failure.Retryable || !strings.Contains(err.Error(), "requested capacity may be unavailable") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestEnsureCloudReplicaPreservesProviderAuthorizationQuotaAndCapacity(t *testing.T) {
	tests := []struct {
		name, code, outcome string
		providerErr         error
		retryable           bool
	}{
		{"authorization", "provider_authorization_failed", "provider_failed", provision.ErrProviderAuthorization, false},
		{"invalid configuration", "provider_configuration_invalid", "provider_failed", provision.ErrInvalidReplicaSpec, false},
		{"quota", "provider_capacity_constrained", "capacity_unavailable", provision.ErrProviderQuota, true},
		{"capacity", "provider_capacity_unavailable", "capacity_unavailable", provision.ErrProviderCapacity, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store := &capacityRecordingStore{fakeCloudStore: &fakeCloudStore{}}
			provider := &fakeReplicaProvider{ensureErr: fmt.Errorf("provider: %w", test.providerErr)}
			_, _, _, err := ensureCloudReplica(context.Background(), store, ReplicaBackend{Name: "aws-ec2", Cloud: "aws", Runtime: "vllm", Provider: provider}, fakeInspector{}, domain.Operation{ID: "operation-1"}, CloudRequest{TenantID: "global", DeploymentID: "deployment-1", RevisionID: "revision-1", Name: "qwen", Model: "Qwen/Qwen3-8B", Cloud: "aws", Region: "eu-central-1", GPU: "L40S", Runtime: "vllm", Port: 8000}, 0)
			var failure operations.Failure
			if !errors.As(err, &failure) || failure.Code != test.code || failure.Retryable != test.retryable {
				t.Fatalf("failure=%+v err=%v", failure, err)
			}
			if len(store.operations) != 1 || store.operations[0].Outcome != test.outcome || store.operations[0].ErrorCode != test.code {
				t.Fatalf("capacity evidence=%#v", store.operations)
			}
		})
	}
}

func TestEnsureCloudReplicaDefersCreateWhenCapacityIsUnavailable(t *testing.T) {
	store := &fakeCloudStore{}
	provider := &fakeReplicaProvider{}
	advisor := &fakeCapacityAdvisor{availability: provision.Availability{State: "unavailable", Message: "Provider reports no current secure capacity for L40S"}}
	_, _, _, err := ensureCloudReplica(context.Background(), store, ReplicaBackend{Name: "sky", Cloud: "runpod", Runtime: "vllm", Provider: provider, Capacity: advisor}, fakeInspector{}, domain.Operation{ID: "operation-1"}, CloudRequest{TenantID: "global", DeploymentID: "deployment-1", RevisionID: "revision-1", Name: "qwen", Model: "Qwen/Qwen3-8B", Cloud: "runpod", GPU: "L40S", GPUCount: 4, Runtime: "vllm", Port: 8000}, 0)
	var failure operations.Failure
	if !errors.As(err, &failure) || failure.Code != "provider_capacity_unavailable" || !failure.Retryable || provider.ensureCalls != 0 || advisor.calls != 1 || advisor.lastRequest.Count != 4 || store.capacity.GPUCount != 4 || store.capacity.State != "unavailable" || store.capacity.Source != "sky.availability" || !store.capacity.ExpiresAt.After(store.capacity.ObservedAt) {
		t.Fatalf("failure=%+v ensure_calls=%d advisor_calls=%d err=%v", failure, provider.ensureCalls, advisor.calls, err)
	}
}

func TestAvailabilityCheckpointStatusUsesOperationLifecycleVocabulary(t *testing.T) {
	for providerState, expected := range map[string]string{
		"available":   "succeeded",
		"constrained": "succeeded",
		"unknown":     "succeeded",
		"unavailable": "waiting",
	} {
		if actual := availabilityCheckpointStatus(providerState); actual != expected {
			t.Fatalf("provider state %q mapped to %q, want %q", providerState, actual, expected)
		}
	}
}

func TestEnsureCloudReplicaAdoptsExistingCapacityBeforeStockCheck(t *testing.T) {
	store := &fakeCloudStore{}
	provider := &fakeReplicaProvider{observation: provision.Observation{Exists: true, State: "ready", Endpoint: "http://gpu:8000", Details: `{}`}}
	advisor := &fakeCapacityAdvisor{availability: provision.Availability{State: "unavailable"}}
	_, _, _, err := ensureCloudReplica(context.Background(), store, ReplicaBackend{Name: "sky", Cloud: "runpod", Runtime: "vllm", Provider: provider, Capacity: advisor}, fakeInspector{ready: true}, domain.Operation{ID: "operation-1"}, CloudRequest{TenantID: "global", DeploymentID: "deployment-1", RevisionID: "revision-1", Name: "qwen", Model: "Qwen/Qwen3-8B", Cloud: "runpod", GPU: "L40S", Runtime: "vllm", Port: 8000}, 0)
	if err != nil || provider.ensureCalls != 1 || advisor.calls != 0 {
		t.Fatalf("ensure_calls=%d advisor_calls=%d err=%v", provider.ensureCalls, advisor.calls, err)
	}
}

func TestEnsureCloudReplicaMeasuresReadinessFromDurableIntentAcrossRetries(t *testing.T) {
	created := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Millisecond)
	replica := domain.Replica{ID: "replica-1", TenantID: "global", DeploymentID: "deployment-1", RevisionID: "revision-1", Ordinal: 0, ExternalKey: "deployment-1-r0", Provider: "aws-ec2", LifecycleState: "pending", CreatedAt: created}
	base := &fakeCloudStore{replica: replica, replicas: map[string]domain.Replica{replica.ID: replica}}
	store := &capacityRecordingStore{fakeCloudStore: base}
	provider := &fakeReplicaProvider{observation: provision.Observation{Exists: true, State: "ready", Endpoint: "http://gpu:8000", Details: `{}`}}
	_, _, _, err := ensureCloudReplica(context.Background(), store, ReplicaBackend{Name: "aws-ec2", Cloud: "aws", Runtime: "vllm", Provider: provider}, fakeInspector{ready: true}, domain.Operation{ID: "operation-1"}, CloudRequest{TenantID: "global", DeploymentID: "deployment-1", RevisionID: "revision-1", Name: "qwen", Model: "Qwen/Qwen3-8B", Cloud: "aws", Region: "eu-central-1", GPU: "L40S", Runtime: "vllm", ComputeMode: "elastic", Port: 8000}, 0)
	if err != nil || len(store.operations) != 1 {
		t.Fatalf("operations=%#v err=%v", store.operations, err)
	}
	operation := store.operations[0]
	if !operation.StartedAt.Equal(created) || operation.Outcome != "succeeded" || operation.CompletedAt.Sub(operation.StartedAt) < 10*time.Minute {
		t.Fatalf("readiness duration did not preserve durable intent boundary: %#v", operation)
	}
}

func TestProviderCapacityMessageUsesGroundedPlacementDetails(t *testing.T) {
	message, code := providerCapacityMessage(provision.Observation{State: "starting", Details: `[{"status":"INIT","region":"AU","init_status_reason":"Provisioning on runpod in AU"}]`})
	if code != "" {
		t.Fatalf("code=%q, want empty", code)
	}
	if message != "Provider capacity: Provisioning on runpod in AU; 1 resource observed; worker endpoint not exposed yet; billing state unavailable" {
		t.Fatalf("unexpected message: %q", message)
	}
}

func TestProviderCapacityMessageDoesNotInventUnavailableStages(t *testing.T) {
	message, code := providerCapacityMessage(provision.Observation{State: "starting", Details: `{}`})
	if code != "" {
		t.Fatalf("code=%q, want empty", code)
	}
	if message != "Provider capacity: starting; 1 resource observed; worker endpoint not exposed yet; billing state unavailable" || strings.Contains(message, "artifact") || strings.Contains(message, "container") {
		t.Fatalf("unexpected message: %q", message)
	}
}

func TestProviderCapacityMessageSurfacesImagePullFailure(t *testing.T) {
	message, code := providerCapacityMessage(provision.Observation{State: "provisioning", Details: `failed to pull image: unexpected EOF`})
	if code != "provider_image_pull_failed" || !strings.Contains(message, "registry stream ended unexpectedly") || !strings.Contains(message, "existing resource is retained") {
		t.Fatalf("message=%q code=%q", message, code)
	}
}

func TestEnsureCloudReplicaStopsAndCleansFailedRuntimeJob(t *testing.T) {
	store := &fakeCloudStore{}
	provider := &fakeReplicaProvider{observation: provision.Observation{Exists: true, State: "failed", Endpoint: "http://gpu:8000", Details: `{"status":"FAILED"}`}}
	_, _, _, err := ensureCloudReplica(context.Background(), store, ReplicaBackend{Name: "sky", Cloud: "runpod", Runtime: "vllm", Provider: provider}, fakeInspector{}, domain.Operation{ID: "operation-1"}, CloudRequest{TenantID: "global", DeploymentID: "deployment-1", RevisionID: "revision-1", Name: "qwen", Model: "Qwen/Qwen3-8B", Cloud: "runpod", GPU: "H100", Runtime: "vllm", Port: 8000}, 0)
	var failure operations.Failure
	if !errors.As(err, &failure) || failure.Code != "runtime_bootstrap_failed" || failure.Retryable || provider.deleteCalls != 1 || store.replica.LifecycleState != "deleted" {
		t.Fatalf("failure=%+v deletes=%d replica=%+v err=%v", failure, provider.deleteCalls, store.replica, err)
	}
}

func TestConvergeResumesAfterProviderCheckpoint(t *testing.T) {
	store := &fakeCloudStore{deployment: domain.Deployment{ID: "deployment-1", Name: "qwen", Model: "Qwen/Qwen3-8B", RoutingStrategy: "round-robin", MinReplicas: 1, MaxReplicas: 1}}
	provider := &fakeReplicaProvider{observation: provision.Observation{Exists: true, State: "starting"}}
	operation := domain.Operation{ID: "operation-1", LeaseOwner: "worker", LeaseGeneration: 1, RequestJSON: `{"deployment_id":"deployment-1","name":"qwen","model":"Qwen/Qwen3-8B","cloud":"runpod","gpu":"L40S","tenant_id":"global"}`}
	handler := QualifiedCloudHandlers(store, provider, fakeInspector{ready: true})[ConvergeKind]
	if _, err := handler(context.Background(), operation); err == nil {
		t.Fatal("starting replica should return retryable wait")
	}
	if store.replica.ProviderResourceID == "" || provider.ensureCalls != 1 || store.publishCalls != 0 {
		t.Fatalf("identity=%q ensure_calls=%d publish_calls=%d", store.replica.ProviderResourceID, provider.ensureCalls, store.publishCalls)
	}

	// Simulate process restart: a fresh handler receives only durable store and
	// provider state, reuses the same external identity, and finishes.
	provider.observation = provision.Observation{Exists: true, State: "ready", Endpoint: "http://gpu:8000", Details: `{}`}
	result, err := QualifiedCloudHandlers(store, provider, fakeInspector{ready: true})[ConvergeKind](context.Background(), operation)
	if err != nil || !strings.Contains(result, `"endpoint_name":"qwen"`) || provider.ensureCalls != 2 || store.replica.LifecycleState != "active" || store.target.URL != "http://gpu:8000" || store.publishCalls != 1 {
		t.Fatalf("result=%s replica=%#v target=%#v ensure_calls=%d publish_calls=%d err=%v", result, store.replica, store.target, provider.ensureCalls, store.publishCalls, err)
	}
}

func TestCloudRequestDefaultsAndValidatesStableEndpointName(t *testing.T) {
	request := CloudRequest{Name: "coder-production", Model: "openai/gpt-oss-20b", Cloud: "runpod", GPU: "L40S", MinReplicas: 1, MaxReplicas: 1}
	if err := request.Validate(); err != nil || request.EndpointName != request.Name {
		t.Fatalf("request=%#v err=%v", request, err)
	}
	request.EndpointName = "Customer Endpoint"
	if err := request.Validate(); err == nil || !strings.Contains(err.Error(), "endpoint_name") {
		t.Fatalf("invalid endpoint name was accepted: %v", err)
	}
}

func TestCloudRequestWithoutEndpointHasNoEndpointName(t *testing.T) {
	request := CloudRequest{Name: "coder-opt-12345678", NoEndpoint: true, Model: "openai/gpt-oss-20b", Cloud: "runpod", GPU: "L40S", MinReplicas: 1, MaxReplicas: 1}
	if err := request.Validate(); err != nil || request.EndpointName != "" || request.PublishedEndpointName() != "" {
		t.Fatalf("request=%#v published=%q err=%v", request, request.PublishedEndpointName(), err)
	}
	request.EndpointName = "coder-production"
	if err := request.Validate(); err == nil || !strings.Contains(err.Error(), "without an endpoint") {
		t.Fatalf("endpoint name was accepted for a deployment without an endpoint: %v", err)
	}
	published := CloudRequest{Name: "coder-production", Model: "openai/gpt-oss-20b", Cloud: "runpod", GPU: "L40S", MinReplicas: 1, MaxReplicas: 1}
	if err := published.Validate(); err != nil || published.PublishedEndpointName() != "coder-production" {
		t.Fatalf("published endpoint=%q err=%v", published.PublishedEndpointName(), err)
	}
}

func TestCloudRequestRequiresExactAdapterForDeclarativeSkyPilotCloud(t *testing.T) {
	request := CloudRequest{Name: "coder-production", Model: "openai/gpt-oss-20b", Cloud: "lambda", ProviderAdapter: "skypilot-lambda", GPU: "H100", MinReplicas: 1, MaxReplicas: 1}
	if err := request.Validate(); err != nil {
		t.Fatalf("configured declarative SkyPilot request was rejected: %v", err)
	}
	for _, adapter := range []string{"", "skypilot", "skypilot-vast"} {
		request.ProviderAdapter = adapter
		if err := request.Validate(); err == nil || !strings.Contains(err.Error(), "not qualified") {
			t.Fatalf("generic cloud with adapter %q did not fail closed: %v", adapter, err)
		}
	}
}

func TestConvergeCancellationDeletesProviderResource(t *testing.T) {
	store := &fakeCloudStore{deployment: domain.Deployment{ID: "deployment-1", Name: "qwen"}, replica: domain.Replica{ID: "replica-1", DeploymentID: "deployment-1", ExternalKey: "deployment-1-r0", ProviderResourceID: "infercrane-deployment-1-r0", LifecycleState: "starting"}}
	provider := &fakeReplicaProvider{observation: provision.Observation{Exists: true, State: "starting"}}
	operation := domain.Operation{ID: "operation-1", LeaseOwner: "worker", LeaseGeneration: 1, RequestJSON: `{"deployment_id":"deployment-1","name":"qwen","model":"Qwen/Qwen3-8B","cloud":"runpod","gpu":"L40S","tenant_id":"global"}`}
	_, err := QualifiedCloudHandlers(store, provider, fakeInspector{})[ConvergeKind+".cancel"](context.Background(), operation)
	if err != nil || provider.deleteCalls != 1 || store.replica.LifecycleState != "deleted" || !store.deleted {
		t.Fatalf("delete_calls=%d replica=%#v deleted=%t err=%v", provider.deleteCalls, store.replica, store.deleted, err)
	}
}

func TestConvergeCancellationWaitsForEventuallyConsistentProviderDelete(t *testing.T) {
	store := &fakeCloudStore{deployment: domain.Deployment{ID: "deployment-1", Name: "qwen"}, replica: domain.Replica{ID: "replica-1", DeploymentID: "deployment-1", ExternalKey: "deployment-1-r0", ProviderResourceID: "infercrane-deployment-1-r0", LifecycleState: "starting"}}
	provider := &fakeReplicaProvider{observation: provision.Observation{Exists: true, State: "deleting"}, deleteLingers: 1}
	operation := domain.Operation{ID: "operation-1", LeaseOwner: "worker", LeaseGeneration: 1, RequestJSON: `{"deployment_id":"deployment-1","name":"qwen","model":"Qwen/Qwen3-8B","cloud":"runpod","gpu":"L40S","tenant_id":"global"}`}
	handler := QualifiedCloudHandlers(store, provider, fakeInspector{})[ConvergeKind+".cancel"]
	_, err := handler(context.Background(), operation)
	var failure operations.Failure
	if !errors.As(err, &failure) || failure.Code != "provider_delete_pending" || !failure.Retryable || store.replica.LifecycleState == "deleted" || store.deleted {
		t.Fatalf("first delete finalized early: failure=%+v replica=%#v deployment_deleted=%t err=%v", failure, store.replica, store.deleted, err)
	}
	if _, err = handler(context.Background(), operation); err != nil || store.replica.LifecycleState != "deleted" || !store.deleted {
		t.Fatalf("delete did not converge after provider absence: replica=%#v deleted=%t err=%v", store.replica, store.deleted, err)
	}
}

func TestRuntimeReadyEvidencePreservesStructuredProviderDetails(t *testing.T) {
	readyAt := time.Date(2026, 8, 23, 12, 0, 0, 0, time.UTC)
	details := withRuntimeReadyEvidence(`{"instance_id":"i-1","startup_evidence":{"current_stage":"runtime_container_started"}}`, readyAt)
	if !strings.Contains(details, `"instance_id":"i-1"`) || !strings.Contains(details, `"current_stage":"runtime_container_started"`) || !strings.Contains(details, `"runtime_ready_at":"2026-08-23T12:00:00Z"`) {
		t.Fatalf("details=%s", details)
	}
	malformed := withRuntimeReadyEvidence("not-json", readyAt)
	if strings.Contains(malformed, "not-json") || !strings.Contains(malformed, `"runtime_ready_at"`) {
		t.Fatalf("malformed provider data was retained: %s", malformed)
	}
}

func TestStartupStageDurationsPreserveOnlyObservedBoundaries(t *testing.T) {
	started := time.Date(2026, 8, 23, 10, 0, 0, 0, time.UTC)
	ready := started.Add(100 * time.Second)
	details := `{"startup_evidence":{"stages":[{"name":"identity_start","at":"2026-08-23T10:00:05Z"},{"name":"identity_ready","at":"2026-08-23T10:00:10Z"},{"name":"image_pull_start","at":"2026-08-23T10:00:20Z"},{"name":"image_pull_complete","at":"2026-08-23T10:00:50Z"},{"name":"runtime_start","at":"2026-08-23T10:00:55Z"},{"name":"runtime_container_started","at":"2026-08-23T10:01:10Z"}]}}`
	var stages map[string]float64
	if err := json.Unmarshal([]byte(startupStageDurations(details, started, ready)), &stages); err != nil {
		t.Fatal(err)
	}
	if stages["deploy_to_ready"] != 100 || stages["identity"] != 5 || stages["image_pull"] != 30 || stages["engine_to_ready"] != 30 {
		t.Fatalf("stages=%#v", stages)
	}
	if _, exists := stages["artifact_cache_attach"]; exists {
		t.Fatalf("unobserved stage was fabricated: %#v", stages)
	}
}

func TestDeleteOfReplicaOnUnregisteredProviderSaysNothingWasTouched(t *testing.T) {
	store := &fakeCloudStore{deployment: domain.Deployment{ID: "deployment-1", Name: "qwen"}, replica: domain.Replica{ID: "replica-1", DeploymentID: "deployment-1", Provider: "retired-adapter", ExternalKey: "deployment-1-r0", ProviderResourceID: "cluster-r0", LifecycleState: "running"}}
	provider := &fakeReplicaProvider{}
	operation := domain.Operation{ID: "operation-1", LeaseOwner: "worker", LeaseGeneration: 1, RequestJSON: `{"deployment_id":"deployment-1","name":"qwen","tenant_id":"global"}`}
	handler := QualifiedCloudHandlers(store, provider, fakeInspector{})[DeleteKind]
	_, err := handler(context.Background(), operation)
	var failure operations.Failure
	if !errors.As(err, &failure) || failure.Code != "provider_backend_unavailable" || failure.Retryable {
		t.Fatalf("failure=%+v err=%v", failure, err)
	}
	for _, want := range []string{"Nothing at the provider was touched", "infercrane delete qwen --forget-unreachable --yes"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not say %q", err, want)
		}
	}
	if provider.deleteCalls != 0 || store.replica.LifecycleState == "deleted" || store.deleted {
		t.Fatalf("refused delete changed state: delete_calls=%d replica=%#v deleted=%t", provider.deleteCalls, store.replica, store.deleted)
	}

	operation.RequestJSON = `{"deployment_id":"deployment-1","name":"qwen","tenant_id":"global","forget_unreachable":true}`
	result, err := handler(context.Background(), operation)
	if err != nil {
		t.Fatal(err)
	}
	if provider.deleteCalls != 0 || store.replica.LifecycleState != "deleted" || !store.deleted {
		t.Fatalf("records-only delete: delete_calls=%d replica=%#v deleted=%t", provider.deleteCalls, store.replica, store.deleted)
	}
	var decoded struct {
		Deleted           bool               `json:"deleted"`
		RecordsOnly       []ForgottenReplica `json:"records_only"`
		ProviderUntouched string             `json:"provider_untouched"`
	}
	if err = json.Unmarshal([]byte(result), &decoded); err != nil {
		t.Fatal(err)
	}
	if !decoded.Deleted || len(decoded.RecordsOnly) != 1 || decoded.RecordsOnly[0] != (ForgottenReplica{Ordinal: 0, Provider: "retired-adapter", ProviderResourceID: "cluster-r0", ExternalKey: "deployment-1-r0"}) || !strings.Contains(decoded.ProviderUntouched, "nothing at the provider was touched") {
		t.Fatalf("result=%s", result)
	}
}

func TestForgetUnreachableStillDeletesReplicasOnARegisteredProvider(t *testing.T) {
	store := &fakeCloudStore{deployment: domain.Deployment{ID: "deployment-1", Name: "qwen"}, replica: domain.Replica{ID: "replica-1", DeploymentID: "deployment-1", ExternalKey: "deployment-1-r0", ProviderResourceID: "infercrane-deployment-1-r0", LifecycleState: "running"}}
	provider := &fakeReplicaProvider{observation: provision.Observation{Exists: true, State: "running"}}
	operation := domain.Operation{ID: "operation-1", LeaseOwner: "worker", LeaseGeneration: 1, RequestJSON: `{"deployment_id":"deployment-1","name":"qwen","tenant_id":"global","forget_unreachable":true}`}
	result, err := QualifiedCloudHandlers(store, provider, fakeInspector{})[DeleteKind](context.Background(), operation)
	if err != nil || provider.deleteCalls != 1 || store.replica.LifecycleState != "deleted" || !store.deleted || result != `{"deleted":true}` {
		t.Fatalf("delete_calls=%d replica=%#v deleted=%t result=%s err=%v", provider.deleteCalls, store.replica, store.deleted, result, err)
	}
}
