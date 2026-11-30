package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/provision"
)

func TestLoadOptimizationPricesRequiresExactSourcedEvidence(t *testing.T) {
	t.Setenv("INFERCRANE_OPTIMIZATION_PRICES_JSON", `[{"cloud":"aws","region":"eu-central-1","gpu":"L40S","replicas":1,"hourly_usd":2.1,"currency":"USD","source":"aws-price-list/2026-08-24","observed_at":"2026-08-24T10:00:00Z","valid_until":"2026-08-25T10:00:00Z"}]`)
	prices, err := envOptimizationPrices("INFERCRANE_OPTIMIZATION_PRICES_JSON")
	if err != nil || len(prices) != 1 || prices[0].HourlyUSD != 2.1 || prices[0].Replicas != 1 {
		t.Fatalf("prices=%+v err=%v", prices, err)
	}
	t.Setenv("INFERCRANE_OPTIMIZATION_PRICES_JSON", `[{"cloud":"aws","gpu":"L40S","replicas":1,"hourly_usd":2.1,"currency":"USD","source":"catalog","observed_at":"2026-08-25T10:00:00Z","valid_until":"2026-08-24T10:00:00Z"}]`)
	if _, err = envOptimizationPrices("INFERCRANE_OPTIMIZATION_PRICES_JSON"); err == nil {
		t.Fatal("reversed price evidence window was accepted")
	}
	t.Setenv("INFERCRANE_OPTIMIZATION_PRICES_JSON", `[{"cloud":"aws","region":"eu-central-1","gpu":"L40S","replicas":1,"hourly_usd":2.1,"currency":"USD","source":"https://raw.githubusercontent.com/example/catalog/main/prices.csv","observed_at":"2026-08-24T10:00:00Z","valid_until":"2026-08-25T10:00:00Z"}]`)
	if _, err = envOptimizationPrices("INFERCRANE_OPTIMIZATION_PRICES_JSON"); err == nil {
		t.Fatal("repository snapshot was accepted as manual optimization price authority")
	}
}

func TestStripePrepaidFundingRequiresCompleteFixedSandboxConfiguration(t *testing.T) {
	t.Setenv("INFERCRANE_API_KEY", "secret")
	t.Setenv("INFERCRANE_STRIPE_SECRET_KEY", "sk_test_fixture")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "partial") {
		t.Fatalf("partial Stripe funding configuration accepted: %v", err)
	}

	t.Setenv("INFERCRANE_STRIPE_WEBHOOK_SECRET", "whsec_fixture")
	t.Setenv("INFERCRANE_BILLING_RETURN_URL", "http://localhost:3200/settings/billing")
	t.Setenv("INFERCRANE_STRIPE_PRICE_IDS_JSON", `{"10":"price_10","25":"price_25","50":"price_50","100":"price_100","250":"price_250","500":"price_500"}`)
	cfg, err := Load()
	if err != nil || !cfg.StripeEnabled() || cfg.StripeLivemode || cfg.StripePriceIDs[25_000_000] != "price_25" {
		t.Fatalf("cfg=%#v err=%v", cfg, err)
	}

	t.Setenv("INFERCRANE_STRIPE_PRICE_IDS_JSON", `{"25":"price_25"}`)
	cfg, err = Load()
	if err != nil || cfg.StripePriceIDs[25_000_000] != "price_25" {
		t.Fatalf("rolling Stripe price subset rejected: cfg=%#v err=%v", cfg, err)
	}

	t.Setenv("INFERCRANE_STRIPE_PRICE_IDS_JSON", `{"10":"price_10","25":"price_25","50":"price_50","100":"price_100","250":"price_250","999":"price_999"}`)
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "advertised USD checkout amounts") {
		t.Fatalf("unexpected Stripe amount accepted: %v", err)
	}
}

func TestStripeModeMustMatchSecretKey(t *testing.T) {
	t.Setenv("INFERCRANE_API_KEY", "secret")
	t.Setenv("INFERCRANE_STRIPE_SECRET_KEY", "sk_test_fixture")
	t.Setenv("INFERCRANE_STRIPE_WEBHOOK_SECRET", "whsec_fixture")
	t.Setenv("INFERCRANE_BILLING_RETURN_URL", "https://console.infercrane.com/settings/billing")
	t.Setenv("INFERCRANE_STRIPE_PRICE_IDS_JSON", `{"10":"price_10","25":"price_25","50":"price_50","100":"price_100","250":"price_250","500":"price_500"}`)
	t.Setenv("INFERCRANE_STRIPE_LIVEMODE", "true")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "live-mode") {
		t.Fatalf("test key accepted for live mode: %v", err)
	}
	t.Setenv("INFERCRANE_STRIPE_LIVEMODE", "maybe")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "true or false") {
		t.Fatalf("invalid Stripe mode accepted: %v", err)
	}
}

func TestHuggingFaceMetadataAccessIsExplicit(t *testing.T) {
	t.Setenv("INFERCRANE_API_KEY", "secret")
	cfg, err := Load()
	if err != nil || cfg.HuggingFaceMetadataEnabled {
		t.Fatalf("Hugging Face metadata access must default to off: %v %v", cfg.HuggingFaceMetadataEnabled, err)
	}
	t.Setenv("INFERCRANE_HUGGING_FACE_METADATA_ENABLED", "true")
	if cfg, err = Load(); err != nil || !cfg.HuggingFaceMetadataEnabled {
		t.Fatalf("enabled=%v err=%v", cfg.HuggingFaceMetadataEnabled, err)
	}
	t.Setenv("INFERCRANE_HUGGING_FACE_METADATA_ENABLED", "sometimes")
	if _, err = Load(); err == nil {
		t.Fatal("an invalid boolean was accepted")
	}
}

func TestLoadRejectsInvalidInteger(t *testing.T) {
	t.Setenv("INFERCRANE_API_KEY", "secret")
	t.Setenv("INFERCRANE_PORT", "not-a-number")
	if _, err := Load(); err == nil {
		t.Fatal("expected invalid port to fail")
	}
}

func TestRunPodContainerDiskIsBounded(t *testing.T) {
	t.Setenv("INFERCRANE_API_KEY", "secret")
	t.Setenv("INFERCRANE_RUNPOD_CONTAINER_DISK_GIB", "500")
	cfg, err := Load()
	if err != nil || cfg.RunPodContainerDiskGiB != 500 {
		t.Fatalf("cfg=%#v err=%v", cfg, err)
	}
	t.Setenv("INFERCRANE_RUNPOD_CONTAINER_DISK_GIB", "49")
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "RUNPOD_CONTAINER_DISK_GIB") {
		t.Fatalf("undersized RunPod disk accepted: %v", err)
	}
}

// testWorkerCredentialKey meets the 32-byte floor of the derivation key.
const testWorkerCredentialKey = "test-worker-credential-key-0123456789"

func TestManagedDeploymentsRequireExplicitEnablementAndRunPodCredential(t *testing.T) {
	t.Setenv("INFERCRANE_API_KEY", "secret")
	config, err := Load()
	if err != nil || config.ManagedDeploymentsEnabled {
		t.Fatalf("managed deployments should be disabled by default: cfg=%#v err=%v", config, err)
	}

	t.Setenv("INFERCRANE_MANAGED_DEPLOYMENTS_ENABLED", "true")
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "RUNPOD_API_KEY") {
		t.Fatalf("managed deployments without platform credential were accepted: %v", err)
	}

	t.Setenv("RUNPOD_API_KEY", "platform-runpod-key")
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "INFERCRANE_WORKER_CREDENTIAL_KEY") {
		t.Fatalf("managed deployments without scoped worker credentials were accepted: %v", err)
	}

	t.Setenv("INFERCRANE_WORKER_CREDENTIAL_KEY", testWorkerCredentialKey)
	config, err = Load()
	if err != nil || !config.ManagedDeploymentsEnabled {
		t.Fatalf("explicit managed deployment configuration was not loaded: cfg=%#v err=%v", config, err)
	}
}

