package integration

import "github.com/infercrane/infercrane/internal/support"

// SkyPilotProviderProfile projects the provider-neutral SkyPilot lifecycle
// contract onto one explicitly configured cloud. Registration proves only the
// adapter contract; real runtime/GPU/provider tuples remain deferred until
// qualification evidence exists.
func SkyPilotProviderProfile(cloud, adapter string) ProviderProfile {
	profile := ProviderProfile{
		Adapter: adapter, Cloud: cloud, ContractVersion: ProviderContractV1, AdapterVersion: "builtin-v1", Modes: []ComputeMode{ElasticMode},
		Capabilities: []Capability{
			{Name: "adoption", State: CapabilitySupported, Evidence: "go:test/internal/provision#TestProviderContractSkyPilotLifecycle"},
			{Name: "capacity_preflight", State: CapabilityUnknown, Detail: "provider-specific read-only stock and quota signals must be registered separately"},
			{Name: "idempotent_delete", State: CapabilitySupported, Evidence: "go:test/internal/provision#TestProviderContractSkyPilotLifecycle"},
			{Name: "orphan_inventory", State: CapabilitySupported, Evidence: "go:test/internal/provision#TestInventoryFiltersOwnedResources"},
			{Name: CapabilityEngineEnvironment, State: CapabilityUnsupported, Detail: "SkyPilot launches run the CUDA platform only, where no engine environment variable is reviewed; a revision that sets one is refused before launch"},
		},
		Qualification: []Qualification{
			{State: QualificationLocal, Environment: "hermetic-provider-contract", Evidence: "go:test/internal/provision#TestProviderContractSkyPilotLifecycle"},
			{State: QualificationDeferred, Environment: "real-" + cloud + "-elastic", Reason: "real-provider qualification remains bound to an exact runtime, model, GPU, region, and workload tuple"},
		},
	}
	if cloud == "runpod" {
		profile.Capabilities[1] = Capability{Name: "capacity_preflight", State: CapabilitySupported, Detail: "advisory provider stock; not a reservation", Evidence: "go:test/internal/provision#TestRunPodAvailabilityUsesExactReviewedGPUIdentity"}
	}
	return profile
}

// BaseCatalog is the smallest compiled integration inventory. It describes
// the core runtime and adoption boundaries used by focused contract tests.
// Public support remains owned by support.Matrix.
func BaseCatalog() (*Registry, error) {
	registry := NewRegistry()
	profiles := []ProviderProfile{
		SkyPilotProviderProfile("runpod", "skypilot"),
		{
			Adapter: "runpod-serverless", Cloud: "runpod", ContractVersion: ProviderContractV1, AdapterVersion: "builtin-v1", Modes: []ComputeMode{ServerlessMode},
			Capabilities: []Capability{
				{Name: "adoption", State: CapabilitySupported, Evidence: "go:test/internal/provision#TestProviderContractRunPodServerlessLifecycleAndLostResponseAdoption"},
				{Name: "provider_native_scale_to_zero", State: CapabilitySupported, Evidence: "go:test/internal/workflows#TestServerlessConvergeRegistersScaleToZeroEndpointWithoutWarmingWorker"},
				{Name: "stream_cancellation", State: CapabilitySupported, Evidence: "go:test/internal/gateway#TestClientCancellationPropagatesToRuntime"},
				{Name: "warm_workers", State: CapabilitySupported, Evidence: "go:test/internal/gateway#TestServerlessNonzeroWorkerEvidenceClassifiesWarmRequest"},
				{Name: CapabilityEngineEnvironment, State: CapabilityUnsupported, Detail: "the serverless worker image is CUDA only and takes no engine environment from a revision; a revision that sets one is refused before the endpoint is created"},
			},
			Qualification: []Qualification{
				{State: QualificationLocal, Environment: "hermetic-provider-contract", Evidence: "go:test/internal/provision#TestProviderContractRunPodServerlessLifecycleAndLostResponseAdoption"},
				{State: QualificationDeferred, Environment: "real-runpod-serverless", Reason: "real-provider qualification has not been completed"},
			},
		},
		{
			Adapter: "openai-compatible-external", Cloud: "external", ContractVersion: ProviderContractV1, AdapterVersion: "boundary-v1", Modes: []ComputeMode{ExternalMode},
			Capabilities: []Capability{
				{Name: "hard_budget", State: CapabilitySupported, Evidence: "go:test/internal/store#TestManagedExternalBindingIsImmutableTenantSafeAndHardBudgeted"},
				{Name: "provisioning", State: CapabilityUnsupported, Detail: "external targets are registered, not provisioned"},
				{Name: "reference_credentials", State: CapabilitySupported, Evidence: "go:test/internal/controlapi#TestManagedExternalEndpointBindingRequiresConsentReferenceAndHardBudget"},
				{Name: "stable_endpoint_binding", State: CapabilitySupported, Evidence: "go:test/internal/reconcile#TestManagedExternalBindingCompilesThroughCredentialAndBudgetCoordinator"},
				{Name: "streaming", State: CapabilityUnknown, Detail: "must be qualified per target"},
			},
			Qualification: []Qualification{
				{State: QualificationLocal, Environment: "hermetic-openai-compatible", Evidence: "go:test/internal/external#TestCoordinatorResolvesManagedExternalBindingWithoutPersistingCredential"},
				{State: QualificationDeferred, Environment: "real-openai-compatible", Reason: "target-specific streaming and provider behavior require operator qualification"},
			},
		},
	}
	for _, profile := range profiles {
		if err := registry.RegisterProvider(profile); err != nil {
			return nil, err
		}
	}
	if err := registry.RegisterRuntime(RuntimeProfile{
		Runtime: support.DefaultRuntime, ContractVersion: RuntimeContractV1, AdapterVersion: "builtin-v1", EngineVersion: support.DefaultRuntimeVersion, Protocol: "openai",
		DefaultWorkload: support.VLLMWorkload(), Images: runtimeImages(support.DefaultRuntime),
		Capabilities: []Capability{
			{Name: "buffered_chat", State: CapabilitySupported, Evidence: "go:test/internal/gateway#TestCompletionRewritesAlias"},
			{Name: "completions", State: CapabilitySupported, Evidence: "go:test/internal/gateway#TestQualifiedProtocolSurfacesPreservePayloads"},
			{Name: "embeddings", State: CapabilitySupported, Detail: "requires an embedding-capable model", Evidence: "go:test/internal/gateway#TestQualifiedProtocolSurfacesPreservePayloads"},
			{Name: "responses", State: CapabilityUnknown, Detail: "the upgraded vLLM profile exposes this surface, but it remains unclaimed until protocol and real-GPU qualification pass"},
			{Name: "chat_batch", State: CapabilityUnknown, Detail: "the upgraded vLLM profile exposes this surface, but it remains unclaimed until protocol and real-GPU qualification pass"},
			{Name: "cancellation", State: CapabilitySupported, Evidence: "go:test/internal/gateway#TestClientCancellationPropagatesToRuntime"},
			{Name: "graceful_drain", State: CapabilitySupported, Evidence: "go:test/internal/reconcile#TestRouterRetirementWaitsForPinnedRequest"},
			{Name: "readiness", State: CapabilitySupported, Evidence: "go:test/internal/conformance#TestRuntimeReadinessConformance"},
			{Name: "streaming_chat", State: CapabilitySupported, Evidence: "go:test/internal/gateway#TestActiveStreamKeepsSelectedRouterAcrossGenerationPublish"},
			{Name: "structured_output", State: CapabilitySupported, Evidence: "go:test/internal/gateway#TestCompletionPreservesOpenAIParametersAndStructuredTools"},
			{Name: "telemetry", State: CapabilitySupported, Evidence: "go:test/internal/gateway#TestTelemetryExportsPrometheusHistogram"},
			{Name: "tool_calling", State: CapabilitySupported, Evidence: "go:test/internal/gateway#TestCompletionPreservesOpenAIParametersAndStructuredTools"},
		},
		Qualification: []Qualification{
			{State: QualificationLocal, Environment: "docker-fake-vllm", Evidence: "make:dev-check-full"},
			{State: QualificationDeferred, Environment: "real-vllm-gpu", Reason: "real GPU evidence remains bound to exact model, accelerator, provider, and workload tuples"},
			{State: QualificationDeferred, Environment: "real-vllm-rocm-gpu", Reason: "neither pinned vLLM ROCm image (0.34.0, nor the legacy 0.22.1) has served a model on an AMD Instinct GPU through InferCrane yet; MI300X, MI325X, MI350X, and MI355X evidence remains bound to exact model, accelerator, provider, and workload tuples"},
		},
	}); err != nil {
		return nil, err
	}
	return registry, nil
}

