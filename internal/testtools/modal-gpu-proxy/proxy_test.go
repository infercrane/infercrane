package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const workerKey = "worker-key"

// fakeBroker records calls and serves one lease.
type fakeBroker struct {
	mu         sync.Mutex
	state      string
	url        string
	created    []map[string]any
	heartbeats atomic.Int64
	released   atomic.Int64
	refuse     atomic.Int64 // refuse this many creates first
	// renewed, when set, is signalled without blocking on every heartbeat.
	renewed chan struct{}
}

func (b *fakeBroker) handler(t *testing.T) http.Handler {
	mux := http.NewServeMux()
	auth := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+workerKey {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			next(w, r)
		}
	}
	lease := func() map[string]any {
		b.mu.Lock()
		defer b.mu.Unlock()
		return map[string]any{"lease_id": "lease-1", "state": b.state, "url": b.url}
	}
	mux.HandleFunc("POST /v1/leases", auth(func(w http.ResponseWriter, r *http.Request) {
		if b.refuse.Add(-1) >= 0 {
			http.Error(w, "gpu limit reached", http.StatusTooManyRequests)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode create: %v", err)
		}
		b.mu.Lock()
		b.created = append(b.created, body)
		b.mu.Unlock()
		out := lease()
		out["api_key"] = "upstream-key"
		_ = json.NewEncoder(w).Encode(out)
	}))
	mux.HandleFunc("GET /v1/leases/{id}", auth(func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(lease()) }))
	mux.HandleFunc("POST /v1/leases/{id}/heartbeat", auth(func(w http.ResponseWriter, _ *http.Request) {
		b.heartbeats.Add(1)
		if b.renewed != nil {
			select {
			case b.renewed <- struct{}{}:
			default:
			}
		}
		_ = json.NewEncoder(w).Encode(lease())
	}))
	mux.HandleFunc("DELETE /v1/leases/{id}", auth(func(w http.ResponseWriter, _ *http.Request) {
		b.released.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	return mux
}

func (b *fakeBroker) set(state, url string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.state, b.url = state, url
}

// fakeServer stands in for vLLM behind the tunnel.
func fakeServer(t *testing.T, healthy *atomic.Bool, seenAuth *atomic.Value, release chan struct{}) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		if !healthy.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintln(w, "vllm:num_requests_waiting 3")
	})
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		seenAuth.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"first\"}}]}\n\n")
		w.(http.Flusher).Flush()
		<-release // the second chunk only comes after the test saw the first
		fmt.Fprint(w, "data: [DONE]\n\n")
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

