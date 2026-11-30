package controlapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/store"
	"github.com/infercrane/infercrane/internal/workflows"
)

// stalledDeleteStore is a store whose deployment "qwen" no longer resolves
// because an earlier delete withdrew it and then failed.
type stalledDeleteStore struct {
	*fakeStore
	stalled     store.StalledDeploymentDelete
	stalledErr  error
	lookupKinds []string
	resubmitted domain.Operation
	// replayed is the operation an earlier request with the same
	// Idempotency-Key created.
	replayed domain.Operation
}

func (s *stalledDeleteStore) ResolveForTenant(context.Context, string, string) (domain.ResolvedDeployment, error) {
	return domain.ResolvedDeployment{}, domain.ErrNotFound
}

func (s *stalledDeleteStore) StalledDeploymentDeleteForTenant(_ context.Context, _, _ string, kinds []string) (store.StalledDeploymentDelete, error) {
	s.lookupKinds = kinds
	return s.stalled, s.stalledErr
}

func (s *stalledDeleteStore) ResubmitDeploymentDelete(_ context.Context, _, name, _ string, operation domain.Operation) (store.DeploymentDeletion, error) {
	if s.replayed.ID != "" {
		return store.DeploymentDeletion{Operation: s.replayed}, nil
	}
	operation.ID, operation.Status, operation.ResourceName = "retry-1", "pending", name
	s.resubmitted = operation
	return store.DeploymentDeletion{Operation: operation, Created: true}, nil
}

func deleteDeploymentAt(t *testing.T, apiStore Store, path string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodDelete, path, nil)
	request.Header.Set("Authorization", "Bearer secret")
	request.Header.Set("Idempotency-Key", "delete-qwen")
	response := httptest.NewRecorder()
	(API{Store: apiStore, APIKey: "secret"}).Handler().ServeHTTP(response, request)
	return response
}

func decodedDeleteRequest(t *testing.T, operation domain.Operation) workflows.DeleteRequest {
	t.Helper()
	var request workflows.DeleteRequest
	if err := json.Unmarshal([]byte(operation.RequestJSON), &request); err != nil {
		t.Fatal(err)
	}
	return request
}

func TestDeleteCarriesForgetUnreachableIntoTheOperation(t *testing.T) {
	fake := &fakeStore{created: true}
	response := deleteDeploymentAt(t, fake, "/api/v1/deployments/qwen?forget_unreachable=true")
	if response.Code != http.StatusAccepted || !decodedDeleteRequest(t, fake.operation).ForgetUnreachable {
		t.Fatalf("response=%d %s operation=%#v", response.Code, response.Body.String(), fake.operation)
	}
	fake = &fakeStore{created: true}
	if response = deleteDeploymentAt(t, fake, "/api/v1/deployments/qwen"); response.Code != http.StatusAccepted || decodedDeleteRequest(t, fake.operation).ForgetUnreachable {
		t.Fatalf("plain delete forgot unreachable replicas: %s", fake.operation.RequestJSON)
	}
	for _, value := range []string{"yes", "1", ""} {
		fake = &fakeStore{created: true}
		if response = deleteDeploymentAt(t, fake, "/api/v1/deployments/qwen?forget_unreachable="+value); response.Code != http.StatusBadRequest || fake.operation.ID != "" {
			t.Fatalf("forget_unreachable=%q: response=%d %s", value, response.Code, response.Body.String())
		}
	}
}