func TestOperatorComputeTenantsAreExplicitAndWildcardIsSingleCustomerOnly(t *testing.T) {
	t.Setenv("INFERCRANE_API_KEY", "secret")
	config, err := Load()
	if err != nil || len(config.OperatorComputeTenants) != 0 {
		t.Fatalf("operator compute must not be granted by default: cfg=%#v err=%v", config.OperatorComputeTenants, err)
	}

	t.Setenv("INFERCRANE_OPERATOR_COMPUTE_TENANTS", " acme , research ")
	config, err = Load()
	if err != nil || strings.Join(config.OperatorComputeTenants, "|") != "acme|research" {
		t.Fatalf("named workspaces were not loaded: cfg=%#v err=%v", config.OperatorComputeTenants, err)
	}

	for _, invalid := range []string{"*,acme", "acme*", "team one"} {
		t.Setenv("INFERCRANE_OPERATOR_COMPUTE_TENANTS", invalid)
		if _, err = Load(); err == nil || !strings.Contains(err.Error(), "INFERCRANE_OPERATOR_COMPUTE_TENANTS") {
			t.Fatalf("invalid grant %q accepted: %v", invalid, err)
		}
	}

	t.Setenv("INFERCRANE_OPERATOR_COMPUTE_TENANTS", "*")
	config, err = Load()
	if err != nil || len(config.OperatorComputeTenants) != 1 || config.OperatorComputeTenants[0] != "*" {
		t.Fatalf("single-customer wildcard was not loaded: cfg=%#v err=%v", config.OperatorComputeTenants, err)
	}

	t.Setenv("INFERCRANE_HOSTED_AUTH_AUTO_PROVISION", "true")
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "single-customer") {
		t.Fatalf("wildcard accepted with self-service sign-up: %v", err)
	}
	t.Setenv("INFERCRANE_HOSTED_AUTH_AUTO_PROVISION", "false")

	t.Setenv("INFERCRANE_MANAGED_DEPLOYMENTS_ENABLED", "true")
	t.Setenv("RUNPOD_API_KEY", "platform-runpod-key")
	t.Setenv("INFERCRANE_WORKER_CREDENTIAL_KEY", testWorkerCredentialKey)
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "single-customer") {
		t.Fatalf("wildcard accepted on a control plane that sells managed capacity: %v", err)
	}
	t.Setenv("INFERCRANE_OPERATOR_COMPUTE_TENANTS", "acme")
	if _, err = Load(); err != nil {
		t.Fatalf("named grant rejected beside managed capacity: %v", err)
	}
}

func TestEnvSecretTenantsDefaultToSingleCustomerAndStayExplicitWhenShared(t *testing.T) {
	t.Setenv("INFERCRANE_API_KEY", "secret")
	config, err := Load()
	if err != nil || strings.Join(config.EnvSecretTenants, "|") != "*" {
		t.Fatalf("a single-customer control plane should keep environment references working: cfg=%#v err=%v", config.EnvSecretTenants, err)
	}

	t.Setenv("INFERCRANE_MANAGED_DEPLOYMENTS_ENABLED", "true")
	t.Setenv("RUNPOD_API_KEY", "platform-runpod-key")
	t.Setenv("INFERCRANE_WORKER_CREDENTIAL_KEY", testWorkerCredentialKey)
	config, err = Load()
	if err != nil || len(config.EnvSecretTenants) != 0 {
		t.Fatalf("a shared control plane must not grant environment references by default: cfg=%#v err=%v", config.EnvSecretTenants, err)
	}

	t.Setenv("INFERCRANE_ENV_SECRET_TENANTS", "*")
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "single-customer") {
		t.Fatalf("wildcard accepted on a shared control plane: %v", err)
	}

	t.Setenv("INFERCRANE_ENV_SECRET_TENANTS", " ops , research ")
	config, err = Load()
	if err != nil || strings.Join(config.EnvSecretTenants, "|") != "ops|research" {
		t.Fatalf("named workspaces were not loaded: cfg=%#v err=%v", config.EnvSecretTenants, err)
	}

	for _, invalid := range []string{"*,ops", "ops*", "team one"} {
		t.Setenv("INFERCRANE_ENV_SECRET_TENANTS", invalid)
		if _, err = Load(); err == nil || !strings.Contains(err.Error(), "INFERCRANE_ENV_SECRET_TENANTS") {
			t.Fatalf("invalid grant %q accepted: %v", invalid, err)
		}
	}
}

func TestTenantComputeCredentialEncryptionRequiresStrongKey(t *testing.T) {
	t.Setenv("INFERCRANE_API_KEY", "secret")
	t.Setenv("INFERCRANE_CREDENTIAL_ENCRYPTION_KEY", "too-short")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "at least 32 bytes") {
		t.Fatalf("weak credential encryption key accepted: %v", err)
	}
	t.Setenv("INFERCRANE_CREDENTIAL_ENCRYPTION_KEY", "01234567890123456789012345678901")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "WORKER_CREDENTIAL_KEY") {
		t.Fatalf("credential storage without an independent worker key was accepted: %v", err)
	}
	t.Setenv("INFERCRANE_WORKER_CREDENTIAL_KEY", "abcdefabcdefabcdefabcdefabcdefab")
	cfg, err := Load()
	if err != nil || cfg.CredentialEncryptionKeyReference != "environment:INFERCRANE_CREDENTIAL_ENCRYPTION_KEY" {
		t.Fatalf("cfg=%#v err=%v", cfg, err)
	}
}

func TestGPUPriceSyncIntervalIsBounded(t *testing.T) {
	t.Setenv("INFERCRANE_API_KEY", "secret")
	t.Setenv("INFERCRANE_GPU_PRICE_SYNC_SECONDS", "3600")
	cfg, err := Load()
	if err != nil || cfg.GPUPriceSyncInterval != time.Hour {
		t.Fatalf("cfg=%#v err=%v", cfg, err)
	}
	t.Setenv("INFERCRANE_GPU_PRICE_SYNC_SECONDS", "75")
	cfg, err = Load()
	if err != nil || cfg.GPUPriceSyncInterval != 75*time.Second {
		t.Fatalf("cfg=%#v err=%v", cfg, err)
	}
	t.Setenv("INFERCRANE_GPU_PRICE_SYNC_SECONDS", "59")
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "GPU_PRICE_SYNC") {
		t.Fatalf("unsafe price refresh interval accepted: %v", err)
	}
}

func TestHostedModelAPIEndpointsAreExplicitConfiguration(t *testing.T) {
	t.Setenv("INFERCRANE_API_KEY", "test-key")
	t.Setenv("INFERCRANE_HOSTED_MODEL_API_ENDPOINTS_JSON", `{"openrouter/openai":"https://openrouter.ai/api/v1"}`)
	t.Setenv("INFERCRANE_MODEL_API_OPERATOR_TENANT_ID", "model-api-operator")
	cfg, err := Load()
	if err != nil || cfg.HostedModelAPIEndpoints["openrouter/openai"] != "https://openrouter.ai/api/v1" {
		t.Fatalf("hosted model API endpoints=%#v err=%v", cfg.HostedModelAPIEndpoints, err)
	}
	t.Setenv("INFERCRANE_HOSTED_MODEL_API_ENDPOINTS_JSON", `{"openrouter/openai":42}`)
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "INFERCRANE_HOSTED_MODEL_API_ENDPOINTS_JSON") {
		t.Fatalf("non-string hosted endpoint accepted: %v", err)
	}
}

func TestOpenRouterModelAliasesAreExplicitAndBounded(t *testing.T) {
	t.Setenv("INFERCRANE_API_KEY", "test-key")
	t.Setenv("INFERCRANE_OPENROUTER_MODEL_ALIASES_JSON", `{"qwen/qwen3.8-27b":"qwen3.8-27b"}`)
	cfg, err := Load()
	if err != nil || cfg.OpenRouterModelAliases["qwen/qwen3.8-27b"] != "qwen3.8-27b" {
		t.Fatalf("OpenRouter model aliases=%#v err=%v", cfg.OpenRouterModelAliases, err)
	}
	t.Setenv("INFERCRANE_OPENROUTER_MODEL_ALIASES_JSON", `{" qwen/qwen3.8-27b":"qwen3.8-27b"}`)
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "INFERCRANE_OPENROUTER_MODEL_ALIASES_JSON") {
		t.Fatalf("model alias with surrounding whitespace accepted: %v", err)
	}
}

