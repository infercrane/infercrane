package controlapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/infercrane/infercrane/internal/domain"
)

// A workspace with no compute of its own is told what is missing and the one
// place that fixes it, not the generic advice for a conflict.
func TestDeploymentRefusalNamesTheMissingComputeAndItsFix(t *testing.T) {
	tenant := func() *fakeStore {
		return &fakeStore{principal: domain.Principal{ID: "member-1", TenantID: "tenant-1", Name: "member", Role: "admin", Scopes: []string{"read", "deploy"}}}
	}
	runpod := []ComputeProvider{{ID: "runpod", Label: "RunPod", Mode: "control-plane", State: "ready", BillingModes: []string{"provider_account"}}}
	aws := []ComputeProvider{{ID: "aws", Label: "AWS", State: "ready", BillingModes: []string{"provider_account"}}}
	refusal := func(t *testing.T, api API, body string) (message, remediation string) {
		t.Helper()
		request := httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer tenant-session")
		request.Header.Set("Idempotency-Key", "refusal-wording")
		response := httptest.NewRecorder()
		api.Handler().ServeHTTP(response, request)
		var envelope struct {
			Error struct {
				Code, Category, Message, Remediation string
				Retryable                            bool
			} `json:"error"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
			t.Fatal(err)
		}
		if response.Code != http.StatusConflict || envelope.Error.Code != "compute_connection_required" || envelope.Error.Category != "conflict" || envelope.Error.Retryable {
			t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
		}
		for _, jargon := range []string{"provider-account", "tenant compute connection", "durable operations", "idempotency key"} {
			if strings.Contains(envelope.Error.Message+envelope.Error.Remediation, jargon) {
				t.Fatalf("the refusal still says %q: %s", jargon, response.Body.String())
			}
		}
		return envelope.Error.Message, envelope.Error.Remediation
	}
	const deployment = `{"name":"qwen","model":"Qwen/Qwen3-8B","cloud":"%s","region":"eu-central-1","gpu":"L40S","min_replicas":1,"max_replicas":1%s}`
	body := func(cloud, extra string) string {
		return strings.Replace(strings.Replace(deployment, "%s", cloud, 1), "%s", extra, 1)
	}

	// RunPod, where a workspace can connect its own account.
	store := tenant()
	message, remediation := refusal(t, API{Store: store, Authenticator: store, ComputeProviders: runpod, ComputeConnections: &fakeComputeConnections{}}, body("runpod", ""))
	if !strings.Contains(message, "No RunPod account is connected") || !strings.Contains(remediation, "Settings → Connections") || !strings.Contains(remediation, "--compute-connection NAME") {
		t.Fatalf("runpod: %q / %q", message, remediation)
	}
	// Another cloud: only the operator can open it, or the workspace uses RunPod.
	store = tenant()
	message, remediation = refusal(t, API{Store: store, Authenticator: store, ComputeProviders: aws, ComputeConnections: &fakeComputeConnections{}}, body("aws", ""))
	if !strings.Contains(message, "no compute of its own on aws") || !strings.Contains(remediation, "--cloud runpod --compute-connection NAME") || !strings.Contains(remediation, "operator") {
		t.Fatalf("aws: %q / %q", message, remediation)
	}
	// A control plane that cannot store a key must not send people to connect one.
	store = tenant()
	message, remediation = refusal(t, API{Store: store, Authenticator: store, ComputeProviders: runpod}, body("runpod", ""))
	if !strings.Contains(message, "cannot store compute connections") || strings.Contains(remediation, "Settings → Connections") || !strings.Contains(remediation, "INFERCRANE_CREDENTIAL_ENCRYPTION_KEY") {
		t.Fatalf("no storage: %q / %q", message, remediation)
	}
	// Prepaid GPUs that are not open are refused as such, with the path that works.
	store = tenant()
	message, remediation = refusal(t, API{Store: store, Authenticator: store, ComputeProviders: runpod, ComputeConnections: &fakeComputeConnections{}}, body("runpod", `,"billing_mode":"customer_wallet","managed_runtime_seconds":3600`))
	if !strings.Contains(message, "Prepaid GPUs (InferCrane Cloud) are not open") || !strings.Contains(remediation, "your own RunPod account") || !strings.Contains(remediation, "--compute-connection NAME") {
		t.Fatalf("prepaid: %q / %q", message, remediation)
	}
}
