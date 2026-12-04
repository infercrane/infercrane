package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/admission"
	"github.com/infercrane/infercrane/internal/contextpassport"
	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/openrouterprovider"
	"github.com/infercrane/infercrane/internal/routes"
	"github.com/infercrane/infercrane/internal/runtimecontract"
)

type fakeAuthenticator struct{ principal domain.Principal }

func (f fakeAuthenticator) AuthenticatePrincipal(context.Context, string) (domain.Principal, error) {
	return f.principal, nil
}

type roundTripper func(*http.Request) (*http.Response, error)

func (fn roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

type oneRequestBudget struct{ remaining int }

func (b *oneRequestBudget) Authorize(policy string) (domain.ExternalBudgetLease, error) {
	if policy == "policy" && b.remaining > 0 {
		b.remaining--
		return domain.ExternalBudgetLease{PolicyID: policy, Requests: 1, ReservedCostMicrousd: 100, MaxRequestCostMicrousd: 100}, nil
	}
	return domain.ExternalBudgetLease{}, errors.New("exhausted")
}

type captureManagedBilling struct {
	authorizeErr error
	authorized   int
	settled      int
	released     int
	requestIDs   []string
	settlement   domain.ManagedUsageSettlement
}

func (b *captureManagedBilling) AuthorizeManagedUsage(_ context.Context, tenant, binding, request, supplier, model string) (domain.ManagedUsageAuthorization, error) {
	if b.authorizeErr != nil {
		return domain.ManagedUsageAuthorization{}, b.authorizeErr
	}
	if tenant == "" || binding == "" || request == "" || supplier == "" || model == "" {
		return domain.ManagedUsageAuthorization{}, errors.New("missing authorization identity")
	}
	b.authorized++
	b.requestIDs = append(b.requestIDs, request)
	return domain.ManagedUsageAuthorization{Required: true, ReservationID: request, ReservedMicrousd: 100}, nil
}

func (b *captureManagedBilling) SettleManagedUsage(_ context.Context, _ string, _ string, settlement domain.ManagedUsageSettlement) (domain.ManagedUsageReservation, error) {
	b.settled++
	b.settlement = settlement
	return domain.ManagedUsageReservation{State: "settled"}, nil
}

func (b *captureManagedBilling) ReleaseManagedUsage(context.Context, string, string, string) error {
	b.released++
	return nil
}

type denyRequestQuota struct{ tenant string }

func (d *denyRequestQuota) Authorize(tenant string) error {
	d.tenant = tenant
	return errors.New("exhausted")
}

type delayedAdmission struct{ delay time.Duration }

func (d delayedAdmission) Acquire(ctx context.Context, _ admission.Request) (func(), error) {
	timer := time.NewTimer(d.delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return func() {}, nil
	}
}

func (delayedAdmission) RetryBudget(string) int              { return 0 }
func (delayedAdmission) RequestTimeout(string) time.Duration { return 0 }

type captureRecorder struct {
	mu         sync.Mutex
	record     domain.InferenceRecord
	contextErr error
}

func (c *captureRecorder) RecordRequest(ctx context.Context, record domain.InferenceRecord) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.record = record
	c.contextErr = ctx.Err()
	return nil
}

func TestCompletionRewritesAlias(t *testing.T) {
	client := &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		if got := r.Header.Get("Accept-Encoding"); got != "identity" {
			t.Errorf("accept-encoding = %q, want identity", got)
		}
		if !validTraceParent.MatchString(r.Header.Get("traceparent")) {
			t.Errorf("invalid traceparent %q", r.Header.Get("traceparent"))
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["model"] != "upstream-model" {
			t.Errorf("model = %v", body["model"])
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: [DONE]\n\n"))}, nil
	})}
	directory := routes.New()
	directory.Put(routes.Snapshot{DeploymentID: "d1", Alias: "alias", UpstreamModel: "upstream-model", RouterURL: "http://router"})
	handler := (&Gateway{Routes: directory, APIKey: "secret", Client: client}).Handler()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"alias","messages":[]}`))
	req.Header.Set("Authorization", "Bearer secret")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	if recorder.Code != 200 {
		t.Fatalf("status = %d", recorder.Code)
	}
	if !validTraceParent.MatchString(recorder.Header().Get("traceparent")) {
		t.Fatalf("response traceparent=%q", recorder.Header().Get("traceparent"))
	}
}

func TestEndpointRestrictedInferenceCredentialCannotEnumerateOrInvokeOtherAlias(t *testing.T) {
	called := ""
	client := &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		called = r.URL.Host
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"choices":[]}`))}, nil
	})}
	directory := routes.New()
	directory.Put(routes.Snapshot{TenantID: "team", DeploymentID: "allowed", Alias: "coder-production", UpstreamModel: "coder", RouterURL: "http://allowed"})
	directory.Put(routes.Snapshot{TenantID: "team", DeploymentID: "other", Alias: "finance-production", UpstreamModel: "finance", RouterURL: "http://other"})
	principal := domain.Principal{ID: "sandbox", TenantID: "team", Role: "viewer", Kind: "inference_token", Scopes: []string{"read"}, EndpointNames: []string{"coder-production"}}
	handler := (&Gateway{Routes: directory, Authenticator: fakeAuthenticator{principal: principal}, Client: client}).Handler()

	modelsRequest := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	modelsRequest.Header.Set("Authorization", "Bearer sandbox-token")
	modelsResponse := httptest.NewRecorder()
	handler.ServeHTTP(modelsResponse, modelsRequest)
	if modelsResponse.Code != http.StatusOK || !strings.Contains(modelsResponse.Body.String(), "coder-production") || strings.Contains(modelsResponse.Body.String(), "finance-production") {
		t.Fatalf("models status=%d body=%s", modelsResponse.Code, modelsResponse.Body.String())
	}

	denied := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"finance-production","messages":[]}`))
	denied.Header.Set("Authorization", "Bearer sandbox-token")
	deniedResponse := httptest.NewRecorder()
	handler.ServeHTTP(deniedResponse, denied)
	if deniedResponse.Code != http.StatusForbidden || called != "" {
		t.Fatalf("denied status=%d called=%q body=%s", deniedResponse.Code, called, deniedResponse.Body.String())
	}

	allowed := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"coder-production","messages":[]}`))
	allowed.Header.Set("Authorization", "Bearer sandbox-token")
	allowedResponse := httptest.NewRecorder()
	handler.ServeHTTP(allowedResponse, allowed)
	if allowedResponse.Code != http.StatusOK || called != "allowed" {
		t.Fatalf("allowed status=%d called=%q body=%s", allowedResponse.Code, called, allowedResponse.Body.String())
	}
}

