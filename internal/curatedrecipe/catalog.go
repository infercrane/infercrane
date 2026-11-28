// Package curatedrecipe is a small reviewed configuration catalog. Entries
// are not benchmark claims; measured recipes remain control-plane evidence.
package curatedrecipe

import (
	"fmt"
	"maps"
	"strconv"
	"strings"

	"github.com/infercrane/infercrane/internal/runtimecontract"
)

type Entry struct {
	Name             string           `json:"name"`
	DisplayName      string           `json:"display_name"`
	Publisher        string           `json:"publisher"`
	Description      string           `json:"description"`
	UseCase          string           `json:"use_case"`
	Tasks            []string         `json:"tasks"`
	Model            string           `json:"model"`
	Revision         string           `json:"revision"`
	Runtime          string           `json:"runtime"`
	RuntimeArgs      []string         `json:"runtime_args"`
	Protocol         string           `json:"protocol"`
	Capabilities     []string         `json:"capabilities"`
	InputModalities  []string         `json:"input_modalities"`
	OutputModalities []string         `json:"output_modalities"`
	License          string           `json:"license"`
	LicenseURL       string           `json:"license_url"`
	Gated            bool             `json:"gated"`
	EvidenceClass    string           `json:"evidence_class"`
	EvidenceSummary  string           `json:"evidence_summary"`
	Source           string           `json:"source"`
	ReviewedAt       string           `json:"reviewed_at"`
	Profiles         []ServingProfile `json:"profiles"`
}

// ServingProfile is a reviewed starting configuration. It intentionally does
// not contain price, throughput, or latency estimates: those only become
// trustworthy after a tenant records measured benchmark evidence.
type ServingProfile struct {
	Name                string                   `json:"name"`
	DisplayName         string                   `json:"display_name"`
	Description         string                   `json:"description"`
	Runtime             string                   `json:"runtime"`
	RuntimeVersion      string                   `json:"runtime_version,omitempty"`
	ComputeMode         string                   `json:"compute_mode"`
	GPUHint             string                   `json:"gpu_hint"`
	CompatibleGPUs      []string                 `json:"compatible_gpus,omitempty"`
	GPUCount            int                      `json:"gpu_count"`
	CloudHint           string                   `json:"cloud_hint,omitempty"`
	ProviderAdapterHint string                   `json:"provider_adapter_hint,omitempty"`
	MinReplicas         int                      `json:"min_replicas"`
	MaxReplicas         int                      `json:"max_replicas"`
	RuntimeArgs         []string                 `json:"runtime_args"`
	EvidenceClass       string                   `json:"evidence_class"`
	QualificationScope  string                   `json:"qualification_scope"`
	Limitations         []string                 `json:"limitations"`
	Workload            runtimecontract.Workload `json:"workload,omitzero"`
	// RuntimeEnv is the engine environment a profile sets, such as vLLM's
	// reviewed front-end switch.
	RuntimeEnv map[string]string `json:"runtime_env,omitempty"`
	// Starting marks a starting setup and says where its command comes from.
	Starting *StartingSetup `json:"starting_setup,omitempty"`
}

const configurationEvidence = "configuration-verified"
const configurationScope = "Model identity, revision, license metadata, protocol, and runtime configuration were reviewed. Provider capacity, GPU fit, performance, and price are not measured claims."

// requalificationScope marks a profile whose configuration was reviewed on a
// pre-release vLLM development build that later releases superseded. Its image
// is not re-pinned without measurement, so its standing on a current release
// stays unknown until it is qualified again.
const requalificationScope = "Model identity, revision, license metadata, protocol, and runtime configuration were reviewed on a pre-release vLLM development build that later vLLM releases supersede. This profile needs re-qualification on a current vLLM release. Provider capacity, GPU fit, performance, and price are not measured claims."

// devBuildPrecedes names the first standard vLLM release each day-zero build
// preceded. Both releases have shipped.
var devBuildPrecedes = map[string]string{"qwen3.8-flash-next": "0.28.0", "glm-5.3-flash": "0.27.0"}

func elasticProfile(runtime string) ServingProfile {
	return elasticProfileFor(runtime, "L40S")
}

// vLLM generation profiles are candidate configurations grounded in upstream
// tuning guidance. They are deliberately configuration-verified rather than
// performance claims; the exact model/GPU/workload must still be benchmarked.
func vllmGenerationProfiles(gpu string) []ServingProfile {
	balanced := elasticProfileFor("vllm", gpu)
	balanced.Name = "vllm-balanced"
	balanced.DisplayName = "vLLM balanced"
	balanced.RuntimeArgs = []string{"--enable-prefix-caching"}
	balanced.Description = "Balanced generation candidate with prefix reuse enabled for repeated prompt prefixes."
	balanced.Limitations = append(balanced.Limitations, "Prefix caching helps only workloads with reusable prefixes and must be measured on the intended prompt distribution.")

	interactive := balanced
	interactive.Name = "vllm-interactive"
	interactive.DisplayName = "vLLM interactive"
	interactive.Description = "Decode-oriented candidate with a smaller chunked-prefill token budget."
	interactive.RuntimeArgs = []string{"--enable-prefix-caching", "--max-num-batched-tokens", "2048"}
	interactive.Limitations = append([]string{}, balanced.Limitations...)
	interactive.Limitations = append(interactive.Limitations, "A smaller batch-token budget may improve inter-token latency while reducing prefill throughput; compare exact workloads.")

	throughput := balanced
	throughput.Name = "vllm-throughput"
	throughput.DisplayName = "vLLM throughput"
	throughput.Description = "Throughput-oriented candidate with a larger chunked-prefill token budget."
	throughput.RuntimeArgs = []string{"--enable-prefix-caching", "--max-num-batched-tokens", "16384"}
	throughput.Limitations = append([]string{}, balanced.Limitations...)
	throughput.Limitations = append(throughput.Limitations, "A larger batch-token budget can improve throughput and prefill TTFT while worsening decode latency or memory pressure; qualify overload behavior.")

	return []ServingProfile{balanced, interactive, throughput}
}

