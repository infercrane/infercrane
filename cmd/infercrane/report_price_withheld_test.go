package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/optimizationcampaign"
	"github.com/infercrane/infercrane/internal/optimizationreport"
	"github.com/infercrane/infercrane/internal/optimizer"
	"github.com/infercrane/infercrane/internal/passport"
	"github.com/infercrane/infercrane/internal/proofreport"
)

// managedRunEvidence is a finished run on InferCrane's managed compute (no
// compute connection), priced from a provider's list price, as a control
// plane that sells managed compute reads it.
func managedRunEvidence() optimizationreport.Evidence {
	proposal, _ := json.Marshal(optimizer.Proposal{Input: optimizer.Request{ModelIdentity: "Qwen/Qwen3-8B", Objective: "throughput", WorkloadSource: optimizer.WorkloadSourceReviewedDefault}, StartingPoint: &optimizer.StartingPoint{CandidateID: "proposal-control"}})
	spec := func(args ...string) string {
		var draft optimizer.DeploymentDraft
		draft.Name, draft.Model.ID, draft.Runtime.Engine, draft.Runtime.Args = "qwen", "Qwen/Qwen3-8B", "vllm", args
		draft.Resources.GPU, draft.Resources.GPUCount, draft.Scaling.MaxReplicas = "L4", 1, 1
		encoded, _ := json.Marshal(draft)
		return string(encoded)
	}
	measured := optimizationcampaign.MeasuredEvidence{Method: optimizationcampaign.MeasurementMethod, Control: optimizationcampaign.ControlEvidence{Role: optimizationcampaign.ControlRoleBracketed, CandidateID: "control", Runs: 4, MaxDrift: 0.01, DriftLimit: 0.05}, Comparison: map[string]optimizationcampaign.MetricComparison{
		"output_token_throughput": {HigherIsBetter: true, ControlMean: 1000, CandidateMean: 1300, Delta: 0.3, NoiseFloor: 0.04, Decision: optimizationcampaign.DecisionImproved},
	}}
	workload, _ := json.Marshal(map[string]any{"workload_source": "synthetic_profile", "concurrency": 16, "measured": measured})
	tps := 1300.0
	campaign := domain.OptimizationCampaign{ID: "campaign-1", TenantID: "tenant-a", ModelIdentity: "Qwen/Qwen3-8B", Objective: "throughput", Intent: optimizationcampaign.IntentNewEndpoint, State: optimizationcampaign.CampaignQualified, InputDigest: strings.Repeat("a", 64), ProposalJSON: string(proposal), Candidates: []domain.OptimizationCandidateRun{
		{ID: "control", ProposalCandidateID: "proposal-control", Rank: 1, State: optimizationcampaign.CandidateCleaned, DeploymentSpecJSON: spec()},
		{ID: "winner", ProposalCandidateID: "proposal-winner", Rank: 2, State: optimizationcampaign.CandidateQualified, DeploymentSpecJSON: spec("--max-num-seqs", "256"), BenchmarkID: "bench-winner"},
	}}
	bench := domain.BenchmarkResult{ID: "bench-winner", TenantID: "tenant-a", GPU: "L4", WorkloadJSON: string(workload), OutputTokenThroughput: &tps,
		CostMetadataJSON: `{"available":true,"hourly":0.83,"currency":"USD","source":"https://api.runpod.io/graphql#gpuTypes.lowestPrice.secureCloud"}`}
	return optimizationreport.Evidence{Campaign: campaign, Benchmarks: map[string]domain.BenchmarkResult{bench.ID: bench}, ManagedCompute: true}
}

// A run report and a Proof Report with InferCrane's rate withheld, saved as
// downloaded, verify with the CLI's own verify commands, and pinned to the
// signing key.
func TestWithheldReportsVerifyWithTheCLI(t *testing.T) {
	public, key, err := passport.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	report := optimizationreport.Assemble(managedRunEvidence())
	if report.Appendix.Winner == nil || report.Appendix.Winner.PriceWithheld != optimizationreport.PriceWithheldInferCraneRate {
		t.Fatalf("winner = %+v", report.Appendix.Winner)
	}
	run, err := optimizationreport.Sign(report, key)
	if err != nil {
		t.Fatal(err)
	}
	proof, err := proofreport.Sign(proofreport.Assemble(proofreport.Input{Title: "Proof Report", Runs: []proofreport.RunEvidence{{Campaign: managedRunEvidence().Campaign, Report: report, Claim: "not shown"}}}), key)
	if err != nil {
		t.Fatal(err)
	}
	dir, pinned := t.TempDir(), base64.StdEncoding.EncodeToString(public)
	for name, test := range map[string]struct {
		document any
		verify   func(*bytes.Buffer, []string) error
	}{
		"run report":   {run, func(out *bytes.Buffer, args []string) error { return optimizeReportVerifyCommand(out, args) }},
		"Proof Report": {proof, func(out *bytes.Buffer, args []string) error { return reportProofVerifyCommand(out, args) }},
	} {
		saved, _ := json.MarshalIndent(test.document, "", "  ")
		if strings.Contains(string(saved), "0.83") || strings.Contains(string(saved), "api.runpod.io") {
			t.Fatalf("%s states the price", name)
		}
		path := filepath.Join(dir, strings.ReplaceAll(name, " ", "-")+".json")
		if err := os.WriteFile(path, saved, 0o600); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := test.verify(&out, []string{path, "--public-key", pinned}); err != nil || !strings.Contains(out.String(), "VERIFIED") || !strings.Contains(out.String(), "matches --public-key") {
			t.Fatalf("%s: %v %s", name, err, out.String())
		}
	}
}
