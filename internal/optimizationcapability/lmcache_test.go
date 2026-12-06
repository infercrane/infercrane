package optimizationcapability

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/infercrane/infercrane/internal/runtimecontract"
	"github.com/infercrane/infercrane/internal/support"
)

func lmcacheRequest() Request {
	return Request{Mechanism: KVReuse, Runtime: "vllm", RuntimeVersion: support.DefaultRuntimeVersion, Model: LMCacheModel, ArtifactPrecision: LMCachePrecision, Accelerator: LMCacheAccelerator}
}

// LMCache KV offload compiles to its multi-process connector, with telemetry
// off, only for vLLM 0.34.0 + Qwen/Qwen3-8B + BF16 + one L4. Every other
// model, GPU, precision, and release is refused, and so are parameters.
func TestLMCacheCompilesOnlyItsExactTuple(t *testing.T) {
	t.Parallel()
	// The tuple names the LMCache inside the product's pinned image, so it
	// moves only with a new reading of a new image.
	if LMCacheRuntimeVersion != support.DefaultRuntimeVersion {
		t.Fatalf("LMCache's tuple is vLLM %s but the pinned image is %s", LMCacheRuntimeVersion, support.DefaultRuntimeVersion)
	}
	registry, err := V1()
	if err != nil {
		t.Fatal(err)
	}
	compiled, err := registry.Compile(lmcacheRequest())
	if err != nil {
		t.Fatal(err)
	}
	if compiled.DescriptorID != "vllm-0.34.0-lmcache-mp-v1" || compiled.State != LocalQualified {
		t.Fatalf("compiled %+v", compiled)
	}
	if !slices.Equal(compiled.Arguments, []string{LMCacheTransferFlag, LMCacheTransferConfig()}) {
		t.Fatalf("arguments %q", compiled.Arguments)
	}
	if len(compiled.Environment) != 1 || compiled.Environment[LMCacheTelemetryVariable] != "false" {
		t.Fatalf("environment %v", compiled.Environment)
	}
	if !strings.Contains(strings.Join(compiled.Limitations, " "), "No GPU run has measured it") {
		t.Fatalf("limitations must say no GPU run measured it: %q", compiled.Limitations)
	}

	var config struct {
		Connector string         `json:"kv_connector"`
		Role      string         `json:"kv_role"`
		Extra     map[string]any `json:"kv_connector_extra_config"`
	}
	if err := json.Unmarshal([]byte(LMCacheTransferConfig()), &config); err != nil {
		t.Fatal(err)
	}
	if config.Connector != "LMCacheMPConnector" || config.Role != "kv_both" || config.Extra["lmcache.mp.autostart"] != true || config.Extra["lmcache.mp.host"] != "tcp://127.0.0.1" {
		t.Fatalf("config %+v", config)
	}
	serverArgs, _ := config.Extra["lmcache.mp.autostart.server_args"].(string)
	for _, want := range []string{"--l1-size-gb 8", "--no-l1-use-lazy", "--eviction-policy LRU", "--http-port 6556"} {
		if !strings.Contains(serverArgs, want) {
			t.Fatalf("server args %q lack %q", serverArgs, want)
		}
	}

	refused := map[string]func(*Request){
		"another model":     func(r *Request) { r.Model = "Qwen/Qwen3-4B" },
		"another GPU":       func(r *Request) { r.Accelerator = "H100" },
		"another precision": func(r *Request) { r.ArtifactPrecision = "fp8" },
		"the older release": func(r *Request) { r.RuntimeVersion = support.LegacyVLLMRuntimeVersion },
		"another runtime":   func(r *Request) { r.Runtime = "sglang" },
		"a parameter":       func(r *Request) { r.Parameters = map[string]string{"connector": "LMCacheConnectorV1"} },
	}
	for name, change := range refused {
		request := lmcacheRequest()
		change(&request)
		if compiled, err := registry.Compile(request); err == nil {
			t.Fatalf("%s compiled %+v", name, compiled)
		}
	}
}

// Every variable a compiled setup needs is a reviewed engine variable for the
// release it runs on, so the deployment checks admit it.
func TestLMCacheEnvironmentIsReviewed(t *testing.T) {
	t.Parallel()
	if err := support.ValidateRuntimeEnv("vllm", support.DefaultRuntimeVersion, LMCacheAccelerator, runtimecontract.Workload{}, LMCacheEnvironment()); err != nil {
		t.Fatal(err)
	}
}