func elasticProfileFor(runtime, gpu string) ServingProfile {
	displayRuntime := map[string]string{
		"vllm":   "vLLM",
		"sglang": "SGLang",
	}[runtime]
	if displayRuntime == "" {
		displayRuntime = strings.ToUpper(runtime[:1]) + runtime[1:]
	}
	return ServingProfile{
		Name:               runtime + "-elastic",
		DisplayName:        displayRuntime + " elastic",
		Description:        "A durable autoscaling deployment with one warm replica and bounded scale-out.",
		Runtime:            runtime,
		ComputeMode:        "elastic",
		GPUHint:            gpu,
		GPUCount:           1,
		MinReplicas:        1,
		MaxReplicas:        2,
		RuntimeArgs:        []string{},
		EvidenceClass:      configurationEvidence,
		QualificationScope: configurationScope,
		Limitations:        []string{"Confirm accelerator memory fit and provider availability with plan and real qualification before production."},
	}
}

func elasticProfileWithLimitations(runtime, gpu string, limitations ...string) ServingProfile {
	profile := elasticProfileFor(runtime, gpu)
	profile.Limitations = append(profile.Limitations, limitations...)
	return profile
}

func qwen38H100ProvisionalProfile() ServingProfile {
	return ServingProfile{
		Name:                "sglang-h100-nextn-k4-provisional",
		DisplayName:         "SGLang H100 NEXTN k4 provisional",
		Description:         "Exact configuration from the qualified FastPath Modal candidate, exposed as a portable starting recipe rather than a cross-provider performance claim.",
		Runtime:             "custom-oci",
		RuntimeVersion:      "0.5.18+71de97b264b04dcd514cf904003028aefe9775c8",
		ComputeMode:         "elastic",
		GPUHint:             "H100",
		CompatibleGPUs:      []string{"H100"},
		GPUCount:            1,
		CloudHint:           "runpod",
		ProviderAdapterHint: "runpod-pods",
		MinReplicas:         1,
		MaxReplicas:         1,
		RuntimeArgs:         []string{},
		EvidenceClass:       configurationEvidence,
		QualificationScope:  configurationScope,
		Limitations: []string{
			"The source candidate passed the FastPath qualification workload on one Modal H100 80GB; importing that document does not qualify a separate InferCrane deployment or provider tuple.",
			"RunPod Pods, RunPod Serverless, cold model download, and any non-H100 accelerator require independent reproduction and qualification.",
			"The ongoing optimization campaign may supersede this provisional candidate; this entry is not recipe-v1 and contains no public-grade performance claim.",
		},
		Workload: runtimecontract.Workload{
			Image: "lmsysorg/sglang@sha256:9e148f5ac788e856a06166bd6347a831831eb9fcfab4d1770874823a7c29a1a1",
			Command: []string{
				"/usr/bin/python3", "-m", "sglang.launch_server",
				"--model-path", "${MODEL}",
				"--host", "0.0.0.0",
				"--port", "${PORT}",
				"--served-model-name", "${MODEL}",
				"--revision", "${MODEL_REVISION}",
				"--tp-size", "1",
				"--context-length", "18432",
				"--mem-fraction-static", "0.90",
				"--enable-metrics",
				"--reasoning-parser", "qwen3",
				"--tool-call-parser", "qwen3_coder",
				"--speculative-algorithm", "NEXTN",
				"--speculative-num-steps", "3",
				"--speculative-eagle-topk", "1",
				"--speculative-num-draft-tokens", "4",
			},
			Protocol: runtimecontract.OpenAIProtocol, Port: 30000, ReadinessPath: "/health", ModelsPath: "/v1/models", MetricsPath: "/metrics", Cancellation: "http-disconnect", Drain: "connection", ShutdownGraceSeconds: 120,
		},
	}
}

