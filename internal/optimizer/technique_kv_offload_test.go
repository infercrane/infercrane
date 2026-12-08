package optimizer

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/infercrane/infercrane/internal/metrics"
	"github.com/infercrane/infercrane/internal/optimizationcapability"
	"github.com/infercrane/infercrane/internal/optimizationreadiness"
	contract "github.com/infercrane/infercrane/internal/technique"
)

// kvOffloadSignals are the readings of the L4 run at 16 at once on 3,840
// shared prompt tokens (bench-l4-rung-1, 26 November 2026): every request
// repeats a prefix, the prefix cache served none of it, the KV cache was 91%
// full with 9 requests waiting beside 7 running.
func kvOffloadSignals() map[string]float64 {
	return map[string]float64{
		optimizationreadiness.SignalSharedPrefixRatio: 1,
		metrics.MeasurementPrefixCacheHitRate:         0,
		metrics.MeasurementKVCacheUsage:               91,
		optimizationreadiness.SignalRunningPerReplica: 7,
		optimizationreadiness.SignalWaitingPerReplica: 9,
	}
}

func kvOffloadSetup() contract.Setup {
	return contract.Setup{
		Model: optimizationcapability.LMCacheModel, Engine: "vllm", EngineVersion: optimizationcapability.LMCacheRuntimeVersion,
		Accelerator: optimizationcapability.LMCacheAccelerator, GPUCount: 1,
		Args: []string{"--max-model-len", "8192"}, Signals: kvOffloadSignals(),
	}
}

// On the recorded shape the technique proposes the compiled connector on top
// of the starting flags, with LMCache's telemetry off, and the registry
// accepts the candidate against the manifest.
func TestKVOffloadProposesTheCompiledSetup(t *testing.T) {
	t.Parallel()
	registry, err := contract.NewRegistry(KVOffload{})
	if err != nil {
		t.Fatal(err)
	}
	candidates, skipped, err := registry.Candidates(context.Background(), kvOffloadSetup())
	if err != nil || len(skipped) != 0 || len(candidates) != 1 {
		t.Fatalf("candidates %+v skipped %+v err %v", candidates, skipped, err)
	}
	candidate := candidates[0]
	want := []string{"--max-model-len", "8192", optimizationcapability.LMCacheTransferFlag, optimizationcapability.LMCacheTransferConfig()}
	if !slices.Equal(candidate.Args, want) || !maps.Equal(candidate.Env, optimizationcapability.LMCacheEnvironment()) {
		t.Fatalf("candidate %+v", candidate)
	}
	if candidate.ChangesAnswers || candidate.Prediction != nil || len(candidate.Bands) != 0 || candidate.Image != nil {
		t.Fatalf("candidate %+v", candidate)
	}
	for _, says := range []string{"100% of requests repeat a prefix", "91% full with requests waiting", "8 GiB of host memory"} {
		if !strings.Contains(candidate.Reason, says) {
			t.Fatalf("reason %q lacks %q", candidate.Reason, says)
		}
	}
}