func TestHostedModelAPIEndpointsRequireExplicitOperatorTenant(t *testing.T) {
	t.Setenv("INFERCRANE_API_KEY", "test-key")
	t.Setenv("INFERCRANE_HOSTED_MODEL_API_ENDPOINTS_JSON", `{"deepseek/openai":"https://api.deepseek.com"}`)
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "INFERCRANE_MODEL_API_OPERATOR_TENANT_ID") {
		t.Fatalf("hosted endpoint without platform operator tenant was accepted: %v", err)
	}
}

func TestBrezelSandboxRequiresDedicatedTenantAndApprovedTemplates(t *testing.T) {
	t.Setenv("INFERCRANE_API_KEY", "test-key")
	t.Setenv("INFERCRANE_BREZEL_SANDBOX_URL", "http://127.0.0.1:8090")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "partial") {
		t.Fatalf("partial Brezel sandbox configuration accepted: %v", err)
	}
	t.Setenv("INFERCRANE_BREZEL_SANDBOX_TOKEN_FILE", filepath.Join(t.TempDir(), "brezel.token"))
	t.Setenv("INFERCRANE_BREZEL_SANDBOX_PROJECT_ID", "enterprise-project")
	t.Setenv("INFERCRANE_BREZEL_SANDBOX_TENANT_ID", "enterprise-tenant")
	t.Setenv("INFERCRANE_BREZEL_SANDBOX_TEMPLATES_JSON", `{"python-agent":"envr_aaaaaaaaaaaaaaaaaaaaaaaa"}`)
	t.Setenv("INFERCRANE_BREZEL_SANDBOX_DEFAULT_TEMPLATE", "python-agent")
	t.Setenv("INFERCRANE_BREZEL_SANDBOX_MODEL_CONNECTORS_JSON", `{"coder-production":"connr_bbbbbbbbbbbbbbbbbbbbbbbb"}`)
	cfg, err := Load()
	if err != nil || !cfg.BrezelSandboxEnabled() || cfg.BrezelSandboxTemplates["python-agent"] == "" || cfg.BrezelSandboxModelConnectors["coder-production"] == "" {
		t.Fatalf("Brezel sandbox config=%#v err=%v", cfg, err)
	}
	t.Setenv("INFERCRANE_BREZEL_SANDBOX_DEFAULT_TEMPLATE", "unapproved")
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "approved template") {
		t.Fatalf("unapproved default Brezel template accepted: %v", err)
	}
	t.Setenv("INFERCRANE_BREZEL_SANDBOX_DEFAULT_TEMPLATE", "python-agent")
	t.Setenv("INFERCRANE_BREZEL_SANDBOX_MODEL_CONNECTORS_JSON", `{"coder-production":"latest"}`)
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "connr_") {
		t.Fatalf("mutable Brezel connector revision accepted: %v", err)
	}
}

func TestManagedSandboxesRequireQualifiedBrezelAndProfitableExactPricing(t *testing.T) {
	t.Setenv("INFERCRANE_API_KEY", "test-key")
	t.Setenv("INFERCRANE_MANAGED_SANDBOXES_ENABLED", "true")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "complete Brezel sandbox configuration") {
		t.Fatalf("managed sandbox without qualified provider accepted: %v", err)
	}
	t.Setenv("INFERCRANE_BREZEL_SANDBOX_URL", "https://sandbox.example.test")
	t.Setenv("INFERCRANE_BREZEL_SANDBOX_TOKEN_FILE", filepath.Join(t.TempDir(), "brezel.token"))
	t.Setenv("INFERCRANE_BREZEL_SANDBOX_PROJECT_ID", "managed-sandboxes")
	t.Setenv("INFERCRANE_BREZEL_SANDBOX_TENANT_ID", "managed-beta-tenant")
	t.Setenv("INFERCRANE_BREZEL_SANDBOX_TEMPLATES_JSON", `{"python-agent":"envr_aaaaaaaaaaaaaaaaaaaaaaaa"}`)
	t.Setenv("INFERCRANE_BREZEL_SANDBOX_DEFAULT_TEMPLATE", "python-agent")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "supplier hourly cost") {
		t.Fatalf("managed sandbox without exact supplier cost accepted: %v", err)
	}
	t.Setenv("INFERCRANE_MANAGED_SANDBOX_SUPPLIER_HOURLY_MICROUSD", "180000")
	cfg, err := Load()
	if err != nil || !cfg.ManagedSandbox.Enabled || cfg.ManagedSandboxPolicy().ActiveHourlyMicrousd != 300_000 || cfg.ManagedSandboxPolicy().MaxActive != 1 {
		t.Fatalf("managed sandbox config=%+v err=%v", cfg.ManagedSandboxPolicy(), err)
	}
	t.Setenv("INFERCRANE_MANAGED_SANDBOX_ACTIVE_HOURLY_MICROUSD", "150000")
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "supplier hourly cost") {
		t.Fatalf("unprofitable managed sandbox price accepted: %v", err)
	}
}

func TestAcceleratorLabRequiresCompletePrivateExecutionBoundary(t *testing.T) {
	t.Setenv("INFERCRANE_API_KEY", "test-key")
	t.Setenv("INFERCRANE_ACCELERATOR_WORKER_URL", "http://127.0.0.1:8091")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "Accelerator Lab configuration is partial") {
		t.Fatalf("partial Accelerator Lab configuration accepted: %v", err)
	}
	t.Setenv("INFERCRANE_BREZEL_SANDBOX_URL", "http://127.0.0.1:8090")
	t.Setenv("INFERCRANE_BREZEL_SANDBOX_TOKEN_FILE", filepath.Join(t.TempDir(), "brezel.token"))
	t.Setenv("INFERCRANE_BREZEL_SANDBOX_PROJECT_ID", "optimization-builds")
	t.Setenv("INFERCRANE_BREZEL_SANDBOX_TENANT_ID", "enterprise-tenant")
	t.Setenv("INFERCRANE_BREZEL_SANDBOX_TEMPLATES_JSON", `{"evaluation-worker":"envr_aaaaaaaaaaaaaaaaaaaaaaaa"}`)
	t.Setenv("INFERCRANE_BREZEL_SANDBOX_DEFAULT_TEMPLATE", "evaluation-worker")
	t.Setenv("INFERCRANE_ACCELERATOR_WORKER_TOKEN_FILE", filepath.Join(t.TempDir(), "worker.token"))
	t.Setenv("INFERCRANE_BREZEL_OPTIMIZATION_ENVIRONMENT", "envr_bbbbbbbbbbbbbbbbbbbbbbbb")
	cfg, err := Load()
	if err != nil || !cfg.AcceleratorLabEnabled() {
		t.Fatalf("Accelerator Lab config=%#v err=%v", cfg, err)
	}
	t.Setenv("INFERCRANE_ACCELERATOR_WORKER_URL", "http://worker.internal:8091")
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "must use HTTPS") {
		t.Fatalf("insecure Accelerator Lab worker origin accepted: %v", err)
	}
	t.Setenv("INFERCRANE_ACCELERATOR_WORKER_URL", "https://worker.internal")
	t.Setenv("INFERCRANE_BREZEL_OPTIMIZATION_ENVIRONMENT", "evaluation-worker:latest")
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "envr_") {
		t.Fatalf("mutable Accelerator Lab environment accepted: %v", err)
	}
}

