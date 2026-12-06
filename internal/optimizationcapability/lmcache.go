package optimizationcapability

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/infercrane/infercrane/internal/support"
)

// LMCache KV offload runs for one exact tuple: vLLM 0.34.0 on its pinned
// linux/amd64 image, the LMCache that image already carries, Qwen/Qwen3-8B in
// BF16, one NVIDIA L4. Every other model, GPU, precision, and release is
// refused (descriptor vllm-0.34.0-lmcache-mp-v1, compiler vllm-lmcache-mp).
//
// What the tuple rests on, read from the pinned code, not from a run:
//
//   - The image was built with INSTALL_KV_CONNECTORS=true, which installs
//     requirements/kv_connectors.txt ("lmcache >= 0.5.6") at build time. Layer
//     sha256:2dcfbc34... of the image holds lmcache-0.5.7.post1.dist-info.
//   - vLLM 0.34.0's in-process LMCacheConnectorV1 imports
//     lmcache.integration.vllm.vllm_v1_adapter, which LMCache 0.5.7.post1 moved
//     to lmcache.inprocess.integration.vllm without an alias; with use_native
//     vLLM's vendored adapter imports lmcache.v1.cache_engine and others, which
//     moved too. Neither starts on the pinned image.
//   - LMCacheMPConnector resolves to LMCache's own connector
//     (lmcache.integration.vllm.lmcache_mp_connector), which can start the
//     cache server itself (lmcache.mp.autostart) and waits for it to answer a
//     ping before the engine finishes starting.
//   - vLLM's --kv-offloading-backend lmcache picks the same connector but
//     cannot pass the auto-start keys, so it would wait for a server nobody
//     started; the technique does not use it.
//   - LMCache sends anonymous usage telemetry to stats.lmcache.ai unless
//     LMCACHE_TRACK_USAGE=false; the server inherits the engine's environment.
const (
	// LMCacheVersion is the LMCache release inside the pinned vLLM 0.34.0
	// image, read from its dist-info.
	LMCacheVersion = "0.5.7.post1"
	// LMCacheRuntimeVersion is the vLLM release whose pinned image carries it.
	LMCacheRuntimeVersion = "0.34.0"
	// LMCacheImageLayer is the image layer that installs it.
	LMCacheImageLayer = "sha256:2dcfbc348cdef3c86e6de6a99b49eb6518134ff1acea59383a68d79a4dd67448"
	// LMCacheModel, LMCacheAccelerator and LMCachePrecision are the rest of
	// the tuple.
	LMCacheModel       = "Qwen/Qwen3-8B"
	LMCacheAccelerator = "L4"
	LMCachePrecision   = "bf16"

	// LMCacheHostTierGiB is the host memory the cache server pins for KV, in
	// GiB, allocated up front so a host without it fails at start, not under
	// load. It holds about 58,000 tokens of Qwen3-8B's BF16 KV (144 KiB a
	// token): with the L4's own cache, about sixteen 3,840-token contexts.
	LMCacheHostTierGiB = 8
	// LMCacheHostMemoryGiB is the host memory a server needs for the tuple:
	// the pinned tier, the engine process, and headroom. The deployment does
	// not record host memory, so the product cannot check it.
	LMCacheHostMemoryGiB = 32
	// The cache server's request (ZMQ) and HTTP ports, on 127.0.0.1 only.
	lmcacheRequestPort = 6555
	lmcacheHTTPPort    = 6556
	// lmcacheStartSeconds bounds the wait for the server to answer.
	lmcacheStartSeconds = 180

	// LMCacheTransferFlag carries the connector configuration.
	LMCacheTransferFlag = "--kv-transfer-config"
	// LMCacheTelemetryVariable turns LMCache's usage telemetry off; the
	// compiled setup always sets it to "false".
	LMCacheTelemetryVariable = "LMCACHE_TRACK_USAGE"
)

// LMCacheServerArgs are the cache server's own arguments: the pinned host
// tier, least-recently-used eviction, and its HTTP API on a fixed port. The
// connector adds --host, --port and --http-host (127.0.0.1).
var LMCacheServerArgs = fmt.Sprintf("--l1-size-gb %d --no-l1-use-lazy --eviction-policy LRU --http-port %d", LMCacheHostTierGiB, lmcacheHTTPPort)

// LMCacheTransferConfig is the one --kv-transfer-config value the product
// emits or admits: LMCache's multi-process connector, which starts its cache
// server on 127.0.0.1 and waits for it.
func LMCacheTransferConfig() string {
	value, _ := json.Marshal(map[string]any{
		"kv_connector": "LMCacheMPConnector",
		"kv_role":      "kv_both",
		"kv_connector_extra_config": map[string]any{
			"lmcache.mp.host":                   "tcp://127.0.0.1",
			"lmcache.mp.port":                   lmcacheRequestPort,
			"lmcache.mp.autostart":              true,
			"lmcache.mp.autostart.server_args":  LMCacheServerArgs,
			"lmcache.mp.autostart.wait_timeout": lmcacheStartSeconds,
		},
	})
	return string(value)
}

