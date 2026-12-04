package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/config"
	"github.com/infercrane/infercrane/internal/integration"
	"github.com/infercrane/infercrane/internal/intentplan"
	"github.com/infercrane/infercrane/internal/pricing"
	"github.com/infercrane/infercrane/internal/spec"
)

// startServer answers planning requests with the real planner, RunPod
// connected and its L4 and H100 priced.
func startServer(t *testing.T, received *intentplan.Request) *httptest.Server {
	t.Helper()
	return startServerFor(t, received, operatorWorkspace)
}

// startServerFor is startServer for a given workspace: who is signed in and
// what compute it has, which decides the deploy command `start` ends with.
func startServerFor(t *testing.T, received *intentplan.Request, workspace testWorkspace) *httptest.Server {
	t.Helper()
	registry, err := integration.V1Catalog()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	price := func(hourly float64) pricing.Estimate {
		return pricing.Estimate{Currency: "USD", Hourly: hourly, CostScope: pricing.CostScopeInstanceTotal, Authority: pricing.PriceAuthorityProviderAPI, Source: "https://api.runpod.io/graphql", ObservedAt: now, StaleAfter: time.Hour}
	}
	planner := intentplan.Planner{Compatibility: registry.Snapshot().Compatibility, Providers: []intentplan.Provider{{ID: "runpod", Label: "RunPod", State: "ready"}},
		Prices: map[pricing.Request]pricing.Estimate{
			{Cloud: "runpod", Region: "global", GPU: "NVIDIA L4", GPUCount: 1, Replicas: 1}:             price(.44),
			{Cloud: "runpod", Region: "global", GPU: "NVIDIA H100 80GB HBM3", GPUCount: 1, Replicas: 1}: price(2.39),
		}}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if workspace.answer(w, r) {
			return
		}
		if r.URL.Path != "/api/v1/planning/intents" || r.Method != http.MethodPost {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
		var request intentplan.Request
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		*received = request
		plan, err := planner.Plan(request)
		if err != nil {
			http.Error(w, err.Error(), http.StatusUnprocessableEntity)
			return
		}
		_ = json.NewEncoder(w).Encode(intentplan.NewEnvelope(plan))
	}))
}

// A model Start does not size gets the reason and the command that does
// plan it, and the header counts in plain words.
func TestStartPointsAModelWithoutAStartingSetupToItsCommand(t *testing.T) {
	var received intentplan.Request
	server := startServer(t, &received)
	defer server.Close()
	cfg := config.Config{ControlURL: server.URL, APIKey: "secret"}
	for _, test := range []struct {
		args     []string
		expected []string
	}{
		{[]string{"mistral-7b-instruct", "--cloud", "runpod", "--peak", "4", "--input-tokens", "500", "--output-tokens", "200"}, []string{
			"No setup suggested. Mistral 7B Instruct has no starting setup yet, so InferCrane can't size it for your workload.",
			"Next: `infercrane models inspect mistral-7b-instruct` shows its reviewed configuration, or run `infercrane start` with one of the models above.",
		}},
		{[]string{"microsoft/phi-4", "--peak", "1", "--input-tokens", "60000", "--output-tokens", "1000", "--budget", "500"}, []string{
			"For chat traffic: up to 1 request at once, about 60,000 tokens in and 1,000 out, $500.00 a month.",
			"Next: `infercrane models check microsoft/phi-4` checks it and proposes a setup",
		}},
	} {
		output, err := captureStdout(t, func() error { return startCommand(context.Background(), cfg, test.args) })
		if err != nil {
			t.Fatal(err)
		}
		for _, expected := range test.expected {
			if !strings.Contains(output, expected) {
				t.Fatalf("%v: output is missing %q:\n%s", test.args, expected, output)
			}
		}
	}
	// A model that has starting setups but none for this workload gets no
	// such pointer.
	output, err := captureStdout(t, func() error {
		return startCommand(context.Background(), cfg, []string{"qwen3-8b", "--kind", "agent", "--peak", "4", "--input-tokens", "500", "--output-tokens", "200"})
	})
	if err != nil || strings.Contains(output, "models inspect") || !strings.Contains(output, "None of Qwen3 8B's starting setups turns on tool calling") {
		t.Fatalf("err=%v output:\n%s", err, output)
	}
}

