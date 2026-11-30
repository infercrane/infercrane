package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"testing"

	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/integration"
	"github.com/infercrane/infercrane/internal/operations"
	"github.com/infercrane/infercrane/internal/provision"
	"github.com/infercrane/infercrane/internal/support"
)

// orderedReplicaStore lists replicas by ordinal and records target deletes.
type orderedReplicaStore struct {
	*fakeCloudStore
	targetsDeleted []string
}

func (s *orderedReplicaStore) ReplicasForDeployment(ctx context.Context, tenant, deployment string) ([]domain.Replica, error) {
	replicas, err := s.fakeCloudStore.ReplicasForDeployment(ctx, tenant, deployment)
	sort.Slice(replicas, func(i, j int) bool { return replicas[i].Ordinal < replicas[j].Ordinal })
	return replicas, err
}

func (s *orderedReplicaStore) DeleteProvisionedTargetByURL(_ context.Context, _, url, provider string) error {
	s.targetsDeleted = append(s.targetsDeleted, provider+" "+url)
	return nil
}

func decodeForgotten(t *testing.T, result string) []ForgottenReplica {
	t.Helper()
	var decoded struct {
		RecordsOnly []ForgottenReplica `json:"records_only"`
	}
	if err := json.Unmarshal([]byte(result), &decoded); err != nil {
		t.Fatalf("result %q: %v", result, err)
	}
	return decoded.RecordsOnly
}

// The forgotten replica is marked deleted in attempt 1, which then waits for
// the reachable replica's provider delete. Attempt 2 must still report it,
// and still remove its target.
func TestForgottenReplicaIsReportedWhenTheDeleteFinishesOnALaterAttempt(t *testing.T) {
	store := &orderedReplicaStore{fakeCloudStore: &fakeCloudStore{deployment: domain.Deployment{ID: "deployment-1", Name: "qwen"}, replicas: map[string]domain.Replica{
		"replica-0": {ID: "replica-0", DeploymentID: "deployment-1", Ordinal: 0, Provider: "retired-adapter", ExternalKey: "deployment-1-r0", ProviderResourceID: "cluster-r0", Endpoint: "https://r0.invalid", ProviderDetails: `{"region":"eu"}`, LifecycleState: "running"},
		"replica-1": {ID: "replica-1", DeploymentID: "deployment-1", Ordinal: 1, Provider: "skypilot", ExternalKey: "deployment-1-r1", ProviderResourceID: "infercrane-deployment-1-r1", Endpoint: "https://r1.invalid", LifecycleState: "running"},
	}}}
	provider := &fakeReplicaProvider{observation: provision.Observation{Exists: true, State: "deleting"}, deleteLingers: 1}
	operation := domain.Operation{ID: "operation-1", LeaseOwner: "worker", LeaseGeneration: 1, RequestJSON: `{"deployment_id":"deployment-1","name":"qwen","tenant_id":"global","forget_unreachable":true}`}
	handler := QualifiedCloudHandlers(store, provider, fakeInspector{})[DeleteKind]

	_, err := handler(context.Background(), operation)
	var failure operations.Failure
	if !errors.As(err, &failure) || failure.Code != "provider_delete_pending" || store.replicas["replica-0"].LifecycleState != "deleted" || store.deleted {
		t.Fatalf("attempt 1: failure=%+v replicas=%+v deleted=%t err=%v", failure, store.replicas, store.deleted, err)
	}
	if endpoint, marked := recordsOnlyMark(store.replicas["replica-0"].ProviderDetails); !marked || endpoint != "https://r0.invalid" || !strings.Contains(store.replicas["replica-0"].ProviderDetails, `"region":"eu"`) {
		t.Fatalf("records-only mark not persisted: %s", store.replicas["replica-0"].ProviderDetails)
	}
	// MarkReplicaDeleted clears the endpoint, as the store does.
	cleared := store.replicas["replica-0"]
	cleared.Endpoint = ""
	store.replicas["replica-0"] = cleared

	result, err := handler(context.Background(), operation)
	if err != nil || !store.deleted || provider.deleteCalls != 2 {
		t.Fatalf("attempt 2: result=%s deleted=%t delete_calls=%d err=%v", result, store.deleted, provider.deleteCalls, err)
	}
	forgotten := decodeForgotten(t, result)
	if len(forgotten) != 1 || forgotten[0] != (ForgottenReplica{Ordinal: 0, Provider: "retired-adapter", ProviderResourceID: "cluster-r0", ExternalKey: "deployment-1-r0"}) {
		t.Fatalf("attempt 2 lost the forgotten replica: %s", result)
	}
	if !strings.Contains(strings.Join(store.targetsDeleted, ","), "retired-adapter https://r0.invalid") {
		t.Fatalf("forgotten replica's target was not removed: %v", store.targetsDeleted)
	}
}

// With two backends registered, a replica created before provider identity
// was persisted may be on either; it is never forgotten.
func TestForgetUnreachableRefusesAReplicaWithNoRecordedProvider(t *testing.T) {
	store := &fakeCloudStore{deployment: domain.Deployment{ID: "deployment-1", Name: "qwen"}, replica: domain.Replica{ID: "replica-1", DeploymentID: "deployment-1", ExternalKey: "deployment-1-r0", LifecycleState: "running"}}
	provider := &fakeReplicaProvider{}
	backends, err := NewReplicaBackends(
		ReplicaBackend{Name: "skypilot", Cloud: "runpod", Runtime: support.DefaultRuntime, Profile: builtinElasticProfile("skypilot", "runpod"), Provider: provider},
		ReplicaBackend{Name: "second-adapter", Cloud: "runpod", Runtime: support.DefaultRuntime, Profile: builtinElasticProfile("second-adapter", "runpod"), Provider: provider, Default: true},
	)
	if err != nil {
		t.Fatal(err)
	}
	runtimes, err := integration.NewRuntimeBackends(integration.RuntimeBackend{Profile: builtinRuntimeProfile(support.DefaultRuntime), Inspector: fakeInspector{}})
	if err != nil {
		t.Fatal(err)
	}
	operation := domain.Operation{ID: "operation-1", LeaseOwner: "worker", LeaseGeneration: 1, RequestJSON: `{"deployment_id":"deployment-1","name":"qwen","tenant_id":"global","forget_unreachable":true}`}
	_, err = CloudHandlersWithBackends(store, backends, runtimes)[DeleteKind](context.Background(), operation)
	var failure operations.Failure
	if !errors.As(err, &failure) || failure.Code != "provider_backend_ambiguous" || failure.Retryable || !strings.Contains(err.Error(), "no recorded provider") {
		t.Fatalf("failure=%+v err=%v", failure, err)
	}
	if store.replica.LifecycleState == "deleted" || store.deleted || provider.deleteCalls != 0 {
		t.Fatalf("ambiguous replica was changed: replica=%+v deleted=%t", store.replica, store.deleted)
	}
}
