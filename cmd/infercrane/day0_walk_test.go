package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/config"
)

// A hosted request with no balance prints one plain line and what to do,
// never the raw JSON body, and fails.
func TestRequestRendersAGatewayRefusalAsOneLineAndANextStep(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Request-ID", "req-402")
		w.WriteHeader(http.StatusPaymentRequired)
		_, _ = io.WriteString(w, `{"error":{"message":"Your prepaid balance is too low for this request. Add credits under Billing in the InferCrane dashboard, then send it again.","type":"billing_error","param":null,"code":"insufficient_balance"}}`)
	}))
	defer server.Close()
	isolatedClientConfig(t)
	t.Setenv("INFERCRANE_URL", server.URL)
	t.Setenv("INFERCRANE_API_KEY", "secret")
	t.Setenv("INFERCRANE_CONSOLE_URL", "https://console.example")
	t.Setenv("NO_COLOR", "1")

	_, stderr, err := runCLI(t, "request", "glm-5.3-flash")
	if err == nil {
		t.Fatal("a refused request must fail")
	}
	for _, want := range []string{
		"Error: Your prepaid balance is too low for this request.",
		"Next: Add credits under Billing in the dashboard (https://console.example), then send the request again.",
		"Code: insufficient_balance",
		"Request ID: req-402",
	} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("stderr lacks %q:\n%s", want, stderr)
		}
	}
	if strings.Contains(stderr, `{"error"`) || strings.Contains(stderr, "HTTP 402:") {
		t.Fatalf("raw body printed:\n%s", stderr)
	}

	_, stderr, err = runCLI(t, "request", "glm-5.3-flash", "--output", "json")
	var envelope struct {
		Error map[string]any `json:"error"`
	}
	if err == nil || json.Unmarshal([]byte(stderr), &envelope) != nil || envelope.Error["code"] != "insufficient_balance" || envelope.Error["status"] != float64(402) || envelope.Error["request_id"] != "req-402" {
		t.Fatalf("json error=%s err=%v", stderr, err)
	}
}

func TestGatewayErrorWithoutAnOpenAIBodyStillReadsPlainly(t *testing.T) {
	err := gatewayError(config.Config{}, "coder", http.StatusBadGateway, []byte("<html>bad gateway</html>"), "")
	message, hints := humanError(err)
	if message != "the gateway refused the request (HTTP 502)" || len(hints) == 0 || !strings.Contains(hints[0], "infercrane doctor coder") {
		t.Fatalf("message=%q hints=%v", message, hints)
	}
	if strings.Contains(message, "<html>") {
		t.Fatal("raw body in message")
	}
}

// Empty lists say what to run next instead of printing a bare header.
func TestEmptyListsPrintTheNextCommand(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[]}`)
	}))
	defer server.Close()
	cfg := config.Config{ControlURL: server.URL, APIKey: "secret"}
	t.Setenv("NO_COLOR", "1")
	for name, run := range map[string]func() error{
		"deployments": func() error { return listDeployments(context.Background(), cfg, nil) },
		"endpoints":   func() error { return endpointCommand(context.Background(), cfg, []string{"list"}) },
	} {
		output, err := captureStdout(t, run)
		want := noDeploymentsLine
		if name == "endpoints" {
			want = noEndpointsLine
		}
		if err != nil || strings.TrimSpace(output) != want {
			t.Fatalf("%s: err=%v output=%q", name, err, output)
		}
	}
	if output := renderDeploymentList(plainTheme, nil, time.Now()); !strings.Contains(output, "infercrane deploy MODEL") {
		t.Fatalf("styled empty list=%q", output)
	}
}

// principal list shows keys and service accounts without any secret.
func TestPrincipalListShowsKeysWithoutSecrets(t *testing.T) {
	var requested string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requested = r.Method + " " + r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[
			{"id":"p-1","tenant_id":"t","name":"test","role":"admin","kind":"service_account","scopes":["read"],"disabled":false,"created_at":"2026-09-28T10:00:00Z","expires_at":null},
			{"id":"p-2","tenant_id":"t","name":"laptop","role":"admin","kind":"cli_session","scopes":["read"],"disabled":true,"created_at":"2026-11-30T10:00:00Z","expires_at":"2027-02-28T10:00:00Z"}]}`)
	}))
	defer server.Close()
	cfg := config.Config{ControlURL: server.URL, APIKey: "secret"}
	output, err := captureStdout(t, func() error { return principalAPICommand(context.Background(), cfg, []string{"list"}) })
	if err != nil || requested != "GET /api/v1/principals" {
		t.Fatalf("err=%v requested=%q", err, requested)
	}
	for _, want := range []string{"ID", "p-1", "test", "service_account", "active", "2026-09-28", "never", "p-2", "revoked", "2027-02-28"} {
		if !strings.Contains(output, want) {
			t.Fatalf("output lacks %q:\n%s", want, output)
		}
	}
	if strings.Contains(output, "secret") || strings.Contains(output, "ic_") {
		t.Fatalf("a credential was printed:\n%s", output)
	}
	output, err = captureStdout(t, func() error {
		return principalAPICommand(context.Background(), cfg, []string{"list", "--output", "json"})
	})
	var listed struct {
		Data []principalSummary `json:"data"`
	}
	if err != nil || json.Unmarshal([]byte(output), &listed) != nil || len(listed.Data) != 2 || listed.Data[1].ExpiresAt == nil {
		t.Fatalf("json=%s err=%v", output, err)
	}
	if err = principalAPICommand(context.Background(), cfg, []string{"list", "extra"}); err == nil {
		t.Fatal("a stray argument must be refused")
	}
}

// An operator key in the environment never goes to the hosted service
// because nothing named a control plane, for any command or for init.
func TestEnvironmentKeyNeedsANamedControlPlane(t *testing.T) {
	isolatedClientConfig(t)
	t.Setenv("INFERCRANE_CONTROL_URL", "")
	t.Setenv("INFERCRANE_API_KEY", "operator-key-000000000000000000")
	for _, args := range [][]string{{"deployments"}, {"whoami"}, {"init"}, {"init", "--skip-check"}} {
		_, stderr, err := runCLI(t, args...)
		if err == nil || !strings.Contains(stderr, "INFERCRANE_URL") || !strings.Contains(stderr, "https://api.infercrane.com") {
			t.Fatalf("%v: err=%v stderr=%q", args, err, stderr)
		}
	}
	// The help line says so instead of claiming the hosted service.
	output, err := captureStdout(t, func() error { return run(context.Background(), nil) })
	if err != nil || !strings.Contains(output, "no control plane is named") {
		t.Fatalf("err=%v help=%s", err, output)
	}
}

// INFERCRANE_CONTROL_URL comes before INFERCRANE_URL, as in the SDKs.
func TestCLIReadsTheSDKControlURLVariableFirst(t *testing.T) {
	recorder := useFakeControlPlane(t)
	t.Setenv("INFERCRANE_CONTROL_URL", os.Getenv("INFERCRANE_URL"))
	t.Setenv("INFERCRANE_URL", "http://127.0.0.1:1")
	if _, _, err := runCLI(t, "integrations", "--output", "json"); err != nil || len(recorder.seen()) != 1 {
		t.Fatalf("err=%v seen=%v", err, recorder.seen())
	}
}
