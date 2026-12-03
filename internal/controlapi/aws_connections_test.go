package controlapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/computeconnection"
	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/provision"
)

type fakeAWSConnections struct {
	mu       sync.Mutex
	ready    bool
	verified bool
	request  computeconnection.CreateRequest
	tenant   string
	store    *fakeComputeConnections
}

func (f *fakeAWSConnections) ExternalID(tenant string) string { return "infercrane-ext-" + tenant }
func (f *fakeAWSConnections) AWSReady() bool                  { return f.ready }
func (f *fakeAWSConnections) CreateAWS(_ context.Context, tenant string, request computeconnection.CreateRequest) (domain.ComputeConnection, provision.AWSVerification, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tenant, f.request = tenant, request
	verification := provision.AWSVerification{Verified: f.verified, Region: request.Region, Checks: []provision.AWSCheck{{Name: "assume_role", State: "passed"}, {Name: "external_id_required", State: map[bool]string{true: "passed", false: "failed"}[f.verified]}}}
	if !f.verified {
		return domain.ComputeConnection{}, verification, computeconnection.ErrAWSNotVerified{Verification: verification}
	}
	f.store.item = domain.ComputeConnection{ID: "aws-connection-1", TenantID: tenant, Name: request.Name, Provider: "aws", Adapter: "aws-ec2", Status: "verified", VerifiedAt: time.Now().UTC()}
	return f.store.item, verification, nil
}
func (f *fakeAWSConnections) VerifyAWS(_ context.Context, tenant, id string) (domain.ComputeConnection, provision.AWSVerification, error) {
	if f.store.item.TenantID != tenant || f.store.item.ID != id {
		return domain.ComputeConnection{}, provision.AWSVerification{}, domain.ErrNotFound
	}
	return f.store.item, provision.AWSVerification{Verified: true, Region: "us-east-1", Quotas: map[string]int{"G": 8}}, nil
}

func awsTestAPI() (API, *fakeAWSConnections) {
	store := &fakeStore{principal: domain.Principal{ID: "member-1", TenantID: "tenant-1", Name: "member", Role: "admin", Scopes: []string{"read", "deploy", "manage_secrets"}}}
	connections := &fakeComputeConnections{}
	aws := &fakeAWSConnections{ready: true, verified: true, store: connections}
	return API{Store: store, Authenticator: store, ComputeConnections: connections, AWSConnections: aws,
		AWSConnectionPrincipalARN: "arn:aws:iam::111122223333:user/infercrane-control-plane",
		AWSConnectionTemplateURL:  "https://infercrane-public.s3.amazonaws.com/aws/infercrane-connection-v1.yaml",
		ComputeProviders:          []ComputeProvider{{ID: "aws", Label: "AWS", State: "unavailable", BillingModes: []string{"provider_account"}}}}, aws
}

func callAPI(t *testing.T, api API, method, path, body string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer tenant-session")
	request.Header.Set("Idempotency-Key", "aws-connection-test")
	response := httptest.NewRecorder()
	api.Handler().ServeHTTP(response, request)
	var decoded map[string]any
	_ = json.Unmarshal(response.Body.Bytes(), &decoded)
	return response, decoded
}

func TestAWSSetupGivesAQuickCreateLinkWithTheWorkspaceExternalID(t *testing.T) {
	api, _ := awsTestAPI()
	response, body := callAPI(t, api, http.MethodGet, "/api/v1/compute/connections/aws-setup?region=eu-central-1", "")
	if response.Code != http.StatusOK || body["state"] != "ready" || body["external_id"] != "infercrane-ext-tenant-1" || body["region"] != "eu-central-1" {
		t.Fatalf("status=%d body=%v", response.Code, body)
	}
	link, err := url.Parse(body["quick_create_url"].(string))
	if err != nil || link.Host != "eu-central-1.console.aws.amazon.com" || !strings.HasPrefix(link.Fragment, "/stacks/quickcreate?") {
		t.Fatalf("link=%v", body["quick_create_url"])
	}
	params, _ := url.ParseQuery(strings.TrimPrefix(link.Fragment, "/stacks/quickcreate?"))
	if params.Get("param_ExternalId") != "infercrane-ext-tenant-1" || params.Get("param_InferCranePrincipalArn") != api.AWSConnectionPrincipalARN || params.Get("templateURL") != api.AWSConnectionTemplateURL || params.Get("stackName") != "InferCrane-Connection" {
		t.Fatalf("params=%v", params)
	}
	if response, _ := callAPI(t, api, http.MethodGet, "/api/v1/compute/connections/aws-setup?region=Frankfurt", ""); response.Code != http.StatusBadRequest {
		t.Fatalf("bad region status=%d", response.Code)
	}
	for name, change := range map[string]func(*API){
		"no storage":  func(a *API) { a.ComputeConnections = nil },
		"no identity": func(a *API) { a.AWSConnections = nil },
		"no template": func(a *API) { a.AWSConnectionTemplateURL = "" },
	} {
		api, _ := awsTestAPI()
		change(&api)
		response, body := callAPI(t, api, http.MethodGet, "/api/v1/compute/connections/aws-setup", "")
		if response.Code != http.StatusOK || body["state"] != "unavailable" || body["reason"] == "" || body["external_id"] != nil {
			t.Fatalf("%s: status=%d body=%v", name, response.Code, body)
		}
	}
}

