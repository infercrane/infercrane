package modelapirouting

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/supplieradapter"
)

// These tests cover how a failed hosted request ends its $2 hold: released
// when the caller received nothing, settled on the supplier's usage when it
// arrived, and charged only the observed output when a stream delivered text
// but no usage. No outcome leaves a hold for an operator.

const zaiChunk = "data: {\"id\":\"resp-1\",\"model\":\"glm-5.3-flash\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"%s\"},\"finish_reason\":null}]}\n\n"

func zaiText(text string) string { return strings.Replace(zaiChunk, "%s", text, 1) }

const zaiFinishWithUsage = "data: {\"id\":\"resp-1\",\"model\":\"glm-5.3-flash\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":4}}\n\n" +
	"data: [DONE]\n\n"

type holdFixture struct {
	runtime    *Runtime
	billing    *billingFake
	reconciles atomic.Int32
	circuit    *circuitRecorder
}

type circuitRecorder struct {
	failures, successes atomic.Int32
}

func (c *circuitRecorder) Allow(string, time.Time) bool { return true }
func (c *circuitRecorder) Observe(_ string, success bool, _ time.Time) {
	if success {
		c.successes.Add(1)
	} else {
		c.failures.Add(1)
	}
}

func newHoldFixture(t *testing.T, transport http.RoundTripper) *holdFixture {
	t.Helper()
	fixture := &holdFixture{billing: &billingFake{}, circuit: &circuitRecorder{}}
	fixture.runtime = zaiStrictRuntimeFixture(t, fixture.billing, transport)
	fixture.runtime.Circuit = fixture.circuit
	fixture.runtime.ReconcileNow = func() { fixture.reconciles.Add(1) }
	fixture.runtime.ClientGoneDrain = 200 * time.Millisecond
	return fixture
}

func holdRequest(t *testing.T, stream bool) ProxyRequest {
	t.Helper()
	if stream {
		return zaiProxyRequest(t, `{"model":"glm-5.3-flash","stream":true,"messages":[{"role":"user","content":"Hello"}],"max_tokens":64}`)
	}
	return zaiProxyRequest(t, `{"model":"glm-5.3-flash","messages":[{"role":"user","content":"Hello"}],"max_tokens":64}`)
}

func zaiResponse(request *http.Request, status int, contentType string, body io.ReadCloser) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {contentType}, "X-Request-Id": {"zai-request-1"}}, Body: body, Request: request}
}

func (f *holdFixture) serve(t *testing.T, ctx context.Context, request ProxyRequest) *flushingRecorder {
	t.Helper()
	recorder := &flushingRecorder{ResponseRecorder: httptest.NewRecorder()}
	f.runtime.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(ctx), request)
	return recorder
}

func (f *holdFixture) onlyEvidence(t *testing.T) ReconciliationEvidence {
	t.Helper()
	f.billing.mu.Lock()
	defer f.billing.mu.Unlock()
	if len(f.billing.evidence) != 1 {
		t.Fatalf("evidence=%+v, want exactly one", f.billing.evidence)
	}
	if f.reconciles.Load() != 1 {
		t.Fatalf("reconciler was asked to run %d times, want 1", f.reconciles.Load())
	}
	return f.billing.evidence[0]
}

func assertReleased(t *testing.T, evidence ReconciliationEvidence, code string) {
	t.Helper()
	if evidence.Outcome != ReconciliationNoCharge || evidence.Authority != EvidenceSupplierAdapter || evidence.InputTokens != nil || evidence.OutputTokens != nil ||
		!strings.HasPrefix(evidence.Reference, "undelivered:"+supplieradapter.ZAIAdapterName+":"+code) || evidence.RecordedBy != "supplier-adapter:"+supplieradapter.ZAIAdapterName {
		t.Fatalf("evidence=%+v, want an undelivered no-charge release with code %s", evidence, code)
	}
}

func TestStrictHoldReleasedWhenSupplierRefuses(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		code   string
		public int
	}{
		{"rate limited", http.StatusTooManyRequests, supplieradapter.ErrorRateLimited, http.StatusTooManyRequests},
		{"server error", http.StatusInternalServerError, supplieradapter.ErrorUnavailable, http.StatusServiceUnavailable},
		{"bad request", http.StatusBadRequest, supplieradapter.ErrorInvalidRequest, http.StatusBadRequest},
		{"gateway timeout", http.StatusGatewayTimeout, supplieradapter.ErrorTimeout, http.StatusGatewayTimeout},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(tc.name+map[bool]string{false: " buffered", true: " streamed"}[stream], func(t *testing.T) {
				fixture := newHoldFixture(t, routingRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
					return zaiResponse(request, tc.status, "application/json", io.NopCloser(strings.NewReader(`{"error":{"message":"no"}}`))), nil
				}))
				recorder := fixture.serve(t, context.Background(), holdRequest(t, stream))
				if recorder.Code != tc.public {
					t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
				}
				evidence := fixture.onlyEvidence(t)
				assertReleased(t, evidence, tc.code)
				if evidence.SupplierRequestID != "zai-request-1" {
					t.Fatalf("supplier request id=%q", evidence.SupplierRequestID)
				}
				if len(fixture.billing.settlements) != 1 || fixture.billing.settlements[0].InputTokens != nil {
					t.Fatalf("settlements=%+v", fixture.billing.settlements)
				}
			})
		}
	}
}