// providerCatalog adds governed external capacity and the AWS EC2 BYOC adapter.
// Real-provider qualification remains explicit evidence, never an implication
// of registration.
func providerCatalog() (*Registry, error) {
	registry, err := BaseCatalog()
	if err != nil {
		return nil, err
	}
	profiles := []ProviderProfile{
		{
			Adapter: "runpod-pods", Cloud: "runpod", ContractVersion: ProviderContractV1, AdapterVersion: "native-rest-v1", Modes: []ComputeMode{ElasticMode},
			Capabilities: []Capability{
				{Name: "adoption", State: CapabilitySupported, Evidence: "go:test/internal/provision#TestRunPodPodsLifecycleIsReplaySafeAndPreservesImmutableWorkload"},
				{Name: "idempotent_delete", State: CapabilitySupported, Evidence: "go:test/internal/provision#TestRunPodPodsLifecycleIsReplaySafeAndPreservesImmutableWorkload"},
				{Name: "immutable_workload", State: CapabilitySupported, Evidence: "go:test/internal/provision#TestRunPodPodsLifecycleIsReplaySafeAndPreservesImmutableWorkload"},
				{Name: "native_http_endpoint", State: CapabilitySupported, Evidence: "go:test/internal/provision#TestRunPodPodsLifecycleIsReplaySafeAndPreservesImmutableWorkload"},
				{Name: CapabilityEngineEnvironment, State: CapabilitySupported, Detail: "reviewed engine variables are set in the Pod env and checked on adoption", Evidence: "go:test/internal/provision#TestProviderAdaptersPassOrRefuseEngineEnvironment"},
			},
			Qualification: []Qualification{
				{State: QualificationLocal, Environment: "hermetic-runpod-rest", Evidence: "go:test/internal/provision#TestRunPodPodsLifecycleIsReplaySafeAndPreservesImmutableWorkload"},
				{State: QualificationDeferred, Environment: "real-runpod-native-pods", Reason: "real-provider qualification remains exact runtime, model, GPU, region, and workload evidence"},
			},
		},
		{
			Adapter: "openrouter", Cloud: "external", ContractVersion: ProviderContractV1, AdapterVersion: "builtin-v1", Modes: []ComputeMode{ExternalMode},
			Capabilities: []Capability{
				{Name: "explicit_health_fallback", State: CapabilitySupported, Evidence: "go:test/internal/reconcile#TestExternalFallbackPublishesOnlyWhenNoPrimaryTargetIsHealthy"},
				{Name: "hard_budget", State: CapabilitySupported, Evidence: "go:test/internal/external#TestBudgetPoolNeverAuthorizesBeyondLease"},
				{Name: "privacy_acknowledgement", State: CapabilitySupported, Evidence: "go:test/internal/controlapi#TestExternalPolicyRequiresPrivacyAndHardBudgets"},
				{Name: "reference_credentials", State: CapabilitySupported, Evidence: "go:test/internal/controlapi#TestManagedExternalEndpointBindingRequiresConsentReferenceAndHardBudget"},
				{Name: "stable_endpoint_binding", State: CapabilitySupported, Evidence: "go:test/internal/reconcile#TestManagedExternalBindingCompilesThroughCredentialAndBudgetCoordinator"},
				{Name: "streaming_without_replay", State: CapabilitySupported, Evidence: "go:test/internal/gateway#TestExternalFallbackConsumesHardBudgetBeforeTransmissionAndNeverReplaysStream"},
				{Name: "provisioning", State: CapabilityUnsupported, Detail: "OpenRouter is a governed external target, not provisioned capacity"},
			},
			Qualification: []Qualification{
				{State: QualificationLocal, Environment: "hermetic-external-target", Evidence: "go:test/internal/external#TestCoordinatorSelectsOnlyHealthyExplicitBudgetedFallback"},
				{State: QualificationDeferred, Environment: "real-openrouter", Reason: "real-provider qualification has not been completed"},
			},
		},
		governedExternalAPIProfile("modal", "Modal web endpoint", "operator supplies an OpenAI-compatible Modal web endpoint; InferCrane does not provision Modal functions"),
		governedExternalAPIProfile("runpod-serverless-api", "RunPod Serverless API", "operator supplies an OpenAI-compatible RunPod Serverless endpoint; native asynchronous worker payloads are outside this binding"),
		governedExternalAPIProfile("fly-io", "Fly.io service", "operator supplies an OpenAI-compatible service hosted on Fly.io; this adapter does not claim GPU provisioning"),
		{
			Adapter: "aws-ec2", Cloud: "aws", ContractVersion: ProviderContractV1, AdapterVersion: "builtin-v1", Modes: []ComputeMode{ElasticMode},
			Capabilities: []Capability{
				{Name: "adoption", State: CapabilitySupported, Evidence: "go:test/internal/conformance#TestAWSEC2LostCreateResponseConformance"},
				{Name: "idempotent_delete", State: CapabilitySupported, Evidence: "go:test/internal/conformance#TestAWSEC2ProviderContractConformance"},
				{Name: "iam_role_assumption", State: CapabilitySupported, Evidence: "go:test/internal/provision#TestAWSEC2RedactsRoleFailureOutput"},
				{Name: "immutable_workload", State: CapabilitySupported, Evidence: "go:test/internal/provision#TestAWSEC2RejectsMutableImageBeforeAWSCall"},
				{Name: "private_network", State: CapabilitySupported, Evidence: "go:test/internal/provision#TestAWSEC2LifecycleIsIdempotentPrivateAndTagged"},
				{Name: "orphan_inventory", State: CapabilitySupported, Evidence: "go:test/internal/conformance#TestAWSEC2ProviderContractConformance"},
				{Name: CapabilityEngineEnvironment, State: CapabilitySupported, Detail: "reviewed engine variables are passed to the runtime container in user data", Evidence: "go:test/internal/provision#TestProviderAdaptersPassOrRefuseEngineEnvironment"},
			},
			Qualification: []Qualification{
				{State: QualificationLocal, Environment: "hermetic-aws-cli", Evidence: "go:test/internal/conformance#TestAWSEC2ProviderContractConformance"},
				{State: QualificationDeferred, Environment: "real-aws-ec2", Reason: "real AWS evidence remains bound to exact region, instance, runtime, model, and workload tuples"},
			},
		},
	}
	for _, profile := range profiles {
		if err := registry.RegisterProvider(profile); err != nil {
			return nil, err
		}
	}
	return registry, nil
}