// It proposes nothing, and says why, for every setup outside its tuple or
// traffic that does not repeat prefixes the GPU's cache has lost.
func TestKVOffloadRefusesEverythingElse(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		change func(*contract.Setup)
		says   string
	}{
		"another GPU":             {func(s *contract.Setup) { s.Accelerator = "H100" }, "not checked on H100"},
		"another release":         {func(s *contract.Setup) { s.EngineVersion = "0.22.1" }, "not checked on vllm 0.22.1"},
		"SGLang":                  {func(s *contract.Setup) { s.Engine, s.EngineVersion = "sglang", "0.5.23" }, "does not run on sglang"},
		"another model":           {func(s *contract.Setup) { s.Model = "Qwen/Qwen3-4B" }, "compiled for Qwen/Qwen3-8B"},
		"two GPUs":                {func(s *contract.Setup) { s.GPUCount = 2 }, "on one L4 only"},
		"hit rate unread":         {func(s *contract.Setup) { delete(s.Signals, metrics.MeasurementPrefixCacheHitRate) }, metrics.MeasurementPrefixCacheHitRate},
		"prefix cache works":      {func(s *contract.Setup) { s.Signals[metrics.MeasurementPrefixCacheHitRate] = 0.6 }, metrics.MeasurementPrefixCacheHitRate},
		"little sharing":          {func(s *contract.Setup) { s.Signals[optimizationreadiness.SignalSharedPrefixRatio] = 0.3 }, "fewer than 50%"},
		"sharing unread":          {func(s *contract.Setup) { delete(s.Signals, optimizationreadiness.SignalSharedPrefixRatio) }, "fewer than 50%"},
		"cache not full":          {func(s *contract.Setup) { s.Signals[metrics.MeasurementKVCacheUsage] = 60 }, "not seen full"},
		"full but nobody waiting": {func(s *contract.Setup) { s.Signals[optimizationreadiness.SignalWaitingPerReplica] = 0 }, "not seen full"},
		"cache use unread":        {func(s *contract.Setup) { delete(s.Signals, metrics.MeasurementKVCacheUsage) }, "did not report its cache use"},
		"prefix caching off":      {func(s *contract.Setup) { s.Args = append(s.Args, "--no-enable-prefix-caching") }, "turns prefix caching off"},
		"a connector already":     {func(s *contract.Setup) { s.Args = append(s.Args, "--kv-transfer-config", "{}") }, "already runs a KV connector"},
		"engine environment":      {func(s *contract.Setup) { s.Env = map[string]string{"VLLM_USE_RUST_FRONTEND": "1"} }, "engine environment"},
		"FP8 weights":             {func(s *contract.Setup) { s.Args = append(s.Args, "--quantization", "fp8") }, "leave LMCache's tuple"},
		"FP8 KV cache":            {func(s *contract.Setup) { s.Args = append(s.Args, "--kv-cache-dtype", "fp8") }, "leave LMCache's tuple"},
	}
	for name, test := range tests {
		setup := kvOffloadSetup()
		test.change(&setup)
		registry, err := contract.NewRegistry(KVOffload{})
		if err != nil {
			t.Fatal(err)
		}
		candidates, skipped, err := registry.Candidates(context.Background(), setup)
		if err != nil || len(candidates) != 0 || len(skipped) != 1 || !strings.Contains(skipped[0].Reason, test.says) {
			t.Errorf("%s: candidates %+v skipped %+v err %v", name, candidates, skipped, err)
		}
	}
	// Evicting running requests counts as a full cache too.
	setup := kvOffloadSetup()
	setup.Signals[metrics.MeasurementKVCacheUsage] = 60
	setup.Signals[optimizationreadiness.SignalPreemptionRate] = 0.08
	if candidates, why, err := (KVOffload{}).Candidates(context.Background(), setup); err != nil || len(candidates) != 1 {
		t.Fatalf("evictions: %+v %q %v", candidates, why, err)
	}
}

// The manifest quotes no figure and predicts nothing: no GPU run has
// measured the technique.
func TestKVOffloadClaimsNothingUnmeasured(t *testing.T) {
	t.Parallel()
	manifest := KVOffload{}.Manifest()
	if err := manifest.Validate(); err != nil {
		t.Fatal(err)
	}
	if manifest.Prediction.Basis != "none" || manifest.ChangesAnswers {
		t.Fatalf("manifest %+v", manifest)
	}
	for _, disclosure := range manifest.Disclosures {
		for _, claim := range []string{"faster", "speedup", "%", "improve"} {
			if strings.Contains(strings.ToLower(disclosure), claim) {
				t.Fatalf("disclosure %q claims %q", disclosure, claim)
			}
		}
	}
	if !slices.Contains(manifest.Disclosures, "It is checked by tests only: no GPU run has measured it on this tuple.") {
		t.Fatalf("disclosures %q", manifest.Disclosures)
	}
}