func TestContextPassportAffinityHitsAndFallsBackWithoutDatabaseLookup(t *testing.T) {
	selected := make(chan string, 2)
	client := &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		selected <- r.URL.Host
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"choices":[]}`))}, nil
	})}
	directory := routes.New()
	directory.PublishEndpoint(routes.EndpointRoute{TenantID: "global", Alias: "coder", RoutingPolicy: "manual", Routes: []routes.Snapshot{
		{TenantID: "global", Alias: "coder", BindingID: "active", RouterURL: "http://active", UpstreamModel: "model"},
		{TenantID: "global", Alias: "coder", BindingID: "preferred", RouterURL: "http://preferred", UpstreamModel: "model"},
	}})
	passports := contextpassport.New()
	passports.Put(contextpassport.Hint{ID: "session", TenantID: "global", SubjectID: "coder", PreferredBindingID: "preferred", ExpiresAt: time.Now().Add(time.Hour)})
	handler := (&Gateway{Routes: directory, APIKey: "secret", Client: client, ContextPassports: passports}).Handler()
	invoke := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"coder","messages":[]}`))
		req.Header.Set("Authorization", "Bearer secret")
		req.Header.Set("X-InferCrane-Context-Passport", "session")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		return response
	}
	response := invoke()
	if host := <-selected; host != "preferred" {
		t.Fatalf("selected=%s", host)
	}
	if response.Header().Get("X-InferCrane-Affinity") != "hit" {
		t.Fatalf("affinity=%q", response.Header().Get("X-InferCrane-Affinity"))
	}
	directory.PublishEndpoint(routes.EndpointRoute{TenantID: "global", Alias: "coder", RoutingPolicy: "manual", Routes: []routes.Snapshot{{TenantID: "global", Alias: "coder", BindingID: "active", RouterURL: "http://active", UpstreamModel: "model"}}})
	response = invoke()
	if host := <-selected; host != "active" {
		t.Fatalf("fallback selected=%s", host)
	}
	if response.Header().Get("X-InferCrane-Affinity") != "fallback" {
		t.Fatalf("fallback affinity=%q", response.Header().Get("X-InferCrane-Affinity"))
	}
}

func TestReplayShapeHashesSessionAndPrefixWithoutContent(t *testing.T) {
	client := &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"usage":{"prompt_tokens":12,"completion_tokens":3},"choices":[]}`))}, nil
	})}
	directory := routes.New()
	directory.Put(routes.Snapshot{DeploymentID: "d1", Alias: "alias", UpstreamModel: "model", RouterURL: "http://router"})
	recorder := &captureRecorder{}
	handler := (&Gateway{Routes: directory, APIKey: "secret", Client: client, Recorder: recorder}).Handler()
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"alias","messages":[{"role":"system","content":"private policy"},{"role":"user","content":"hello"}]}`))
	request.Header.Set("Authorization", "Bearer secret")
	request.Header.Set("X-InferCrane-Session-ID", "session-raw")
	request.Header.Set("X-InferCrane-Parent-Session-ID", "parent-raw")
	request.Header.Set("X-InferCrane-Tool-Pause-MS", "25.5")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	record := recorder.record
	if response.Code != 200 || len(record.SessionIDHash) != 64 || len(record.ParentSessionIDHash) != 64 || len(record.SharedPrefixHash) != 64 || record.ToolPauseMS == nil || *record.ToolPauseMS != 25.5 {
		t.Fatalf("status=%d record=%#v", response.Code, record)
	}
	encoded, _ := json.Marshal(record)
	if strings.Contains(string(encoded), "private policy") || strings.Contains(string(encoded), "session-raw") || strings.Contains(string(encoded), "parent-raw") {
		t.Fatalf("raw replay content persisted: %s", encoded)
	}
}