type timeoutError struct{}

func (timeoutError) Error() string   { return "i/o timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }

func TestStrictHoldReleasedWhenNoResponseArrives(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		code string
	}{
		{"connection refused", errors.New("dial tcp: connection refused"), supplieradapter.ErrorTransport},
		{"timeout before first byte", timeoutError{}, supplieradapter.ErrorTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newHoldFixture(t, routingRoundTripperFunc(func(*http.Request) (*http.Response, error) { return nil, tc.err }))
			recorder := fixture.serve(t, context.Background(), holdRequest(t, false))
			if recorder.Code != http.StatusServiceUnavailable {
				t.Fatalf("status=%d", recorder.Code)
			}
			assertReleased(t, fixture.onlyEvidence(t), tc.code)
			if fixture.circuit.failures.Load() != 1 {
				t.Fatalf("circuit failures=%d", fixture.circuit.failures.Load())
			}
		})
	}
}

func TestStrictHoldReleasedWhenBufferedAnswerIsInvalid(t *testing.T) {
	fixture := newHoldFixture(t, routingRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
		return zaiResponse(request, http.StatusOK, "application/json", io.NopCloser(strings.NewReader(`{"id":"resp-1","model":"glm-5.3-flash","choices":[]}`))), nil
	}))
	recorder := fixture.serve(t, context.Background(), holdRequest(t, false))
	if recorder.Code != http.StatusBadGateway || strings.Contains(recorder.Body.String(), "resp-1") {
		t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	assertReleased(t, fixture.onlyEvidence(t), supplieradapter.ErrorProtocol)
}

type failingBody struct {
	reader io.Reader
}

func (b failingBody) Read(p []byte) (int, error) {
	n, err := b.reader.Read(p)
	if errors.Is(err, io.EOF) {
		return n, io.ErrUnexpectedEOF
	}
	return n, err
}
func (failingBody) Close() error { return nil }

func TestStrictHoldReleasedWhenStreamBreaksBeforeOutput(t *testing.T) {
	fixture := newHoldFixture(t, routingRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
		return zaiResponse(request, http.StatusOK, "text/event-stream", failingBody{reader: strings.NewReader(zaiText(""))}), nil
	}))
	recorder := fixture.serve(t, context.Background(), holdRequest(t, true))
	if strings.Contains(recorder.Body.String(), "[DONE]") {
		t.Fatalf("broken stream looked complete: %s", recorder.Body.String())
	}
	assertReleased(t, fixture.onlyEvidence(t), supplieradapter.ErrorProtocol)
}

func TestStrictHoldChargesObservedOutputWhenStreamBreaksAfterOutput(t *testing.T) {
	fixture := newHoldFixture(t, routingRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
		return zaiResponse(request, http.StatusOK, "text/event-stream", failingBody{reader: strings.NewReader(zaiText("Hel") + zaiText("") + zaiText("lo") + zaiText("!"))}), nil
	}))
	recorder := fixture.serve(t, context.Background(), holdRequest(t, true))
	if !strings.Contains(recorder.Body.String(), `"content":"Hel"`) || strings.Contains(recorder.Body.String(), "[DONE]") {
		t.Fatalf("body=%s", recorder.Body.String())
	}
	evidence := fixture.onlyEvidence(t)
	if evidence.Outcome != ReconciliationUsage || evidence.InputTokens == nil || *evidence.InputTokens != 0 || evidence.OutputTokens == nil || *evidence.OutputTokens != 3 ||
		!strings.HasPrefix(evidence.Reference, "observed-output-lower-bound:"+supplieradapter.ZAIAdapterName+":protocol_error:3-chunks") {
		t.Fatalf("evidence=%+v, want three observed output tokens and no input", evidence)
	}
	if fixture.circuit.failures.Load() != 1 {
		t.Fatalf("a supplier stream failure must trip the circuit, failures=%d", fixture.circuit.failures.Load())
	}
}

// cancelOnWrite cancels the caller's context on its first body write, the
// way a client that hangs up after the first chunk does.
type cancelOnWrite struct {
	*flushingRecorder
	cancel context.CancelFunc
	writes atomic.Int32
}