// catalog is in popularity order: text-generation models by their 30-day
// Hugging Face downloads, then embedding models. Downloads read 2026-11-28
// 15:15 CET: Qwen3.8-27B-FP8 6.78M, GLM-5.3-Flash 5.97M, Qwen3-8B 5.51M,
// Qwen3.5-9B 5.48M, Qwen2.5-VL-7B 4.28M, Llama 3.1 8B 3.80M, Mistral 7B
// 1.77M, Qwen2.5-Coder-7B 1.68M, Gemma 3 4B 1.13M, GLM-4.7-Flash 0.98M,
// DeepSeek-R1-0528-Qwen3-8B 0.58M, Qwen3.8-Flash-Next-FP8 0.42M,
// DeepSeek-R1-Distill-Qwen-7B 0.30M, Granite 3.3 8B 0.09M; BGE-M3 36.37M.
var catalog = []Entry{
	{Name: "qwen3.8-27b-fp8", DisplayName: "Qwen3.8 27B FP8", Publisher: "Qwen", Description: "Dense FP8 coding, reasoning, tool, and agent model with native NEXTN speculative decoding support.", UseCase: "coding agents, reasoning, and tool-oriented inference", Tasks: []string{"chat", "reasoning", "tools", "coding", "agents"}, Model: "Qwen/Qwen3.8-27B-FP8", Revision: "017b9c7af6b5689d5dd426a76e0bc077eb5ca20a", Runtime: "custom-oci", Protocol: "chat", Capabilities: []string{"chat-completions", "streaming", "tool-calling", "structured-output", "native-nextn"}, InputModalities: []string{"text"}, OutputModalities: []string{"text"}, License: "apache-2.0", LicenseURL: "https://huggingface.co/Qwen/Qwen3.8-27B-FP8/blob/017b9c7af6b5689d5dd426a76e0bc077eb5ca20a/LICENSE", EvidenceClass: configurationEvidence, EvidenceSummary: configurationScope, Source: "fastpath:qwen38-h100-current-qualified", ReviewedAt: "2026-09-07", Profiles: []ServingProfile{qwen38H100ProvisionalProfile()}},
	{Name: "glm-5.3-flash", DisplayName: "GLM-5.3 Flash", Publisher: "Z.ai", Description: "Native-FP8 multimodal mixture-of-experts model with 321B total parameters, 18B active parameters, and a declared 1M-token context window.", UseCase: "large-scale multimodal, reasoning, tool, and coding workloads", Tasks: []string{"chat", "reasoning", "tools", "vision", "coding"}, Model: "zai-org/GLM-5.3-Flash", Revision: "3f1971b7b5f7a528c9c4ef6212c8785298a8c24a", Runtime: "custom-oci", Protocol: "chat", Capabilities: []string{"chat-completions", "streaming", "tool-calling", "vision"}, InputModalities: []string{"text", "image", "video"}, OutputModalities: []string{"text"}, License: "mit", LicenseURL: "https://huggingface.co/zai-org/GLM-5.3-Flash/blob/main/LICENSE", EvidenceClass: configurationEvidence, EvidenceSummary: configurationScope, Source: "https://huggingface.co/zai-org/GLM-5.3-Flash", ReviewedAt: "2026-08-27", Profiles: []ServingProfile{{Name: "custom-oci-hopper-tp8", DisplayName: "Custom OCI Hopper TP8", Description: "Immutable upstream GLM runtime candidate on one eight-H200 Hopper worker; it is not a measured performance or capacity claim.", Runtime: "custom-oci", RuntimeVersion: "0.1.dev20051+g487ecf187", ComputeMode: "elastic", GPUHint: "H200", CompatibleGPUs: []string{"H200"}, GPUCount: 8, CloudHint: "runpod", ProviderAdapterHint: "runpod-pods", MinReplicas: 1, MaxReplicas: 1, RuntimeArgs: []string{}, EvidenceClass: configurationEvidence, QualificationScope: configurationScope, Limitations: []string{"The current upstream H200 recipe uses a full eight-H200 TP8 worker; smaller shapes and alternative accelerators require separate exact-tuple qualification.", "This profile uses BF16 KV cache. FP8 KV cache is no longer Blackwell-only: vLLM 0.32.0 added it on Hopper for GLM-5.3 sparse MLA. Whether it serves this model correctly and faster on H200 is unknown until a profile on a current vLLM release is qualified.", "This profile is experimental and must not be represented as one-click production-qualified."}, Workload: runtimecontract.Workload{Image: "vllm/vllm-openai@sha256:2c6da6c6f16ed15c91e412d896dba13701f25fe1861eaec9ddaa4db34d1d21c4", Command: []string{"vllm", "serve", "${MODEL}", "--revision", "${MODEL_REVISION}", "--host", "0.0.0.0", "--port", "${PORT}", "--tensor-parallel-size", "8", "--max-model-len", "131072", "--no-enable-flashinfer-autotune", "--speculative-config", "{\"method\":\"mtp\",\"num_speculative_tokens\":5}", "--tool-call-parser", "glm47", "--reasoning-parser", "glm45", "--enable-auto-tool-choice", "--served-model-name", "${MODEL}"}, Protocol: "openai", Port: 8000, ReadinessPath: "/health", ModelsPath: "/v1/models", MetricsPath: "/metrics", Cancellation: "http-disconnect", Drain: "connection", ShutdownGraceSeconds: 120}}}},
	{Name: "qwen3-8b", DisplayName: "Qwen3 8B", Publisher: "Qwen", Description: "Compact reasoning-capable model with vLLM and SGLang model-card guidance.", UseCase: "chat, reasoning, and tools", Tasks: []string{"chat", "reasoning", "tools"}, Model: "Qwen/Qwen3-8B", Revision: "b968826d9c46dd6066d109eabc6255188de91218", Runtime: "vllm", Protocol: "chat", Capabilities: []string{"chat-completions", "streaming", "tool-calling", "structured-output"}, InputModalities: []string{"text"}, OutputModalities: []string{"text"}, License: "apache-2.0", LicenseURL: "https://huggingface.co/Qwen/Qwen3-8B/blob/main/LICENSE", EvidenceClass: configurationEvidence, EvidenceSummary: configurationScope, Source: "https://huggingface.co/Qwen/Qwen3-8B", ReviewedAt: "2026-08-13", Profiles: append(vllmGenerationProfiles("L40S"), elasticProfile("sglang"))},
	{Name: "qwen3.5-9b", DisplayName: "Qwen3.5 9B", Publisher: "Qwen", Description: "Compact hybrid-attention model with reasoning, tool calling, and image input, with a vLLM command on its model card.", UseCase: "chat, reasoning, tools, and agents", Tasks: []string{"chat", "reasoning", "tools", "agents"}, Model: "Qwen/Qwen3.5-9B", Revision: "c202236235762e1c871ad0ccb60c8ee5ba337b9a", Runtime: "vllm", Protocol: "chat", Capabilities: []string{"chat-completions", "streaming", "tool-calling", "structured-output"}, InputModalities: []string{"text", "image"}, OutputModalities: []string{"text"}, License: "apache-2.0", LicenseURL: "https://huggingface.co/Qwen/Qwen3.5-9B/blob/c202236235762e1c871ad0ccb60c8ee5ba337b9a/LICENSE", EvidenceClass: configurationEvidence, EvidenceSummary: configurationScope, Source: "https://huggingface.co/Qwen/Qwen3.5-9B", ReviewedAt: "2026-11-28", Profiles: []ServingProfile{elasticProfileFor("vllm", "L40S")}},
	{Name: "qwen2.5-vl-7b-instruct", DisplayName: "Qwen2.5 VL 7B Instruct", Publisher: "Qwen", Description: "Vision-language instruction model for document, screenshot, and image understanding.", UseCase: "document understanding and visual question answering", Tasks: []string{"vision", "documents", "chat"}, Model: "Qwen/Qwen2.5-VL-7B-Instruct", Revision: "cc594898137f460bfe9f0759e9844b3ce807cfb5", Runtime: "vllm", Protocol: "chat", Capabilities: []string{"chat-completions", "streaming", "vision"}, InputModalities: []string{"text", "image", "video"}, OutputModalities: []string{"text"}, License: "apache-2.0", LicenseURL: "https://huggingface.co/Qwen/Qwen2.5-VL-7B-Instruct/blob/main/LICENSE", EvidenceClass: configurationEvidence, EvidenceSummary: configurationScope, Source: "https://huggingface.co/Qwen/Qwen2.5-VL-7B-Instruct", ReviewedAt: "2026-08-19", Profiles: []ServingProfile{elasticProfileWithLimitations("vllm", "L40S", "Image resolution, item count, video duration, and media-fetch policy materially affect memory and latency; qualify bounded media inputs.")}},
	{Name: "llama-3.1-8b-instruct", DisplayName: "Llama 3.1 8B Instruct", Publisher: "Meta", Description: "Widely used gated instruction model; access and Llama 3.1 license acceptance are required.", UseCase: "chat and tool-oriented inference", Tasks: []string{"chat", "tools"}, Model: "meta-llama/Llama-3.1-8B-Instruct", Revision: "0e9e39f249a16976918f6564b8830bc894c89659", Runtime: "vllm", Protocol: "chat", Capabilities: []string{"chat-completions", "streaming", "tool-calling"}, InputModalities: []string{"text"}, OutputModalities: []string{"text"}, License: "llama3.1", LicenseURL: "https://llama.meta.com/llama3_1/license/", Gated: true, EvidenceClass: configurationEvidence, EvidenceSummary: configurationScope, Source: "https://huggingface.co/meta-llama/Llama-3.1-8B-Instruct", ReviewedAt: "2026-08-13", Profiles: vllmGenerationProfiles("L40S")},
	{Name: "mistral-7b-instruct", DisplayName: "Mistral 7B Instruct", Publisher: "Mistral AI", Description: "Compact instruction model with an Apache-2.0 model license.", UseCase: "chat and tool-oriented inference", Tasks: []string{"chat", "tools"}, Model: "mistralai/Mistral-7B-Instruct-v0.3", Revision: "c170c708c41dac9275d15a8fff4eca08d52bab71", Runtime: "vllm", Protocol: "chat", Capabilities: []string{"chat-completions", "streaming", "tool-calling"}, InputModalities: []string{"text"}, OutputModalities: []string{"text"}, License: "apache-2.0", LicenseURL: "https://huggingface.co/mistralai/Mistral-7B-Instruct-v0.3/blob/main/LICENSE", EvidenceClass: configurationEvidence, EvidenceSummary: configurationScope, Source: "https://huggingface.co/mistralai/Mistral-7B-Instruct-v0.3", ReviewedAt: "2026-08-13", Profiles: vllmGenerationProfiles("L40S")},
	{Name: "qwen2.5-coder-7b-instruct", DisplayName: "Qwen2.5 Coder 7B Instruct", Publisher: "Qwen", Description: "Compact code-focused instruction model for completion, explanation, and code repair workloads.", UseCase: "coding assistants and code generation", Tasks: []string{"coding", "chat"}, Model: "Qwen/Qwen2.5-Coder-7B-Instruct", Revision: "c03e6d358207e414f1eca0bb1891e29f1db0e242", Runtime: "vllm", Protocol: "chat", Capabilities: []string{"chat-completions", "streaming"}, InputModalities: []string{"text"}, OutputModalities: []string{"text"}, License: "apache-2.0", LicenseURL: "https://huggingface.co/Qwen/Qwen2.5-Coder-7B-Instruct/blob/main/LICENSE", EvidenceClass: configurationEvidence, EvidenceSummary: configurationScope, Source: "https://huggingface.co/Qwen/Qwen2.5-Coder-7B-Instruct", ReviewedAt: "2026-08-19", Profiles: vllmGenerationProfiles("L40S")},
	{Name: "gemma-3-4b-it", DisplayName: "Gemma 3 4B IT", Publisher: "Google", Description: "Compact multimodal instruction model for text-and-image application workflows; upstream terms and access acceptance are required.", UseCase: "compact multimodal chat and document understanding", Tasks: []string{"vision", "chat", "documents"}, Model: "google/gemma-3-4b-it", Revision: "093f9f388b31de276ce2de164bdc2081324b9767", Runtime: "vllm", Protocol: "chat", Capabilities: []string{"chat-completions", "streaming", "vision"}, InputModalities: []string{"text", "image"}, OutputModalities: []string{"text"}, License: "gemma", LicenseURL: "https://ai.google.dev/gemma/terms", Gated: true, EvidenceClass: configurationEvidence, EvidenceSummary: configurationScope, Source: "https://huggingface.co/google/gemma-3-4b-it", ReviewedAt: "2026-08-19", Profiles: []ServingProfile{elasticProfileWithLimitations("vllm", "A10G", "Multimodal memory use depends on image count, resolution, and prompt length; qualify the exact prompt shape.")}},
	{Name: "glm-4.7-flash", DisplayName: "GLM-4.7 Flash", Publisher: "Z.ai", Description: "30B mixture-of-experts model with about 3B active parameters and multi-head latent attention, for coding, tools, and agents.", UseCase: "coding, tools, and agents", Tasks: []string{"chat", "reasoning", "tools", "coding", "agents"}, Model: "zai-org/GLM-4.7-Flash", Revision: "7dd20894a642a0aa287e9827cb1a1f7f91386b67", Runtime: "vllm", Protocol: "chat", Capabilities: []string{"chat-completions", "streaming", "tool-calling"}, InputModalities: []string{"text"}, OutputModalities: []string{"text"}, License: "mit", LicenseURL: "https://huggingface.co/zai-org/GLM-4.7-Flash/blob/7dd20894a642a0aa287e9827cb1a1f7f91386b67/README.md", EvidenceClass: configurationEvidence, EvidenceSummary: configurationScope, Source: "https://huggingface.co/zai-org/GLM-4.7-Flash", ReviewedAt: "2026-11-28", Profiles: []ServingProfile{elasticProfileFor("vllm", "H100")}},
	{Name: "deepseek-r1-0528-qwen3-8b", DisplayName: "DeepSeek R1 0528 Qwen3 8B", Publisher: "DeepSeek", Description: "Qwen3 8B post-trained on DeepSeek-R1-0528's chain of thought, under the MIT license.", UseCase: "reasoning, math, and code", Tasks: []string{"chat", "reasoning"}, Model: "deepseek-ai/DeepSeek-R1-0528-Qwen3-8B", Revision: "6e8885a6ff5c1dc5201574c8fd700323f23c25fa", Runtime: "vllm", Protocol: "chat", Capabilities: []string{"chat-completions", "streaming"}, InputModalities: []string{"text"}, OutputModalities: []string{"text"}, License: "mit", LicenseURL: "https://huggingface.co/deepseek-ai/DeepSeek-R1-0528-Qwen3-8B/blob/6e8885a6ff5c1dc5201574c8fd700323f23c25fa/LICENSE", EvidenceClass: configurationEvidence, EvidenceSummary: configurationScope, Source: "https://huggingface.co/deepseek-ai/DeepSeek-R1-0528-Qwen3-8B", ReviewedAt: "2026-11-28", Profiles: []ServingProfile{elasticProfileFor("vllm", "L40S")}},
	{Name: "qwen3.8-flash-next", DisplayName: "Qwen3.8 Flash Next", Publisher: "Qwen", Description: "Experimental multimodal Qwen4-architecture preview with a 125B main model, 6B active parameters, 51B n-gram embeddings, and 4B MTP parameters.", UseCase: "large-scale multimodal, reasoning, tool, coding, and agent workloads", Tasks: []string{"chat", "reasoning", "tools", "vision", "coding", "agents"}, Model: "Qwen/Qwen3.8-Flash-Next-FP8", Revision: "bcd9f01ddc9cff2316eb84281bebcd5b058bddce", Runtime: "custom-oci", Protocol: "chat", Capabilities: []string{"chat-completions", "streaming", "tool-calling", "vision"}, InputModalities: []string{"text", "image"}, OutputModalities: []string{"text"}, License: "qwen-community-1.0", LicenseURL: "https://huggingface.co/Qwen/Qwen3.8-Flash-Next-FP8/blob/bcd9f01ddc9cff2316eb84281bebcd5b058bddce/LICENSE", EvidenceClass: configurationEvidence, EvidenceSummary: configurationScope, Source: "https://huggingface.co/Qwen/Qwen3.8-Flash-Next-FP8", ReviewedAt: "2026-08-27", Profiles: []ServingProfile{{Name: "custom-oci-hopper-tep8", DisplayName: "Custom OCI Hopper TEP8", Description: "Immutable upstream Qwen day-zero runtime candidate on one eight-H200 worker using tensor and expert parallelism; it is not a measured performance or capacity claim.", Runtime: "custom-oci", RuntimeVersion: "0.1.dev20073+g8e685d198", ComputeMode: "elastic", GPUHint: "H200", CompatibleGPUs: []string{"H200"}, GPUCount: 8, CloudHint: "runpod", ProviderAdapterHint: "runpod-pods", MinReplicas: 1, MaxReplicas: 1, RuntimeArgs: []string{}, EvidenceClass: configurationEvidence, QualificationScope: configurationScope, Limitations: []string{"This is the experimental Qwen3.8-Flash-Next open-weight preview, not the separate production Qwen3.8-Flash service announced for QwenCloud.", "The official FP8 H200 recipe requires TEP8 with the Triton MoE backend; plain TP8 is incompatible with the checkpoint's 128-wide quantization blocks.", "The profile deliberately bounds context at 131K. Native 262K requests and one-million-token YaRN require separate memory, latency, and quality qualification.", "The Qwen Community License 1.0 is not an OSI open-source license and requires a separate Qwen license for specified commercial Model-as-a-Service and AI work-assistant uses; operators must review the linked terms.", "Model loading, GPU fit, multimodal behavior, tool calling, throughput, and cleanup require real eight-H200 qualification before production claims."}, Workload: runtimecontract.Workload{Image: "vllm/vllm-openai@sha256:fc120ece0a388cc0aa1caad4a9f1cd92113484ab7ec2fd0efadd62585be05bf8", Command: []string{"vllm", "serve", "${MODEL}", "--revision", "${MODEL_REVISION}", "--host", "0.0.0.0", "--port", "${PORT}", "--tensor-parallel-size", "8", "--enable-expert-parallel", "--moe-backend", "triton", "--gpu-memory-utilization", "0.85", "--max-num-seqs", "256", "--max-model-len", "131072", "--enable-prefix-caching", "--no-enable-flashinfer-autotune", "--enable-auto-tool-choice", "--tool-call-parser", "qwen3_xml", "--reasoning-parser", "qwen3", "--served-model-name", "${MODEL}"}, Protocol: "openai", Port: 8000, ReadinessPath: "/health", ModelsPath: "/v1/models", MetricsPath: "/metrics", Cancellation: "http-disconnect", Drain: "connection", ShutdownGraceSeconds: 120}}}},
	{Name: "deepseek-r1-distill-qwen-7b", DisplayName: "DeepSeek R1 Distill Qwen 7B", Publisher: "DeepSeek", Description: "Compact reasoning-oriented distillation built from the Qwen2.5 family under the MIT license.", UseCase: "reasoning and analysis", Tasks: []string{"reasoning", "chat"}, Model: "deepseek-ai/DeepSeek-R1-Distill-Qwen-7B", Revision: "916b56a44061fd5cd7d6a8fb632557ed4f724f60", Runtime: "vllm", Protocol: "chat", Capabilities: []string{"chat-completions", "streaming"}, InputModalities: []string{"text"}, OutputModalities: []string{"text"}, License: "mit", LicenseURL: "https://huggingface.co/deepseek-ai/DeepSeek-R1-Distill-Qwen-7B/blob/main/LICENSE", EvidenceClass: configurationEvidence, EvidenceSummary: configurationScope, Source: "https://huggingface.co/deepseek-ai/DeepSeek-R1-Distill-Qwen-7B", ReviewedAt: "2026-08-19", Profiles: vllmGenerationProfiles("L40S")},
	{Name: "granite-3.3-8b-instruct", DisplayName: "Granite 3.3 8B Instruct", Publisher: "IBM", Description: "Apache-2.0 instruction model for enterprise text generation, extraction, and summarization workloads.", UseCase: "enterprise assistants, extraction, and summarization", Tasks: []string{"chat", "extraction", "summarization"}, Model: "ibm-granite/granite-3.3-8b-instruct", Revision: "51dd4bc2ade4059a6bd87649d68aa11e4fb2529b", Runtime: "vllm", Protocol: "chat", Capabilities: []string{"chat-completions", "streaming"}, InputModalities: []string{"text"}, OutputModalities: []string{"text"}, License: "apache-2.0", LicenseURL: "https://huggingface.co/ibm-granite/granite-3.3-8b-instruct/blob/main/LICENSE", EvidenceClass: configurationEvidence, EvidenceSummary: configurationScope, Source: "https://huggingface.co/ibm-granite/granite-3.3-8b-instruct", ReviewedAt: "2026-08-19", Profiles: vllmGenerationProfiles("L40S")},
	{Name: "bge-m3-embeddings", DisplayName: "BGE-M3", Publisher: "BAAI", Description: "Multilingual embedding model under the MIT license.", UseCase: "embeddings, retrieval, and RAG", Tasks: []string{"embeddings", "retrieval", "rag"}, Model: "BAAI/bge-m3", Revision: "5617a9f61b028005a4858fdac845db406aefb181", Runtime: "vllm", Protocol: "embeddings", Capabilities: []string{"embeddings"}, InputModalities: []string{"text"}, OutputModalities: []string{"embeddings"}, License: "mit", LicenseURL: "https://huggingface.co/BAAI/bge-m3/blob/main/LICENSE", EvidenceClass: configurationEvidence, EvidenceSummary: configurationScope, Source: "https://huggingface.co/BAAI/bge-m3", ReviewedAt: "2026-08-13", Profiles: []ServingProfile{elasticProfile("vllm")}},
}