func TestCompletionEnforcesTenantQuotaBeforeUpstream(t *testing.T) {
	upstreamCalled := false
	client := &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
		upstreamCalled = true
		return nil, errors.New("must not be called")
	})}
	directory := routes.New()
	directory.Put(routes.Snapshot{TenantID: "team", DeploymentID: "d1", Alias: "alias", UpstreamModel: "model", RouterURL: "http://router"})
	quota := &denyRequestQuota{}
	captured := &captureRecorder{}
	handler := (&Gateway{Routes: directory, Authenticator: fakeAuthenticator{principal: domain.Principal{ID: "p1", TenantID: "team", Role: "viewer", Scopes: []string{"read"}}}, Client: client, RequestAuthorizer: quota, Recorder: captured}).Handler()
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"alias","messages":[]}`))
	request.Header.Set("Authorization", "Bearer tenant-token")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusTooManyRequests || quota.tenant != "team" || upstreamCalled {
		t.Fatalf("status=%d tenant=%q upstream_called=%t body=%s", response.Code, quota.tenant, upstreamCalled, response.Body.String())
	}
	if response.Header().Get("Retry-After") != "1" || !strings.HasPrefix(response.Header().Get("X-Request-ID"), "req_") || captured.record.QueueMS == nil {
		t.Fatalf("headers=%v record=%#v", response.Header(), captured.record)
	}
}

func TestCompletionPreservesOpenAIParametersAndStructuredTools(t *testing.T) {
	client := &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body["model"] != "upstream-model" || body["temperature"] != 0.25 || body["max_tokens"] != float64(64) || body["tool_choice"] != "auto" {
			t.Fatalf("scalar parameters changed: %#v", body)
		}
		if _, ok := body["tools"].([]any); !ok {
			t.Fatalf("tools changed: %#v", body["tools"])
		}
		format, ok := body["response_format"].(map[string]any)
		if !ok || format["type"] != "json_schema" {
			t.Fatalf("response_format changed: %#v", body["response_format"])
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"choices":[]}`))}, nil
	})}
	directory := routes.New()
	directory.Put(routes.Snapshot{DeploymentID: "d1", Alias: "alias", UpstreamModel: "upstream-model", RouterURL: "http://router"})
	handler := (&Gateway{Routes: directory, APIKey: "secret", Client: client}).Handler()
	requestBody := `{"model":"alias","messages":[],"temperature":0.25,"max_tokens":64,"tool_choice":"auto","tools":[{"type":"function","function":{"name":"weather","parameters":{"type":"object"}}}],"response_format":{"type":"json_schema","json_schema":{"name":"answer","schema":{"type":"object"}}}}`
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(requestBody))
	request.Header.Set("Authorization", "Bearer secret")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestQualifiedProtocolSurfacesPreservePayloads(t *testing.T) {
	for _, test := range []struct {
		path      string
		operation string
		body      string
	}{
		{path: "/v1/responses", operation: "responses", body: `{"model":"alias","input":"hello","reasoning":{"effort":"low"}}`},
		{path: "/v1/embeddings", operation: "embeddings", body: `{"model":"alias","input":["one","two"],"encoding_format":"float"}`},
		{path: "/v1/completions", operation: "completions", body: `{"model":"alias","prompt":"hello","logprobs":2}`},
		{path: "/v1/chat/completions/batch", operation: "batch", body: `{"model":"alias","messages":[[{"role":"user","content":"one"}],[{"role":"user","content":"two"}]]}`},
	} {
		t.Run(test.operation, func(t *testing.T) {
			client := &http.Client{Transport: roundTripper(func(request *http.Request) (*http.Response, error) {
				if request.URL.Path != test.path {
					t.Fatalf("upstream path=%q want %q", request.URL.Path, test.path)
				}
				var payload map[string]any
				if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
					t.Fatal(err)
				}
				if payload["model"] != "upstream-model" {
					t.Fatalf("model=%v", payload["model"])
				}
				switch test.operation {
				case "responses":
					if payload["input"] != "hello" || payload["reasoning"].(map[string]any)["effort"] != "low" {
						t.Fatalf("responses payload changed: %#v", payload)
					}
				case "embeddings":
					if len(payload["input"].([]any)) != 2 || payload["encoding_format"] != "float" {
						t.Fatalf("embeddings payload changed: %#v", payload)
					}
				case "completions":
					if payload["prompt"] != "hello" || payload["logprobs"] != float64(2) {
						t.Fatalf("completions payload changed: %#v", payload)
					}
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"model":"upstream-model","usage":{"prompt_tokens":2,"completion_tokens":1}}`))}, nil
			})}
			directory := routes.New()
			directory.Put(routes.Snapshot{TenantID: "global", DeploymentID: "d1", Alias: "alias", UpstreamModel: "upstream-model", RouterURL: "http://runtime", ProtocolCapabilities: runtimecontract.ProtocolCapabilities{Responses: true, Embeddings: true, Completions: true, Batch: true}})
			captured := &captureRecorder{}
			handler := (&Gateway{Routes: directory, APIKey: "secret", Client: client, Recorder: captured}).Handler()
			request := httptest.NewRequest(http.MethodPost, test.path, strings.NewReader(test.body))
			request.Header.Set("Authorization", "Bearer secret")
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
			captured.mu.Lock()
			operation := captured.record.OperationName
			captured.mu.Unlock()
			if operation != test.operation {
				t.Fatalf("recorded operation=%q", operation)
			}
		})
	}
}

func TestUnqualifiedProtocolFailsBeforeUpstream(t *testing.T) {
	called := false
	client := &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
		called = true
		return nil, errors.New("unexpected upstream request")
	})}
	directory := routes.New()
	directory.Put(routes.Snapshot{TenantID: "global", Alias: "alias", UpstreamModel: "model", RouterURL: "http://runtime", ProtocolCapabilities: runtimecontract.ProtocolCapabilities{ChatCompletions: true}})
	handler := (&Gateway{Routes: directory, APIKey: "secret", Client: client}).Handler()
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"alias","input":"hello"}`))
	request.Header.Set("Authorization", "Bearer secret")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusUnprocessableEntity || called || !strings.Contains(response.Body.String(), "unsupported_protocol") {
		t.Fatalf("status=%d called=%t body=%s", response.Code, called, response.Body.String())
	}
}

func TestAdmissionRejectsBeforeUpstream(t *testing.T) {
	called := false
	client := &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
		called = true
		return nil, errors.New("unexpected upstream request")
	})}
	pool := admission.New()
	pool.Replace([]admission.Policy{{Key: "global\x00alias", MaxConcurrency: 1, MaxQueueDepth: 0, QueueTimeout: time.Second, MaxRequestBytes: 10, MaxOutputTokens: 4, AllowedPriorities: map[string]struct{}{"normal": {}}, Enabled: true}})
	directory := routes.New()
	directory.Put(routes.Snapshot{TenantID: "global", Alias: "alias", UpstreamModel: "model", RouterURL: "http://runtime", ProtocolCapabilities: runtimecontract.ProtocolCapabilities{ChatCompletions: true}})
	handler := (&Gateway{Routes: directory, APIKey: "secret", Client: client, AdmissionAuthorizer: pool}).Handler()
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"alias","messages":[]}`))
	request.Header.Set("Authorization", "Bearer secret")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusRequestEntityTooLarge || called {
		t.Fatalf("status=%d called=%t body=%s", response.Code, called, response.Body.String())
	}
}

func TestSaturationReturnsCorrelated429WhileGatewayRemainsLive(t *testing.T) {
	upstreamStarted := make(chan struct{})
	releaseUpstream := make(chan struct{})
	client := &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
		close(upstreamStarted)
		<-releaseUpstream
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"model":"model","choices":[]}`))}, nil
	})}
	pool := admission.New()
	pool.Replace([]admission.Policy{{Key: "global\x00alias", MaxConcurrency: 1, MaxQueueDepth: 0, QueueTimeout: time.Second, MaxRequestBytes: 4096, MaxOutputTokens: 4096, AllowedPriorities: map[string]struct{}{"normal": {}}, Enabled: true}})
	directory := routes.New()
	directory.Put(routes.Snapshot{TenantID: "global", Alias: "alias", UpstreamModel: "model", RouterURL: "http://runtime", ProtocolCapabilities: runtimecontract.ProtocolCapabilities{ChatCompletions: true}})
	handler := (&Gateway{Routes: directory, APIKey: "secret", Client: client, AdmissionAuthorizer: pool}).Handler()
	firstDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"alias","messages":[]}`))
		request.Header.Set("Authorization", "Bearer secret")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		firstDone <- response
	}()
	<-upstreamStarted

	live := httptest.NewRecorder()
	handler.ServeHTTP(live, httptest.NewRequest(http.MethodGet, "/livez", nil))
	if live.Code != http.StatusOK {
		t.Fatalf("saturation changed liveness: status=%d body=%s", live.Code, live.Body.String())
	}
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"alias","messages":[]}`))
	request.Header.Set("Authorization", "Bearer secret")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusTooManyRequests || response.Header().Get("Retry-After") != "1" || !strings.HasPrefix(response.Header().Get("X-Request-ID"), "req_") {
		t.Fatalf("status=%d headers=%v body=%s", response.Code, response.Header(), response.Body.String())
	}
	close(releaseUpstream)
	if first := <-firstDone; first.Code != http.StatusOK {
		t.Fatalf("first request status=%d body=%s", first.Code, first.Body.String())
	}
}