func TestRunPodNetworkVolumesRequireImmutableExactMappings(t *testing.T) {
	t.Setenv("INFERCRANE_API_KEY", "secret")
	t.Setenv("INFERCRANE_RUNPOD_ARTIFACT_CACHE_POLICY", "required")
	t.Setenv("INFERCRANE_RUNPOD_NETWORK_VOLUMES_JSON", `{"org/model@0123456789abcdef0123456789abcdef01234567":"volume_1234"}`)
	cfg, err := Load()
	if err != nil || cfg.RunPodNetworkVolumes["org/model@0123456789abcdef0123456789abcdef01234567"] != "volume_1234" {
		t.Fatalf("cfg=%#v err=%v", cfg, err)
	}
	t.Setenv("INFERCRANE_RUNPOD_NETWORK_VOLUMES_JSON", `{"org/model@main":"volume_1234"}`)
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "immutable model identities") {
		t.Fatalf("mutable RunPod mapping accepted: %v", err)
	}
}

func TestRunPodHuggingFaceCredentialIsReferenceOnly(t *testing.T) {
	t.Setenv("INFERCRANE_API_KEY", "secret")
	t.Setenv("INFERCRANE_RUNPOD_HF_TOKEN_SECRET", "infercrane-hf-token")
	cfg, err := Load()
	if err != nil || cfg.RunPodHFTokenSecret != "infercrane-hf-token" {
		t.Fatalf("cfg=%#v err=%v", cfg, err)
	}
	t.Setenv("INFERCRANE_RUNPOD_HF_TOKEN_SECRET", "{{unsafe}}")
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "secret name") {
		t.Fatalf("unsafe secret reference accepted: %v", err)
	}
}

func TestSkyPilotExecutionBoundary(t *testing.T) {
	t.Setenv("INFERCRANE_API_KEY", "test-key")
	t.Setenv("INFERCRANE_SKYPILOT_API", "disabled")
	t.Setenv("RUNPOD_API_KEY", "runpod-key")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SkyPilotEnabled() {
		t.Fatal("disabled SkyPilot was executable")
	}

	t.Setenv("INFERCRANE_SKYPILOT_API", "auto")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SkyPilotEnabled() || len(cfg.ConfiguredSkyPilotProviders()) != 0 {
		t.Fatalf("RunPod credentials silently enabled SkyPilot: cfg=%#v", cfg)
	}

	t.Setenv("INFERCRANE_SKYPILOT_PROVIDERS_JSON", `[{"cloud":"runpod","runtimes":["vllm","sglang","custom-oci"],"credential_env":["RUNPOD_API_KEY"]}]`)
	cfg, err = Load()
	if err != nil || !cfg.SkyPilotEnabled() {
		t.Fatalf("explicit RunPod SkyPilot manifest was not enabled: enabled=%v err=%v", cfg.SkyPilotEnabled(), err)
	}

	t.Setenv("INFERCRANE_SKYPILOT_API", "invalid")
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "INFERCRANE_SKYPILOT_API") {
		t.Fatalf("invalid SkyPilot mode accepted: %v", err)
	}
}

func TestSkyPilotEnabledRequiresConfiguredManifestCredentials(t *testing.T) {
	t.Setenv("INFERCRANE_API_KEY", "test-key")
	t.Setenv("INFERCRANE_SKYPILOT_API", "enabled")
	t.Setenv("RUNPOD_API_KEY", "")
	t.Setenv("INFERCRANE_SKYPILOT_PROVIDERS_JSON", `[{"cloud":"lambda","runtimes":["vllm","sglang"],"credential_env":["LAMBDA_API_KEY"]}]`)
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "at least one manifest") {
		t.Fatalf("credential-less enabled SkyPilot accepted: %v", err)
	}
	t.Setenv("LAMBDA_API_KEY", "configured-outside-the-manifest")
	cfg, err := Load()
	if err != nil || !cfg.SkyPilotEnabled() || len(cfg.ConfiguredSkyPilotProviders()) != 1 || cfg.ConfiguredSkyPilotProviders()[0].Cloud != "lambda" {
		t.Fatalf("configured generic SkyPilot manifest was not enabled: cfg=%#v err=%v", cfg, err)
	}
}

func TestSkyPilotProviderManifestIsStrictAndDoesNotContainCredentialValues(t *testing.T) {
	t.Setenv("INFERCRANE_API_KEY", "test-key")
	t.Setenv("INFERCRANE_SKYPILOT_PROVIDERS_JSON", `[{"cloud":"lambda","runtimes":["vllm"],"credential_env":["LAMBDA_API_KEY"],"api_key":"unsafe"}]`)
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("secret-bearing manifest accepted: %v", err)
	}
	t.Setenv("INFERCRANE_SKYPILOT_PROVIDERS_JSON", `[{"cloud":"Lambda Cloud","runtimes":["vllm"],"credential_env":["LAMBDA_API_KEY"]}]`)
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "safe cloud ID") {
		t.Fatalf("unsafe cloud identity accepted: %v", err)
	}
}

func TestLoadRequiresAPIKey(t *testing.T) {
	t.Setenv("INFERCRANE_API_KEY", "")
	if _, err := Load(); err == nil {
		t.Fatal("expected missing API key to fail")
	}
}

func TestProductionRequiresStrongSecretAndDatabaseTLS(t *testing.T) {
	t.Setenv("INFERCRANE_ENV", "production")
	t.Setenv("INFERCRANE_API_KEY", "short")
	t.Setenv("INFERCRANE_DATABASE_URL", "postgres://db/infercrane?sslmode=disable")
	if _, err := Load(); err == nil {
		t.Fatal("expected insecure production configuration to fail")
	}
	t.Setenv("INFERCRANE_API_KEY", "01234567890123456789012345678901")
	t.Setenv("INFERCRANE_DATABASE_URL", "postgres://db/infercrane?sslmode=verify-full")
	if _, err := Load(); err != nil {
		t.Fatal(err)
	}
}

func TestRejectsUnsafeControlPlaneURL(t *testing.T) {
	t.Setenv("INFERCRANE_API_KEY", "secret")
	t.Setenv("INFERCRANE_URL", "https://user:password@control.example/api?token=secret")
	if _, err := Load(); err == nil {
		t.Fatal("expected embedded control-plane credentials and query to be rejected")
	}
}

func TestTLSConfigurationFailsClosedWhenIdentityIsPartial(t *testing.T) {
	t.Setenv("INFERCRANE_API_KEY", "secret")
	t.Setenv("INFERCRANE_TLS_CERT_FILE", "/cert.pem")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "configured together") {
		t.Fatalf("partial server TLS identity accepted: %v", err)
	}
	t.Setenv("INFERCRANE_TLS_CERT_FILE", "")
	t.Setenv("INFERCRANE_TLS_CLIENT_CA_FILE", "/ca.pem")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "requires") {
		t.Fatalf("client CA without server TLS accepted: %v", err)
	}
	t.Setenv("INFERCRANE_TLS_CLIENT_CA_FILE", "")
	t.Setenv("INFERCRANE_CLIENT_TLS_CERT_FILE", "/client.pem")
	if _, err := LoadClient(); err == nil || !strings.Contains(err.Error(), "configured together") {
		t.Fatalf("partial client TLS identity accepted: %v", err)
	}
}

func TestHostedAuthenticationIsExplicitAndProductionPartiesRequireHTTPS(t *testing.T) {
	t.Setenv("INFERCRANE_API_KEY", "secret")
	t.Setenv("INFERCRANE_HOSTED_AUTH_ISSUER", "https://infercrane.clerk.accounts.dev")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "partial") {
		t.Fatalf("partial hosted auth accepted: %v", err)
	}
	t.Setenv("INFERCRANE_HOSTED_AUTH_JWT_KEY_FILE", "/run/secrets/clerk-jwt.pem")
	t.Setenv("INFERCRANE_HOSTED_AUTH_AUTHORIZED_PARTIES", "http://localhost:3200")
	config, err := Load()
	if err != nil || !config.HostedAuthEnabled() {
		t.Fatalf("development hosted auth config=%#v err=%v", config, err)
	}
	t.Setenv("INFERCRANE_ENV", "production")
	t.Setenv("INFERCRANE_API_KEY", "01234567890123456789012345678901")
	t.Setenv("INFERCRANE_DATABASE_URL", "postgres://db/infercrane?sslmode=verify-full")
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "authorized party") {
		t.Fatalf("production localhost party accepted: %v", err)
	}
	t.Setenv("INFERCRANE_HOSTED_AUTH_AUTHORIZED_PARTIES", "https://app.infercrane.ai")
	if _, err = Load(); err != nil {
		t.Fatalf("production hosted auth rejected: %v", err)
	}
	t.Setenv("INFERCRANE_HOSTED_AUTH_JWT_KEY", "-----BEGIN PUBLIC KEY-----\nfixture\n-----END PUBLIC KEY-----")
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "exactly one") {
		t.Fatalf("ambiguous hosted auth key source accepted: %v", err)
	}
	t.Setenv("INFERCRANE_HOSTED_AUTH_JWT_KEY_FILE", "")
	t.Setenv("INFERCRANE_HOSTED_AUTH_AUTO_PROVISION", "true")
	config, err = Load()
	if err != nil || config.HostedAuthJWTKey == "" || !config.HostedAuthEnabled() || !config.HostedAuthAutoProvision {
		t.Fatalf("secret-manager hosted auth config=%#v err=%v", config, err)
	}
}