// materializedHuggingFaceVLLMCommand is a reusable compatibility path for
// integration runtimes that require a filesystem model path before their
// ordinary Hub resolver runs. It preserves the immutable repo revision,
// downloads the complete snapshot into container storage, then replaces the
// bootstrap process with vLLM so signals and exit status retain their normal
// container semantics. Additional runtime arguments remain ordinary argv.
func materializedHuggingFaceVLLMCommand(command []string, localDir string) []string {
	if len(command) < 5 || command[0] != "vllm" || command[1] != "serve" || command[2] != "${MODEL}" || command[3] != "--revision" || command[4] != "${MODEL_REVISION}" {
		panic("materialized Hugging Face vLLM command requires a pinned vllm serve prefix")
	}
	bootstrap := fmt.Sprintf("import os,sys\nfrom huggingface_hub import snapshot_download\nos.environ.setdefault('HF_XET_HIGH_PERFORMANCE','1')\nlocal_dir=os.environ.get('INFERCRANE_MODEL_DIR',%s)\nmodel_path=snapshot_download(repo_id='${MODEL}',revision='${MODEL_REVISION}',local_dir=local_dir)\nos.execvp('vllm',['vllm','serve',model_path]+sys.argv[1:])", strconv.Quote(localDir))
	return append([]string{"python3", "-c", bootstrap}, command[5:]...)
}