func TestAdmissionRetryBudgetRetriesOnlyBufferedInternalRequest(t *testing.T) {
	attempts := 0
	client := &http.Client{Transport: roundTripper(func(request *http.Request) (*http.Response, error) {
		attempts++
		if request.Header.Get("X-InferCrane-Attempt") != string(rune('0'+attempts)) {
			t.Fatalf("attempt header=%q", request.Header.Get("X-InferCrane-Attempt"))
		}
		if attempts < 3 {
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"error":"starting"}`))}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"model":"model","choices":[]}`))}, nil
	})}
	pool := admission.New()
	pool.Replace([]admission.Policy{{Key: "global\x00alias", MaxConcurrency: 1, MaxQueueDepth: 0, QueueTimeout: time.Second, MaxRequestBytes: 4096, MaxOutputTokens: 4096, AllowedPriorities: map[string]struct{}{"normal": {}}, RetryBudget: 2, Enabled: true}})
	directory := routes.New()
	directory.Put(routes.Snapshot{TenantID: "global", Alias: "alias", UpstreamModel: "model", RouterURL: "http://runtime", ProtocolCapabilities: runtimecontract.ProtocolCapabilities{ChatCompletions: true}})
	captured := &captureRecorder{}
	handler := (&Gateway{Routes: directory, APIKey: "secret", Client: client, AdmissionAuthorizer: pool, Recorder: captured}).Handler()
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"alias","messages":[]}`))
	request.Header.Set("Authorization", "Bearer secret")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || attempts != 3 {
		t.Fatalf("status=%d attempts=%d body=%s", response.Code, attempts, response.Body.String())
	}
	if captured.record.RetryCount != 2 || captured.record.QueueMS == nil || captured.record.LatencyMS < *captured.record.QueueMS {
		t.Fatalf("record=%#v", captured.record)
	}
}

func TestEndpointDeadlineBoundsQueueRetriesAndUpstreamTogether(t *testing.T) {
	// The first attempt fails at once and is retried; a later attempt works
	// until its context ends. Each attempt reports the deadline its request
	// carried, so the test checks the shared deadline itself rather than a
	// wall-clock bound that a loaded host stretches.
	const requestTimeout = 35 * time.Millisecond
	var deadlines []time.Time
	var firstAttemptAt time.Time
	client := &http.Client{Transport: roundTripper(func(request *http.Request) (*http.Response, error) {
		deadline, ok := request.Context().Deadline()
		if !ok {
			return nil, errors.New("upstream request carries no deadline")
		}
		deadlines = append(deadlines, deadline)
		if len(deadlines) == 1 {
			firstAttemptAt = time.Now()
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"error":"starting"}`))}, nil
		}
		<-request.Context().Done()
		return nil, request.Context().Err()
	})}
	pool := admission.New()
	pool.Replace([]admission.Policy{{Key: "global\x00alias", MaxConcurrency: 1, MaxQueueDepth: 1, QueueTimeout: time.Second, RequestTimeout: requestTimeout, MaxRequestBytes: 4096, MaxOutputTokens: 4096, AllowedPriorities: map[string]struct{}{"normal": {}}, RetryBudget: 3, Enabled: true}})
	directory := routes.New()
	directory.Put(routes.Snapshot{TenantID: "global", Alias: "alias", UpstreamModel: "model", RouterURL: "http://runtime", ProtocolCapabilities: runtimecontract.ProtocolCapabilities{ChatCompletions: true}})
	captured := &captureRecorder{}
	handler := (&Gateway{Routes: directory, APIKey: "secret", Client: client, AdmissionAuthorizer: pool, Recorder: captured}).Handler()
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"alias","messages":[]}`))
	request.Header.Set("Authorization", "Bearer secret")
	response := httptest.NewRecorder()
	started := time.Now()
	handler.ServeHTTP(response, request)
	attempts := len(deadlines)
	// Without one deadline the retry budget of 3 would buy four attempts. The
	// deadline ends either the first retry backoff or the second attempt,
	// depending on how the host scheduler services the 25ms backoff timer.
	// Both outcomes preserve the invariant under test.
	if response.Code != http.StatusGatewayTimeout || attempts < 1 || attempts > 2 {
		t.Fatalf("status=%d attempts=%d body=%s", response.Code, attempts, response.Body.String())
	}
	for _, deadline := range deadlines {
		if !deadline.Equal(deadlines[0]) {
			t.Fatalf("attempt deadlines = %v, want every attempt to share one deadline", deadlines)
		}
	}
	// The deadline is counted from when the request arrived, before admission
	// and the first attempt, not from when an attempt started.
	if arrived := deadlines[0].Add(-requestTimeout); arrived.Before(started) || arrived.After(firstAttemptAt) {
		t.Fatalf("deadline %s minus the endpoint timeout falls outside the request's arrival window [%s, %s]", deadlines[0], started, firstAttemptAt)
	}
	if captured.record.ErrorType != "request_deadline_exceeded" || captured.record.RetryCount != attempts-1 || captured.record.LatencyMS < 30 || captured.contextErr != nil {
		t.Fatalf("record=%#v", captured.record)
	}
}

func TestEndpointDeadlineExpiresWhileWaitingWithoutCallingUpstream(t *testing.T) {
	called := false
	client := &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
		called = true
		return nil, errors.New("unexpected upstream request")
	})}
	pool := admission.New()
	policy := admission.Policy{Key: "global\x00alias", MaxConcurrency: 1, MaxQueueDepth: 1, QueueTimeout: time.Second, RequestTimeout: 25 * time.Millisecond, MaxRequestBytes: 4096, MaxOutputTokens: 4096, AllowedPriorities: map[string]struct{}{"normal": {}}, Enabled: true}
	pool.Replace([]admission.Policy{policy})
	release, err := pool.Acquire(context.Background(), admission.Request{Key: policy.Key, RequestBytes: 10})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	directory := routes.New()
	directory.Put(routes.Snapshot{TenantID: "global", Alias: "alias", UpstreamModel: "model", RouterURL: "http://runtime", ProtocolCapabilities: runtimecontract.ProtocolCapabilities{ChatCompletions: true}})
	captured := &captureRecorder{}
	handler := (&Gateway{Routes: directory, APIKey: "secret", Client: client, AdmissionAuthorizer: pool, Recorder: captured}).Handler()
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"alias","messages":[]}`))
	request.Header.Set("Authorization", "Bearer secret")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusGatewayTimeout || called || captured.record.ErrorType != "request_deadline_exceeded" || captured.contextErr != nil {
		t.Fatalf("status=%d called=%t record=%#v body=%s", response.Code, called, captured.record, response.Body.String())
	}
}

func TestAdmissionWaitIsIncludedInEndToEndRequestEvidence(t *testing.T) {
	client := &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"model":"model","choices":[]}`))}, nil
	})}
	directory := routes.New()
	directory.Put(routes.Snapshot{TenantID: "global", EndpointID: "endpoint", Alias: "alias", UpstreamModel: "model", RouterURL: "http://runtime", ProtocolCapabilities: runtimecontract.ProtocolCapabilities{ChatCompletions: true}})
	captured := &captureRecorder{}
	handler := (&Gateway{Routes: directory, APIKey: "secret", Client: client, AdmissionAuthorizer: delayedAdmission{delay: 20 * time.Millisecond}, Recorder: captured}).Handler()
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"alias","messages":[]}`))
	request.Header.Set("Authorization", "Bearer secret")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || captured.record.QueueMS == nil || *captured.record.QueueMS < 15 || captured.record.LatencyMS < *captured.record.QueueMS {
		t.Fatalf("status=%d record=%#v", response.Code, captured.record)
	}
}