func governedExternalAPIProfile(adapter, environment, provisioningDetail string) ProviderProfile {
	return ProviderProfile{
		Adapter: adapter, Cloud: "external", ContractVersion: ProviderContractV1, AdapterVersion: "boundary-v1", Modes: []ComputeMode{ExternalMode},
		Capabilities: []Capability{
			{Name: "hard_budget", State: CapabilitySupported, Evidence: "go:test/internal/external#TestBudgetPoolNeverAuthorizesBeyondLease"},
			{Name: "prepaid_reservation", State: CapabilitySupported, Evidence: "go:test/internal/gateway#TestManagedModelAPIInsufficientPrepaidBalanceNeverReachesSupplier"},
			{Name: "reference_credentials", State: CapabilitySupported, Evidence: "go:test/internal/controlapi#TestManagedExternalEndpointBindingRequiresConsentReferenceAndHardBudget"},
			{Name: "stable_endpoint_binding", State: CapabilitySupported, Evidence: "go:test/internal/reconcile#TestManagedExternalBindingCompilesThroughCredentialAndBudgetCoordinator"},
			{Name: "streaming_without_replay", State: CapabilitySupported, Evidence: "go:test/internal/gateway#TestExternalFallbackConsumesHardBudgetBeforeTransmissionAndNeverReplaysStream"},
			{Name: "provisioning", State: CapabilityUnsupported, Detail: provisioningDetail},
		},
		Qualification: []Qualification{
			{State: QualificationLocal, Environment: "hermetic-openai-compatible", Evidence: "go:test/internal/external#TestCoordinatorResolvesManagedExternalBindingWithoutPersistingCredential"},
			{State: QualificationDeferred, Environment: "real-" + adapter, Reason: environment + " behavior remains target-specific and has not been real-provider qualified"},
		},
	}
}

// PortableCatalog adds portable OCI and SGLang profiles without changing the
// V1 contract. Real GPU qualification remains explicitly evidence-gated.
func PortableCatalog() (*Registry, error) {
	registry, err := providerCatalog()
	if err != nil {
		return nil, err
	}
	common := []Capability{
		{Name: "autoscaling_signals", State: CapabilityUnsupported, Detail: "portable runtimes require fixed replica bounds until normalized runtime metrics are qualified"},
		{Name: "buffered_chat", State: CapabilitySupported, Evidence: "go:test/internal/gateway#TestCompletionRewritesAlias"},
		{Name: "cancellation", State: CapabilitySupported, Evidence: "go:test/internal/gateway#TestClientCancellationPropagatesToRuntime"},
		{Name: "graceful_drain", State: CapabilitySupported, Evidence: "go:test/internal/reconcile#TestRouterRetirementWaitsForPinnedRequest"},
		{Name: "immutable_oci_image", State: CapabilitySupported, Evidence: "go:test/internal/runtimecontract#TestWorkloadValidation"},
		{Name: "readiness", State: CapabilitySupported, Evidence: "go:test/internal/conformance#TestPortableRuntimeConformance"},
		{Name: "streaming_chat", State: CapabilitySupported, Evidence: "go:test/internal/gateway#TestActiveStreamKeepsSelectedRouterAcrossGenerationPublish"},
		{Name: "telemetry", State: CapabilitySupported, Evidence: "go:test/internal/conformance#TestPortableRuntimeConformance"},
	}
	sglang := RuntimeProfile{
		Runtime: "sglang", ContractVersion: RuntimeContractV1, AdapterVersion: "builtin-v1", EngineVersion: support.SGLangRuntimeVersion, Protocol: "openai", Capabilities: common,
		DefaultWorkload: support.SGLangWorkload(), Images: runtimeImages("sglang"),
		Qualification: []Qualification{{State: QualificationSimulated, Environment: "hermetic-runtime-contract", Evidence: "go:test/internal/conformance#TestPortableRuntimeConformance"}, {State: QualificationDeferred, Environment: "real-sglang-rocm-gpu", Reason: "no pinned SGLang ROCm image (0.5.23, nor the legacy 0.5.12; mi30x for gfx942, mi35x for gfx950) has served a model on an AMD Instinct GPU through InferCrane yet"}, {State: QualificationDeferred, Environment: "real-sglang-gpu", Reason: "the legacy 0.5.12 image passed recorded AWS lifecycle checks (Qwen3-8B on one L40S with five-request AIPerf samples, docs/testing/aws-real-evidence.md); those runs are not retained catalog evidence or performance qualification, the current 0.5.23 image has not run through InferCrane, and every other model, accelerator, provider, and workload tuple is unqualified"}},
	}
	custom := RuntimeProfile{Runtime: "custom-oci", ContractVersion: RuntimeContractV1, AdapterVersion: "declarative-v1", Protocol: "openai", Capabilities: common, Qualification: []Qualification{{State: QualificationSimulated, Environment: "hermetic-runtime-contract", Evidence: "go:test/internal/conformance#TestPortableRuntimeConformance"}, {State: QualificationDeferred, Environment: "real-custom-oci-gpu", Reason: "real GPU evidence remains bound to exact image, model, accelerator, provider, and workload tuples"}}}
	for _, profile := range []RuntimeProfile{sglang, custom} {
		if err = registry.RegisterRuntime(profile); err != nil {
			return nil, err
		}
	}
	if err = registry.SetCompatibility(
		RuntimeCompatibility{Runtime: "vllm", Adapter: "skypilot", Cloud: "runpod", Mode: ElasticMode, State: QualificationLocal, Evidence: "make:dev-check-full"},
		RuntimeCompatibility{Runtime: "vllm", Adapter: "runpod-pods", Cloud: "runpod", Mode: ElasticMode, State: QualificationLocal, Evidence: "go:test/internal/provision#TestRunPodPodsLifecycleIsReplaySafeAndPreservesImmutableWorkload"},
		RuntimeCompatibility{Runtime: "sglang", Adapter: "runpod-pods", Cloud: "runpod", Mode: ElasticMode, State: QualificationLocal, Evidence: "go:test/internal/provision#TestRunPodPodsLifecycleIsReplaySafeAndPreservesImmutableWorkload"},
		RuntimeCompatibility{Runtime: "custom-oci", Adapter: "runpod-pods", Cloud: "runpod", Mode: ElasticMode, State: QualificationLocal, Evidence: "go:test/internal/provision#TestRunPodPodsLifecycleIsReplaySafeAndPreservesImmutableWorkload"},
		RuntimeCompatibility{Runtime: "vllm", Adapter: "runpod-serverless", Cloud: "runpod", Mode: ServerlessMode, State: QualificationLocal, Evidence: "go:test/internal/workflows#TestServerlessConvergeRegistersScaleToZeroEndpointWithoutWarmingWorker"},
		RuntimeCompatibility{Runtime: "vllm", Adapter: "aws-ec2", Cloud: "aws", Mode: ElasticMode, State: QualificationLocal, Evidence: "go:test/internal/conformance#TestAWSEC2ProviderContractConformance"},
		RuntimeCompatibility{Runtime: "sglang", Adapter: "aws-ec2", Cloud: "aws", Mode: ElasticMode, State: QualificationSimulated, Evidence: "go:test/internal/conformance#TestPortableRuntimeConformance"},
		RuntimeCompatibility{Runtime: "custom-oci", Adapter: "aws-ec2", Cloud: "aws", Mode: ElasticMode, State: QualificationSimulated, Evidence: "go:test/internal/conformance#TestPortableRuntimeConformance"},
	); err != nil {
		return nil, err
	}
	return registry, nil
}