// A delete that failed after it withdrew routing (for example because the
// deployment's provider has no backend in this control plane) can be
// retried, with the same cleanup kind.
func TestDeleteRetriesAStalledDeleteWithItsOwnKind(t *testing.T) {
	stalled := &stalledDeleteStore{fakeStore: &fakeStore{}, stalled: store.StalledDeploymentDelete{DeploymentID: "deployment-7", Kind: workflows.DeleteKind}}
	response := deleteDeploymentAt(t, stalled, "/api/v1/deployments/qwen?forget_unreachable=true")
	if response.Code != http.StatusAccepted || response.Header().Get("Location") != "/api/v1/operations/retry-1" {
		t.Fatalf("response=%d %s", response.Code, response.Body.String())
	}
	request := decodedDeleteRequest(t, stalled.resubmitted)
	if stalled.resubmitted.Kind != workflows.DeleteKind || stalled.resubmitted.IdempotencyKey != "delete-qwen" || request.DeploymentID != "deployment-7" || request.Name != "qwen" || !request.ForgetUnreachable {
		t.Fatalf("resubmitted=%#v request=%#v", stalled.resubmitted, request)
	}
	if !slices.Equal(stalled.lookupKinds, []string{workflows.DeleteKind, workflows.ServerlessDeleteKind}) {
		t.Fatalf("stalled lookup kinds=%v", stalled.lookupKinds)
	}
	var body map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || body["retried_stalled_delete"] != true {
		t.Fatalf("body=%s err=%v", response.Body.String(), err)
	}
}

func TestDeleteOfAnUnknownDeploymentIsStillNotFound(t *testing.T) {
	stalled := &stalledDeleteStore{fakeStore: &fakeStore{}, stalledErr: domain.ErrNotFound}
	if response := deleteDeploymentAt(t, stalled, "/api/v1/deployments/qwen"); response.Code != http.StatusNotFound || stalled.resubmitted.Kind != "" {
		t.Fatalf("response=%d %s", response.Code, response.Body.String())
	}
}

// Replaying the Idempotency-Key of the delete that failed returns that
// operation as it is, not a retry that never happened.
func TestReplayedKeyOfTheFailedDeleteIsNotReportedAsARetry(t *testing.T) {
	stalled := &stalledDeleteStore{fakeStore: &fakeStore{}, stalled: store.StalledDeploymentDelete{DeploymentID: "deployment-7", Kind: workflows.DeleteKind}, replayed: domain.Operation{ID: "failed-1", Kind: workflows.DeleteKind, Status: "failed", ErrorCode: "provider_backend_unavailable"}}
	response := deleteDeploymentAt(t, stalled, "/api/v1/deployments/qwen")
	var body map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	operation, _ := body["operation"].(map[string]any)
	if response.Code != http.StatusAccepted || body["created"] != false || body["retried_stalled_delete"] != nil || operation["id"] != "failed-1" || operation["status"] != "failed" {
		t.Fatalf("response=%d %s", response.Code, response.Body.String())
	}
}

func TestForgetUnreachableIsRefusedForServerlessDeletes(t *testing.T) {
	stalled := &stalledDeleteStore{fakeStore: &fakeStore{}, stalled: store.StalledDeploymentDelete{DeploymentID: "deployment-7", Kind: workflows.ServerlessDeleteKind}}
	if response := deleteDeploymentAt(t, stalled, "/api/v1/deployments/qwen?forget_unreachable=true"); response.Code != http.StatusBadRequest || stalled.resubmitted.Kind != "" {
		t.Fatalf("stalled serverless: response=%d %s", response.Code, response.Body.String())
	}
	if response := deleteDeploymentAt(t, stalled, "/api/v1/deployments/qwen"); response.Code != http.StatusAccepted || stalled.resubmitted.Kind != workflows.ServerlessDeleteKind {
		t.Fatalf("stalled serverless retry without the flag: response=%d %s", response.Code, response.Body.String())
	}
	cancelled := domain.Operation{ID: "deploy-1", Kind: workflows.ServerlessConvergeKind, Status: "cancelled"}
	fake := &fakeStore{created: true, deleteCancelled: &cancelled, activeOperation: domain.Operation{ID: "deploy-1", Kind: workflows.ServerlessConvergeKind, Status: "waiting"}}
	if response := deleteDeploymentAt(t, fake, "/api/v1/deployments/qwen?forget_unreachable=true"); response.Code != http.StatusBadRequest || fake.operation.ID != "" {
		t.Fatalf("serverless: response=%d %s operation=%#v", response.Code, response.Body.String(), fake.operation)
	}
}
