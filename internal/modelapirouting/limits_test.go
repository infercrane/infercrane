package modelapirouting

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestWorkspaceLimiterBoundsRateAndConcurrencyPerWorkspace(t *testing.T) {
	limiter := &WorkspaceLimiter{RequestsPerMinute: 60, MaxConcurrent: 2}
	now := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	first, _, _, ok := limiter.Acquire("a", now)
	second, _, _, ok2 := limiter.Acquire("a", now)
	if !ok || !ok2 {
		t.Fatal("two requests within the limits were refused")
	}
	if _, retry, reason, ok := limiter.Acquire("a", now); ok || reason != LimitReasonConcurrency || retry <= 0 {
		t.Fatalf("third concurrent request: ok=%t reason=%q retry=%s", ok, reason, retry)
	}
	if release, _, _, ok := limiter.Acquire("b", now); !ok {
		t.Fatal("another workspace was limited by the first one")
	} else {
		release()
	}
	first()
	first() // a second release must not free another slot
	second()
	// Burst is a fifth of a minute: 12 requests, then one per second.
	admitted := 2
	for ; admitted < 20; admitted++ {
		release, retry, reason, ok := limiter.Acquire("a", now)
		if !ok {
			if reason != LimitReasonRate || retry < time.Second {
				t.Fatalf("reason=%q retry=%s", reason, retry)
			}
			break
		}
		release()
	}
	if admitted != 12 {
		t.Fatalf("admitted %d in a burst, want 12", admitted)
	}
	if release, _, _, ok := limiter.Acquire("a", now.Add(time.Second)); !ok {
		t.Fatal("the bucket did not refill after a second")
	} else {
		release()
	}
}

func TestWorkspaceLimiterIsSafeUnderConcurrentUse(t *testing.T) {
	limiter := &WorkspaceLimiter{RequestsPerMinute: 6000, MaxConcurrent: 4}
	now := time.Now()
	var wg sync.WaitGroup
	var mu sync.Mutex
	peak, inFlight := 0, 0
	for index := 0; index < 64; index++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release, _, _, ok := limiter.Acquire("tenant", now)
			if !ok {
				return
			}
			mu.Lock()
			inFlight++
			if inFlight > peak {
				peak = inFlight
			}
			mu.Unlock()
			time.Sleep(time.Millisecond)
			mu.Lock()
			inFlight--
			mu.Unlock()
			release()
		}()
	}
	wg.Wait()
	if peak > 4 {
		t.Fatalf("peak in flight %d exceeds the limit of 4", peak)
	}
}

func TestWorkspaceLimiterForgetsIdleWorkspaces(t *testing.T) {
	limiter := &WorkspaceLimiter{RequestsPerMinute: 60}
	now := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	release, _, _, _ := limiter.Acquire("idle", now)
	release()
	release, _, _, _ = limiter.Acquire("active", now.Add(2*time.Minute))
	release()
	if _, kept := limiter.buckets["idle"]; kept || len(limiter.buckets) != 1 {
		t.Fatalf("buckets=%v", limiter.buckets)
	}
}