func TestAWSBYOCConfigurationIsAllOrNothingAndImmutable(t *testing.T) {
	t.Setenv("INFERCRANE_API_KEY", "secret")
	t.Setenv("INFERCRANE_AWS_ROLE_ARN", "arn:aws:iam::123456789012:role/infercrane")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "partial") {
		t.Fatalf("expected partial AWS configuration failure, got %v", err)
	}
	for key, value := range map[string]string{
		"INFERCRANE_AWS_REGION": "eu-central-1", "INFERCRANE_AWS_SUBNET_ID": "subnet-private",
		"INFERCRANE_AWS_SECURITY_GROUP_IDS": "sg-runtime, sg-egress", "INFERCRANE_AWS_AMI_ID": "ami-gpu",
		"INFERCRANE_AWS_INSTANCE_TYPE": "g6e.xlarge", "INFERCRANE_AWS_GPU": "L40S",
		"INFERCRANE_AWS_INSTANCE_PROFILE_ARN": "arn:aws:iam::123456789012:instance-profile/infercrane-worker",
		"INFERCRANE_AWS_WORKER_SECRET_ARN":    "arn:aws:secretsmanager:eu-central-1:123456789012:secret:worker",
		"INFERCRANE_AWS_IMAGE_DIGEST":         "ghcr.io/infercrane/runtime:mutable",
	} {
		t.Setenv(key, value)
	}
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("expected mutable image failure, got %v", err)
	}
	t.Setenv("INFERCRANE_AWS_IMAGE_DIGEST", "ghcr.io/infercrane/runtime@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	cfg, err := Load()
	if err != nil || !cfg.AWSEnabled() || len(cfg.AWSSecurityGroupIDs) != 2 || cfg.AWSGPUCount != 1 || cfg.AWSRootVolumeGiB != 200 || cfg.AWSImageCachePolicy != "prefer" {
		t.Fatalf("cfg=%#v err=%v", cfg, err)
	}
	t.Setenv("INFERCRANE_AWS_GPU_COUNT", "4")
	if cfg, err = Load(); err != nil || cfg.AWSGPUCount != 4 {
		t.Fatalf("multi-GPU AWS topology rejected: cfg=%#v err=%v", cfg, err)
	}
	t.Setenv("INFERCRANE_AWS_GPU_COUNT", "0")
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "AWS_GPU_COUNT") {
		t.Fatalf("invalid AWS GPU count accepted: %v", err)
	}
	t.Setenv("INFERCRANE_AWS_GPU_COUNT", "1")
	t.Setenv("INFERCRANE_AWS_SUBNET_ID", "")
	t.Setenv("INFERCRANE_AWS_SUBNET_IDS", "subnet-private-a, subnet-private-b,subnet-private-a")
	cfg, err = Load()
	if err != nil || len(cfg.AWSSubnetIDs) != 3 || cfg.AWSSubnetIDs[0] != "subnet-private-a" || cfg.AWSSubnetIDs[1] != "subnet-private-b" {
		t.Fatalf("multi-subnet cfg=%#v err=%v", cfg.AWSSubnetIDs, err)
	}
	t.Setenv("INFERCRANE_AWS_IMAGE_CACHE_POLICY", "fastest")
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "IMAGE_CACHE_POLICY") {
		t.Fatalf("expected invalid cache policy failure, got %v", err)
	}
	t.Setenv("INFERCRANE_AWS_IMAGE_CACHE_POLICY", "required")
	t.Setenv("INFERCRANE_AWS_ROOT_VOLUME_GIB", "30")
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "ROOT_VOLUME_GIB") {
		t.Fatalf("expected unsafe AWS root volume failure, got %v", err)
	}
}

func TestAWSArtifactSnapshotConfigurationIsExactAndBounded(t *testing.T) {
	t.Setenv("INFERCRANE_API_KEY", "secret")
	for key, value := range map[string]string{
		"INFERCRANE_AWS_ROLE_ARN":                                  "arn:aws:iam::123456789012:role/infercrane",
		"INFERCRANE_AWS_REGION":                                    "eu-central-1",
		"INFERCRANE_AWS_SUBNET_ID":                                 "subnet-private",
		"INFERCRANE_AWS_SECURITY_GROUP_IDS":                        "sg-runtime",
		"INFERCRANE_AWS_AMI_ID":                                    "ami-gpu",
		"INFERCRANE_AWS_INSTANCE_TYPE":                             "g6e.xlarge",
		"INFERCRANE_AWS_GPU":                                       "L40S",
		"INFERCRANE_AWS_INSTANCE_PROFILE_ARN":                      "arn:aws:iam::123456789012:instance-profile/infercrane-worker",
		"INFERCRANE_AWS_WORKER_SECRET_ARN":                         "arn:aws:secretsmanager:eu-central-1:123456789012:secret:worker",
		"INFERCRANE_AWS_IMAGE_DIGEST":                              "ghcr.io/infercrane/runtime@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"INFERCRANE_AWS_ARTIFACT_CACHE_POLICY":                     "required",
		"INFERCRANE_AWS_ARTIFACT_SNAPSHOTS_JSON":                   `{"mistralai/Mistral-7B-Instruct-v0.3@0123456789abcdef0123456789abcdef01234567":"snap-0123456789abcdef0"}`,
		"INFERCRANE_AWS_ARTIFACT_VOLUME_INITIALIZATION_RATE_MIBPS": "200",
	} {
		t.Setenv(key, value)
	}
	cfg, err := Load()
	if err != nil || cfg.AWSArtifactCachePolicy != "required" || cfg.AWSArtifactSnapshots["mistralai/Mistral-7B-Instruct-v0.3@0123456789abcdef0123456789abcdef01234567"] != "snap-0123456789abcdef0" || cfg.AWSArtifactVolumeInitializationRate != 200 {
		t.Fatalf("cfg=%#v err=%v", cfg, err)
	}

	t.Setenv("INFERCRANE_AWS_ARTIFACT_SNAPSHOTS_JSON", `{"mutable-model":"snap-0123456789abcdef0"}`)
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "model identities") {
		t.Fatalf("mutable identity accepted: %v", err)
	}
	t.Setenv("INFERCRANE_AWS_ARTIFACT_SNAPSHOTS_JSON", `{"model@0123456789abcdef0123456789abcdef01234567":"snapshot-latest"}`)
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "snapshot IDs") {
		t.Fatalf("invalid snapshot accepted: %v", err)
	}
	t.Setenv("INFERCRANE_AWS_ARTIFACT_SNAPSHOTS_JSON", `{"model@0123456789abcdef0123456789abcdef01234567":"snap-0123456789abcdef0"} trailing`)
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "exactly one JSON object") {
		t.Fatalf("trailing JSON accepted: %v", err)
	}
	t.Setenv("INFERCRANE_AWS_ARTIFACT_SNAPSHOTS_JSON", `{"model@0123456789abcdef0123456789abcdef01234567":"snap-0123456789abcdef0"}`)
	t.Setenv("INFERCRANE_AWS_ARTIFACT_VOLUME_INITIALIZATION_RATE_MIBPS", "99")
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "INITIALIZATION_RATE") {
		t.Fatalf("unsafe initialization rate accepted: %v", err)
	}
	t.Setenv("INFERCRANE_AWS_ARTIFACT_VOLUME_INITIALIZATION_RATE_MIBPS", "0")
	t.Setenv("INFERCRANE_AWS_ARTIFACT_CACHE_POLICY", "disabled")
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "cannot be set") {
		t.Fatalf("disabled policy accepted snapshot mapping: %v", err)
	}
}