func TestAdmissionRetryBudgetDoesNotRetryStreaming(t *testing.T) {
	attempts := 0
	client := &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) { attempts++; return nil, errors.New("unavailable") })}
	pool := admission.New()
	pool.Replace([]admission.Policy{{Key: "global\x00alias", MaxConcurrency: 1, MaxQueueDepth: 0, QueueTimeout: time.Second, MaxRequestBytes: 4096, MaxOutputTokens: 4096, AllowedPriorities: map[string]struct{}{"normal": {}}, RetryBudget: 3, Enabled: true}})
	directory := routes.New()
	directory.Put(routes.Snapshot{TenantID: "global", Alias: "alias", UpstreamModel: "model", RouterURL: "http://runtime", ProtocolCapabilities: runtimecontract.ProtocolCapabilities{ChatCompletions: true, Streaming: true}})
	handler := (&Gateway{Routes: directory, APIKey: "secret", Client: client, AdmissionAuthorizer: pool}).Handler()
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"alias","messages":[],"stream":true}`))
	request.Header.Set("Authorization", "Bearer secret")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if attempts != 1 {
		t.Fatalf("stream was retried %d times", attempts)
	}
}

func TestResponsesUsageNormalizesInputAndOutputTokens(t *testing.T) {
	input, output := 7, 3
	usage := (responseObservation{body: []byte(`{"model":"model","usage":{"input_tokens":7,"output_tokens":3}}`)}).usage()
	actualInput, actualOutput := usage.inputTokens, usage.outputTokens
	if actualInput == nil || *actualInput != input || actualOutput == nil || *actualOutput != output {
		t.Fatalf("input=%v output=%v", actualInput, actualOutput)
	}
}

func TestCompletionRecordsStreamingTelemetry(t *testing.T) {
	client := &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
		body := "data: {\"model\":\"Qwen/Qwen3-8B\",\"choices\":[]}\n\n" +
			"data: {\"model\":\"Qwen/Qwen3-8B\",\"choices\":[],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":7}}\n\n" +
			"data: [DONE]\n\n"
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	directory := routes.New()
	directory.Put(routes.Snapshot{DeploymentID: "d1", RevisionID: "rev-3", LogicalModelID: "model-1", EnvironmentID: "environment-1", EndpointID: "endpoint-1", ServingPlanID: "plan-1", BindingID: "binding-1", Alias: "alias", UpstreamModel: "Qwen/Qwen3-8B", RouterURL: "http://router", Provider: "runpod", Runtime: "vllm", ComputeMode: "elastic"})
	captured := &captureRecorder{}
	handler := (&Gateway{Routes: directory, APIKey: "secret", Client: client, Recorder: captured}).Handler()
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"alias","stream":true,"messages":[]}`))
	request.Header.Set("Authorization", "Bearer secret")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	captured.mu.Lock()
	record := captured.record
	captured.mu.Unlock()
	if record.DeploymentID != "d1" || record.RevisionID != "rev-3" || record.Provider != "runpod" || record.Runtime != "vllm" || record.ComputeMode != "elastic" || record.OperationName != "chat" || record.RequestModel != "alias" || record.SemanticConventionSchema != "https://opentelemetry.io/schemas/gen-ai/1.42.0" {
		t.Fatalf("metadata=%+v", record)
	}
	if record.LogicalModelID != "model-1" || record.EnvironmentID != "environment-1" || record.EndpointID != "endpoint-1" || record.ServingPlanID != "plan-1" || record.BindingID != "binding-1" {
		t.Fatalf("endpoint metadata=%+v", record)
	}
	if !record.Streaming || record.QueueMS == nil || record.TTFTMS == nil || record.GenerationMS == nil || *record.TTFTMS < 0 || *record.GenerationMS < 0 || record.LatencyMS < *record.TTFTMS {
		t.Fatalf("timings=%+v", record)
	}
	if record.InputTokens == nil || *record.InputTokens != 12 || record.OutputTokens == nil || *record.OutputTokens != 7 || record.ResponseModel != "Qwen/Qwen3-8B" {
		t.Fatalf("usage=%+v", record)
	}
	if record.StartedAt.After(time.Now()) || record.ErrorType != "" {
		t.Fatalf("record=%+v", record)
	}
}

func TestCompletionReplacesPublicCredentialForServerlessUpstream(t *testing.T) {
	client := &http.Client{Transport: roundTripper(func(request *http.Request) (*http.Response, error) {
		if request.Header.Get("Authorization") != "Bearer runpod-secret" {
			t.Fatalf("upstream authorization=%q", request.Header.Get("Authorization"))
		}
		if request.URL.String() != "https://api.runpod.invalid/v2/endpoint/openai/v1/chat/completions" {
			t.Fatalf("upstream URL=%s", request.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"choices":[]}`))}, nil
	})}
	directory := routes.New()
	directory.Put(routes.Snapshot{DeploymentID: "d1", Alias: "alias", UpstreamModel: "Qwen/Qwen3-8B", RouterURL: "https://api.runpod.invalid/v2/endpoint/openai", Provider: "runpod", Runtime: "vllm", ComputeMode: "serverless", UpstreamAPIKey: "runpod-secret"})
	handler := (&Gateway{Routes: directory, APIKey: "infercrane-secret", Client: client}).Handler()
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"alias","messages":[]}`))
	request.Header.Set("Authorization", "Bearer infercrane-secret")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestCompletionDoesNotForwardPublicCredentialToUncredentialedUpstream(t *testing.T) {
	client := &http.Client{Transport: roundTripper(func(request *http.Request) (*http.Response, error) {
		if authorization := request.Header.Get("Authorization"); authorization != "" {
			t.Fatalf("public credential leaked upstream: %q", authorization)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"choices":[]}`))}, nil
	})}
	directory := routes.New()
	directory.Put(routes.Snapshot{DeploymentID: "d1", Alias: "alias", UpstreamModel: "model", RouterURL: "http://router"})
	handler := (&Gateway{Routes: directory, APIKey: "infercrane-secret", Client: client}).Handler()
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"alias","messages":[]}`))
	request.Header.Set("Authorization", "Bearer infercrane-secret")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestServerlessColdEvidenceClassifiesOnlyTriggeringRequest(t *testing.T) {
	client := &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"model":"Qwen/Qwen3-8B","choices":[]}`))}, nil
	})}
	workers := 0
	directory := routes.New()
	directory.Put(routes.Snapshot{DeploymentID: "d1", RevisionID: "rev-1", Alias: "alias", UpstreamModel: "Qwen/Qwen3-8B", RouterURL: "https://api.runpod.invalid/openai", Provider: "runpod", Runtime: "vllm", ComputeMode: "serverless", UpstreamAPIKey: "runpod-secret", ProviderWorkers: &workers, ProviderObservedAt: time.Now()})
	captured := &captureRecorder{}
	handler := (&Gateway{Routes: directory, APIKey: "infercrane-secret", Client: client, Recorder: captured}).Handler()
	send := func() {
		request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"alias","messages":[]}`))
		request.Header.Set("Authorization", "Bearer infercrane-secret")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
		}
	}
	send()
	captured.mu.Lock()
	first := captured.record
	captured.mu.Unlock()
	if first.ColdStart == nil || !*first.ColdStart || first.ProviderWorkersAtArrival == nil || *first.ProviderWorkersAtArrival != 0 || first.ProviderCapacityObservedAt == nil {
		t.Fatalf("first=%+v", first)
	}
	published, _ := directory.Get("alias")
	if published.ProviderWorkers != nil || !published.ProviderObservedAt.IsZero() {
		t.Fatalf("cold evidence was not invalidated: %+v", published)
	}
	send()
	captured.mu.Lock()
	second := captured.record
	captured.mu.Unlock()
	if second.ColdStart != nil || second.ProviderWorkersAtArrival != nil {
		t.Fatalf("second request reused cold evidence: %+v", second)
	}
}