func TestStartPrintsTheSuggestionInPlainWordsAndWritesItsSpec(t *testing.T) {
	var received intentplan.Request
	server := startServer(t, &received)
	defer server.Close()
	cfg := config.Config{ControlURL: server.URL, APIKey: "secret"}
	path := filepath.Join(t.TempDir(), "start.yaml")
	output, err := captureStdout(t, func() error {
		return startCommand(context.Background(), cfg, []string{"qwen3-8b", "--gpu", "L4", "--cloud", "runpod", "--peak", "16", "--input-tokens", "40", "--output-tokens", "264", "--ttft-p95-ms", "500", "--budget", "1500", "--closed-model", "gpt-4o-mini", "--spec", path})
	})
	if err != nil {
		t.Fatal(err)
	}
	if received.Model != "qwen3-8b" || received.Workload == nil || received.Workload.PeakConcurrentRequests != 16 || received.Workload.LatencyTarget.TTFTP95MS != 500 || *received.MonthlyBudgetUSD != 1500 || received.CurrentClosedModel != "gpt-4o-mini" {
		t.Fatalf("request %+v", received)
	}
	for _, expected := range []string{
		"For chat traffic: up to 16 requests at once, about 40 tokens in and 264 out, $1,500.00 a month.",
		"You use gpt-4o-mini today. InferCrane does not guess", "/features/migration",
		"Suggested starting setup", "Qwen3 8B on one L4 · vllm 0.34.0", "Measured by InferCrane (2026-11-26)",
		"Per month   $321.20 on runpod", "Budget      fits: $321.20 a month at the listed price, within your $1,500.00.", "Per 1M out  unknown:", "In InferCrane's run on one L4 on Modal, no router, this setup served 242.7 output tokens a second",
		"Latency     unknown:", "the first token arrived in 218 ms at the 95th percentile, inside the target you set. Your servers may differ; the Proof measures them.", "--max-model-len 8192",
		"Changes from the publisher's command:", "The Proof on your own traffic confirms or refuses it.", "infercrane deploy " + path,
	} {
		if !strings.Contains(output, expected) {
			t.Fatalf("output is missing %q:\n%s", expected, output)
		}
	}
	if !strings.Contains(output, "Defaults used: --kind chat. Pass") || strings.Contains(output, "$1500") {
		t.Fatalf("a named cloud counted as a default, or money in a second format:\n%s", output)
	}
	if strings.Contains(output, "would be $") || strings.Contains(output, "listed price that") || strings.Contains(output, "your target") {
		t.Fatalf("a dollar figure per token or a verdict on the caller's target:\n%s", output)
	}
	document, err := spec.Load(path)
	if err != nil || document.Model.ID != "Qwen/Qwen3-8B" || document.Model.Revision != "b968826d9c46dd6066d109eabc6255188de91218" || document.Resources.GPU != "L4" || strings.Join(document.Runtime.Args, " ") != "--max-model-len 8192" {
		t.Fatalf("spec %+v err=%v", document, err)
	}
	// The measured Qwen3.8 setup keeps the engine switch it was measured with.
	h100 := filepath.Join(t.TempDir(), "h100.yaml")
	if _, err = captureStdout(t, func() error {
		return startCommand(context.Background(), cfg, []string{"qwen3.8-27b-fp8", "--cloud", "runpod", "--peak", "8", "--input-tokens", "2000", "--output-tokens", "400", "--spec", h100})
	}); err != nil {
		t.Fatal(err)
	}
	if document, err = spec.Load(h100); err != nil || document.Runtime.Env["VLLM_USE_RUST_FRONTEND"] != "1" || document.Model.Revision != "c3a462cc3d38cf351f3b26cbd763469eeb74ef81" {
		t.Fatalf("h100 spec %+v err=%v", document, err)
	}
	// A negative value is refused before any request.
	if err = startCommand(context.Background(), cfg, []string{"--peak", "-1"}); err == nil || !strings.Contains(err.Error(), "positive") {
		t.Fatalf("negative workload: %v", err)
	}
}

