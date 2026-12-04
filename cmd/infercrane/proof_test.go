package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/infercrane/infercrane/internal/benchmark"
	"github.com/infercrane/infercrane/internal/endpointproof"
	"github.com/infercrane/infercrane/internal/passport"
)

// proofServer answers chat requests with the same text a reference would.
func proofServer(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret-key" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"id": "m"}}})
		case "/v1/chat/completions":
			_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": "the same answer"}}}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func TestProofCompareMeasuresSignsAndVerifiesWithoutAControlPlane(t *testing.T) {
	isolatedClientConfig(t)
	t.Setenv("PROOF_KEY", "secret-key")
	baseline, candidate := proofServer(t), proofServer(t)
	speeds := map[string]float64{baseline.URL: 1000, candidate.URL: 1200}
	var sentKeys []string
	load := func(_ context.Context, cfg benchmark.Config) (benchmark.Result, error) {
		sentKeys = append(sentKeys, cfg.APIKey)
		throughput := speeds[cfg.Endpoint] * (1 + 0.001*float64(cfg.RandomSeed%2))
		return benchmark.Result{Tool: "aiperf", ToolVersion: benchmark.AIPerfVersion, Requests: cfg.Requests, Succeeded: cfg.Requests, OutputTokenThroughput: &throughput}, nil
	}
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "proof.key")
	_, private, _ := passport.GenerateKey()
	if err := os.WriteFile(keyPath, []byte(passport.EncodePrivateKey(private)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	outPath := filepath.Join(dir, "proof.json")
	var stdout, stderr bytes.Buffer
	args := []string{"--baseline", baseline.URL, "--candidate", candidate.URL, "--model", "m", "--api-key-env", "PROOF_KEY", "--key", keyPath, "--out", outPath, "--requests", "20", "--concurrency", "2"}
	if err := proofCompareCommand(context.Background(), &stdout, &stderr, args, load); err != nil {
		t.Fatalf("err %v\n%s\n%s", err, stdout.String(), stderr.String())
	}
	for _, want := range []string{"Verdict  PASS", "What this proof could not control", "Signed by key"} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, stdout.String())
		}
	}
	for _, key := range sentKeys {
		if key != "secret-key" {
			t.Fatalf("AIPerf got key %q", key)
		}
	}
	saved, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(saved, []byte("secret-key")) || bytes.Contains(saved, []byte(keyPath)) {
		t.Fatal("the saved proof holds a key or the key's path")
	}
	var document endpointproof.Document
	if err = json.Unmarshal(saved, &document); err != nil || !strings.Contains(document.Report.Rerun, "--api-key-env PROOF_KEY") || strings.Contains(document.Report.Rerun, "--out") {
		t.Fatalf("document %+v err %v", document.Report.Rerun, err)
	}
	var verified bytes.Buffer
	if err = proofVerifyCommand(&verified, []string{outPath}); err != nil || !strings.Contains(verified.String(), "VERIFIED") || !strings.Contains(verified.String(), "PASS") {
		t.Fatalf("verify %v: %s", err, verified.String())
	}
	if err = proofCompareCommand(context.Background(), &stdout, &stderr, args, load); err == nil || !strings.Contains(err.Error(), "refusing to overwrite") {
		t.Fatalf("overwrote a saved proof: %v", err)
	}
}

func TestProofCompareExitsNonZeroWhenTheVerdictIsNotAPass(t *testing.T) {
	isolatedClientConfig(t)
	t.Setenv("PROOF_KEY", "secret-key")
	baseline, candidate := proofServer(t), proofServer(t)
	load := func(_ context.Context, cfg benchmark.Config) (benchmark.Result, error) {
		if cfg.Endpoint == candidate.URL {
			return benchmark.Result{}, errors.New("aiperf exited 1")
		}
		throughput := 1000.0
		return benchmark.Result{Requests: cfg.Requests, OutputTokenThroughput: &throughput}, nil
	}
	var stdout, stderr bytes.Buffer
	err := proofCompareCommand(context.Background(), &stdout, &stderr,
		[]string{"--baseline", baseline.URL, "--candidate", candidate.URL, "--model", "m", "--api-key-env", "PROOF_KEY", "--output", "json"}, load)
	var failed errProofFailed
	if !errors.As(err, &failed) || failed.verdict != endpointproof.VerdictUnknown {
		t.Fatalf("err %v", err)
	}
	var document endpointproof.Document
	if json.Unmarshal(stdout.Bytes(), &document) != nil || document.UnsignedReason != endpointproof.UnsignedNoKey || stderr.Len() != 0 {
		t.Fatalf("stdout %s stderr %s", stdout.String(), stderr.String())
	}
}

func TestProofCommandRefusesUsageErrorsBeforeSendingAnything(t *testing.T) {
	for _, args := range [][]string{
		{"compare"},
		{"compare", "--baseline", "http://a:1", "--candidate", "http://a:1", "--model", "m"},
		{"compare", "--baseline", "http://a:1", "--candidate", "http://b:1", "--model", "m", "--output", "yaml"},
		{"verify"},
		{"nothing"},
	} {
		if err := proofCommand(context.Background(), args); err == nil {
			t.Errorf("%v accepted", args)
		}
	}
}

func TestProofRerunLeavesOutTheKeyAndTheFile(t *testing.T) {
	got := proofRerun([]string{"--baseline", "http://a:1", "--key", "k.key", "--out=p.json", "--model", "Qwen/Qwen3 8B"})
	if got != "infercrane proof compare --baseline http://a:1 --model 'Qwen/Qwen3 8B'" {
		t.Fatal(got)
	}
}