// KubernetesCatalog adds the namespaced Kubernetes provider boundary. Kind
// proves Kubernetes API lifecycle semantics; real GPU/runtime compatibility
// remains evidence-gated.
func KubernetesCatalog() (*Registry, error) {
	registry, err := PortableCatalog()
	if err != nil {
		return nil, err
	}
	if err = registry.RegisterProvider(ProviderProfile{
		Adapter: "kubernetes", Cloud: "kubernetes", ContractVersion: ProviderContractV1, AdapterVersion: "builtin-v1", Modes: []ComputeMode{ElasticMode},
		Capabilities: []Capability{
			{Name: "adoption", State: CapabilitySupported, Evidence: "go:test/internal/conformance#TestKubernetesLostCreateResponseConformance"},
			{Name: "idempotent_delete", State: CapabilitySupported, Evidence: "go:test/internal/conformance#TestKubernetesProviderContractConformance"},
			{Name: "immutable_workload", State: CapabilitySupported, Evidence: "go:test/internal/provision#TestKubernetesConfigurationAndManifestFailClosed"},
			{Name: "kserve_standard", State: CapabilitySupported, Detail: "conditional on the serving.kserve.io InferenceService CRD; KServe owns generated children", Evidence: "go:test/internal/provision#TestKubernetesKServeModeRequiresCRDAndUsesOneOwner"},
			{Name: "gateway_api_exposure", State: CapabilitySupported, Detail: "optional HTTPRoute exposes the InferCrane gateway and never routes revisions", Evidence: "script:scripts/test-kubernetes-manifests.sh"},
			{Name: "namespaced_rbac", State: CapabilitySupported, Evidence: "script:scripts/test-kubernetes-manifests.sh"},
			{Name: "orphan_inventory", State: CapabilitySupported, Evidence: "go:test/internal/provision#TestKubernetesProviderAdoptsLostResponseAndRepairsPartialOwnerSet"},
			{Name: "server_side_apply", State: CapabilitySupported, Evidence: "script:scripts/test-kubernetes-kind.sh"},
			{Name: CapabilityEngineEnvironment, State: CapabilitySupported, Detail: "reviewed engine variables are set in the runtime container env and covered by the intent hash", Evidence: "go:test/internal/provision#TestProviderAdaptersPassOrRefuseEngineEnvironment"},
			{Name: "advanced_disaggregated_runtime", State: CapabilityUnsupported, Detail: "KServe LLMInferenceService, llm-d, and Dynamo own routing or scheduling and require a future explicit routing contract"},
		},
		Qualification: []Qualification{
			{State: QualificationLocal, Environment: "kind-and-hermetic-kubectl", Evidence: "script:scripts/test-kubernetes-kind.sh"},
			{State: QualificationDeferred, Environment: "real-kubernetes-gpu", Reason: "real GPU Kubernetes and KServe qualification has not been completed"},
		},
	}); err != nil {
		return nil, err
	}
	compatibility := append(registry.Snapshot().Compatibility,
		RuntimeCompatibility{Runtime: "vllm", Adapter: "kubernetes", Cloud: "kubernetes", Mode: ElasticMode, State: QualificationSimulated, Evidence: "go:test/internal/conformance#TestKubernetesProviderContractConformance"},
		// The customer install, end to end, on one Amazon EKS 1.36 node with an
		// NVIDIA A10G in us-east-1 on 27 Nov 2026: vLLM 0.34.0 at its pinned
		// image, the control plane in the cluster. Only this tuple; every other
		// GPU and version keeps the entry above.
		RuntimeCompatibility{Runtime: "vllm", Adapter: "kubernetes", Cloud: "kubernetes", Mode: ElasticMode, State: QualificationReal,
			Accelerators: []string{"NVIDIA-A10G"}, RuntimeVersion: "0.34.0", Image: "vllm/vllm-openai@sha256:20fdb089454afbb324efa4110a2c025ff7b27cc1a086e07aa580b18df8ad1ce1",
			Evidence: "docs:docs/testing/evidence/eks-customer-install-a10g-2026-11-27.json"},
		RuntimeCompatibility{Runtime: "sglang", Adapter: "kubernetes", Cloud: "kubernetes", Mode: ElasticMode, State: QualificationSimulated, Evidence: "go:test/internal/conformance#TestPortableRuntimeConformance"},
		RuntimeCompatibility{Runtime: "custom-oci", Adapter: "kubernetes", Cloud: "kubernetes", Mode: ElasticMode, State: QualificationSimulated, Evidence: "go:test/internal/conformance#TestPortableRuntimeConformance"},
	)
	if err = registry.SetCompatibility(compatibility...); err != nil {
		return nil, err
	}
	return registry, nil
}

