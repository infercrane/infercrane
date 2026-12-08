package optimizer

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/infercrane/infercrane/internal/metrics"
	"github.com/infercrane/infercrane/internal/optimizationcapability"
	"github.com/infercrane/infercrane/internal/optimizationreadiness"
	contract "github.com/infercrane/infercrane/internal/technique"
)

// TechniqueKVOffload keeps prompt prefixes the GPU's KV cache evicts in host
// memory (LMCache) and restores them instead of computing them again.
const TechniqueKVOffload = "lmcache-kv-offload"

// KVOffloadVersion is the version of the method; a change to when it
// proposes or what it sets is a new version.
const KVOffloadVersion = "0.1.0"

// EvidenceExternalPrefixHits is what every result of the technique carries:
// vLLM's own count of prompt tokens served from the external (host) cache,
// read from the engine's metrics in every measured run. Without it a change
// cannot be put down to restored prefixes.
const EvidenceExternalPrefixHits = "external-prefix-hits"

// The engine's counters of prompt tokens looked up in, and found in, the KV
// connector's cache (vLLM 0.34.0 /metrics).
const (
	ExternalPrefixQueriesCounter = "vllm:external_prefix_cache_queries_total"
	ExternalPrefixHitsCounter    = "vllm:external_prefix_cache_hits_total"
)

// kvOffloadDisclosures travel with every claim of the technique. No GPU run
// has measured it, so they quote no figure.
var kvOffloadDisclosures = []string{
	"It runs LMCache " + optimizationcapability.LMCacheVersion + " as the pinned vLLM 0.34.0 image ships it, in multi-process mode: the engine starts a cache server on 127.0.0.1 and does not finish starting until it answers.",
	fmt.Sprintf("The cache server pins %d GiB of host memory at start; the host needs about %d GiB of RAM, which the deployment does not record.", optimizationcapability.LMCacheHostTierGiB, optimizationcapability.LMCacheHostMemoryGiB),
	"It restores evicted prompt prefixes; it adds no room for more requests at once, so requests that wait for cache room still wait.",
	"LMCache's usage telemetry is turned off (LMCACHE_TRACK_USAGE=false).",
	"It is checked by tests only: no GPU run has measured it on this tuple.",
}

// KVOffload is LMCache KV offload for the one tuple the capability registry
// compiles (optimizationcapability.LMCacheTransferConfig): vLLM 0.34.0,
// Qwen/Qwen3-8B in BF16, one L4. It proposes only for traffic that repeats
// long prefixes the GPU's cache can no longer hold: most requests share a
// prefix, the prefix cache serves little of the input, and the KV cache is
// full (nearly full while requests wait, or evicting running requests). It
// never measures.
type KVOffload struct{}

var _ contract.Technique = KVOffload{}

// Manifest declares the technique.
func (KVOffload) Manifest() contract.Manifest {
	return contract.Manifest{
		SchemaVersion: contract.SchemaV1,
		ID:            TechniqueKVOffload,
		Version:       KVOffloadVersion,
		Label:         "Keep evicted prompt prefixes in host memory (LMCache)",
		License:       "Apache-2.0",
		Requires: contract.Requires{
			Engines:      []contract.Engine{{Name: "vllm", Versions: []string{optimizationcapability.LMCacheRuntimeVersion}}},
			Accelerators: []string{optimizationcapability.LMCacheAccelerator},
			// Only where the prefix cache already misses: traffic it serves
			// well has nothing to restore, and a hit rate nobody read is not
			// a miss.
			SignalsAtMost: map[string]float64{metrics.MeasurementPrefixCacheHitRate: optimizationreadiness.DefaultPolicy().PrefixHitRateFloor},
		},
		Relieves: []contract.Limit{contract.LimitPrefillCompute, contract.LimitFirstToken},
		Costs:    []contract.Limit{contract.LimitHostMemory},
		// No basis to predict from until a GPU run measures it.
		Prediction:     contract.Method{Metric: "output_tokens_per_second", Basis: "none"},
		Evidence:       []string{EvidenceExternalPrefixHits},
		Disclosures:    slices.Clone(kvOffloadDisclosures),
		ChangesAnswers: false,
		Runtime:        contract.Runtime{Policy: contract.RuntimeStatic},
		Fallback: contract.Fallback{Serves: contract.FallbackEngineDefault,
			Reason: "while the cache server does not answer, the engine skips it and computes prefixes again as vLLM does without it; a server that never answers stops the engine from starting, and the starting setup keeps serving"},
	}
}