func qwen38H200ProvisionalProfile() ServingProfile {
	return ServingProfile{
		Name:                "sglang-h200-nextn-k4-provisional",
		DisplayName:         "SGLang H200 NEXTN k4 provisional",
		Description:         "Launch configuration from the paired Modal H200 screening receipt, exposed as a starting candidate rather than a provider performance claim.",
		Runtime:             "custom-oci",
		RuntimeVersion:      "0.5.20",
		ComputeMode:         "elastic",
		GPUHint:             "H200",
		CompatibleGPUs:      []string{"H200"},
		GPUCount:            1,
		CloudHint:           "runpod",
		ProviderAdapterHint: "runpod-pods",
		MinReplicas:         1,
		MaxReplicas:         1,
		RuntimeArgs:         []string{},
		EvidenceClass:       configurationEvidence,
		QualificationScope:  configurationScope,
		Limitations: []string{
			"The source receipt is screening evidence from one Modal H200 and does not qualify a RunPod Pods deployment or any other provider tuple.",
			"The near-262K context run missed its p95 TTFT limit; only the workload shapes in the source receipt were measured.",
			"This entry is not recipe-v1 and contains no public-grade performance claim; every target requires its own benchmark, quality, and cost evidence.",
		},
		Workload: runtimecontract.Workload{
			Image: "lmsysorg/sglang@sha256:06e4f2ed21afde4ff513cda65070124e727ba23ccaeff7712b8c40e1097d611f",
			Command: []string{
				"/opt/sglang/bin/python", "-m", "sglang.launch_server",
				"--model-path", "${MODEL}",
				"--host", "0.0.0.0",
				"--port", "${PORT}",
				"--served-model-name", "${MODEL}",
				"--revision", "${MODEL_REVISION}",
				"--tp-size", "1",
				"--context-length", "262144",
				"--mem-fraction-static", "0.90",
				"--kv-cache-dtype", "fp8_e4m3",
				"--enable-metrics",
				"--reasoning-parser", "qwen3",
				"--tool-call-parser", "qwen3_coder",
				"--speculative-algorithm", "NEXTN",
				"--speculative-num-steps", "3",
				"--speculative-eagle-topk", "1",
				"--speculative-num-draft-tokens", "4",
				"--cuda-graph-bs-decode", "1", "2", "4", "8", "12", "16", "24", "32", "33",
				"--cuda-graph-bs-prefill", "256", "512", "1024", "2048", "4096", "8192",
			},
			Protocol: runtimecontract.OpenAIProtocol, Port: 30000, ReadinessPath: "/health", ModelsPath: "/v1/models", MetricsPath: "/metrics", Cancellation: "http-disconnect", Drain: "connection", ShutdownGraceSeconds: 120,
		},
	}
}