// --kv-transfer-config stays refused for tenants. It is admitted only with the
// exact compiled value, on the exact tuple, with telemetry off, and with no
// flag that leaves the tuple.
func TestLMCacheEngineArgsAdmitOnlyTheCompiledSetup(t *testing.T) {
	t.Parallel()
	tuple := Tuple{Runtime: "vllm", RuntimeVersion: support.DefaultRuntimeVersion, Model: LMCacheModel + "@b968826d", Accelerator: LMCacheAccelerator, GPUCount: 1}
	value := LMCacheTransferConfig()
	env := LMCacheEnvironment()
	admitted := map[string][]string{
		"spaced":           {"--max-model-len", "8192", LMCacheTransferFlag, value, "--enable-prefix-caching"},
		"inline":           {LMCacheTransferFlag + "=" + value},
		"one tensor rank":  {LMCacheTransferFlag, value, "--tensor-parallel-size", "1"},
		"auto KV dtype":    {LMCacheTransferFlag, value, "--kv-cache-dtype=auto"},
		"no LMCache asked": {"--max-model-len", "8192"},
	}
	for name, args := range admitted {
		if err := ValidateEngineArgsFor(tuple, args, env); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	// A setup that names no release runs the current one, and "v0.34.0" is
	// the same release.
	for _, version := range []string{"", "v0.34.0"} {
		named := tuple
		named.RuntimeVersion = version
		if err := ValidateEngineArgsFor(named, []string{LMCacheTransferFlag, value}, env); err != nil {
			t.Fatalf("release %q: %v", version, err)
		}
	}

	refused := []struct {
		name  string
		tuple Tuple
		args  []string
		env   map[string]string
	}{
		{"another value", tuple, []string{LMCacheTransferFlag, `{"kv_connector":"LMCacheConnectorV1","kv_role":"kv_both"}`}, env},
		{"telemetry on", tuple, []string{LMCacheTransferFlag, value}, nil},
		{"telemetry explicitly on", tuple, []string{LMCacheTransferFlag, value}, map[string]string{LMCacheTelemetryVariable: "true"}},
		{"twice", tuple, []string{LMCacheTransferFlag, value, LMCacheTransferFlag, value}, env},
		{"no value", tuple, []string{LMCacheTransferFlag}, env},
		{"quantized", tuple, []string{LMCacheTransferFlag, value, "--quantization", "fp8"}, env},
		{"fp8 KV", tuple, []string{LMCacheTransferFlag, value, "--kv-cache-dtype", "fp8"}, env},
		{"prefix caching off", tuple, []string{LMCacheTransferFlag, value, "--no-enable-prefix-caching"}, env},
		{"speculation", tuple, []string{LMCacheTransferFlag, value, "--speculative-config", `{"method":"ngram"}`}, env},
		{"a second offload", tuple, []string{LMCacheTransferFlag, value, "--kv-offloading-size", "8"}, env},
		{"two GPUs", tuple, []string{LMCacheTransferFlag, value, "-tp", "2"}, env},
		{"an unreviewed flag beside it", tuple, []string{LMCacheTransferFlag, value, "--trust-remote-code"}, env},
		{"another model", Tuple{Runtime: "vllm", RuntimeVersion: support.DefaultRuntimeVersion, Model: "Qwen/Qwen3-4B", Accelerator: LMCacheAccelerator}, []string{LMCacheTransferFlag, value}, env},
		{"another GPU", Tuple{Runtime: "vllm", RuntimeVersion: support.DefaultRuntimeVersion, Model: LMCacheModel, Accelerator: "H100"}, []string{LMCacheTransferFlag, value}, env},
		{"the older release", Tuple{Runtime: "vllm", RuntimeVersion: support.LegacyVLLMRuntimeVersion, Model: LMCacheModel, Accelerator: LMCacheAccelerator}, []string{LMCacheTransferFlag, value}, env},
		{"two GPUs by count", Tuple{Runtime: "vllm", RuntimeVersion: support.DefaultRuntimeVersion, Model: LMCacheModel, Accelerator: LMCacheAccelerator, GPUCount: 2}, []string{LMCacheTransferFlag, value}, env},
		{"no tuple", Tuple{Runtime: "vllm"}, []string{LMCacheTransferFlag, value}, env},
	}
	for _, test := range refused {
		if err := ValidateEngineArgsFor(test.tuple, test.args, test.env); err == nil {
			t.Fatalf("%s was admitted", test.name)
		}
	}
	// The tuple-blind check every other path uses still refuses the flag.
	if err := ValidateEngineArgs("vllm", []string{LMCacheTransferFlag, value}); err == nil {
		t.Fatal("ValidateEngineArgs admitted --kv-transfer-config")
	}
}
