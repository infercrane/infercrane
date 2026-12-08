package router

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"strconv"
	"testing"
	"time"
)

// The tests start this test binary as a stand-in vLLM Router: TestMain hands
// the process to fakeRouter before the test flags are parsed, so the router
// arguments Start passes are read as they are.
const fakeRouterEnv = "INFERCRANE_FAKE_VLLM_ROUTER"

func TestMain(m *testing.M) {
	if os.Getenv(fakeRouterEnv) == "1" {
		fakeRouter(os.Args[1:])
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// fakeRouter serves like a vLLM Router whose worker is busy with a full batch:
// a completion waits FAKE_ROUTER_COMPLETION_MS before its answer, and a model
// list is answered at once when it carries the worker key.
func fakeRouter(args []string) {
	host, port, key := "127.0.0.1", "", ""
	for i := 0; i+1 < len(args); i++ {
		switch args[i] {
		case "--host":
			host = args[i+1]
		case "--port":
			port = args[i+1]
		case "--api-key":
			key = args[i+1]
		}
	}
	completion, _ := strconv.Atoi(os.Getenv("FAKE_ROUTER_COMPLETION_MS"))
	model := os.Getenv("FAKE_ROUTER_MODEL")
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+key || os.Getenv("FAKE_ROUTER_REJECT_KEY") == "1" {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": []map[string]string{{"id": model}}})
	})
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(time.Duration(completion) * time.Millisecond)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	})
	_ = http.ListenAndServe(net.JoinHostPort(host, port), mux)
}

func freePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port
}

func startFakeRouter(t *testing.T, timeout time.Duration, env map[string]string) (*VLLM, Spec, time.Duration, string, error) {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(fakeRouterEnv, "1")
	t.Setenv("FAKE_ROUTER_MODEL", "Qwen/Qwen3-8B")
	for name, value := range env {
		t.Setenv(name, value)
	}
	backend := NewVLLM(binary, "control-plane-key")
	backend.ReadinessTimeout = timeout
	spec := Spec{DeploymentID: "d1", ProcessID: "d1-1", Model: "Qwen/Qwen3-8B", Workers: []string{"http://127.0.0.1:1"}, Strategy: "round-robin", Host: "127.0.0.1", Port: freePort(t), WorkerAPIKey: "deployment-worker-key"}
	began := time.Now()
	endpoint, err := backend.Start(context.Background(), spec)
	elapsed := time.Since(began)
	t.Cleanup(func() { _ = backend.Stop(spec.ProcessID) })
	return backend, spec, elapsed, endpoint, err
}

// Step 1 of the optimizer plan (25 Nov 2026) lost its route under 128 requests
// at once: a new router generation needed a one-token completion within
// 500 ms, and a worker running a full batch answers later than that. Here
// every completion takes 3 s, and the router must still be ready.
func TestStartIsReadyWhileTheWorkerRunsAFullBatch(t *testing.T) {
	backend, spec, elapsed, endpoint, err := startFakeRouter(t, 10*time.Second, map[string]string{"FAKE_ROUTER_COMPLETION_MS": "3000"})
	if err != nil {
		t.Fatalf("Start = %v after %s, want ready", err, elapsed)
	}
	if endpoint != "http://127.0.0.1:"+strconv.Itoa(spec.Port) {
		t.Fatalf("endpoint = %q", endpoint)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("ready after %s, want well inside the readiness timeout", elapsed)
	}
	if !backend.Running(spec.ProcessID) {
		t.Fatal("router process is not running after a successful start")
	}
}

func TestStartRefusesARouterWhoseWorkerRejectsTheKey(t *testing.T) {
	backend, spec, _, _, err := startFakeRouter(t, 1500*time.Millisecond, map[string]string{"FAKE_ROUTER_REJECT_KEY": "1"})
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Start = %v, want ErrUnavailable", err)
	}
	if backend.Running(spec.ProcessID) {
		t.Fatal("a router that never became ready is still running")
	}
}

func TestStartRefusesARouterThatDoesNotServeTheModel(t *testing.T) {
	_, _, _, _, err := startFakeRouter(t, 1500*time.Millisecond, map[string]string{"FAKE_ROUTER_MODEL": "another/model"})
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Start = %v, want ErrUnavailable", err)
	}
}

func TestServesModelSendsTheWorkerKey(t *testing.T) {
	var seen string
	server := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"data":[{"id":"m"}]}`))
	})}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	client := &http.Client{Timeout: time.Second}
	if !servesModel(context.Background(), client, "http://"+listener.Addr().String(), "worker-key", "m") {
		t.Fatal("servesModel = false for a listed model")
	}
	if seen != "Bearer worker-key" {
		t.Fatalf("Authorization = %q", seen)
	}
	if servesModel(context.Background(), client, "http://"+listener.Addr().String(), "worker-key", "other") {
		t.Fatal("servesModel = true for a model the worker does not list")
	}
}