func TestServerlessNonzeroWorkerEvidenceClassifiesWarmRequest(t *testing.T) {
	client := &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"choices":[]}`))}, nil
	})}
	workers := 1
	directory := routes.New()
	directory.Put(routes.Snapshot{DeploymentID: "d1", Alias: "alias", UpstreamModel: "model", RouterURL: "https://api.runpod.invalid/openai", Provider: "runpod", Runtime: "vllm", ComputeMode: "serverless", ProviderWorkers: &workers, ProviderObservedAt: time.Now()})
	captured := &captureRecorder{}
	handler := (&Gateway{Routes: directory, APIKey: "secret", Client: client, Recorder: captured}).Handler()
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"alias","messages":[]}`))
	request.Header.Set("Authorization", "Bearer secret")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	captured.mu.Lock()
	record := captured.record
	captured.mu.Unlock()
	if response.Code != http.StatusOK || record.ColdStart == nil || *record.ColdStart || record.ProviderWorkersAtArrival == nil || *record.ProviderWorkersAtArrival != 1 {
		t.Fatalf("status=%d record=%+v", response.Code, record)
	}
}

func TestServerlessFreshCapacityOverridesStaleRouteSnapshot(t *testing.T) {
	client := &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"choices":[]}`))}, nil
	})}
	staleWorkers := 2
	directory := routes.New()
	directory.Put(routes.Snapshot{DeploymentID: "d1", Alias: "alias", UpstreamModel: "model", RouterURL: "https://api.runpod.invalid/openai", Provider: "runpod", ProviderResourceID: "endpoint-1", Runtime: "vllm", ComputeMode: "serverless", ProviderWorkers: &staleWorkers, ProviderObservedAt: time.Now()})
	captured := &captureRecorder{}
	handler := (&Gateway{Routes: directory, APIKey: "secret", Client: client, Recorder: captured, CapacityObservers: map[string]CapacityObserver{"runpod": func(context.Context, string) (int, error) { return 0, nil }}}).Handler()
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"alias","messages":[]}`))
	request.Header.Set("Authorization", "Bearer secret")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	captured.mu.Lock()
	record := captured.record
	captured.mu.Unlock()
	if response.Code != http.StatusOK || record.ColdStart == nil || !*record.ColdStart || record.ProviderWorkersAtArrival == nil || *record.ProviderWorkersAtArrival != 0 {
		t.Fatalf("status=%d record=%+v", response.Code, record)
	}
}

func TestCopyResponseStopsAtTerminalSSEMarker(t *testing.T) {
	response := &http.Response{Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: {\"choices\":[]}\n\ndata: [DONE]\n\n"))}
	recorder := httptest.NewRecorder()
	observation := responseObservation{}
	if err := copyResponse(recorder, response, &observation, false); err != nil || !hasSSEDone(observation.body) {
		t.Fatalf("body=%q err=%v", observation.body, err)
	}
}

func TestServeChatAsRunsTheGatewayPathForAnAuthenticatedPrincipal(t *testing.T) {
	var upstreamAuthorization string
	client := &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		upstreamAuthorization = r.Header.Get("Authorization")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["model"] != "upstream-model" || body["tools"] == nil {
			t.Errorf("upstream payload = %v", body)
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: {\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2}}\n\ndata: [DONE]\n\n"))}, nil
	})}
	directory := routes.New()
	directory.Put(routes.Snapshot{TenantID: "tenant-a", DeploymentID: "d1", Alias: "support", UpstreamModel: "upstream-model", RouterURL: "http://router"})
	directory.Put(routes.Snapshot{TenantID: "tenant-b", DeploymentID: "d2", Alias: "private", UpstreamModel: "other", RouterURL: "http://router"})
	recorded := &captureRecorder{}
	quota := &denyRequestQuota{}
	gateway := &Gateway{Routes: directory, APIKey: "secret", Client: client, Recorder: recorded, Telemetry: &Telemetry{}}
	member := domain.Principal{ID: "user_1", TenantID: "tenant-a", Role: "viewer", Kind: "human"}

	request := httptest.NewRequest(http.MethodPost, "/api/v1/playground/chat/completions", strings.NewReader(`{"model":"support","stream":true,"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"weather"}}]}`))
	request.Header.Set("Authorization", "Bearer member-session-token")
	response := httptest.NewRecorder()
	gateway.ServeChatAs(response, request, member)
	if response.Code != http.StatusOK || !strings.HasPrefix(response.Header().Get("X-Request-ID"), "req_") || !strings.Contains(response.Body.String(), "[DONE]") {
		t.Fatalf("response=%d headers=%v body=%s", response.Code, response.Header(), response.Body.String())
	}
	if upstreamAuthorization != "" {
		t.Fatalf("member credential reached the runtime: %q", upstreamAuthorization)
	}
	recorded.mu.Lock()
	record := recorded.record
	recorded.mu.Unlock()
	if record.TenantID != "tenant-a" || record.RequestID != response.Header().Get("X-Request-ID") || !record.Streaming {
		t.Fatalf("record=%+v", record)
	}
	if gateway.Telemetry.requests.Load() != 1 {
		t.Fatalf("observed requests=%d", gateway.Telemetry.requests.Load())
	}

	// Another tenant's endpoint is an unknown alias, exactly as on /v1.
	foreign := httptest.NewRecorder()
	gateway.ServeChatAs(foreign, httptest.NewRequest(http.MethodPost, "/api/v1/playground/chat/completions", strings.NewReader(`{"model":"private","messages":[]}`)), member)
	if foreign.Code != http.StatusNotFound {
		t.Fatalf("foreign endpoint response=%d %s", foreign.Code, foreign.Body.String())
	}

	// The tenant quota applies to a member as it does to an API key.
	gateway.RequestAuthorizer = quota
	limited := httptest.NewRecorder()
	gateway.ServeChatAs(limited, httptest.NewRequest(http.MethodPost, "/api/v1/playground/chat/completions", strings.NewReader(`{"model":"support","messages":[]}`)), member)
	if limited.Code != http.StatusTooManyRequests || quota.tenant != "tenant-a" || limited.Header().Get("Retry-After") == "" {
		t.Fatalf("limited response=%d tenant=%q headers=%v", limited.Code, quota.tenant, limited.Header())
	}
}

