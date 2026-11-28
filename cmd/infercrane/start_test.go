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
		"Per month   $321.20 on runpod", "Per 1M out  unknown:", "In InferCrane's run on one L4 on Modal, no router, this setup served 242.7 output tokens a second",
		"Latency     unknown:", "the first token arrived in 218 ms at the 95th percentile, inside the target you set. Your servers may differ; the Proof measures them.", "--max-model-len 8192",
		"Changes from the publisher's command:", "The Proof on your own traffic confirms or refuses it.", "infercrane deploy " + path,
	} {
		if !strings.Contains(output, expected) {
			t.Fatalf("output is missing %q:\n%s", expected, output)
		}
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
	// Part of a workload is refused before any request.
	if err = startCommand(context.Background(), cfg, []string{"--peak", "16"}); err == nil || !strings.Contains(err.Error(), "--input-tokens") {
		t.Fatalf("partial workload: %v", err)
	}
	if err = startCommand(context.Background(), cfg, nil); err == nil || !strings.Contains(err.Error(), "--closed-model") {
		t.Fatalf("empty request: %v", err)
	}
}