func TestKubernetesConfigurationIsExplicitCompleteAndImmutable(t *testing.T) {
	t.Setenv("INFERCRANE_API_KEY", "secret")
	t.Setenv("INFERCRANE_KUBERNETES_CONTEXT", "production")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "partial") {
		t.Fatalf("expected partial Kubernetes configuration failure, got %v", err)
	}
	t.Setenv("INFERCRANE_KUBERNETES_IMAGE_DIGEST", "ghcr.io/infercrane/runtime:latest")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("expected mutable Kubernetes image failure, got %v", err)
	}
	t.Setenv("INFERCRANE_KUBERNETES_IMAGE_DIGEST", "ghcr.io/infercrane/runtime@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	// Engine pods take traffic only from named sources; the choice is required.
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "INFERCRANE_KUBERNETES_ENGINE_INGRESS") {
		t.Fatalf("expected a required engine ingress choice, got %v", err)
	}
	t.Setenv("INFERCRANE_KUBERNETES_ENGINE_INGRESS", "gateway")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "not an address range") {
		t.Fatalf("expected an invalid engine ingress failure, got %v", err)
	}
	t.Setenv("INFERCRANE_KUBERNETES_ENGINE_INGRESS", "pods:app.kubernetes.io/name=infercrane")
	cfg, err := Load()
	if err != nil || !cfg.KubernetesEnabled() || cfg.KubernetesNamespace != "infercrane-system" || cfg.KubernetesWorkloadAPI != "deployment" {
		t.Fatalf("cfg=%#v err=%v", cfg, err)
	}
	// KServe owns its own pods, so the choice is not required there.
	t.Setenv("INFERCRANE_KUBERNETES_ENGINE_INGRESS", "")
	t.Setenv("INFERCRANE_KUBERNETES_WORKLOAD_API", "kserve")
	if _, err = Load(); err != nil {
		t.Fatalf("kserve without engine ingress: %v", err)
	}
	t.Setenv("INFERCRANE_KUBERNETES_WORKLOAD_API", "operator")
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "deployment or kserve") {
		t.Fatalf("expected bounded workload API failure, got %v", err)
	}
}

func TestKubernetesTolerationsAreOptionalAndStrict(t *testing.T) {
	t.Setenv("INFERCRANE_API_KEY", "secret")
	t.Setenv("INFERCRANE_KUBERNETES_CONTEXT", "production")
	t.Setenv("INFERCRANE_KUBERNETES_ENGINE_INGRESS", "pods:app.kubernetes.io/name=infercrane")
	t.Setenv("INFERCRANE_KUBERNETES_IMAGE_DIGEST", "ghcr.io/infercrane/runtime@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	cfg, err := Load()
	if err != nil || cfg.KubernetesTolerations != nil {
		t.Fatalf("tolerations without the setting: %#v err=%v", cfg.KubernetesTolerations, err)
	}
	const gpuTaint = `[{"key":"nvidia.com/gpu","operator":"Exists","effect":"NoSchedule"}]`
	t.Setenv("INFERCRANE_KUBERNETES_TOLERATIONS_JSON", gpuTaint)
	cfg, err = Load()
	want := []provision.KubernetesToleration{{Key: "nvidia.com/gpu", Operator: "Exists", Effect: "NoSchedule"}}
	if err != nil || !reflect.DeepEqual(cfg.KubernetesTolerations, want) {
		t.Fatalf("tolerations=%#v err=%v", cfg.KubernetesTolerations, err)
	}
	for _, invalid := range []string{
		`nvidia.com/gpu:NoSchedule`,
		`[{"key":"nvidia.com/gpu","effect":"NoSchedule"}]`,
		`[{"operator":"Exists","effect":"NoSchedule"}]`,
		`[{"key":"nvidia.com/gpu","operator":"Exists","effect":"NoExecute","tolerationSeconds":60}]`,
	} {
		t.Setenv("INFERCRANE_KUBERNETES_TOLERATIONS_JSON", invalid)
		if _, err = Load(); err == nil || !strings.Contains(err.Error(), "INFERCRANE_KUBERNETES_TOLERATIONS_JSON") {
			t.Fatalf("%s was accepted: %v", invalid, err)
		}
	}
	// Tolerations belong to a complete Kubernetes configuration.
	t.Setenv("INFERCRANE_KUBERNETES_TOLERATIONS_JSON", gpuTaint)
	t.Setenv("INFERCRANE_KUBERNETES_CONTEXT", "")
	t.Setenv("INFERCRANE_KUBERNETES_IMAGE_DIGEST", "")
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "partial") {
		t.Fatalf("tolerations without a Kubernetes configuration: %v", err)
	}
}

func TestKubernetesArtifactPVCConfigurationIsExactAndBounded(t *testing.T) {
	t.Setenv("INFERCRANE_API_KEY", "secret")
	t.Setenv("INFERCRANE_KUBERNETES_ENGINE_INGRESS", "none")
	t.Setenv("INFERCRANE_KUBERNETES_CONTEXT", "production")
	t.Setenv("INFERCRANE_KUBERNETES_IMAGE_DIGEST", "ghcr.io/infercrane/runtime@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	identity := "Qwen/Qwen3-8B@0123456789abcdef0123456789abcdef01234567"
	t.Setenv("INFERCRANE_KUBERNETES_ARTIFACT_CACHE_POLICY", "required")
	t.Setenv("INFERCRANE_KUBERNETES_ARTIFACT_PVCS_JSON", `{"`+identity+`":"qwen3-immutable-cache"}`)
	cfg, err := Load()
	if err != nil || cfg.KubernetesArtifactCachePolicy != "required" || cfg.KubernetesArtifactPVCs[identity] != "qwen3-immutable-cache" {
		t.Fatalf("cfg=%#v err=%v", cfg, err)
	}
	t.Setenv("INFERCRANE_KUBERNETES_ARTIFACT_PVCS_JSON", `{"Qwen/Qwen3-8B":"qwen3-cache"}`)
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "immutable model identities") {
		t.Fatalf("mutable model cache identity accepted: %v", err)
	}
	t.Setenv("INFERCRANE_KUBERNETES_ARTIFACT_PVCS_JSON", `{"`+identity+`":"Bad_Claim"}`)
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "claim names") {
		t.Fatalf("invalid PVC name accepted: %v", err)
	}
	t.Setenv("INFERCRANE_KUBERNETES_ARTIFACT_PVCS_JSON", `{"`+identity+`":"qwen3-cache"}`)
	t.Setenv("INFERCRANE_KUBERNETES_ARTIFACT_CACHE_POLICY", "disabled")
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "cannot configure") {
		t.Fatalf("disabled cache policy accepted PVC mapping: %v", err)
	}
}