// With no flags, start uses the dashboard's Start form defaults and names
// each one; a partial workload fills only what is missing.
func TestStartWithoutFlagsUsesTheDashboardDefaults(t *testing.T) {
	var received intentplan.Request
	server := startServer(t, &received)
	defer server.Close()
	cfg := config.Config{ControlURL: server.URL, APIKey: "secret"}
	output, err := captureStdout(t, func() error { return startCommand(context.Background(), cfg, nil) })
	if err != nil {
		t.Fatal(err)
	}
	if workload := received.Workload; workload == nil || workload.Kind != "" || workload.PeakConcurrentRequests != 8 || workload.InputTokens != 1024 || workload.OutputTokens != 256 {
		t.Fatalf("request %+v", received)
	}
	for _, expected := range []string{
		"For chat traffic: up to 8 requests at once, about 1,024 tokens in and 256 out.",
		"Defaults used: --kind chat, --peak 8, --input-tokens 1024, --output-tokens 256",
	} {
		if !strings.Contains(output, expected) {
			t.Fatalf("output is missing %q:\n%s", expected, output)
		}
	}

	output, err = captureStdout(t, func() error {
		return startCommand(context.Background(), cfg, []string{"--peak", "16", "--output", "json"})
	})
	if err != nil {
		t.Fatal(err)
	}
	if workload := received.Workload; workload == nil || workload.PeakConcurrentRequests != 16 || workload.InputTokens != 1024 || workload.OutputTokens != 256 {
		t.Fatalf("partial request %+v", received)
	}
	var envelope intentplan.Envelope
	if err = json.Unmarshal([]byte(output), &envelope); err != nil || envelope.Plan.Start == nil {
		t.Fatalf("json=%s err=%v", output, err)
	}
	defaults := strings.Join(envelope.Plan.Start.Workload.DefaultsApplied, ",")
	if !strings.HasPrefix(defaults, "kind,input_tokens,output_tokens") || strings.Contains(defaults, "peak") {
		t.Fatalf("defaults_applied=%s", defaults)
	}

	// Only a closed model: the control plane applies the defaults itself.
	if _, err = captureStdout(t, func() error {
		return startCommand(context.Background(), cfg, []string{"--closed-model", "gpt-4o-mini"})
	}); err != nil || received.Workload != nil {
		t.Fatalf("closed-model request %+v err=%v", received, err)
	}
}

// Every default that shaped the answer is named as the flag that sets it,
// the cloud the suggested setup is priced on included.
func TestStartNamesEveryDefaultItUsed(t *testing.T) {
	var received intentplan.Request
	server := startServer(t, &received)
	defer server.Close()
	cfg := config.Config{ControlURL: server.URL, APIKey: "secret"}
	for _, test := range []struct {
		args     []string
		expected string
	}{
		{[]string{"--budget", "1500"}, "Defaults used: --kind chat, --peak 8, --input-tokens 1024, --output-tokens 256, --cloud runpod. Pass other values to change the answer."},
		{[]string{"qwen3-8b", "--peak", "4", "--input-tokens", "500", "--output-tokens", "200"}, "Defaults used: --kind chat, --cloud runpod. Pass other values to change the answer."},
		{[]string{"qwen3-8b", "--kind", "chat", "--cloud", "runpod", "--peak", "4", "--input-tokens", "500", "--output-tokens", "200"}, ""},
	} {
		output, err := captureStdout(t, func() error { return startCommand(context.Background(), cfg, test.args) })
		if err != nil {
			t.Fatalf("%v: %v", test.args, err)
		}
		if test.expected == "" && strings.Contains(output, "Defaults used") || test.expected != "" && !strings.Contains(output, test.expected) {
			t.Fatalf("%v: want %q:\n%s", test.args, test.expected, output)
		}
		if test.expected != "" && !strings.Contains(output, "on runpod (runpod's listed price of $") {
			t.Fatalf("%v: the default cloud is not the one the setup is priced on:\n%s", test.args, output)
		}
	}
}