// Candidates proposes the compiled LMCache setup on top of the starting
// setup's flags, or says why not.
func (k KVOffload) Candidates(_ context.Context, setup contract.Setup) ([]contract.Candidate, string, error) {
	manifest := k.Manifest()
	if ok, why := manifest.Admits(setup); !ok {
		return nil, why, nil
	}
	policy := optimizationreadiness.DefaultPolicy()
	if setup.Model != optimizationcapability.LMCacheModel || setup.GPUCount > 1 {
		return nil, fmt.Sprintf("It is compiled for %s on one %s only.", optimizationcapability.LMCacheModel, optimizationcapability.LMCacheAccelerator), nil
	}
	shared, known := setup.Signals[optimizationreadiness.SignalSharedPrefixRatio]
	if !known || shared < policy.SharedPrefixRatio {
		return nil, fmt.Sprintf("It restores repeated prefixes, and fewer than %s of requests were seen to repeat one.", percentWords(policy.SharedPrefixRatio*100)), nil
	}
	full, why := kvCacheFull(setup.Signals, policy)
	if !full {
		return nil, "The KV cache was not seen full, so the GPU's own prefix cache keeps what repeats; " + why, nil
	}
	if flagPresent(setup.Args, "--no-enable-prefix-caching") {
		return nil, "The starting setup turns prefix caching off, which LMCache needs; prefix caching is planned on its own first.", nil
	}
	if flagPresent(setup.Args, optimizationcapability.LMCacheTransferFlag) {
		return nil, "The starting setup already runs a KV connector.", nil
	}
	if len(setup.Env) > 0 {
		return nil, "The starting setup sets engine environment; the LMCache setup is checked with LMCache's telemetry switch only.", nil
	}
	registry, err := optimizationcapability.V1()
	if err != nil {
		return nil, "", err
	}
	compiled, err := registry.Compile(optimizationcapability.Request{
		Mechanism: optimizationcapability.KVReuse, Runtime: setup.Engine, RuntimeVersion: setup.EngineVersion,
		Model: setup.Model, ArtifactPrecision: optimizationcapability.LMCachePrecision, Accelerator: setup.Accelerator,
	})
	if err != nil {
		return nil, "The capability registry does not compile LMCache for this setup: " + err.Error(), nil
	}
	args := append(slices.Clone(setup.Args), compiled.Arguments...)
	env := maps.Clone(compiled.Environment)
	tuple := optimizationcapability.Tuple{Runtime: setup.Engine, RuntimeVersion: setup.EngineVersion, Model: setup.Model, Accelerator: setup.Accelerator, GPUCount: setup.GPUCount}
	if err := optimizationcapability.ValidateEngineArgsFor(tuple, args, env); err != nil {
		return nil, "The starting setup's flags leave LMCache's tuple: " + err.Error(), nil
	}
	reason := fmt.Sprintf("%s of requests repeat a prefix but the prefix cache served %s of prompt tokens while %s. "+
		"LMCache keeps prefixes the GPU's cache evicts in %d GiB of host memory and restores them instead of computing them again.",
		percentWords(shared*100), percentWords(setup.Signals[metrics.MeasurementPrefixCacheHitRate]*100), why, optimizationcapability.LMCacheHostTierGiB)
	candidate := contract.Candidate{
		Technique: manifest.ID, TechniqueVersion: manifest.Version, Label: manifest.Label,
		Args: args, Env: env, ChangesAnswers: manifest.ChangesAnswers, Reason: reason,
	}
	return []contract.Candidate{candidate}, "", nil
}

// kvCacheFull reads the readiness rules' KV pressure from the signals: the
// cache nearly full while requests waited, or running requests evicted.
func kvCacheFull(signals map[string]float64, policy optimizationreadiness.Policy) (bool, string) {
	if rate, ok := signals[optimizationreadiness.SignalPreemptionRate]; ok && rate >= policy.PreemptionRate {
		return true, fmt.Sprintf("the engine evicted running requests (%s per completed request)", ratioWords(rate))
	}
	usage, usageOK := signals[metrics.MeasurementKVCacheUsage]
	waiting := signals[optimizationreadiness.SignalWaitingPerReplica] > 0 || signals[metrics.MeasurementRequestsWaiting] > 0
	switch {
	case !usageOK:
		return false, "the engine did not report its cache use."
	case usage >= policy.KVCacheUsagePercent && waiting:
		return true, fmt.Sprintf("the KV cache was %s full with requests waiting", percentWords(usage))
	default:
		return false, fmt.Sprintf("it was %s full (limit %s with requests waiting) and evicted no running request.", percentWords(usage), percentWords(policy.KVCacheUsagePercent))
	}
}

// flagPresent reports a flag in either "--flag value" or "--flag=value" form.
func flagPresent(args []string, flag string) bool {
	for _, arg := range args {
		if arg == flag || strings.HasPrefix(arg, flag+"=") {
			return true
		}
	}
	return false
}
