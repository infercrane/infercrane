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

	"github.com/infercrane/infercrane/internal/config"
)

func captureStderr(t *testing.T, run func() error) (string, error) {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	original := os.Stderr
	os.Stderr = writer
	runErr := run()
	os.Stderr = original
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	output, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	return string(output), runErr
}

func hostedChatServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Fatalf("unexpected %s", r.URL.Path)
		}
		w.Header().Set("X-Request-ID", "req_0123")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-upstream","choices":[{"message":{"content":"Hello."}}]}`))
	}))
}

func TestRequestNamesTheGatewayRequestIDOutsideTheAnswer(t *testing.T) {
	server := hostedChatServer(t)
	defer server.Close()
	cfg := config.Config{ControlURL: server.URL, APIKey: "secret"}
	var stdout string
	stderr, err := captureStderr(t, func() error {
		var runErr error
		stdout, runErr = captureStdout(t, func() error { return requestCommand(context.Background(), cfg, []string{"glm-5.3-flash"}) })
		return runErr
	})
	if err != nil || stdout != "Hello.\n" || !strings.Contains(stderr, "Request ID  req_0123  (infercrane request inspect req_0123)") {
		t.Fatalf("stdout=%q stderr=%q err=%v", stdout, stderr, err)
	}

	stdout, err = captureStdout(t, func() error {
		return requestCommand(context.Background(), cfg, []string{"glm-5.3-flash", "--output", "json"})
	})
	var document map[string]any
	if err != nil || json.Unmarshal([]byte(stdout), &document) != nil || document["infercrane_request_id"] != "req_0123" || document["id"] != "chatcmpl-upstream" {
		t.Fatalf("json=%q err=%v", stdout, err)
	}
}

func TestRequestInspectShowsAHostedCallAndWhatIsNotRecorded(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/requests/req_0123" {
			t.Fatalf("unexpected %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"request_id":"req_0123","kind":"hosted_model_api","model":"glm-5.3-flash","billing_state":"settled","charged_microusd":53,"input_tokens":18,"output_tokens":100,"reserved_at":"2026-11-30T03:30:25Z","sent_at":"2026-11-30T03:30:25Z","response_started_at":"2026-11-30T03:30:26Z","request_log":"not_recorded","content_recorded":false}`))
	}))
	defer server.Close()
	output, err := captureStdout(t, func() error {
		return requestInspectCommand(context.Background(), config.Config{ControlURL: server.URL, APIKey: "secret"}, []string{"req_0123"})
	})
	for _, want := range []string{"hosted Model API call", "glm-5.3-flash", "settled", "0.000053 USD", "18 tokens", "The request log has no entry for hosted Model API calls", "latency, time to first token, and routing are not recorded"} {
		if err != nil || !strings.Contains(output, want) {
			t.Fatalf("output %q does not say %q (err=%v)", output, want, err)
		}
	}
}

func TestControlCallsNameTheCLIVersion(t *testing.T) {
	var userAgent string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		userAgent = r.Header.Get("User-Agent")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()
	var response map[string]any
	if err := controlJSON(context.Background(), config.Config{ControlURL: server.URL, APIKey: "secret"}, http.MethodGet, "/api/v1/whoami", "", nil, &response); err != nil {
		t.Fatal(err)
	}
	if userAgent != "infercrane-cli/"+version {
		t.Fatalf("User-Agent=%q", userAgent)
	}
}