func TestProxyHealthFollowsTheRemoteServer(t *testing.T) {
	var healthy atomic.Bool
	var auth atomic.Value
	upstream := fakeServer(t, &healthy, &auth, make(chan struct{}))
	proxy := &Proxy{WorkerKey: workerKey, HealthCache: time.Nanosecond}
	pod := httptest.NewServer(proxy)
	defer pod.Close()

	status := func(path string) int {
		response, err := http.Get(pod.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		return response.StatusCode
	}
	if got := status("/health"); got != http.StatusServiceUnavailable {
		t.Fatalf("health without a lease = %d, want 503", got)
	}
	if got := status("/metrics"); got != http.StatusServiceUnavailable {
		t.Fatalf("requests without a lease = %d, want 503", got)
	}
	if err := proxy.SetLease(Lease{ID: "lease-1", State: LeaseReady, URL: upstream.URL, APIKey: "upstream-key"}); err != nil {
		t.Fatal(err)
	}
	if got := status("/health"); got != http.StatusServiceUnavailable {
		t.Fatalf("health while the remote server is unhealthy = %d, want 503", got)
	}
	healthy.Store(true)
	if got := status("/health"); got != http.StatusOK {
		t.Fatalf("health with a healthy remote server = %d, want 200", got)
	}
	if got := status("/metrics"); got != http.StatusOK {
		t.Fatalf("metrics = %d, want 200 without a key, as vLLM serves them", got)
	}
	if stats := proxy.Stats(); stats.Samples == 0 || stats.RTTp95MS < stats.RTTMinMS {
		t.Fatalf("stats = %+v, want health round trips recorded", stats)
	}
	proxy.End(ErrLeaseEnded)
	if got := status("/health"); got != http.StatusServiceUnavailable {
		t.Fatalf("health after the lease ended = %d, want 503", got)
	}
}

func TestProxyRefusesNotReadyLeases(t *testing.T) {
	proxy := &Proxy{WorkerKey: workerKey}
	for _, lease := range []Lease{
		{ID: "a", State: LeaseStarting, URL: "https://x.modal.host", APIKey: "k"},
		{ID: "b", State: LeaseReady, URL: "", APIKey: "k"},
		{ID: "c", State: LeaseReady, URL: "https://x.modal.host"},
		{ID: "d", State: LeaseReady, URL: "ftp://x", APIKey: "k"},
	} {
		if err := proxy.SetLease(lease); err == nil {
			t.Fatalf("SetLease(%+v) succeeded, want refusal", lease)
		}
	}
}

func TestProxySwapsTheKeyAndStreamsWithoutBuffering(t *testing.T) {
	var healthy atomic.Bool
	healthy.Store(true)
	var auth atomic.Value
	release := make(chan struct{})
	upstream := fakeServer(t, &healthy, &auth, release)
	proxy := &Proxy{WorkerKey: workerKey}
	if err := proxy.SetLease(Lease{ID: "lease-1", State: LeaseReady, URL: upstream.URL, APIKey: "upstream-key"}); err != nil {
		t.Fatal(err)
	}
	pod := httptest.NewServer(proxy)
	defer pod.Close()

	unauthorized, err := http.Post(pod.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	unauthorized.Body.Close()
	if unauthorized.StatusCode != http.StatusUnauthorized {
		t.Fatalf("request without the worker key = %d, want 401", unauthorized.StatusCode)
	}

	request, _ := http.NewRequest(http.MethodPost, pod.URL+"/v1/chat/completions", strings.NewReader(`{"stream":true}`))
	request.Header.Set("Authorization", "Bearer "+workerKey)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	reader := bufio.NewReader(response.Body)
	first, err := reader.ReadString('\n')
	if err != nil || !strings.Contains(first, "first") {
		t.Fatalf("first streamed line = %q, %v; want it before the server finishes", first, err)
	}
	close(release)
	rest, _ := reader.ReadString(0)
	if !strings.Contains(rest, "[DONE]") {
		t.Fatalf("stream tail = %q, want [DONE]", rest)
	}
	if got := auth.Load(); got != "Bearer upstream-key" {
		t.Fatalf("upstream saw Authorization %q, want the lease key only", got)
	}
}

// gatedBody holds the request body back until open is closed, as a loaded
// pod does when its copy of the body to the remote server starts late.
type gatedBody struct {
	io.ReadCloser
	open <-chan struct{}
}

func (b gatedBody) Read(p []byte) (int, error) {
	<-b.open
	return b.ReadCloser.Read(p)
}

func TestProxyKeepsTheStreamWhileTheBodyIsStillBeingCopied(t *testing.T) {
	// Seen on a loaded CI runner: the remote server's first chunk reached the
	// caller before the request body was copied upstream. The pod then
	// discarded the rest of the body, the copy failed, and the transport
	// closed the upstream connection with the stream half sent.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = http.NewResponseController(w).EnableFullDuplex()
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: first\n\n")
		w.(http.Flusher).Flush()
		if body, err := io.ReadAll(r.Body); err != nil || string(body) != `{"stream":true}` {
			t.Errorf("upstream request body = %q, %v; want all of it", body, err)
			return
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()
	proxy := &Proxy{WorkerKey: workerKey}
	if err := proxy.SetLease(Lease{ID: "lease-1", State: LeaseReady, URL: upstream.URL, APIKey: "upstream-key"}); err != nil {
		t.Fatal(err)
	}
	open := make(chan struct{})
	release := sync.OnceFunc(func() { close(open) })
	pod := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = gatedBody{ReadCloser: r.Body, open: open}
		proxy.ServeHTTP(w, r)
	}))
	defer pod.Close()
	defer release() // before pod.Close, which waits for the gated request

	request, _ := http.NewRequest(http.MethodPost, pod.URL+"/v1/chat/completions", strings.NewReader(`{"stream":true}`))
	request.Header.Set("Authorization", "Bearer "+workerKey)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	reader := bufio.NewReader(response.Body)
	if first, err := reader.ReadString('\n'); err != nil || !strings.Contains(first, "first") {
		t.Fatalf("first streamed line = %q, %v", first, err)
	}
	release()
	if rest, _ := reader.ReadString(0); !strings.Contains(rest, "[DONE]") {
		t.Fatalf("stream tail = %q, want [DONE] after the body reached the server", rest)
	}
	if stats := proxy.Stats(); stats.FailedRequests != 0 {
		t.Fatalf("stats = %+v, want no failed requests", stats)
	}
}