// kvOffloadPlan plans for Qwen3-8B on one L4 with the given diagnosis.
func kvOffloadPlan(t *testing.T, findings ...DiagnosisFinding) (Proposal, PlannedTechnique, bool) {
	t.Helper()
	diagnosis := testDiagnosis(optimizationreadiness.BottleneckKVCachePressure, kvOffloadSignals(), findings...)
	request := genericRequest(optimizationcapability.LMCacheAccelerator, diagnosis)
	request.ModelIdentity, request.MaxCandidates = optimizationcapability.LMCacheModel, 12
	request.StartingSetup = &StartingSetup{Deployment: "chat", Revision: 3, Engine: "vllm", Version: optimizationcapability.LMCacheRuntimeVersion, Args: []string{"--max-model-len", "8192"}, GPU: optimizationcapability.LMCacheAccelerator, GPUCount: 1}
	proposal, err := catalogSource(t).Propose(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	if err = ValidateProposal(proposal); err != nil {
		t.Fatal(err)
	}
	for _, planned := range proposal.Diagnosis.Techniques {
		if planned.Technique == TechniqueKVOffload {
			return proposal, planned, true
		}
	}
	return proposal, PlannedTechnique{}, false
}

var (
	lowReuseFinding  = DiagnosisFinding{Rule: optimizationreadiness.RulePrefixReuse, Signal: metrics.MeasurementPrefixCacheHitRate, Observed: 0, Comparison: "<", Threshold: .25, Unit: "ratio"}
	saturatedFinding = DiagnosisFinding{Rule: optimizationreadiness.RuleKVSaturation, Signal: metrics.MeasurementKVCacheUsage, Observed: 91, Comparison: ">=", Threshold: 90, Unit: "percent"}
)

// Low prefix reuse with a full KV cache chooses the technique, and the plan
// measures the compiled setup with the evidence its manifest requires and
// its disclosures among the limitations.
func TestAPlanWithLowReuseAndAFullCacheMeasuresKVOffload(t *testing.T) {
	t.Parallel()
	proposal, planned, found := kvOffloadPlan(t, lowReuseFinding, saturatedFinding)
	if !found || len(planned.CandidateIDs) != 1 || planned.Skipped != "" || !slices.Contains(planned.Rules, optimizationreadiness.RulePrefixReuse) {
		t.Fatalf("planned %+v", planned)
	}
	var candidate *Candidate
	for index := range proposal.Candidates {
		if proposal.Candidates[index].ID == planned.CandidateIDs[0] {
			candidate = &proposal.Candidates[index]
		}
	}
	if candidate == nil || candidate.Technique == nil || candidate.Technique.ID != TechniqueKVOffload {
		t.Fatalf("candidate %+v", candidate)
	}
	runtime := candidate.Deployment.Runtime
	if !slices.Contains(runtime.Args, optimizationcapability.LMCacheTransferConfig()) || !maps.Equal(runtime.Env, optimizationcapability.LMCacheEnvironment()) || !runtime.Workload.Empty() {
		t.Fatalf("runtime %+v", runtime)
	}
	if !slices.Contains(candidate.RequiredEvidence, evidenceSentence(EvidenceExternalPrefixHits)) {
		t.Fatalf("required evidence %v", candidate.RequiredEvidence)
	}
	for _, disclosure := range kvOffloadDisclosures {
		if !slices.Contains(candidate.Limitations, disclosure) {
			t.Fatalf("limitations %v lack %q", candidate.Limitations, disclosure)
		}
	}
	// The deployment checks admit what the plan proposes.
	tuple := optimizationcapability.Tuple{Runtime: "vllm", RuntimeVersion: runtime.Version, Model: candidate.Deployment.Model.ID, Accelerator: candidate.Deployment.Resources.GPU, GPUCount: candidate.Deployment.Resources.GPUCount}
	if err := optimizationcapability.ValidateEngineArgsFor(tuple, runtime.Args, runtime.Env); err != nil {
		t.Fatal(err)
	}
}

// Without a full cache the prefix-reuse rule does not choose the technique:
// a prefix cache that misses with room to spare is planned on its own.
func TestLowReuseWithRoomDoesNotChooseKVOffload(t *testing.T) {
	t.Parallel()
	if _, planned, found := kvOffloadPlan(t, lowReuseFinding); found {
		t.Fatalf("planned %+v", planned)
	}
}