// V1Catalog is the current public integration inventory. Registration is not
// qualification: mutation profiles become local-qualified only after an
// executable adapter passes Provider Contract V1, while real environments
// remain explicit evidence boundaries.
func V1Catalog() (*Registry, error) {
	registry, err := KubernetesCatalog()
	if err != nil {
		return nil, err
	}
	// External gateways remain separately operated dependencies. These profiles
	// describe only the protocol surfaces InferCrane is qualified to preserve;
	// they do not transfer gateway lifecycle or licensing into the control plane.
	externalCapabilities := []Capability{
		{Name: "buffered_chat", State: CapabilitySupported, Evidence: "go:test/internal/gateway#TestQualifiedProtocolSurfacesPreservePayloads"},
		{Name: "responses", State: CapabilitySupported, Evidence: "go:test/internal/gateway#TestQualifiedProtocolSurfacesPreservePayloads"},
		{Name: "embeddings", State: CapabilitySupported, Evidence: "go:test/internal/gateway#TestQualifiedProtocolSurfacesPreservePayloads"},
		{Name: "completions", State: CapabilitySupported, Evidence: "go:test/internal/gateway#TestQualifiedProtocolSurfacesPreservePayloads"},
		{Name: "streaming_chat", State: CapabilitySupported, Evidence: "go:test/internal/gateway#TestActiveStreamKeepsSelectedRouterAcrossGenerationPublish"},
		{Name: "cancellation", State: CapabilitySupported, Evidence: "go:test/internal/gateway#TestClientCancellationPropagatesToRuntime"},
	}
	for _, runtimeName := range []string{"openai-compatible", "litellm"} {
		if err = registry.RegisterRuntime(RuntimeProfile{Runtime: runtimeName, ContractVersion: RuntimeContractV1, AdapterVersion: "external-v1", Protocol: "openai", Capabilities: externalCapabilities, Qualification: []Qualification{{State: QualificationLocal, Environment: "hermetic-openai-compatible", Evidence: "go:test/internal/controlapi#TestDiscoverEndpointSelectsSingleModelAndConservativelyClassifiesRuntime"}, {State: QualificationDeferred, Environment: "real-" + runtimeName, Reason: "operator-managed gateway requires target-specific qualification"}}}); err != nil {
			return nil, err
		}
	}
	for _, profile := range []CompositionProfile{
		{
			Adapter: "litellm", Kind: "gateway", ContractVersion: CompositionV1,
			Ownership: "LiteLLM owns provider protocol translation and credentials; InferCrane owns stable endpoint identity, policy, evidence, and release semantics.",
			Capabilities: []Capability{
				{Name: "connect_existing", State: CapabilitySupported, Evidence: "go:test/internal/controlapi#TestDiscoverEndpointNamesLiteLLMOnlyFromEvidence"},
				{Name: "provider_translation", State: CapabilitySupported, Detail: "executed by the separately operated LiteLLM deployment", Evidence: "go:test/internal/gateway#TestQualifiedProtocolSurfacesPreservePayloads"},
				{Name: "gateway_lifecycle", State: CapabilityUnsupported, Detail: "InferCrane does not install, fork, or upgrade LiteLLM"},
			},
			Qualification: []Qualification{{State: QualificationLocal, Environment: "hermetic-openai-compatible", Evidence: "go:test/internal/controlapi#TestDiscoverEndpointNamesLiteLLMOnlyFromEvidence"}, {State: QualificationDeferred, Environment: "real-litellm", Reason: "operator-managed gateway requires target-specific protocol qualification"}},
		},
		{
			Adapter: "external-sandbox", Kind: "sandbox", ContractVersion: CompositionV1,
			Ownership: "The sandbox provider owns isolation, commands, files, snapshots, and network policy; InferCrane owns only the external reference and expiring endpoint-scoped inference credential.",
			Capabilities: []Capability{
				{Name: "external_reference", State: CapabilitySupported, Evidence: "go:test/internal/store#TestSandboxReferenceIssuesEndpointRestrictedExpiringCredential"},
				{Name: "endpoint_scoped_credential", State: CapabilitySupported, Evidence: "go:test/internal/gateway#TestEndpointRestrictedInferenceCredentialCannotEnumerateOrInvokeOtherAlias"},
				{Name: "sandbox_execution", State: CapabilityUnsupported, Detail: "execution remains in E2B, Modal, Kubernetes, or another user-managed sandbox"},
			},
			Qualification: []Qualification{{State: QualificationLocal, Environment: "postgres-and-hermetic-gateway", Evidence: "go:test/internal/store#TestSandboxReferenceIssuesEndpointRestrictedExpiringCredential"}, {State: QualificationDeferred, Environment: "real-sandbox-provider", Reason: "provider secret injection and network policy remain provider-specific"}},
		},
		{
			Adapter: "signed-artifact-handoff", Kind: "training", ContractVersion: CompositionV1,
			Ownership: "The external platform owns training data, execution, checkpoints, and scheduling; InferCrane verifies immutable provenance and connects the artifact to release qualification.",
			Capabilities: []Capability{
				{Name: "signed_lineage", State: CapabilitySupported, Evidence: "go:test/internal/trainingartifact#TestSignedHandoffRoundTripAndTamperRejection"},
				{Name: "immutable_revision_binding", State: CapabilitySupported, Evidence: "go:test/internal/store#TestTrainingHandoffIsRevisionBoundImmutableAndTenantSafe"},
				{Name: "training_execution", State: CapabilityUnsupported, Detail: "training remains in MLflow-connected pipelines, SkyPilot, Kubeflow, or another external system"},
			},
			Qualification: []Qualification{{State: QualificationLocal, Environment: "signed-fixture-and-postgres", Evidence: "go:test/internal/store#TestTrainingHandoffIsRevisionBoundImmutableAndTenantSafe"}, {State: QualificationDeferred, Environment: "real-training-platform", Reason: "registry identity and checkpoint availability require system-specific qualification"}},
		},
		{
			Adapter: "llm-compressor", Kind: CompositionArtifactBuilder, ContractVersion: CompositionV1,
			Ownership: "LLM Compressor owns quantization execution; InferCrane owns the immutable build plan, digest attestation, semantic quality evidence, candidate binding, and release decision.",
			Capabilities: []Capability{
				{Name: "quantized_checkpoint_provenance", State: CapabilitySupported, Evidence: "go:test/internal/store#TestOptimizedArtifactRequiresExactBuilderCandidateRevisionAndQualityEvidence"},
				{Name: "builder_execution", State: CapabilityUnsupported, Detail: "the control plane never imports or executes the Python builder in-process"},
			},
			Qualification: []Qualification{{State: QualificationLocal, Environment: "immutable-plan-and-attestation", Evidence: "go:test/internal/store#TestOptimizedArtifactRequiresExactBuilderCandidateRevisionAndQualityEvidence"}, {State: QualificationDeferred, Environment: "real-llm-compressor-gpu", Reason: "model-specific quantization, kernel compatibility, and semantic quality require a real builder and target GPU"}},
		},
		{
			Adapter: "modelopt", Kind: CompositionArtifactBuilder, ContractVersion: CompositionV1,
			Ownership: "NVIDIA ModelOpt owns quantization and export execution; InferCrane owns the immutable plan, artifact provenance, quality gate, and rollout evidence.",
			Capabilities: []Capability{
				{Name: "quantized_checkpoint_provenance", State: CapabilitySupported, Evidence: "go:test/internal/store#TestOptimizedArtifactRequiresExactBuilderCandidateRevisionAndQualityEvidence"},
				{Name: "builder_execution", State: CapabilityUnsupported, Detail: "execution stays in an isolated, digest-pinned external builder"},
			},
			Qualification: []Qualification{{State: QualificationLocal, Environment: "immutable-plan-and-attestation", Evidence: "go:test/internal/store#TestOptimizedArtifactRequiresExactBuilderCandidateRevisionAndQualityEvidence"}, {State: QualificationDeferred, Environment: "real-modelopt-gpu", Reason: "hardware-specific formats and exported runtime compatibility require real GPU qualification"}},
		},
		{
			Adapter: "vllm-speculators", Kind: CompositionArtifactBuilder, ContractVersion: CompositionV1,
			Ownership: "vLLM Speculators owns draft-model training and conversion; InferCrane owns verifier compatibility, immutable artifact lineage, performance and semantic qualification, and rollout.",
			Capabilities: []Capability{
				{Name: "speculator_checkpoint_provenance", State: CapabilitySupported, Evidence: "go:test/internal/store#TestOptimizedArtifactRequiresExactBuilderCandidateRevisionAndQualityEvidence"},
				{Name: "speculator_training", State: CapabilityUnsupported, Detail: "training remains an external GPU job and is never run in the control-plane process"},
			},
			Qualification: []Qualification{{State: QualificationLocal, Environment: "immutable-plan-and-attestation", Evidence: "go:test/internal/store#TestOptimizedArtifactRequiresExactBuilderCandidateRevisionAndQualityEvidence"}, {State: QualificationDeferred, Environment: "real-vllm-speculator-gpu", Reason: "verifier pairing, acceptance rate, latency, and output equivalence require model-specific GPU evidence"}},
		},
		{
			Adapter: "tensorrt-llm", Kind: CompositionArtifactBuilder, ContractVersion: CompositionV1,
			Ownership: "TensorRT-LLM owns engine build and GPU execution; InferCrane owns exact hardware constraints, immutable engine provenance, qualification, and release policy.",
			Capabilities: []Capability{
				{Name: "engine_artifact_provenance", State: CapabilitySupported, Evidence: "go:test/internal/store#TestOptimizedArtifactRequiresExactBuilderCandidateRevisionAndQualityEvidence"},
				{Name: "runtime_execution", State: CapabilityUnsupported, Detail: "no TensorRT-LLM runtime adapter is locally or GPU qualified yet"},
			},
			Qualification: []Qualification{{State: QualificationLocal, Environment: "immutable-plan-and-attestation", Evidence: "go:test/internal/store#TestOptimizedArtifactRequiresExactBuilderCandidateRevisionAndQualityEvidence"}, {State: QualificationDeferred, Environment: "real-tensorrt-llm-gpu", Reason: "current TensorRT-LLM releases removed the engine backend and load checkpoints through PyTorch; engine provenance covers only engines built by an earlier pinned release, and build and execution remain model, GPU architecture, CUDA, and TensorRT version specific"}},
		},
		{
			Adapter: "lmcache", Kind: CompositionCache, ContractVersion: CompositionV1,
			Ownership: "LMCache owns KV storage, eviction, and transfer; the serving backend owns cache-aware request execution; InferCrane owns the selected immutable topology and qualification evidence.",
			Capabilities: []Capability{
				{Name: "configuration_registration", State: CapabilitySupported, Evidence: "go:test/internal/optimizationcapability#TestV1CompilesOnlyQualifiedExactTuples"},
				{Name: "exact_tuple_compilation", State: CapabilitySupported, Evidence: "go:test/internal/optimizationcapability#TestLMCacheCompilesOnlyItsExactTuple"},
				{Name: "executable_lifecycle", State: CapabilityUnknown, Detail: "compiled for one tuple only (vLLM 0.34.0 with the LMCache 0.5.7.post1 its pinned image ships, Qwen/Qwen3-8B, BF16, one L4), where the engine starts LMCache's cache server itself; no GPU run has started it, so start, hit rate, memory pressure, and fallback are unknown; every other combination fails closed"},
			},
			Qualification: []Qualification{{State: QualificationRegistered, Environment: "serving-contract"}, {State: QualificationLocal, Environment: "exact-tuple-compile", Evidence: "go:test/internal/optimizationcapability#TestLMCacheCompilesOnlyItsExactTuple"}, {State: QualificationDeferred, Environment: "real-lmcache-gpu", Reason: "the compiled L4 tuple awaits an approved GPU run; cache-server start, hit rate, memory pressure, and failure behavior need real runtime evidence"}},
		},
		{
			Adapter: "dynamo-nixl", Kind: CompositionOrchestrator, ContractVersion: CompositionV1,
			Ownership: "Dynamo owns prefill/decode components and NIXL transport; InferCrane records immutable topology intent and translates arguments but refuses execution until the full transport lifecycle is qualified.",
			Capabilities: []Capability{
				{Name: "argument_translation", State: CapabilitySupported, Evidence: "go:test/internal/servingcontract#TestDeferredNIXLTranslationIsRuntimeSpecificAndCannotCompile"},
				{Name: "executable_lifecycle", State: CapabilityUnsupported, Detail: "compile fails closed; no NIXL support claim is made"},
			},
			Qualification: []Qualification{{State: QualificationRegistered, Environment: "serving-contract"}, {State: QualificationDeferred, Environment: "real-dynamo-nixl-gpu-kubernetes", Reason: "NIXL versions, GPU transport, routing, recovery, and drain behavior require a real version-pinned cluster"}},
		},
		{
			Adapter: "llm-d", Kind: CompositionOrchestrator, ContractVersion: CompositionV1,
			Ownership: "llm-d owns Kubernetes scheduling and data-plane routing for its deployment; InferCrane may own only the outer immutable serving plan, evidence, and release decision.",
			Capabilities: []Capability{
				{Name: "outer_plan_registration", State: CapabilitySupported, Evidence: "go:test/internal/servingcontract#TestDynamoTopologyRejectsConflictingOwnershipAndCacheCombinations"},
				{Name: "mutation_ownership", State: CapabilityUnsupported, Detail: "no shared scaling or routing mutation owner is permitted"},
			},
			Qualification: []Qualification{{State: QualificationRegistered, Environment: "ownership-contract"}, {State: QualificationDeferred, Environment: "real-llm-d-kubernetes", Reason: "Gateway API routing, scheduler ownership, drain, and GPU behavior require a dedicated adapter and cluster evidence"}},
		},
		{
			Adapter: "aibrix", Kind: CompositionOrchestrator, ContractVersion: CompositionV1,
			Ownership: "AIBrix owns its Kubernetes autoscaling, routing, and cache components; InferCrane may own only an outer plan and evidence when an explicit single-writer adapter exists.",
			Capabilities: []Capability{
				{Name: "outer_plan_registration", State: CapabilitySupported, Evidence: "go:test/internal/servingcontract#TestDynamoTopologyRejectsConflictingOwnershipAndCacheCombinations"},
				{Name: "mutation_ownership", State: CapabilityUnsupported, Detail: "the current adapter intentionally refuses overlapping controllers"},
			},
			Qualification: []Qualification{{State: QualificationRegistered, Environment: "ownership-contract"}, {State: QualificationDeferred, Environment: "real-aibrix-kubernetes", Reason: "routing, autoscaling, cache and model-adapter APIs require a dedicated version-pinned cluster qualification"}},
		},
	} {
		if err = registry.RegisterComposition(profile); err != nil {
			return nil, err
		}
	}
	profiles := []ProviderProfile{
		providerBoundary("aws-asg", "aws", ElasticMode, []Capability{
			{Name: "launch_template_version", State: CapabilityUnknown, Detail: "requires an explicit immutable numbered launch-template version"},
			{Name: "intent_observation", State: CapabilityUnknown, Detail: "accepted ASG mutations must be observed to convergence"},
			{Name: "instance_refresh", State: CapabilityUnknown, Detail: "provider-owned rolling replacement; InferCrane owns desired revision evidence"},
		}),
		providerBoundary("aws-eks", "aws", ElasticMode, []Capability{
			{Name: "kubernetes_contract", State: CapabilityUnknown, Detail: "reuses the namespaced Kubernetes adapter against an explicit EKS context"},
			{Name: "workload_identity", State: CapabilityUnknown, Detail: "service-account identity must be short-lived and cluster scoped"},
		}),
		providerBoundary("aws-sagemaker", "aws", ElasticMode, []Capability{
			{Name: "import", State: CapabilityUnknown, Detail: "adopt an existing endpoint without assuming lifecycle ownership"},
			{Name: "managed_endpoint_lifecycle", State: CapabilityUnknown, Detail: "SageMaker owns endpoint instances and autoscaling children"},
			{Name: "private_network", State: CapabilityUnknown, Detail: "requires explicit VPC/private endpoint evidence"},
		}),
		providerBoundary("aws-bedrock", "aws", ExternalMode, []Capability{
			{Name: "provisioning", State: CapabilityUnsupported, Detail: "Bedrock is governed external capacity"},
			{Name: "hard_budget", State: CapabilityUnknown, Detail: "must reuse external-capacity request and cost reservations"},
			{Name: "private_network", State: CapabilityUnknown, Detail: "optional interface VPC endpoint is customer configured"},
		}),
		providerBoundary("gcp-compute", "gcp", ElasticMode, []Capability{
			{Name: "idempotent_request_id", State: CapabilityUnknown, Detail: "mutations require durable request identity and label adoption"},
			{Name: "private_network", State: CapabilityUnknown, Detail: "workers require no external IP and explicit subnet"},
			{Name: "workload_identity", State: CapabilityUnknown, Detail: "attached service account without stored key material"},
		}),
		providerBoundary("gcp-mig", "gcp", ElasticMode, []Capability{
			{Name: "immutable_instance_template", State: CapabilityUnknown},
			{Name: "intent_observation", State: CapabilityUnknown, Detail: "declarative update acceptance is not convergence"},
			{Name: "rolling_update", State: CapabilityUnknown, Detail: "MIG owns replacement; rollback is a new desired template"},
		}),
		providerBoundary("gcp-gke", "gcp", ElasticMode, []Capability{
			{Name: "kubernetes_contract", State: CapabilityUnknown, Detail: "reuses the namespaced Kubernetes adapter against an explicit GKE context"},
			{Name: "workload_identity", State: CapabilityUnknown, Detail: "Kubernetes service account maps to short-lived Google identity"},
		}),
		providerBoundary("gcp-vertex", "gcp", ElasticMode, []Capability{
			{Name: "import", State: CapabilityUnknown},
			{Name: "managed_endpoint_lifecycle", State: CapabilityUnknown, Detail: "Vertex owns deployed model replicas"},
			{Name: "private_service_connect", State: CapabilityUnknown, Detail: "endpoint type limitations remain provider-owned"},
		}),
		providerBoundary("coreweave-cks", "coreweave", ElasticMode, []Capability{
			{Name: "kubernetes_contract", State: CapabilityUnknown, Detail: "CKS-first profile reuses namespaced Kubernetes lifecycle"},
			{Name: "provider_managed_gpu_operator", State: CapabilityUnsupported, Detail: "InferCrane must not install or own the NVIDIA GPU Operator"},
			{Name: "private_vpc", State: CapabilityUnknown},
		}),
	}
	for _, profile := range profiles {
		if profile.Adapter == "gcp-compute" {
			profile.AdapterVersion = "builtin-v1"
			profile.Capabilities = []Capability{{Name: "adoption", State: CapabilitySupported, Evidence: "go:test/internal/provision#TestGCPComputeLifecycleIsPrivateIdempotentAndAdoptable"}, {Name: "capacity_preflight", State: CapabilitySupported, Detail: "read-only exact-zone support and GPU quota blockers; current stock remains unknown", Evidence: "go:test/internal/provision#TestGCPComputeProbeLaunchHeadroomDoesNotClaimStockOrDeployability"}, {Name: "idempotent_delete", State: CapabilitySupported, Evidence: "go:test/internal/provision#TestGCPComputeLifecycleIsPrivateIdempotentAndAdoptable"}, {Name: "immutable_workload", State: CapabilitySupported, Evidence: "go:test/internal/provision#TestGCPComputeRejectsMutableContainerBeforeProviderCall"}, {Name: "orphan_inventory", State: CapabilitySupported, Evidence: "go:test/internal/provision#TestGCPComputeLifecycleIsPrivateIdempotentAndAdoptable"}, {Name: "private_network", State: CapabilitySupported, Evidence: "go:test/internal/provision#TestGCPComputeLifecycleIsPrivateIdempotentAndAdoptable"}, {Name: "workload_identity", State: CapabilitySupported, Detail: "attached service account; no static service-account key", Evidence: "go:test/internal/provision#TestGCPComputeLifecycleIsPrivateIdempotentAndAdoptable"}, {Name: CapabilityEngineEnvironment, State: CapabilitySupported, Detail: "reviewed engine variables are passed to the runtime container in the startup script and covered by the intent digest", Evidence: "go:test/internal/provision#TestProviderAdaptersPassOrRefuseEngineEnvironment"}}
			profile.Qualification = []Qualification{{State: QualificationLocal, Environment: "hermetic-gcloud", Evidence: "go:test/internal/provision#TestGCPComputeLifecycleIsPrivateIdempotentAndAdoptable"}, {State: QualificationDeferred, Environment: "real-gcp-compute", Reason: "awaiting consolidated manual qualification"}}
		}
		if err = registry.RegisterProvider(profile); err != nil {
			return nil, err
		}
	}
	dynamo := ProviderProfile{
		Adapter: "kubernetes-dynamo", Cloud: "kubernetes", ContractVersion: ProviderContractV1, AdapterVersion: "builtin-v1", Modes: []ComputeMode{ElasticMode},
		Capabilities: []Capability{
			{Name: "dgd_parent_lifecycle", State: CapabilitySupported, Detail: "InferCrane owns one DynamoGraphDeployment; the Dynamo operator owns children", Evidence: "go:test/internal/provision#TestKubernetesDynamoLifecycleIsReplaySafeAndOwnsOneParent"},
			{Name: "lost_response_adoption", State: CapabilitySupported, Evidence: "go:test/internal/provision#TestKubernetesDynamoAdoptsLostApplyResponseAndRejectsStaleReadiness"},
			{Name: "aggregated_serving", State: CapabilitySupported, Evidence: "go:test/internal/provision#TestKubernetesDynamoManifestMakesTopologyAndSecretsExplicit"},
			{Name: "disaggregated_serving", State: CapabilityUnsupported, Detail: "NIXL argument translation is registered but compile fails closed until transport and failure contracts are qualified"},
			{Name: "kv_aware_routing", State: CapabilitySupported, Evidence: "go:test/internal/provision#TestKubernetesDynamoManifestMakesTopologyAndSecretsExplicit"},
			{Name: "kvbm_cache", State: CapabilitySupported, Detail: "aggregated vLLM only until additional combinations are qualified", Evidence: "go:test/internal/provision#TestKubernetesDynamoManifestMakesTopologyAndSecretsExplicit"},
			{Name: "dynamo_planner_autoscaling", State: CapabilityUnsupported, Detail: "registered in the serving contract but fails closed until DGDSA ownership is qualified"},
			{Name: "lmcache", State: CapabilityUnsupported, Detail: "registered with exact vLLM argument translation; compile fails closed until lifecycle qualification"},
			{Name: "hicache", State: CapabilityUnsupported, Detail: "registered in the serving contract but not emitted by this adapter"},
			{Name: CapabilityEngineEnvironment, State: CapabilityUnsupported, Detail: "Dynamo components are not given engine environment variables yet; a revision that sets one is refused before the graph is applied"},
		},
		Qualification: []Qualification{
			{State: QualificationLocal, Environment: "hermetic-kubectl", Evidence: "go:test/internal/provision#TestKubernetesDynamoLifecycleIsReplaySafeAndOwnsOneParent"},
			{State: QualificationDeferred, Environment: "real-dynamo-gpu-kubernetes", Reason: "Dynamo operator, GPU runtime, NIXL, cache, and performance semantics require real infrastructure"},
		},
		// A Kubernetes cluster does not run Dynamo by itself. The control
		// plane configures it per runtime from its Dynamo image settings.
		Prerequisite: Prerequisite{Name: "NVIDIA Dynamo"},
	}
	if err = registry.RegisterProvider(dynamo); err != nil {
		return nil, err
	}
	compatibility := append([]RuntimeCompatibility(nil), registry.Snapshot().Compatibility...)
	compatibility = append(compatibility,
		RuntimeCompatibility{Runtime: "vllm", Adapter: "gcp-compute", Cloud: "gcp", Mode: ElasticMode, State: QualificationLocal, Evidence: "go:test/internal/provision#TestGCPComputeLifecycleIsPrivateIdempotentAndAdoptable"},
		RuntimeCompatibility{Runtime: "sglang", Adapter: "gcp-compute", Cloud: "gcp", Mode: ElasticMode, State: QualificationSimulated, Evidence: "go:test/internal/provision#TestGCPComputePortableWorkloadExpandsArgumentsSafely"},
		RuntimeCompatibility{Runtime: "custom-oci", Adapter: "gcp-compute", Cloud: "gcp", Mode: ElasticMode, State: QualificationSimulated, Evidence: "go:test/internal/provision#TestGCPComputePortableWorkloadExpandsArgumentsSafely"},
		RuntimeCompatibility{Runtime: "vllm", Adapter: "kubernetes-dynamo", Cloud: "kubernetes", Mode: ElasticMode, State: QualificationSimulated, Evidence: "go:test/internal/provision#TestKubernetesDynamoDisaggregatedVLLMAndSGLangAreExplicit"},
		RuntimeCompatibility{Runtime: "sglang", Adapter: "kubernetes-dynamo", Cloud: "kubernetes", Mode: ElasticMode, State: QualificationSimulated, Evidence: "go:test/internal/provision#TestKubernetesDynamoDisaggregatedVLLMAndSGLangAreExplicit"},
	)
	for _, profile := range profiles {
		if profile.Adapter == "gcp-compute" || profile.Adapter == "aws-bedrock" {
			continue
		}
		compatibility = append(compatibility, RuntimeCompatibility{Runtime: "vllm", Adapter: profile.Adapter, Cloud: profile.Cloud, Mode: ElasticMode, State: QualificationDeferred, Reason: "registered provider boundary requires executable local conformance and real manual qualification"})
	}
	if err = registry.SetCompatibility(compatibility...); err != nil {
		return nil, err
	}
	return registry, nil
}

func providerBoundary(adapter, cloud string, mode ComputeMode, capabilities []Capability) ProviderProfile {
	return ProviderProfile{Adapter: adapter, Cloud: cloud, ContractVersion: ProviderContractV1, AdapterVersion: "boundary-v1", Modes: []ComputeMode{mode}, Capabilities: capabilities, Qualification: []Qualification{{State: QualificationRegistered, Environment: "contract-boundary"}, {State: QualificationDeferred, Environment: "real-" + adapter, Reason: "awaiting executable local adapter and consolidated manual qualification"}}}
}

// runtimeImages are one built-in runtime's pinned images, current release
// first, CUDA first within a release. Legacy images stay so that revisions
// recording an older release keep serving it. Pinning an image is not GPU
// qualification: a platform's real evidence stays bound to an exact model,
// accelerator, provider, and workload tuple.
func runtimeImages(runtime string) []support.RuntimeImage {
	var out []support.RuntimeImage
	for _, image := range support.RuntimeImages() {
		if image.Runtime == runtime {
			out = append(out, image)
		}
	}
	return out
}