func qwen38BlackwellTP4Profile() ServingProfile {
	return ServingProfile{
		Name:                "custom-oci-blackwell-tep4",
		DisplayName:         "Custom OCI Blackwell TEP4",
		Description:         "Immutable upstream Qwen FP8 runtime candidate on four B200 GPUs using tensor and expert parallelism; it is not a measured performance or capacity claim.",
		Runtime:             "custom-oci",
		RuntimeVersion:      "0.1.dev20073+g8e685d198",
		ComputeMode:         "elastic",
		GPUHint:             "B200",
		CompatibleGPUs:      []string{"B200"},
		GPUCount:            4,
		CloudHint:           "runpod",
		ProviderAdapterHint: "runpod-pods",
		MinReplicas:         1,
		MaxReplicas:         1,
		RuntimeArgs:         []string{},
		EvidenceClass:       configurationEvidence,
		QualificationScope:  configurationScope,
		Limitations: []string{
			"The official FP8 guidance validates TP4/TEP4 on Blackwell trays, but this exact four-B200 RunPod tuple still requires real qualification.",
			"The profile deliberately bounds context at 131K; native 262K requests and one-million-token YaRN require separate memory, latency, and quality qualification.",
			"The Qwen Community License 1.0 is not an OSI open-source license and requires operator review for the intended distribution and service model.",
		},
		Workload: runtimecontract.Workload{
			Image:    "vllm/vllm-openai@sha256:fc120ece0a388cc0aa1caad4a9f1cd92113484ab7ec2fd0efadd62585be05bf8",
			Command:  []string{"vllm", "serve", "${MODEL}", "--revision", "${MODEL_REVISION}", "--host", "0.0.0.0", "--port", "${PORT}", "--tensor-parallel-size", "4", "--enable-expert-parallel", "--gpu-memory-utilization", "0.90", "--max-num-seqs", "256", "--max-model-len", "131072", "--enable-prefix-caching", "--no-enable-flashinfer-autotune", "--enable-auto-tool-choice", "--tool-call-parser", "qwen3_xml", "--reasoning-parser", "qwen3", "--served-model-name", "${MODEL}"},
			Protocol: "openai", Port: 8000, ReadinessPath: "/health", ModelsPath: "/v1/models", MetricsPath: "/metrics", Cancellation: "http-disconnect", Drain: "connection", ShutdownGraceSeconds: 120,
		},
	}
}