func TestHostedRefusalsAreLimitedCountedAndLoggedWithoutContent(t *testing.T) {
	var logs bytes.Buffer
	telemetry := &Telemetry{}
	billing := &billingFake{}
	runtime := zaiStrictRuntimeFixture(t, billing, routingRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
		return zaiSupplierStream(request), nil
	}))
	runtime.Limiter = &WorkspaceLimiter{RequestsPerMinute: 5}
	runtime.Telemetry = telemetry
	runtime.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	body := `{"model":"glm-5.3-flash","messages":[{"role":"user","content":"secret prompt text"}],"max_tokens":16}`
	for index := 0; index < 3; index++ {
		recorder := httptest.NewRecorder()
		runtime.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil), zaiProxyRequest(t, body))
		if index == 2 {
			if recorder.Code != http.StatusTooManyRequests || recorder.Header().Get("Retry-After") == "" || !strings.Contains(recorder.Body.String(), "rate_limit_exceeded") {
				t.Fatalf("status=%d headers=%v body=%s", recorder.Code, recorder.Header(), recorder.Body.String())
			}
		}
	}
	if len(billing.requests) != 1 {
		t.Fatalf("reservations=%d, want one before the limit (burst is one)", len(billing.requests))
	}
	refused := zaiProxyRequest(t, `{"model":"glm-5.3-flash","messages":[{"role":"user","content":"x"}],"tools":[]}`)
	runtime.Limiter = nil
	recorder := httptest.NewRecorder()
	runtime.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil), refused)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status=%d", recorder.Code)
	}
	billing.reserveErr = ErrInsufficientPrepaidBalance
	for index := 0; index < 3; index++ {
		recorder = httptest.NewRecorder()
		runtime.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil), zaiProxyRequest(t, body))
	}
	var metrics bytes.Buffer
	telemetry.WritePrometheus(&metrics)
	for _, line := range []string{
		`infercrane_model_api_refusals_total{reason="rate_limited"} 2`,
		`infercrane_model_api_refusals_total{reason="invalid_request"} 1`,
		`infercrane_model_api_refusals_total{reason="insufficient_balance"} 3`,
	} {
		if !strings.Contains(metrics.String(), line) {
			t.Fatalf("metrics missing %q:\n%s", line, metrics.String())
		}
	}
	text := logs.String()
	if strings.Count(text, "reason=insufficient_balance") != 1 || strings.Count(text, "reason=rate_limited") != 1 {
		t.Fatalf("refusal logs are not limited to one per minute per workspace:\n%s", text)
	}
	if !strings.Contains(text, "field=tools") || !strings.Contains(text, "workspace=customer") || strings.Contains(text, "secret prompt") {
		t.Fatalf("logs=%s", text)
	}
}

func TestHostedSupplierErrorsAndHoldOutcomesAreCounted(t *testing.T) {
	telemetry := &Telemetry{}
	runtime := zaiStrictRuntimeFixture(t, &billingFake{}, routingRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
		return zaiResponse(request, http.StatusTooManyRequests, "application/json", io.NopCloser(strings.NewReader(`{}`))), nil
	}))
	runtime.Telemetry = telemetry
	recorder := httptest.NewRecorder()
	runtime.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(context.Background()), holdRequest(t, false))
	var metrics bytes.Buffer
	telemetry.WritePrometheus(&metrics)
	if !strings.Contains(metrics.String(), `infercrane_model_api_supplier_errors_total{code="rate_limited"} 1`) || !strings.Contains(metrics.String(), `infercrane_model_api_hold_evidence_total{outcome="no_charge"} 1`) {
		t.Fatalf("metrics=%s", metrics.String())
	}
}

func TestCallerHangUpFreesTheWorkspaceSlotDuringTheDrain(t *testing.T) {
	stalled, sent := make(chan struct{}), make(chan struct{})
	defer close(stalled)
	runtime := zaiStrictRuntimeFixture(t, &billingFake{}, routingRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
		close(sent)
		reader, writer := io.Pipe()
		go func() {
			_, _ = io.WriteString(writer, "data: {\"id\":\"r\",\"model\":\"glm-5.3-flash\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"a\"},\"finish_reason\":null}]}\n\n")
			select {
			case <-stalled:
			case <-request.Context().Done():
			}
			_ = writer.CloseWithError(io.ErrUnexpectedEOF)
		}()
		return zaiResponse(request, http.StatusOK, "text/event-stream", reader), nil
	}))
	limiter := &WorkspaceLimiter{RequestsPerMinute: 6000, MaxConcurrent: 1}
	runtime.Limiter = limiter
	runtime.ClientGoneDrain = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runtime.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(ctx), holdRequest(t, true))
	}()
	<-sent
	if _, _, reason, ok := limiter.Acquire("customer", time.Now()); ok || reason != LimitReasonConcurrency {
		t.Fatalf("slot was free while the first request ran: reason=%q", reason)
	}
	deadline := time.Now().Add(5 * time.Second)
	cancel()
	for {
		release, _, _, ok := limiter.Acquire("customer", time.Now())
		if ok {
			release()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("slot stayed taken after the caller hung up")
		}
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case <-done:
		t.Fatal("handler returned before the drain; the test no longer covers the drain")
	default:
	}
}