func TestCreatingAnAWSConnectionReturnsEveryCheck(t *testing.T) {
	api, aws := awsTestAPI()
	response, body := callAPI(t, api, http.MethodPost, "/api/v1/compute/connections", `{"name":"prod-aws","provider":"aws","role_arn":"arn:aws:iam::123456789012:role/InferCrane","region":"us-east-1","subnet_ids":["subnet-0123abcd"]}`)
	if response.Code != http.StatusCreated || aws.tenant != "tenant-1" || aws.request.RoleARN != "arn:aws:iam::123456789012:role/InferCrane" || aws.request.SubnetIDs[0] != "subnet-0123abcd" {
		t.Fatalf("status=%d body=%v", response.Code, body)
	}
	connection := body["connection"].(map[string]any)
	verification := body["verification"].(map[string]any)
	if connection["provider"] != "aws" || connection["adapter"] != "aws-ec2" || verification["verified"] != true || len(verification["checks"].([]any)) != 2 {
		t.Fatalf("body=%v", body)
	}

	api, aws = awsTestAPI()
	aws.verified = false
	response, body = callAPI(t, api, http.MethodPost, "/api/v1/compute/connections", `{"name":"prod-aws","provider":"aws","role_arn":"arn:aws:iam::123456789012:role/InferCrane","region":"us-east-1"}`)
	if response.Code != http.StatusUnprocessableEntity || body["error"].(map[string]any)["code"] != "verification_failed" || body["verification"].(map[string]any)["verified"] != false {
		t.Fatalf("status=%d body=%v", response.Code, body)
	}

	api, _ = awsTestAPI()
	api.AWSConnections = nil
	if response, _ := callAPI(t, api, http.MethodPost, "/api/v1/compute/connections", `{"name":"prod-aws","provider":"aws","role_arn":"arn:aws:iam::123456789012:role/InferCrane","region":"us-east-1"}`); response.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d", response.Code)
	}
}

func TestReverifyingAnAWSConnectionReadsItAgain(t *testing.T) {
	api, _ := awsTestAPI()
	if response, _ := callAPI(t, api, http.MethodPost, "/api/v1/compute/connections", `{"name":"prod-aws","provider":"aws","role_arn":"arn:aws:iam::123456789012:role/InferCrane","region":"us-east-1"}`); response.Code != http.StatusCreated {
		t.Fatalf("create status=%d", response.Code)
	}
	response, body := callAPI(t, api, http.MethodPost, "/api/v1/compute/connections/aws-connection-1/verify", "")
	if response.Code != http.StatusOK || body["verification"].(map[string]any)["quota_vcpus"].(map[string]any)["G"] != float64(8) {
		t.Fatalf("status=%d body=%v", response.Code, body)
	}
	if response, _ := callAPI(t, api, http.MethodPost, "/api/v1/compute/connections/missing/verify", ""); response.Code != http.StatusNotFound {
		t.Fatalf("missing status=%d", response.Code)
	}
	api.ComputeConnections.(*fakeComputeConnections).item.Provider = "runpod"
	if response, _ := callAPI(t, api, http.MethodPost, "/api/v1/compute/connections/aws-connection-1/verify", ""); response.Code != http.StatusUnprocessableEntity {
		t.Fatalf("runpod status=%d", response.Code)
	}
}

// A connected AWS account proves access and quota, but no GPU server starts in
// it from the hosted control plane yet; the refusal says so before any work.
func TestADeploymentOnAConnectedAWSAccountIsRefusedPlainly(t *testing.T) {
	api, _ := awsTestAPI()
	api.ComputeConnections.(*fakeComputeConnections).item = domain.ComputeConnection{ID: "aws-connection-1", TenantID: "tenant-1", Name: "prod-aws", Provider: "aws", Adapter: "aws-ec2", Status: "verified"}
	response, body := callAPI(t, api, http.MethodPost, "/api/v1/deployments", `{"name":"qwen","model":"Qwen/Qwen3-8B","cloud":"aws","region":"us-east-1","gpu":"L4","min_replicas":1,"max_replicas":1,"compute_connection_id":"aws-connection-1"}`)
	envelope, _ := body["error"].(map[string]any)
	if response.Code != http.StatusConflict || envelope["code"] != "compute_connection_launch_unavailable" || !strings.Contains(envelope["message"].(string), "connected and checked") {
		t.Fatalf("status=%d body=%v", response.Code, body)
	}
	if store := api.Store.(*fakeStore); store.created {
		t.Fatal("a deployment was stored")
	}
}