func qwen38BlackwellTP2Profile() ServingProfile {
	profile := qwen38BlackwellTP4Profile()
	profile.Name = "custom-oci-blackwell-tp2"
	profile.DisplayName = "Custom OCI Blackwell TP2"
	profile.Description = "Immutable upstream Qwen FP8 runtime candidate on two B200 GPUs using tensor parallelism; it is not a measured performance or capacity claim."
	profile.GPUCount = 2
	profile.Limitations[0] = "Upstream validates TP2 as the minimum FP8 Blackwell topology on GB300; this exact two-B200 RunPod tuple still requires real qualification."
	command := make([]string, 0, len(profile.Workload.Command)-1)
	for index := 0; index < len(profile.Workload.Command); index++ {
		if profile.Workload.Command[index] == "--enable-expert-parallel" {
			continue
		}
		if index > 0 && profile.Workload.Command[index-1] == "--tensor-parallel-size" {
			command = append(command, "2")
			continue
		}
		command = append(command, profile.Workload.Command[index])
	}
	profile.Workload.Command = command
	return profile
}

func glm53BlackwellTP4Profile() ServingProfile {
	return ServingProfile{
		Name:                "custom-oci-blackwell-tp4",
		DisplayName:         "Custom OCI Blackwell TP4",
		Description:         "Immutable upstream GLM native-FP8 runtime candidate on four B200 GPUs; it is not a measured performance or capacity claim.",
		Runtime:             "custom-oci",
		RuntimeVersion:      "0.1.dev20051+g487ecf187",
		ComputeMode:         "elastic",
		GPUHint:             "B200",
		CompatibleGPUs:      []string{"B200"},
		GPUCount:            4,
		CloudHint:           "runpod",
		ProviderAdapterHint: "runpod-pods",
		MinReplicas:         1,
		MaxReplicas:         1,
		RuntimeArgs:         []string{},
		EvidenceClass:       configurationEvidence,
		QualificationScope:  configurationScope,
		Limitations: []string{
			"Upstream documents TP4 on a GB200 tray; a four-B200 RunPod worker has the same GPU generation but remains a separate exact tuple that must pass real qualification.",
			"The profile deliberately bounds context at 131K; the declared one-million-token limit requires separate memory, latency, and quality qualification.",
			"This profile is experimental and must not be represented as one-click production-qualified until exact-tuple evidence exists.",
		},
		Workload: runtimecontract.Workload{
			Image:    "vllm/vllm-openai@sha256:2c6da6c6f16ed15c91e412d896dba13701f25fe1861eaec9ddaa4db34d1d21c4",
			Command:  []string{"vllm", "serve", "${MODEL}", "--revision", "${MODEL_REVISION}", "--host", "0.0.0.0", "--port", "${PORT}", "--tensor-parallel-size", "4", "--kv-cache-dtype", "fp8", "--max-model-len", "131072", "--no-enable-flashinfer-autotune", "--speculative-config", "{\"method\":\"mtp\",\"num_speculative_tokens\":5}", "--tool-call-parser", "glm47", "--reasoning-parser", "glm45", "--enable-auto-tool-choice", "--served-model-name", "${MODEL}"},
			Protocol: "openai", Port: 8000, ReadinessPath: "/health", ModelsPath: "/v1/models", MetricsPath: "/metrics", Cancellation: "http-disconnect", Drain: "connection", ShutdownGraceSeconds: 120,
		},
	}
}