// LMCacheEnvironment is the engine environment the compiled setup needs.
func LMCacheEnvironment() map[string]string {
	return map[string]string{LMCacheTelemetryVariable: "false"}
}

// lmcacheConflicts are flags that leave the qualified tuple when they appear
// beside the connector: another precision, speculation, another offload, or
// prefix caching off. A value listed after a flag is the one value admitted.
var lmcacheConflicts = map[string]string{
	"--quantization": "", "-q": "", "--kv-cache-dtype": "auto",
	"--speculative-config": "", "-sc": "",
	"--no-enable-prefix-caching": "",
	"--kv-offloading-size":       "", "--kv-offloading-backend": "", "--cpu-offload-gb": "", "--swap-space": "",
	"--tensor-parallel-size": "1", "-tp": "1", "--pipeline-parallel-size": "1", "-pp": "1", "--data-parallel-size": "1", "-dp": "1",
}

// Tuple is what a setup runs: the engine and release, the model, and the GPU
// and how many. Weights are taken as served by the model's own files unless
// the arguments change them. A GPU count of 0 is the deployment default, one.
type Tuple struct {
	Runtime        string
	RuntimeVersion string
	Model          string
	Accelerator    string
	GPUCount       int
}

// ValidateEngineArgsFor checks a built-in runtime's arguments like
// ValidateEngineArgs and, for the one tuple LMCache runs on, also admits the
// exact --kv-transfer-config value the capability compiler emits, with
// LMCache's telemetry off and no flag that leaves the tuple. Anywhere else
// that flag stays refused.
func ValidateEngineArgsFor(tuple Tuple, args []string, env map[string]string) error {
	rest, value, found := cutFlag(args, LMCacheTransferFlag)
	if !found {
		return ValidateEngineArgs(tuple.Runtime, args)
	}
	if err := ValidateEngineArgs(tuple.Runtime, rest); err != nil {
		return err
	}
	return lmcacheAdmits(tuple, rest, value, env)
}

func lmcacheAdmits(tuple Tuple, rest []string, value string, env map[string]string) error {
	refuse := func(why string) error {
		return fmt.Errorf("engine argument %s is admitted only as LMCache KV offload on %s %s with %s on one %s: %s", LMCacheTransferFlag, "vllm", LMCacheRuntimeVersion, LMCacheModel, LMCacheAccelerator, why)
	}
	if value != LMCacheTransferConfig() {
		return refuse("its value is not the reviewed connector configuration")
	}
	registry, err := V1()
	if err != nil {
		return err
	}
	if tuple.GPUCount > 1 {
		return refuse("it runs on one GPU only")
	}
	model, _, _ := strings.Cut(strings.TrimSpace(tuple.Model), "@")
	// A setup that names no release runs the runtime's current one.
	version := support.NormalizeRuntimeVersion(tuple.RuntimeVersion)
	if version == "" {
		version = support.CurrentRuntimeVersion(tuple.Runtime)
	}
	compiled, err := registry.Compile(Request{Mechanism: KVReuse, Runtime: tuple.Runtime, RuntimeVersion: version, Model: model, ArtifactPrecision: LMCachePrecision, Accelerator: tuple.Accelerator})
	if err != nil {
		return refuse("this setup is another tuple")
	}
	if !slices.Contains(compiled.Arguments, value) {
		return refuse("the compiler emits another value for this tuple")
	}
	for name, want := range compiled.Environment {
		if env[name] != want {
			return refuse(fmt.Sprintf("it needs %s=%s, which turns LMCache's usage telemetry off", name, want))
		}
	}
	for flag, admitted := range lmcacheConflicts {
		if _, got, present := cutFlag(rest, flag); present && (admitted == "" || got != admitted) {
			return refuse(flag + " leaves the qualified tuple")
		}
	}
	return nil
}

// cutFlag removes one flag and its value from an argument list, in either
// "--flag value" or "--flag=value" form, and returns the value. A flag that
// appears more than once is left in place for the reviewed set to refuse.
func cutFlag(args []string, flag string) ([]string, string, bool) {
	index, value, count := -1, "", 0
	for position, arg := range args {
		name, inline, hasValue := strings.Cut(arg, "=")
		if name != flag {
			continue
		}
		count++
		index = position
		switch {
		case hasValue:
			value = inline
		case position+1 < len(args):
			value = args[position+1]
		}
	}
	if count != 1 {
		return args, "", count > 1
	}
	out := slices.Clone(args[:index])
	skip := index + 1
	if !strings.Contains(args[index], "=") {
		skip++
	}
	if skip <= len(args) {
		out = append(out, args[skip:]...)
	}
	return out, value, true
}
