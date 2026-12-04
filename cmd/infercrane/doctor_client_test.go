package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/infercrane/infercrane/internal/config"
)

// doctorServer is a control plane that answers doctor's calls. operator
// decides whether /api/v1/doctor returns the server's own checks or 403.
type doctorServer struct {
	mu             sync.Mutex
	paths          []string
	operator       bool
	otherForbidden bool
}

func (d *doctorServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	d.paths = append(d.paths, r.URL.RequestURI())
	d.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.URL.Path == "/livez":
		_, _ = io.WriteString(w, `{"status":"ok"}`)
	case r.Header.Get("Authorization") != "Bearer secret":
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"code":"unauthorized","message":"invalid credential"}}`)
	case r.URL.Path == "/api/v1/whoami":
		_, _ = io.WriteString(w, `{"principal":{"id":"p1","tenant_id":"hosted-1b5e","name":"Ada","role":"admin"}}`)
	case r.URL.Path == "/api/v1/doctor" && d.operator:
		_, _ = io.WriteString(w, `{"ready":true,"checks":[{"name":"vLLM Router","status":"pass","message":"Router binary found at /usr/local/bin/vllm-router"}]}`)
	case r.URL.Path == "/api/v1/doctor" && d.otherForbidden:
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"error":{"code":"permission_denied","message":"principal is not allowed"}}`)
	case r.URL.Path == "/api/v1/doctor":
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"error":{"code":"diagnostics_operator_only","message":"control-plane diagnostics are for the operator"}}`)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (d *doctorServer) requested() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.paths...)
}

func doctorConfig(t *testing.T, url, key string) config.Config {
	t.Helper()
	t.Setenv("INFERCRANE_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	return config.Config{ControlURL: url, APIKey: key, ClientContextName: "default", CredentialSource: "test keychain"}
}

// A workspace on a hosted control plane gets its own checks and a plain
// statement of what it cannot check, never the server's layout.
func TestDoctorChecksTheClientAndLeavesServerChecksToTheOperator(t *testing.T) {
	server := &doctorServer{}
	httpServer := httptest.NewServer(server)
	defer httpServer.Close()
	cfg := doctorConfig(t, httpServer.URL, "secret")

	output, err := captureStdout(t, func() error { return doctorCommand(context.Background(), cfg, nil) })
	if err != nil {
		t.Fatalf("err=%v output:\n%s", err, output)
	}
	for _, want := range []string{"PASS  CLI config", "PASS  Control plane", "PASS  Signed in            Ada (admin), key from test keychain", "PASS  Workspace            hosted-1b5e", "Not checked", "its operator checks them", "infercrane doctor ENDPOINT"} {
		if !strings.Contains(output, want) {
			t.Fatalf("output lacks %q:\n%s", want, output)
		}
	}
	if strings.Contains(output, "/usr/local/bin") {
		t.Fatalf("server layout shown to a workspace:\n%s", output)
	}

	output, err = captureStdout(t, func() error {
		return doctorCommand(context.Background(), cfg, []string{"--cloud", "--gpu", "L4", "--output", "json"})
	})
	if err != nil {
		t.Fatal(err)
	}
	var report doctorReport
	if err = json.Unmarshal([]byte(output), &report); err != nil || !report.Ready || report.ServerChecks != serverChecksOperatorOnly || len(report.Checks) != 4 {
		t.Fatalf("report=%+v err=%v", report, err)
	}
	if !strings.Contains(strings.Join(report.NotChecked, " "), "--cloud") {
		t.Fatalf("provider flags not explained: %v", report.NotChecked)
	}
	if paths := server.requested(); paths[len(paths)-1] != "/api/v1/doctor?aws=false&cloud=true&gcp=false&gpu=L4&kubernetes=false&serverless=false" {
		t.Fatalf("paths=%v", paths)
	}
}

// The operator still gets the server's checks after the client's.
func TestDoctorShowsServerChecksToTheOperator(t *testing.T) {
	server := &doctorServer{operator: true}
	httpServer := httptest.NewServer(server)
	defer httpServer.Close()
	cfg := doctorConfig(t, httpServer.URL, "secret")
	output, err := captureStdout(t, func() error { return doctorCommand(context.Background(), cfg, []string{"--output", "json"}) })
	if err != nil {
		t.Fatal(err)
	}
	var report doctorReport
	if err = json.Unmarshal([]byte(output), &report); err != nil || report.ServerChecks != serverChecksIncluded || len(report.Checks) != 5 || report.Checks[4].Name != "vLLM Router" {
		t.Fatalf("report=%+v err=%v", report, err)
	}
	if !isLocalControlPlane(httpServer.URL) || isLocalControlPlane(config.HostedControlURL) {
		t.Fatal("loopback detection")
	}
}

// Without a key, or with a refused one, doctor fails its own check and never
// asks for the server's.
func TestDoctorReportsAMissingOrRefusedKey(t *testing.T) {
	server := &doctorServer{operator: true}
	httpServer := httptest.NewServer(server)
	defer httpServer.Close()
	for key, want := range map[string]string{"": "FAIL  Signed in            No key for context default", "wrong": "FAIL  Signed in            The control plane refused the key"} {
		cfg := doctorConfig(t, httpServer.URL, key)
		output, err := captureStdout(t, func() error { return doctorCommand(context.Background(), cfg, nil) })
		if err == nil || !strings.Contains(output, want) || !strings.Contains(output, "Fix: Run infercrane login") || !strings.Contains(output, "sign in first") {
			t.Fatalf("key %q: err=%v output:\n%s", key, err, output)
		}
	}
	for _, path := range server.requested() {
		if strings.HasPrefix(path, "/api/v1/doctor") {
			t.Fatalf("server checks requested without a sign-in: %v", server.requested())
		}
	}
}

func TestDoctorReportsAnUnreachableControlPlane(t *testing.T) {
	httpServer := httptest.NewServer(http.NotFoundHandler())
	url := httpServer.URL
	httpServer.Close()
	cfg := doctorConfig(t, url, "secret")
	output, err := captureStdout(t, func() error { return doctorCommand(context.Background(), cfg, nil) })
	if err == nil || !strings.Contains(output, "FAIL  Control plane        "+url+" is unreachable") || strings.Contains(output, "Signed in") {
		t.Fatalf("err=%v output:\n%s", err, output)
	}
}

// `infercrane doctor` runs through the CLI without a key at all.
func TestDoctorRunsWithoutAKeyThroughTheCLI(t *testing.T) {
	server := &doctorServer{}
	httpServer := httptest.NewServer(server)
	defer httpServer.Close()
	isolatedClientConfig(t)
	t.Setenv("INFERCRANE_URL", httpServer.URL)
	stdout, _, err := runCLI(t, "doctor")
	if err == nil || !strings.Contains(stdout, "No key for context default") || strings.Contains(stdout, "not signed in;") {
		t.Fatalf("err=%v stdout:\n%s", err, stdout)
	}
}

// Only the operator-only refusal counts as "operator only"; another 403 is
// reported as a server check that could not be read.
func TestDoctorTellsAnOperatorOnlyRefusalFromAnotherForbidden(t *testing.T) {
	server := &doctorServer{otherForbidden: true}
	httpServer := httptest.NewServer(server)
	defer httpServer.Close()
	cfg := doctorConfig(t, httpServer.URL, "secret")
	output, err := captureStdout(t, func() error { return doctorCommand(context.Background(), cfg, []string{"--output", "json"}) })
	if err != nil {
		t.Fatal(err)
	}
	var report doctorReport
	if err = json.Unmarshal([]byte(output), &report); err != nil || report.ServerChecks != serverChecksUnavailable || report.Checks[len(report.Checks)-1].Status != "warn" {
		t.Fatalf("report=%+v err=%v", report, err)
	}
}

// A key from the environment with no control plane named, or a --context
// that does not exist, stops doctor before any request.
func TestDoctorStopsBeforeAnyRequestWithoutANamedControlPlane(t *testing.T) {
	isolatedClientConfig(t)
	t.Setenv("INFERCRANE_CONTROL_URL", "")
	t.Setenv("INFERCRANE_API_KEY", "operator-key-000000000000000000")
	stdout, stderr, err := runCLI(t, "doctor")
	if err == nil || stdout != "" || !strings.Contains(stderr, "set INFERCRANE_URL (https://api.infercrane.com for the hosted service)") {
		t.Fatalf("err=%v stdout=%q stderr=%q", err, stdout, stderr)
	}
	t.Setenv("INFERCRANE_API_KEY", "")
	stdout, stderr, err = runCLI(t, "--context", "typo", "doctor")
	if err == nil || stdout != "" || !strings.Contains(stderr, `context "typo" was not found`) {
		t.Fatalf("err=%v stdout=%q stderr=%q", err, stdout, stderr)
	}
}