func TestDynamoConfigurationIsOptionalCompleteAndImmutable(t *testing.T) {
	t.Setenv("INFERCRANE_API_KEY", "secret")
	t.Setenv("INFERCRANE_KUBERNETES_ENGINE_INGRESS", "none")
	t.Setenv("INFERCRANE_DYNAMO_VLLM_IMAGE_DIGEST", "nvcr.io/nvidia/ai-dynamo/vllm-runtime:latest")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "Kubernetes") {
		t.Fatalf("expected missing Kubernetes boundary, got %v", err)
	}
	for key, value := range map[string]string{
		"INFERCRANE_KUBERNETES_CONTEXT":          "production",
		"INFERCRANE_KUBERNETES_IMAGE_DIGEST":     "ghcr.io/infercrane/runtime@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"INFERCRANE_DYNAMO_VLLM_IMAGE_DIGEST":    "nvcr.io/nvidia/ai-dynamo/vllm-runtime@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		"INFERCRANE_DYNAMO_VLLM_RUNTIME_VERSION": "1.4.0",
		"INFERCRANE_DYNAMO_MODEL_SECRET_NAME":    "huggingface-models",
	} {
		t.Setenv(key, value)
	}
	cfg, err := Load()
	if err != nil || !cfg.KubernetesEnabled() || !cfg.DynamoEnabled() || cfg.DynamoModelSecretName != "huggingface-models" {
		t.Fatalf("cfg=%#v err=%v", cfg, err)
	}
	t.Setenv("INFERCRANE_DYNAMO_MODEL_SECRET_NAME", "Bad_Secret")
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "DNS label") {
		t.Fatalf("invalid secret name accepted: %v", err)
	}
	t.Setenv("INFERCRANE_DYNAMO_MODEL_SECRET_NAME", "huggingface-models")
	t.Setenv("INFERCRANE_DYNAMO_VLLM_RUNTIME_VERSION", "latest")
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "MAJOR.MINOR.PATCH") {
		t.Fatalf("unversioned Dynamo runtime accepted: %v", err)
	}
}

// A setup refused for a missing Dynamo runtime names these settings, so they
// must be the ones that configure that runtime and no other.
func TestDynamoRuntimeSettingsAreTheOnesThatConfigureTheRuntime(t *testing.T) {
	t.Setenv("INFERCRANE_API_KEY", "secret")
	t.Setenv("INFERCRANE_KUBERNETES_ENGINE_INGRESS", "none")
	t.Setenv("INFERCRANE_KUBERNETES_CONTEXT", "production")
	t.Setenv("INFERCRANE_KUBERNETES_IMAGE_DIGEST", "ghcr.io/infercrane/runtime@sha256:"+strings.Repeat("a", 64))
	for _, runtime := range []string{"vllm", "sglang"} {
		settings := DynamoRuntimeSettings(runtime)
		if len(settings) != 2 {
			t.Fatalf("%s settings=%v", runtime, settings)
		}
		before, err := Load()
		if err != nil || before.DynamoRuntimeEnabled(runtime) {
			t.Fatalf("%s enabled before its settings: err=%v", runtime, err)
		}
		t.Setenv(settings[0], "nvcr.io/nvidia/ai-dynamo/"+runtime+"-runtime@sha256:"+strings.Repeat("b", 64))
		t.Setenv(settings[1], "1.4.0")
		cfg, err := Load()
		if err != nil || !cfg.DynamoRuntimeEnabled(runtime) {
			t.Fatalf("%s settings %v do not configure it: err=%v", runtime, settings, err)
		}
	}
	if settings := DynamoRuntimeSettings("custom-oci"); settings != nil {
		t.Fatalf("custom-oci has Dynamo settings %v", settings)
	}
}

func TestGCPBYOCConfigurationIsAllOrNothingAndImmutable(t *testing.T) {
	t.Setenv("INFERCRANE_API_KEY", "secret")
	t.Setenv("INFERCRANE_GCP_PROJECT", "acme-prod")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "partial") {
		t.Fatalf("expected partial GCP configuration failure, got %v", err)
	}
	for key, value := range map[string]string{
		"INFERCRANE_GCP_ZONE": "europe-west4-a", "INFERCRANE_GCP_SUBNET": "private-runtime",
		"INFERCRANE_GCP_MACHINE_TYPE": "g2-standard-4", "INFERCRANE_GCP_GPU": "nvidia-l4",
		"INFERCRANE_GCP_SERVICE_ACCOUNT": "runtime@acme-prod.iam.gserviceaccount.com",
		"INFERCRANE_GCP_VM_IMAGE":        "projects/cos-cloud/global/images/cos-stable-20260801",
		"INFERCRANE_GCP_WORKER_SECRET":   "infercrane-worker-key",
		"INFERCRANE_GCP_CONTAINER_IMAGE": "europe-docker.pkg.dev/acme/runtime:v1",
	} {
		t.Setenv(key, value)
	}
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("expected mutable GCP image failure, got %v", err)
	}
	t.Setenv("INFERCRANE_GCP_CONTAINER_IMAGE", "europe-docker.pkg.dev/acme/runtime@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	cfg, err := Load()
	if err != nil || !cfg.GCPEnabled() || cfg.GCPZone != "europe-west4-a" {
		t.Fatalf("cfg=%#v err=%v", cfg, err)
	}
	if cfg.GCPBootDiskGiB != 200 {
		t.Fatalf("unexpected safe GCP boot disk default: %d", cfg.GCPBootDiskGiB)
	}
	t.Setenv("INFERCRANE_GCP_BOOT_DISK_GIB", "10")
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "BOOT_DISK_GIB") {
		t.Fatalf("undersized GCP boot disk accepted: %v", err)
	}
	t.Setenv("INFERCRANE_GCP_BOOT_DISK_GIB", "200")
	t.Setenv("INFERCRANE_GCP_VM_IMAGE", "projects/cos-cloud/global/images/family/cos-stable")
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "image family") {
		t.Fatalf("expected mutable VM image family failure, got %v", err)
	}
}

func TestGCPArtifactDiskConfigurationIsExactAndBounded(t *testing.T) {
	t.Setenv("INFERCRANE_API_KEY", "secret")
	for key, value := range map[string]string{
		"INFERCRANE_GCP_PROJECT":               "acme-prod",
		"INFERCRANE_GCP_ZONE":                  "europe-west4-a",
		"INFERCRANE_GCP_SUBNET":                "private-runtime",
		"INFERCRANE_GCP_MACHINE_TYPE":          "g2-standard-4",
		"INFERCRANE_GCP_GPU":                   "nvidia-l4",
		"INFERCRANE_GCP_SERVICE_ACCOUNT":       "runtime@acme-prod.iam.gserviceaccount.com",
		"INFERCRANE_GCP_VM_IMAGE":              "projects/cos-cloud/global/images/cos-stable-20260801",
		"INFERCRANE_GCP_WORKER_SECRET":         "infercrane-worker-key",
		"INFERCRANE_GCP_CONTAINER_IMAGE":       "europe-docker.pkg.dev/acme/runtime@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"INFERCRANE_GCP_ARTIFACT_CACHE_POLICY": "required",
		"INFERCRANE_GCP_ARTIFACT_DISKS_JSON":   `{"Qwen/Qwen3-8B@0123456789abcdef0123456789abcdef01234567":"qwen3-8b-cache"}`,
	} {
		t.Setenv(key, value)
	}
	cfg, err := Load()
	if err != nil || cfg.GCPArtifactDisks["Qwen/Qwen3-8B@0123456789abcdef0123456789abcdef01234567"] != "qwen3-8b-cache" {
		t.Fatalf("cfg=%#v err=%v", cfg, err)
	}
	t.Setenv("INFERCRANE_GCP_ARTIFACT_DISKS_JSON", `{"Qwen/Qwen3-8B":"qwen-cache"}`)
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "immutable model identities") {
		t.Fatalf("mutable model identity accepted: %v", err)
	}
	t.Setenv("INFERCRANE_GCP_ARTIFACT_DISKS_JSON", `{"Qwen/Qwen3-8B@0123456789abcdef0123456789abcdef01234567":"Bad_Disk"}`)
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "disk names") {
		t.Fatalf("invalid disk name accepted: %v", err)
	}
	t.Setenv("INFERCRANE_GCP_ARTIFACT_DISKS_JSON", `{}`)
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "needs INFERCRANE_GCP_ARTIFACT_DISKS_JSON") {
		t.Fatalf("required empty mapping accepted: %v", err)
	}
}