func init() {
	// Day-zero integration builds can resolve processor or n-gram metadata from
	// a filesystem path before their ordinary Hub resolver has materialized the
	// repository. Use one provider-neutral, immutable snapshot bootstrap for the
	// affected profiles. On persistent storage providers the same command also
	// turns the model cache contract into a reusable exact-model artifact.
	for entryIndex := range catalog {
		switch catalog[entryIndex].Name {
		case "qwen3.8-27b-fp8":
			catalog[entryIndex].Profiles = append(catalog[entryIndex].Profiles, qwen38H200ProvisionalProfile())
		case "qwen3.8-flash-next":
			catalog[entryIndex].Profiles = append(catalog[entryIndex].Profiles, qwen38BlackwellTP2Profile(), qwen38BlackwellTP4Profile())
		case "glm-5.3-flash":
			catalog[entryIndex].Profiles = append(catalog[entryIndex].Profiles, glm53BlackwellTP4Profile())
		}
		release, devBuild := devBuildPrecedes[catalog[entryIndex].Name]
		if !devBuild {
			continue
		}
		for profileIndex := range catalog[entryIndex].Profiles {
			profile := &catalog[entryIndex].Profiles[profileIndex]
			profile.Workload.Command = materializedHuggingFaceVLLMCommand(profile.Workload.Command, "/opt/infercrane/model")
			profile.QualificationScope = requalificationScope
			profile.Limitations = append([]string{"The pinned image is a vLLM development build that preceded vLLM " + release + ". That release and later ones have shipped, so this profile needs re-qualification on a current vLLM release before its image is re-pinned; its behavior on current releases is unknown."}, profile.Limitations...)
			profile.Limitations = append(profile.Limitations, "The pinned Hugging Face snapshot is materialized to container or attached persistent storage before vLLM starts; size storage for the exact checkpoint plus runtime overhead.")
		}
	}
}

func cloneEntry(entry Entry) Entry {
	entry.Tasks = append([]string{}, entry.Tasks...)
	entry.RuntimeArgs = append([]string{}, entry.RuntimeArgs...)
	entry.Capabilities = append([]string{}, entry.Capabilities...)
	entry.InputModalities = append([]string{}, entry.InputModalities...)
	entry.OutputModalities = append([]string{}, entry.OutputModalities...)
	entry.Profiles = append([]ServingProfile{}, entry.Profiles...)
	for index := range entry.Profiles {
		entry.Profiles[index].RuntimeArgs = append([]string{}, entry.Profiles[index].RuntimeArgs...)
		entry.Profiles[index].CompatibleGPUs = append([]string{}, entry.Profiles[index].CompatibleGPUs...)
		entry.Profiles[index].Limitations = append([]string{}, entry.Profiles[index].Limitations...)
		entry.Profiles[index].Workload.Command = append([]string{}, entry.Profiles[index].Workload.Command...)
		entry.Profiles[index].RuntimeEnv = maps.Clone(entry.Profiles[index].RuntimeEnv)
		if setup := entry.Profiles[index].Starting; setup != nil {
			copied := *setup
			copied.Measured = append([]MeasuredPoint{}, setup.Measured...)
			copied.Source.Differences = append([]string{}, setup.Source.Differences...)
			entry.Profiles[index].Starting = &copied
		}
	}
	return entry
}

func All() []Entry {
	out := make([]Entry, 0, len(catalog))
	for _, entry := range catalog {
		out = append(out, cloneEntry(entry))
	}
	return out
}

func Search(query string) []Entry {
	query = strings.ToLower(strings.TrimSpace(query))
	if query == "" {
		return All()
	}
	var out []Entry
	for _, entry := range catalog {
		haystack := strings.ToLower(entry.Name + " " + entry.DisplayName + " " + entry.Publisher + " " + entry.Model + " " + entry.UseCase + " " + strings.Join(entry.Tasks, " ") + " " + entry.Runtime + " " + entry.Protocol)
		if strings.Contains(haystack, query) {
			out = append(out, cloneEntry(entry))
		}
	}
	return out
}

func Get(name string) (Entry, bool) {
	for _, entry := range catalog {
		if entry.Name == name {
			return cloneEntry(entry), true
		}
	}
	return Entry{}, false
}