func (w *cancelOnWrite) Write(p []byte) (int, error) {
	if w.writes.Add(1) == 1 {
		defer w.cancel()
	}
	return w.flushingRecorder.Write(p)
}

func TestStrictHoldSettlesSupplierUsageAfterCallerDisconnects(t *testing.T) {
	fixture := newHoldFixture(t, routingRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
		return zaiResponse(request, http.StatusOK, "text/event-stream", io.NopCloser(strings.NewReader(zaiText("one")+zaiText("two")+zaiText("three")+zaiFinishWithUsage))), nil
	}))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	writer := &cancelOnWrite{flushingRecorder: &flushingRecorder{ResponseRecorder: httptest.NewRecorder()}, cancel: cancel}
	fixture.runtime.ServeHTTP(writer, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(ctx), holdRequest(t, true))
	if strings.Contains(writer.Body.String(), "two") {
		t.Fatalf("wrote to a caller that had gone: %s", writer.Body.String())
	}
	fixture.billing.mu.Lock()
	defer fixture.billing.mu.Unlock()
	if len(fixture.billing.evidence) != 0 || fixture.reconciles.Load() != 0 {
		t.Fatalf("evidence=%+v, want the supplier's own usage", fixture.billing.evidence)
	}
	if len(fixture.billing.settlements) != 1 || fixture.billing.settlements[0].InputTokens == nil || *fixture.billing.settlements[0].InputTokens != 12 || *fixture.billing.settlements[0].OutputTokens != 4 {
		t.Fatalf("settlements=%+v", fixture.billing.settlements)
	}
	if fixture.circuit.failures.Load() != 0 || fixture.circuit.successes.Load() != 1 {
		t.Fatalf("a caller hang-up must not count against the supplier: failures=%d successes=%d", fixture.circuit.failures.Load(), fixture.circuit.successes.Load())
	}
}

func TestStrictHoldDrainIsBoundedWhenSupplierStallsAfterCallerDisconnects(t *testing.T) {
	fixture := newHoldFixture(t, routingRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
		reader, writer := io.Pipe()
		go func() {
			_, _ = io.WriteString(writer, zaiText("one")+zaiText("two"))
			<-request.Context().Done()
			_ = writer.CloseWithError(request.Context().Err())
		}()
		return zaiResponse(request, http.StatusOK, "text/event-stream", reader), nil
	}))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	writer := &cancelOnWrite{flushingRecorder: &flushingRecorder{ResponseRecorder: httptest.NewRecorder()}, cancel: cancel}
	started := time.Now()
	fixture.runtime.ServeHTTP(writer, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(ctx), holdRequest(t, true))
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("drain took %s, want about the 200ms window", elapsed)
	}
	evidence := fixture.onlyEvidence(t)
	if evidence.Outcome != ReconciliationUsage || *evidence.OutputTokens != 2 || *evidence.InputTokens != 0 {
		t.Fatalf("evidence=%+v", evidence)
	}
	if fixture.circuit.failures.Load() != 0 {
		t.Fatalf("our own drain limit must not count against the supplier, failures=%d", fixture.circuit.failures.Load())
	}
}

func TestStrictHoldSuccessRecordsNoEvidence(t *testing.T) {
	fixture := newHoldFixture(t, routingRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
		return zaiResponse(request, http.StatusOK, "text/event-stream", io.NopCloser(strings.NewReader(zaiText("hi")+zaiFinishWithUsage))), nil
	}))
	recorder := fixture.serve(t, context.Background(), holdRequest(t, true))
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "[DONE]") {
		t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	if len(fixture.billing.evidence) != 0 || len(fixture.billing.settlements) != 1 || *fixture.billing.settlements[0].OutputTokens != 4 {
		t.Fatalf("evidence=%+v settlements=%+v", fixture.billing.evidence, fixture.billing.settlements)
	}
}

func TestPassThroughHoldReleasedOnSupplierErrorStatus(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	billing := &billingFake{}
	runtime, _ := runtimeFixture(t, server, billing)
	recorder := httptest.NewRecorder()
	runtime.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil), ProxyRequest{
		TenantID: "customer", ProductID: "glm-5.3", Operation: "chat", Resource: "chat/completions", RequestID: "pass-through",
		Payload: map[string]any{"model": "glm-5.3", "messages": []any{}},
	})
	if recorder.Code != http.StatusServiceUnavailable || len(billing.evidence) != 1 || billing.evidence[0].Outcome != ReconciliationNoCharge ||
		!strings.HasPrefix(billing.evidence[0].Reference, "undelivered:"+openAICompatibleAdapter) {
		t.Fatalf("status=%d evidence=%+v", recorder.Code, billing.evidence)
	}
}