func TestAcquireWaitsForGrantAndReadiness(t *testing.T) {
	var healthy atomic.Bool
	var auth atomic.Value
	upstream := fakeServer(t, &healthy, &auth, make(chan struct{}))
	fake := &fakeBroker{state: LeaseStarting}
	fake.refuse.Store(2)
	server := httptest.NewServer(fake.handler(t))
	defer server.Close()
	broker := Broker{BaseURL: server.URL, Token: workerKey}
	go func() {
		time.Sleep(50 * time.Millisecond)
		fake.set(LeaseReady, upstream.URL)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	lease, err := acquire(ctx, broker, "pod-a", "Qwen/Qwen3-8B", []string{"--served-model-name", "Qwen/Qwen3-8B", "--kv-cache-dtype", "fp8"}, 5*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if lease.State != LeaseReady || lease.URL != upstream.URL || lease.APIKey != "upstream-key" {
		t.Fatalf("lease = %+v, want ready with the granted key", lease)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.created) != 1 {
		t.Fatalf("creates recorded = %d, want 1 after two refusals", len(fake.created))
	}
	got := fmt.Sprint(fake.created[0]["args"])
	if got != "[--served-model-name Qwen/Qwen3-8B --kv-cache-dtype fp8]" || fake.created[0]["model"] != "Qwen/Qwen3-8B" || fake.created[0]["pod"] != "pod-a" {
		t.Fatalf("create body = %v, want the exact server arguments", fake.created[0])
	}
}

func TestAcquireStopsOnAFailedServer(t *testing.T) {
	fake := &fakeBroker{state: LeaseFailed}
	server := httptest.NewServer(fake.handler(t))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := acquire(ctx, Broker{BaseURL: server.URL, Token: workerKey}, "pod-a", "m", nil, time.Millisecond)
	if !errors.Is(err, ErrLeaseEnded) {
		t.Fatalf("acquire error = %v, want ErrLeaseEnded", err)
	}
}

func TestAcquireReleasesWhenThePodStopsWhileStarting(t *testing.T) {
	fake := &fakeBroker{state: LeaseStarting, renewed: make(chan struct{}, 1)}
	server := httptest.NewServer(fake.handler(t))
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The pod stops once the broker has granted the lease and the pod has
	// renewed it while the server starts. A fixed delay could instead stop it
	// while the grant is still in flight, when there is no lease to release.
	// The timer only keeps a regression from hanging the test; the heartbeat
	// check below then fails.
	go func() {
		select {
		case <-fake.renewed:
		case <-time.After(10 * time.Second):
		}
		cancel()
	}()
	if _, err := acquire(ctx, Broker{BaseURL: server.URL, Token: workerKey}, "pod-a", "m", nil, time.Millisecond); !errors.Is(err, context.Canceled) {
		t.Fatalf("acquire error = %v, want context.Canceled once the pod stopped", err)
	}
	if fake.released.Load() != 1 {
		t.Fatalf("releases = %d, want the starting lease released", fake.released.Load())
	}
	if fake.heartbeats.Load() == 0 {
		t.Fatal("a starting lease was never renewed")
	}
}

func TestKeepAliveEndsWhenTheBrokerEndsTheLease(t *testing.T) {
	fake := &fakeBroker{state: LeaseReady, url: "https://x.modal.host"}
	server := httptest.NewServer(fake.handler(t))
	defer server.Close()
	go func() {
		time.Sleep(20 * time.Millisecond)
		fake.set(LeaseStopped, "")
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := keepAlive(ctx, Broker{BaseURL: server.URL, Token: workerKey}, "lease-1", time.Millisecond)
	if !errors.Is(err, ErrLeaseEnded) {
		t.Fatalf("keepAlive = %v, want ErrLeaseEnded once the broker stopped the lease", err)
	}
}

func TestKeepAliveGivesUpOnAnUnreachableBroker(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	server.Close() // nothing listens any more
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := keepAlive(ctx, Broker{BaseURL: server.URL, Token: workerKey, Client: &http.Client{Timeout: 50 * time.Millisecond}}, "lease-1", time.Millisecond)
	if !errors.Is(err, ErrLeaseEnded) {
		t.Fatalf("keepAlive = %v, want ErrLeaseEnded after the broker stayed unreachable", err)
	}
}

func TestParseKeepsServerArgumentsVerbatim(t *testing.T) {
	parsed, err := parse([]string{"--broker", "http://host:1", "--port", "8080", "--model", "Qwen/Qwen3-8B", "--", "--served-model-name", "Qwen/Qwen3-8B", "--quantization", "fp8"})
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(parsed.serverArgs) != "[--served-model-name Qwen/Qwen3-8B --quantization fp8]" {
		t.Fatalf("server args = %v", parsed.serverArgs)
	}
	if _, err := parse([]string{"--port", "8080"}); err == nil {
		t.Fatal("parse without broker and model succeeded")
	}
}