func TestServeChatAsRefusesMissingIdentityScopeAndForeignEndpoints(t *testing.T) {
	directory := routes.New()
	directory.Put(routes.Snapshot{TenantID: "tenant-a", Alias: "support", RouterURL: "http://router"})
	gateway := &Gateway{Routes: directory, Client: &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
		t.Error("a refused request reached the runtime")
		return nil, errors.New("unreachable")
	})}}
	for name, test := range map[string]struct {
		principal domain.Principal
		status    int
	}{
		"no identity":       {domain.Principal{}, http.StatusUnauthorized},
		"no tenant":         {domain.Principal{ID: "p", Role: "admin"}, http.StatusUnauthorized},
		"no read scope":     {domain.Principal{ID: "p", TenantID: "tenant-a", Role: "operator", Scopes: []string{"deploy"}}, http.StatusForbidden},
		"endpoint restrict": {domain.Principal{ID: "p", TenantID: "tenant-a", Role: "viewer", EndpointNames: []string{"other"}}, http.StatusForbidden},
	} {
		response := httptest.NewRecorder()
		gateway.ServeChatAs(response, httptest.NewRequest(http.MethodPost, "/api/v1/playground/chat/completions", strings.NewReader(`{"model":"support","messages":[]}`)), test.principal)
		if response.Code != test.status {
			t.Errorf("%s: response=%d %s", name, response.Code, response.Body.String())
		}
	}
}

func TestAuthentication(t *testing.T) {
	handler := (&Gateway{Routes: routes.New(), APIKey: "secret"}).Handler()
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d", recorder.Code)
	}
}

func TestInferenceRejectsOversizedBodyWithRequestTooLargeContract(t *testing.T) {
	handler := (&Gateway{Routes: routes.New(), APIKey: "secret"}).Handler()
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(strings.Repeat("x", (16<<20)+1)))
	request.Header.Set("Authorization", "Bearer secret")
	response := httptest.NewRecorder()

	handler.ServeHTTP(response, request)

	if response.Code != http.StatusRequestEntityTooLarge || !strings.Contains(response.Body.String(), `"type":"request_too_large"`) {
		t.Fatalf("response=%d %s", response.Code, response.Body.String())
	}
}

func TestModelsAreTenantScoped(t *testing.T) {
	directory := routes.New()
	directory.Put(routes.Snapshot{TenantID: "tenant-a", Alias: "shared"})
	directory.Put(routes.Snapshot{TenantID: "tenant-b", Alias: "private"})
	handler := (&Gateway{Routes: directory, Authenticator: fakeAuthenticator{principal: domain.Principal{ID: "p", TenantID: "tenant-a", Role: "viewer"}}}).Handler()
	request := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	request.Header.Set("Authorization", "Bearer scoped")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != 200 || !strings.Contains(response.Body.String(), "shared") || strings.Contains(response.Body.String(), "private") {
		t.Fatalf("response=%d %s", response.Code, response.Body.String())
	}
}

func TestInferenceRequiresReadScope(t *testing.T) {
	directory := routes.New()
	directory.Put(routes.Snapshot{TenantID: "tenant-a", Alias: "model"})
	handler := (&Gateway{Routes: directory, Authenticator: fakeAuthenticator{principal: domain.Principal{ID: "p", TenantID: "tenant-a", Role: "operator", Scopes: []string{"deploy"}}}}).Handler()
	request := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	request.Header.Set("Authorization", "Bearer scoped")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusForbidden {
		t.Fatalf("response=%d %s", response.Code, response.Body.String())
	}
}

func TestExternalFallbackConsumesHardBudgetBeforeTransmissionAndNeverReplaysStream(t *testing.T) {
	requests := 0
	client := &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		requests++
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: [DONE]\n\n"))}, nil
	})}
	directory := routes.New()
	directory.Put(routes.Snapshot{DeploymentID: "deployment", Alias: "alias", UpstreamModel: "provider/model", RouterURL: "https://external.invalid/api", Provider: "openrouter", ComputeMode: "external", ExternalPolicyID: "policy", UpstreamAPIKey: "provider-key"})
	handler := (&Gateway{Routes: directory, APIKey: "secret", Client: client, ExternalAuthorizer: &oneRequestBudget{remaining: 1}}).Handler()
	for attempt := 0; attempt < 2; attempt++ {
		request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"alias","stream":true,"messages":[]}`))
		request.Header.Set("Authorization", "Bearer secret")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if attempt == 0 && response.Code != http.StatusOK {
			t.Fatalf("first response=%d %s", response.Code, response.Body.String())
		}
		if attempt == 1 && response.Code != http.StatusTooManyRequests {
			t.Fatalf("second response=%d %s", response.Code, response.Body.String())
		}
	}
	if requests != 1 {
		t.Fatalf("external stream was transmitted %d times", requests)
	}
}

func TestManagedModelAPIReservesBeforeTransmissionAndSettlesObservedSSEUsage(t *testing.T) {
	requests := 0
	client := &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		requests++
		body := "data: {\"model\":\"supplier/model\",\"usage\":{\"prompt_tokens\":11,\"completion_tokens\":7}}\n\ndata: [DONE]\n\n"
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	billing := &captureManagedBilling{}
	directory := routes.New()
	directory.Put(routes.Snapshot{TenantID: "global", Alias: "managed", UpstreamModel: "supplier/model", RouterURL: "https://supplier.invalid/v1", Provider: "modal", ComputeMode: "external", ExternalPolicyID: "policy", UpstreamAPIKey: "supplier-key"})
	handler := (&Gateway{Routes: directory, APIKey: "secret", Client: client, ExternalAuthorizer: &oneRequestBudget{remaining: 1}, ManagedBilling: billing}).Handler()
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"managed","stream":true,"messages":[]}`))
	request.Header.Set("Authorization", "Bearer secret")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || requests != 1 || billing.authorized != 1 || billing.settled != 1 || billing.released != 0 {
		t.Fatalf("response=%d requests=%d authorize=%d settle=%d release=%d", response.Code, requests, billing.authorized, billing.settled, billing.released)
	}
	if billing.settlement.InputTokens == nil || *billing.settlement.InputTokens != 11 || billing.settlement.OutputTokens == nil || *billing.settlement.OutputTokens != 7 {
		t.Fatalf("settlement=%+v", billing.settlement)
	}
}