func TestInitializeClientWritesPrivateConfigAndLoadClientUsesIt(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", root)
	t.Setenv("INFERCRANE_API_KEY", "")
	t.Setenv("INFERCRANE_URL", "")
	path, err := InitializeClient("https://control.example", "issued-control-plane-credential")
	if err != nil || path != filepath.Join(root, "infercrane", "config.json") {
		t.Fatalf("path=%q err=%v", path, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("config mode=%v", info.Mode().Perm())
	}
	config, err := LoadClient()
	if err != nil || config.ControlURL != "https://control.example" || config.APIKey != "issued-control-plane-credential" {
		t.Fatalf("config=%#v err=%v", config, err)
	}
}

func TestInitializeClientRejectsUnregisteredLocalCredentialGeneration(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if _, err := InitializeClient("https://control.example", ""); err == nil || !strings.Contains(err.Error(), "existing control-plane credential") {
		t.Fatalf("err=%v", err)
	}
}

func TestClientContextsCanBeSelectedWithoutExposingCredentials(t *testing.T) {
	t.Setenv("INFERCRANE_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	t.Setenv("INFERCRANE_API_KEY", "")
	t.Setenv("INFERCRANE_URL", "")
	if _, err := InitializeClientContext("staging", "https://staging.example", "staging-secret", true); err != nil {
		t.Fatal(err)
	}
	if _, err := InitializeClientContext("production", "https://production.example", "production-secret", false); err != nil {
		t.Fatal(err)
	}
	settings, err := ClientConfiguration()
	if err != nil || settings.Current != "staging" || len(settings.Contexts) != 2 {
		t.Fatalf("settings=%#v err=%v", settings, err)
	}
	if err = SelectClientContext("production"); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadClient()
	if err != nil || loaded.ControlURL != "https://production.example" || loaded.APIKey != "production-secret" {
		t.Fatalf("loaded=%#v err=%v", loaded, err)
	}
}

func TestLoadClientReadsLegacySingleContextConfiguration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	t.Setenv("INFERCRANE_CONFIG", path)
	t.Setenv("INFERCRANE_API_KEY", "")
	t.Setenv("INFERCRANE_URL", "")
	if err := os.WriteFile(path, []byte(`{"url":"https://legacy.example","api_key":"legacy-secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadClient()
	if err != nil || loaded.ControlURL != "https://legacy.example" || loaded.APIKey != "legacy-secret" {
		t.Fatalf("loaded=%#v err=%v", loaded, err)
	}
}

func TestOptimizationPricesAcceptOwnedClusterRateCardOnlyForKubernetes(t *testing.T) {
	window := `"observed_at":"2026-11-12T10:00:00Z","valid_until":"2026-12-12T10:00:00Z"`
	t.Setenv("INFERCRANE_OPTIMIZATION_PRICES_JSON", `[{"cloud":"kubernetes","gpu":"LOCAL-CPU","replicas":1,"hourly_usd":0.5,"currency":"USD","source":"operator-rate-card/poc-2026-11","authority":"account_contract","cost_scope":"instance_total",`+window+`}]`)
	prices, err := envOptimizationPrices("INFERCRANE_OPTIMIZATION_PRICES_JSON")
	if err != nil || len(prices) != 1 || prices[0].Authority != "account_contract" || prices[0].CostScope != "instance_total" {
		t.Fatalf("owned-cluster rate card was not accepted: prices=%+v err=%v", prices, err)
	}
	rejected := map[string]string{
		"rate card for a cloud with a provider price API": `[{"cloud":"aws","region":"eu-central-1","gpu":"L40S","replicas":1,"hourly_usd":2.1,"currency":"USD","source":"contract","authority":"account_contract","cost_scope":"instance_total",` + window + `}]`,
		"rate card without a complete instance price":     `[{"cloud":"kubernetes","gpu":"LOCAL-CPU","replicas":1,"hourly_usd":0.5,"currency":"USD","source":"contract","authority":"account_contract",` + window + `}]`,
		"provider authority declared by hand":             `[{"cloud":"kubernetes","gpu":"LOCAL-CPU","replicas":1,"hourly_usd":0.5,"currency":"USD","source":"contract","authority":"provider_api","cost_scope":"instance_total",` + window + `}]`,
		"invoice authority declared by hand":              `[{"cloud":"kubernetes","gpu":"LOCAL-CPU","replicas":1,"hourly_usd":0.5,"currency":"USD","source":"contract","authority":"measured_invoice","cost_scope":"instance_total",` + window + `}]`,
		"unknown cost scope":                              `[{"cloud":"kubernetes","gpu":"LOCAL-CPU","replicas":1,"hourly_usd":0.5,"currency":"USD","source":"contract","cost_scope":"accelerator_plus",` + window + `}]`,
	}
	for name, raw := range rejected {
		t.Setenv("INFERCRANE_OPTIMIZATION_PRICES_JSON", raw)
		if _, err := envOptimizationPrices("INFERCRANE_OPTIMIZATION_PRICES_JSON"); err == nil {
			t.Fatalf("%s was accepted", name)
		}
	}
	t.Setenv("INFERCRANE_OPTIMIZATION_PRICES_JSON", `[{"cloud":"aws","region":"eu-central-1","gpu":"L40S","replicas":1,"hourly_usd":2.1,"currency":"USD","source":"aws-price-list/2026-08-24",`+window+`}]`)
	prices, err = envOptimizationPrices("INFERCRANE_OPTIMIZATION_PRICES_JSON")
	if err != nil || prices[0].Authority != "unknown" || prices[0].CostScope != "unknown" {
		t.Fatalf("plain manual price did not stay advisory: prices=%+v err=%v", prices, err)
	}
}

func TestReplayPromptCorpusFileIsOptionalAndAbsolute(t *testing.T) {
	t.Setenv("INFERCRANE_API_KEY", "secret")
	config, err := Load()
	if err != nil || config.ReplayPromptCorpusFile != "" {
		t.Fatalf("a prompt corpus was configured by default: %q err=%v", config.ReplayPromptCorpusFile, err)
	}
	t.Setenv("INFERCRANE_REPLAY_PROMPT_CORPUS_FILE", "corpus.json")
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "INFERCRANE_REPLAY_PROMPT_CORPUS_FILE") {
		t.Fatalf("a relative prompt corpus path was accepted: %v", err)
	}
	t.Setenv("INFERCRANE_REPLAY_PROMPT_CORPUS_FILE", "/etc/infercrane/corpus.json")
	if config, err = Load(); err != nil || config.ReplayPromptCorpusFile != "/etc/infercrane/corpus.json" {
		t.Fatalf("config=%q err=%v", config.ReplayPromptCorpusFile, err)
	}
}

func TestHostedAbuseLimitsDefaultToZeroAndAreBounded(t *testing.T) {
	t.Setenv("INFERCRANE_API_KEY", "secret")
	config, err := Load()
	if err != nil || config.HostedModelAPIRequestsPerMinute != 0 || config.HostedModelAPIConcurrentRequests != 0 || config.HostedSignupsPerMinute != 0 || config.HostedSignupsPerUserPerHour != 0 {
		t.Fatalf("defaults config=%+v err=%v", config, err)
	}
	t.Setenv("INFERCRANE_HOSTED_MODEL_API_REQUESTS_PER_MINUTE", "600")
	t.Setenv("INFERCRANE_HOSTED_MODEL_API_CONCURRENT_REQUESTS", "64")
	t.Setenv("INFERCRANE_HOSTED_SIGNUPS_PER_MINUTE", "40")
	t.Setenv("INFERCRANE_HOSTED_SIGNUP_BURST", "100")
	t.Setenv("INFERCRANE_HOSTED_SIGNUPS_PER_USER_PER_HOUR", "10")
	if config, err = Load(); err != nil || config.HostedModelAPIRequestsPerMinute != 600 || config.HostedModelAPIConcurrentRequests != 64 || config.HostedSignupsPerMinute != 40 || config.HostedSignupBurst != 100 || config.HostedSignupsPerUserPerHour != 10 {
		t.Fatalf("configured=%+v err=%v", config, err)
	}
	t.Setenv("INFERCRANE_HOSTED_SIGNUPS_PER_MINUTE", "-1")
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "INFERCRANE_HOSTED_SIGNUPS_PER_MINUTE") {
		t.Fatalf("negative limit accepted: %v", err)
	}
}