func TestManagedModelAPIInsufficientPrepaidBalanceNeverReachesSupplier(t *testing.T) {
	requests := 0
	client := &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		requests++
		return nil, errors.New("must not be called")
	})}
	billing := &captureManagedBilling{authorizeErr: fmt.Errorf("conflict: %w: prepaid balance is insufficient", domain.ErrInsufficientCredits)}
	directory := routes.New()
	directory.Put(routes.Snapshot{TenantID: "global", Alias: "managed", UpstreamModel: "supplier/model", RouterURL: "https://supplier.invalid/v1", Provider: "runpod-serverless-api", ComputeMode: "external", ExternalPolicyID: "policy"})
	handler := (&Gateway{Routes: directory, APIKey: "secret", Client: client, ExternalAuthorizer: &oneRequestBudget{remaining: 1}, ManagedBilling: billing}).Handler()
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"managed","messages":[]}`))
	request.Header.Set("Authorization", "Bearer secret")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusPaymentRequired || requests != 0 {
		t.Fatalf("response=%d requests=%d body=%s", response.Code, requests, response.Body.String())
	}
	if body := response.Body.String(); !strings.Contains(body, `"code":"insufficient_balance"`) || !strings.Contains(body, "Billing") {
		t.Fatalf("body=%s", body)
	}
}

// Any other billing refusal (an expired rate card, a policy mismatch, a
// database error) is not a low balance: no 402 and no "add credits".
func TestManagedModelAPIOtherBillingRefusalsDoNotAskForCredits(t *testing.T) {
	requests := 0
	client := &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		requests++
		return nil, errors.New("must not be called")
	})}
	billing := &captureManagedBilling{authorizeErr: errors.New("conflict: managed rate card expired; supplier request was not sent")}
	directory := routes.New()
	directory.Put(routes.Snapshot{TenantID: "global", Alias: "managed", UpstreamModel: "supplier/model", RouterURL: "https://supplier.invalid/v1", Provider: "runpod-serverless-api", ComputeMode: "external", ExternalPolicyID: "policy"})
	handler := (&Gateway{Routes: directory, APIKey: "secret", Client: client, ExternalAuthorizer: &oneRequestBudget{remaining: 1}, ManagedBilling: billing}).Handler()
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"managed","messages":[]}`))
	request.Header.Set("Authorization", "Bearer secret")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	body := response.Body.String()
	if response.Code != http.StatusServiceUnavailable || requests != 0 || strings.Contains(body, "insufficient_balance") || strings.Contains(body, "credits") || !strings.Contains(body, `"code":null`) {
		t.Fatalf("response=%d requests=%d body=%s", response.Code, requests, body)
	}
}

func TestManagedModelAPIBillingIdentityIgnoresReusedClientRequestID(t *testing.T) {
	client := &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"usage":{"prompt_tokens":1,"completion_tokens":1}}`))}, nil
	})}
	billing := &captureManagedBilling{}
	directory := routes.New()
	directory.Put(routes.Snapshot{TenantID: "global", Alias: "managed", UpstreamModel: "supplier/model", RouterURL: "https://supplier.invalid/v1", Provider: "modal", ComputeMode: "external", ExternalPolicyID: "policy", UpstreamAPIKey: "supplier-key"})
	handler := (&Gateway{Routes: directory, APIKey: "secret", Client: client, ExternalAuthorizer: &oneRequestBudget{remaining: 2}, ManagedBilling: billing}).Handler()
	for range 2 {
		request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"managed","messages":[]}`))
		request.Header.Set("Authorization", "Bearer secret")
		request.Header.Set("X-Request-ID", "client-reused")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("response=%d %s", response.Code, response.Body.String())
		}
	}
	if len(billing.requestIDs) != 2 || billing.requestIDs[0] == billing.requestIDs[1] || billing.requestIDs[0] == "client-reused" || billing.requestIDs[1] == "client-reused" {
		t.Fatalf("billing request identities=%#v", billing.requestIDs)
	}
}

func TestActiveStreamKeepsSelectedRouterAcrossGenerationPublish(t *testing.T) {
	selected := make(chan string, 1)
	release := make(chan struct{})
	client := &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		selected <- r.URL.Host
		<-release
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: first\n\ndata: [DONE]\n\n"))}, nil
	})}
	directory := routes.New()
	directory.Put(routes.Snapshot{DeploymentID: "d1", Alias: "alias", UpstreamModel: "model", RouterURL: "http://router-g1", RouterProcessID: "d1-g1"})
	handler := (&Gateway{Routes: directory, APIKey: "secret", Client: client}).Handler()
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"alias","stream":true,"messages":[]}`))
	request.Header.Set("Authorization", "Bearer secret")
	response := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		handler.ServeHTTP(response, request)
		close(done)
	}()
	if host := <-selected; host != "router-g1" {
		t.Fatalf("selected router=%s", host)
	}
	directory.Put(routes.Snapshot{DeploymentID: "d1", Alias: "alias", UpstreamModel: "model", RouterURL: "http://router-g2", RouterProcessID: "d1-g2"})
	close(release)
	<-done
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "[DONE]") {
		t.Fatalf("response=%d %s", response.Code, response.Body.String())
	}
}

func TestClientCancellationPropagatesToRuntime(t *testing.T) {
	upstreamStarted := make(chan struct{})
	upstreamCancelled := make(chan struct{})
	client := &http.Client{Transport: roundTripper(func(request *http.Request) (*http.Response, error) {
		close(upstreamStarted)
		<-request.Context().Done()
		close(upstreamCancelled)
		return nil, request.Context().Err()
	})}
	directory := routes.New()
	directory.Put(routes.Snapshot{DeploymentID: "d1", Alias: "alias", UpstreamModel: "model", RouterURL: "http://runtime", Runtime: "vllm"})
	handler := (&Gateway{Routes: directory, APIKey: "secret", Client: client}).Handler()
	ctx, cancel := context.WithCancel(context.Background())
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"alias","stream":true,"messages":[]}`)).WithContext(ctx)
	request.Header.Set("Authorization", "Bearer secret")
	response := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		handler.ServeHTTP(response, request)
		close(done)
	}()
	<-upstreamStarted
	cancel()
	select {
	case <-upstreamCancelled:
	case <-time.After(time.Second):
		t.Fatal("runtime request did not observe client cancellation")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("gateway did not finish after cancellation")
	}
}

func TestOpenRouterCatalogUsesDedicatedAuthenticatedPath(t *testing.T) {
	catalog := &openrouterprovider.Catalog{Data: []openrouterprovider.Model{{
		SchemaVersion: "2.4", ID: "qwen/qwen3.8-27b", Name: "Qwen 3.8 27B",
		HuggingFaceID: "Qwen/Qwen3.8-27B-FP8", Created: 1,
		InputModalities:  []openrouterprovider.InputModality{{Type: "text"}},
		OutputModalities: []openrouterprovider.OutputModality{{Type: "text", SupportedParameters: map[string]any{}}},
		OpenRouter:       openrouterprovider.OpenRouterIdentity{Slug: "qwen/qwen3.8-27b"},
	}}}
	handler := (&Gateway{Routes: routes.New(), APIKey: "provider-secret", OpenRouterCatalog: catalog}).Handler()

	unauthorized := httptest.NewRecorder()
	handler.ServeHTTP(unauthorized, httptest.NewRequest(http.MethodGet, "/openrouter/v1/models", nil))
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized response=%d", unauthorized.Code)
	}

	request := httptest.NewRequest(http.MethodGet, "/openrouter/v1/models", nil)
	request.Header.Set("Authorization", "Bearer provider-secret")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"schema_version":"2.4"`) {
		t.Fatalf("catalog response=%d %s", response.Code, response.Body.String())
	}
}

func TestOpenRouterModelAliasTargetsDurableHostedProduct(t *testing.T) {
	gateway := &Gateway{OpenRouterModelAliases: map[string]string{"qwen/qwen3.8-27b": "qwen3.8-27b"}}
	if got := gateway.hostedProductID("qwen/qwen3.8-27b"); got != "qwen3.8-27b" {
		t.Fatalf("hosted product id=%q", got)
	}
	if got := gateway.hostedProductID("customer-model"); got != "customer-model" {
		t.Fatalf("unmapped hosted product id=%q", got)
	}
}
