package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/infercrane/infercrane/internal/acceleratorlab"
	"github.com/infercrane/infercrane/internal/accounting"
	"github.com/infercrane/infercrane/internal/admission"
	"github.com/infercrane/infercrane/internal/agentprotocol"
	"github.com/infercrane/infercrane/internal/agentrelay"
	"github.com/infercrane/infercrane/internal/alert"
	"github.com/infercrane/infercrane/internal/artifact"
	"github.com/infercrane/infercrane/internal/artifactcache"
	"github.com/infercrane/infercrane/internal/asyncinference"
	"github.com/infercrane/infercrane/internal/authn"
	"github.com/infercrane/infercrane/internal/autoscale"
	"github.com/infercrane/infercrane/internal/benchmark"
	"github.com/infercrane/infercrane/internal/brezelexecutor"
	"github.com/infercrane/infercrane/internal/brezelsandbox"
	"github.com/infercrane/infercrane/internal/clilogin"
	"github.com/infercrane/infercrane/internal/computeconnection"
	"github.com/infercrane/infercrane/internal/config"
	"github.com/infercrane/infercrane/internal/contextpassport"
	"github.com/infercrane/infercrane/internal/controlapi"
	"github.com/infercrane/infercrane/internal/curatedrecipe"
	"github.com/infercrane/infercrane/internal/doctor"
	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/engineingress"
	"github.com/infercrane/infercrane/internal/enginetelemetry"
	"github.com/infercrane/infercrane/internal/external"
	"github.com/infercrane/infercrane/internal/gateway"
	"github.com/infercrane/infercrane/internal/huggingfacesearch"
	"github.com/infercrane/infercrane/internal/integration"
	"github.com/infercrane/infercrane/internal/managedbilling"
	"github.com/infercrane/infercrane/internal/managedsandbox"
	"github.com/infercrane/infercrane/internal/modelapicatalog"
	"github.com/infercrane/infercrane/internal/modelapirouting"
	"github.com/infercrane/infercrane/internal/modelcheck"
	"github.com/infercrane/infercrane/internal/notification"
	"github.com/infercrane/infercrane/internal/openrouterprovider"
	"github.com/infercrane/infercrane/internal/operations"
	"github.com/infercrane/infercrane/internal/optimizationcampaign"
	"github.com/infercrane/infercrane/internal/optimizationcapability"
	"github.com/infercrane/infercrane/internal/optimizationreport"
	"github.com/infercrane/infercrane/internal/passport"
	"github.com/infercrane/infercrane/internal/performanceprofile"
	"github.com/infercrane/infercrane/internal/planning"
	"github.com/infercrane/infercrane/internal/priceingest"
	"github.com/infercrane/infercrane/internal/pricewithheld"
	"github.com/infercrane/infercrane/internal/pricing"
	"github.com/infercrane/infercrane/internal/provideridentity"
	"github.com/infercrane/infercrane/internal/provision"
	"github.com/infercrane/infercrane/internal/qualitycheck"
	"github.com/infercrane/infercrane/internal/readiness"
	"github.com/infercrane/infercrane/internal/reconcile"
	"github.com/infercrane/infercrane/internal/replay"
	"github.com/infercrane/infercrane/internal/requestquota"
	"github.com/infercrane/infercrane/internal/router"
	"github.com/infercrane/infercrane/internal/routes"
	runtimeadapter "github.com/infercrane/infercrane/internal/runtime"
	"github.com/infercrane/infercrane/internal/runtimecontract"
	"github.com/infercrane/infercrane/internal/sandboxprovider"
	"github.com/infercrane/infercrane/internal/secretcipher"
	"github.com/infercrane/infercrane/internal/secrets"
	"github.com/infercrane/infercrane/internal/servingcontract"
	"github.com/infercrane/infercrane/internal/spec"
	"github.com/infercrane/infercrane/internal/store"
	"github.com/infercrane/infercrane/internal/supplieradapter"
	"github.com/infercrane/infercrane/internal/support"
	"github.com/infercrane/infercrane/internal/workercredential"
	"github.com/infercrane/infercrane/internal/workflows"
)

func readinessState(ready bool) string {
	if ready {
		return "ready"
	}
	return "connection-required"
}

func readinessReason(ready bool, missing string) string {
	if ready {
		return ""
	}
	return missing
}

func skyPilotAdapter(cloud string) string {
	if cloud == "runpod" {
		return "skypilot"
	}
	return "skypilot-" + cloud
}

// registerSkyPilotPlanningCandidates exposes validated declarations to the
// side-effect-free planning catalog. Credential evidence is deliberately not
// consulted here: it gates executable backends and probes, not whether a user
// can compare a provider and receive connection remediation.
func registerSkyPilotPlanningCandidates(registry *integration.Registry, manifests []config.SkyPilotProvider) error {
	compatibility := registry.Snapshot().Compatibility
	compatibilitySeen := make(map[string]struct{}, len(compatibility))
	for _, entry := range compatibility {
		compatibilitySeen[entry.Runtime+"\x00"+entry.Adapter+"\x00"+string(entry.Mode)] = struct{}{}
	}
	for _, manifest := range manifests {
		adapter := skyPilotAdapter(manifest.Cloud)
		if manifest.Cloud != "runpod" {
			if err := registry.RegisterProvider(integration.SkyPilotProviderProfile(manifest.Cloud, adapter)); err != nil {
				return fmt.Errorf("register SkyPilot provider %q: %w", manifest.Cloud, err)
			}
		}
		for _, runtimeName := range manifest.Runtimes {
			key := runtimeName + "\x00" + adapter + "\x00" + string(integration.ElasticMode)
			if _, exists := compatibilitySeen[key]; exists {
				continue
			}
			compatibility = append(compatibility, integration.RuntimeCompatibility{Runtime: runtimeName, Adapter: adapter, Cloud: manifest.Cloud, Mode: integration.ElasticMode, State: integration.QualificationRegistered, Reason: "portable lifecycle is registered; real tuple qualification remains required"})
			compatibilitySeen[key] = struct{}{}
		}
	}
	if len(manifests) == 0 {
		return nil
	}
	if err := registry.SetCompatibility(compatibility...); err != nil {
		return fmt.Errorf("register SkyPilot runtime compatibility: %w", err)
	}
	return nil
}

// dynamoRuntimes are the runtimes a Dynamo graph can run.
var dynamoRuntimes = []string{"vllm", "sglang"}

// configuredDynamoRuntimes are the runtimes this control plane runs Dynamo
// graphs with: each one with a complete image digest and version pair.
func configuredDynamoRuntimes(cfg config.Config) []string {
	var runtimes []string
	for _, runtimeName := range dynamoRuntimes {
		if cfg.DynamoRuntimeEnabled(runtimeName) {
			runtimes = append(runtimes, runtimeName)
		}
	}
	return runtimes
}

// configureDynamoPlanning tells the planner and the control API which
// runtimes this control plane runs Dynamo graphs with, the same ones it
// registers Dynamo backends for, and the settings that configure each. A
// proposal for provider kubernetes then offers a kubernetes-dynamo setup only
// where one can run. It records them also when none is configured, so a
// request that names kubernetes-dynamo for a runtime without an image is
// warned in its proposal and refused before it deploys.
func configureDynamoPlanning(registry *integration.Registry, cfg config.Config) error {
	settings := make(map[string][]string, len(dynamoRuntimes))
	for _, runtimeName := range dynamoRuntimes {
		settings[runtimeName] = config.DynamoRuntimeSettings(runtimeName)
	}
	if err := registry.ConfigurePrerequisite("kubernetes-dynamo", settings, configuredDynamoRuntimes(cfg)...); err != nil {
		return fmt.Errorf("configure Dynamo planning: %w", err)
	}
	return nil
}

func computeProviderInventory(cfg config.Config, configuredSkyPilotProviders []config.SkyPilotProvider) []controlapi.ComputeProvider {
	providers := []controlapi.ComputeProvider{
		{ID: "runpod", Label: "RunPod", Mode: "control-plane", State: readinessState(cfg.RunPodAPIKey != ""), Reason: readinessReason(cfg.RunPodAPIKey != "", "RUNPOD_API_KEY is not configured")},
		{ID: "aws", Label: "AWS", Mode: "BYOC", State: readinessState(cfg.AWSEnabled()), Reason: readinessReason(cfg.AWSEnabled(), "AWS workload identity is not configured")},
		{ID: "gcp", Label: "Google Cloud", Mode: "BYOC", State: readinessState(cfg.GCPEnabled()), Reason: readinessReason(cfg.GCPEnabled(), "GCP project and workload identity are not configured")},
		{ID: "kubernetes", Label: "Kubernetes", Mode: "BYOC", State: readinessState(cfg.KubernetesEnabled()), Reason: readinessReason(cfg.KubernetesEnabled(), "Kubernetes context is not configured")},
	}
	configured := make(map[string]struct{}, len(configuredSkyPilotProviders))
	for _, manifest := range configuredSkyPilotProviders {
		configured[manifest.Cloud] = struct{}{}
	}
	for _, manifest := range cfg.SkyPilotProviders {
		_, credentialsConfigured := configured[manifest.Cloud]
		executable := credentialsConfigured && cfg.SkyPilotAPI != "disabled"
		reason := "provider credential environment references are not configured"
		if credentialsConfigured && cfg.SkyPilotAPI == "disabled" {
			reason = "SkyPilot execution is disabled"
		}
		found := false
		for index := range providers {
			if providers[index].ID != manifest.Cloud {
				continue
			}
			// A declaration may add a second adapter for a native provider. It
			// can upgrade readiness when executable, but must not downgrade an
			// already-ready native connection when its own credentials are absent.
			if executable {
				providers[index].State, providers[index].Reason = "ready", ""
				if providers[index].Mode != "control-plane" {
					providers[index].Mode = "SkyPilot"
				}
			}
			found = true
			break
		}
		if found {
			continue
		}
		label := manifest.Label
		if label == "" {
			label = manifest.Cloud
		}
		providers = append(providers, controlapi.ComputeProvider{ID: manifest.Cloud, Label: label, Mode: "SkyPilot", State: readinessState(executable), Reason: readinessReason(executable, reason)})
	}
	return providers
}

var version = "2.3.1"

const controlPlaneProtocolMin, controlPlaneProtocolMax = 1, 2

func loadPassportSigningKey(path string) (ed25519.PrivateKey, error) {
	if path == "" {
		return nil, nil
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("inspect passport signing key: %w", err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("passport signing key file must not be accessible by group or others")
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read passport signing key: %w", err)
	}
	key, err := passport.DecodePrivateKey(strings.TrimSpace(string(body)))
	if err != nil {
		return nil, err
	}
	return key, nil
}

// builtinQualitySigner returns the key that signs InferCrane-run quality
// evidence: the passport signing key when one is configured, otherwise a key
// generated for this process. A generated key still makes every row
// verifiable, but its key ID changes on restart.
func builtinQualitySigner(passportKey ed25519.PrivateKey, logger *slog.Logger) (ed25519.PrivateKey, error) {
	if len(passportKey) == ed25519.PrivateKeySize {
		return passportKey, nil
	}
	_, key, err := passport.GenerateKey()
	if err != nil {
		return nil, fmt.Errorf("generate built-in quality evidence key: %w", err)
	}
	logger.Info("built-in quality evidence is signed with a key generated for this process; set INFERCRANE_PASSPORT_SIGNING_KEY_FILE for a stable key ID")
	return key, nil
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		writeCLIError(os.Stderr, os.Args[1:], err)
		os.Exit(2)
	}
}

func writeCLIError(w io.Writer, args []string, err error) {
	jsonOutput := false
	for index, arg := range args {
		if arg == "--output=json" || arg == "-output=json" || ((arg == "--output" || arg == "-output") && index+1 < len(args) && args[index+1] == "json") {
			jsonOutput = true
			break
		}
	}
	if !jsonOutput {
		t := plainTheme
		if file, ok := w.(*os.File); ok {
			t = themeFor(file, "")
		}
		renderHumanError(w, t, err)
		return
	}
	detail := map[string]any{"code": "client_error", "category": "client", "message": err.Error(), "retryable": false, "remediation": "Correct the command or check the current state before retrying."}
	var watcherErr *WatcherStoppedError
	if errors.As(err, &watcherErr) {
		code, message := "operation_watch_interrupted", "Operation watch stopped; the operation keeps running in the control plane."
		if errors.Is(watcherErr.Cause, context.DeadlineExceeded) {
			code, message = "operation_watch_timeout", "Wait timeout reached; the operation keeps running in the control plane."
		}
		detail = map[string]any{
			"code": code, "category": "operation", "message": message, "retryable": true,
			"remediation": "Resume with: infercrane operation watch " + watcherErr.OperationID + "; cancel only if intended: infercrane operation cancel " + watcherErr.OperationID,
		}
	}
	var controlErr *ControlError
	if errors.As(err, &controlErr) {
		detail = map[string]any{"code": controlErr.Code, "category": controlErr.Category, "message": controlErr.Message, "retryable": controlErr.Retryable, "remediation": controlErr.Remediation, "status": controlErr.StatusCode}
		if controlErr.RequestID != "" {
			detail["request_id"] = controlErr.RequestID
		}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"error": detail})
}
func run(ctx context.Context, args []string) error {
	args, err := applyGlobalFlags(args)
	if err != nil {
		return err
	}
	root := newRootCommand(ctx)
	root.SetArgs(args)
	return root.Execute()
}

func runLegacy(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("a command is required")
	}
	switch args[0] {
	case "version", "--version":
		return versionCommand(args[1:])
	case "init":
		return initCommand(args[1:])
	case "login":
		return loginCommand(ctx, args[1:])
	case "logout":
		return logoutCommand(ctx, args[1:])
	case "open":
		return openCommand(ctx, args[1:])
	case "auth":
		if len(args) > 1 && args[1] == "login" {
			return loginCommand(ctx, args[2:])
		}
		if len(args) > 1 && args[1] == "logout" {
			return logoutCommand(ctx, args[2:])
		}
	case "whoami":
		args = append([]string{"auth", "status"}, args[1:]...)
	case "context":
		return contextCommand(args[1:])
	case "workload":
		return workloadCommand(ctx, args[1:])
	case "evaluation":
		return evaluationCommand(ctx, args[1:])
	}
	if args[0] == "training" && len(args) > 1 && (args[1] == "keygen" || args[1] == "sign" || args[1] == "verify") {
		return trainingCommand(ctx, config.Config{}, args[1:])
	}
	if args[0] == "passport" && len(args) > 1 && (args[1] == "keygen" || args[1] == "verify") {
		return passportCommand(ctx, config.Config{}, args[1:])
	}
	if args[0] == "optimize" {
		return optimizeCommand(ctx, args[1:])
	}
	if args[0] == "results" {
		return resultsCommand(ctx, args[1:])
	}
	if args[0] == "report" {
		return reportCommand(ctx, args[1:])
	}
	if args[0] == "proof" {
		// Runs on this machine against endpoints you run: no sign-in.
		return proofCommand(ctx, args[1:])
	}
	if args[0] == "discover" {
		return discoverCommand(ctx, args[1:])
	}
	if args[0] == "agent" {
		return agentCommand(ctx, args[1:])
	}
	if args[0] == "models" && (len(args) == 1 || args[1] != "check" && args[1] != "import" && args[1] != "adapter-check") {
		// The catalog is built into the CLI: browsing it needs no sign-in.
		return modelsCommand(args[1:])
	}
	if args[0] == "profile" && profileIsLocal(args[1:]) {
		// Analyzing without recording needs no control plane or sign-in.
		return profileCommand(ctx, config.Config{}, args[1:])
	}
	if !isPublicCommand(args[0]) {
		return fmt.Errorf("unknown command %q", args[0])
	}
	if args[0] == "serve" {
		cfg, err := config.Load()
		if err != nil {
			return err
		}
		s, err := store.Open(ctx, cfg.DatabaseURL, store.Options{MaxOpenConns: cfg.DatabaseMaxOpen, MaxIdleConns: cfg.DatabaseMaxIdle})
		if err != nil {
			return err
		}
		defer s.Close()
		return serve(ctx, cfg, s)
	}
	if args[0] == "doctor" && (len(args) == 1 || strings.HasPrefix(args[1], "-")) {
		// doctor reports a missing sign-in as a check of its own.
		cfg, err := loadDoctorConfig()
		if err != nil {
			return err
		}
		return doctorCommand(ctx, cfg, args[1:])
	}
	cfg, err := config.LoadClient()
	if err != nil {
		return err
	}
	switch args[0] {
	case "plan":
		return planCommand(ctx, cfg, args[1:])
	case "doctor":
		return doctorCommand(ctx, cfg, args[1:])
	case "connect":
		return connectCommand(ctx, cfg, args[1:])
	case "adopt":
		return adoptCommand(ctx, cfg, args[1:])
	case "alert":
		return alertCommand(ctx, cfg, args[1:])
	case "admission":
		return admissionCommand(ctx, cfg, args[1:])
	case "async":
		return asyncCommand(ctx, cfg, args[1:])
	case "ui":
		return uiCommand(ctx, cfg, args[1:])
	case "mcp":
		return mcpCommand(ctx, cfg, args[1:])
	case "observe":
		return observeCommand(ctx, cfg, args[1:])
	case "telemetry":
		return telemetryCommand(ctx, cfg, args[1:])
	case "profile":
		return profileCommand(ctx, cfg, args[1:])
	case "inbox":
		return inboxCommand(ctx, cfg, args[1:])
	case "deploy":
		return deployAPICommand(ctx, cfg, "deploy", args[1:])
	case "apply":
		return deployAPICommand(ctx, cfg, "apply", args[1:])
	case "delete":
		return deleteAPICommand(ctx, cfg, args[1:])
	case "deployments":
		return listDeployments(ctx, cfg, args[1:])
	case "endpoints":
		return endpointCommand(ctx, cfg, append([]string{"list"}, args[1:]...))
	case "endpoint":
		return endpointCommand(ctx, cfg, args[1:])
	case "environment":
		return environmentCommand(ctx, cfg, args[1:])
	case "logical-model":
		return logicalModelCommand(ctx, cfg, args[1:])
	case "status":
		return statusCommand(ctx, cfg, args[1:])
	case "events":
		return eventsCommand(ctx, cfg, args[1:])
	case "logs":
		return logsCommand(ctx, cfg, args[1:])
	case "auth":
		return authCommand(ctx, cfg, args[1:])
	case "request":
		return requestCommand(ctx, cfg, args[1:])
	case "inspect":
		return inspectCommand(ctx, cfg, args[1:])
	case "explain":
		return explainCommand(ctx, cfg, args[1:])
	case "rollout":
		return rolloutCommand(ctx, cfg, args[1:])
	case "operation":
		return operationCommand(ctx, cfg, args[1:])
	case "target":
		return targetAPICommand(ctx, cfg, args[1:])
	case "provider":
		return providerCommand(ctx, cfg, args[1:])
	case "model-api":
		return modelAPICommand(ctx, cfg, args[1:])
	case "orphans":
		return orphanAPICommand(ctx, cfg, args[1:])
	case "integrations":
		return integrationsCommand(ctx, cfg, args[1:])
	case "system":
		return systemCommand(ctx, cfg, args[1:])
	case "route":
		return routeAPICommand(ctx, cfg, args[1:])
	case "tenant":
		return tenantAPICommand(ctx, cfg, args[1:])
	case "principal":
		return principalAPICommand(ctx, cfg, args[1:])
	case "secret":
		return secretAPICommand(ctx, cfg, args[1:])
	case "external":
		return externalAPICommand(ctx, cfg, args[1:])
	case "benchmark":
		return benchmarkCommand(ctx, cfg, args[1:])
	case "replay":
		return replayCommand(ctx, cfg, args[1:])
	case "data":
		return dataCommand(ctx, cfg, args[1:])
	case "migrate":
		return migrateCommand(ctx, cfg, args[1:])
	case "capacity":
		return capacityCommand(ctx, cfg, args[1:])
	case "artifact":
		return artifactCommand(ctx, cfg, args[1:])
	case "sandbox":
		return sandboxCommand(ctx, cfg, args[1:])
	case "training":
		return trainingCommand(ctx, cfg, args[1:])
	case "finops":
		return finOpsCommand(ctx, cfg, args[1:])
	case "autopilot":
		return autopilotCommand(ctx, cfg, args[1:])
	case "session":
		return sessionCommand(ctx, cfg, args[1:])
	case "burst":
		return burstCommand(ctx, cfg, args[1:])
	case "recipe":
		return recipeCommand(ctx, cfg, args[1:])
	case "recipes":
		return recipesCommand(ctx, cfg, args[1:])
	case "start":
		return startCommand(ctx, cfg, args[1:])
	case "models":
		if len(args) > 1 && args[1] == "check" {
			return modelsCheckCommand(ctx, cfg, args[2:])
		}
		if len(args) > 1 && args[1] == "import" {
			return modelsImportCommand(ctx, cfg, args[2:])
		}
		if len(args) > 1 && args[1] == "adapter-check" {
			return modelsAdapterCheckCommand(ctx, cfg, args[2:])
		}
		// Browsing the catalog returned before sign-in, above.
	case "lab":
		return labCommand(ctx, cfg, args[1:])
	case "passport":
		return passportCommand(ctx, cfg, args[1:])
	case "recommend":
		return recommendCommand(ctx, cfg, args[1:])
	case "slo":
		return sloCommand(ctx, cfg, args[1:])
	}
	return fmt.Errorf("command %q is unavailable in this build", args[0])
}
func initCommand(args []string) error {
	fs := newFlagSet("init")
	controlURL := fs.String("url", "", "control-plane URL, such as https://api.infercrane.com for the hosted service (default: INFERCRANE_CONTROL_URL or INFERCRANE_URL)")
	apiKey := fs.String("api-key", "", "existing control-plane credential (prefer INFERCRANE_API_KEY to avoid shell history)")
	contextName := fs.String("context", "default", "context name")
	skipCheck := fs.Bool("skip-check", false, "store configuration without validating the control plane")
	output := fs.String("output", "human", "human or json")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *output != "human" && *output != "json" {
		return errors.New("--output must be human or json")
	}
	if *controlURL == "" {
		*controlURL, _ = config.ClientURLFromEnvironment()
	}
	if *controlURL == "" {
		// init stores a key it did not get from a sign-in to this control
		// plane, so it never sends one to the hosted service unasked.
		return errors.New("init needs the control plane: pass --url (https://api.infercrane.com for the hosted service) or set INFERCRANE_URL")
	}
	credential := *apiKey
	if credential == "" {
		credential = os.Getenv("INFERCRANE_API_KEY")
	}
	if credential == "" {
		return errors.New("an existing control-plane credential is required; pass --api-key or set INFERCRANE_API_KEY")
	}
	if !*skipCheck {
		var identity struct {
			Principal map[string]any `json:"principal"`
		}
		if err := controlJSON(context.Background(), config.Config{ControlURL: *controlURL, APIKey: credential}, http.MethodGet, "/api/v1/whoami", "", nil, &identity); err != nil {
			return fmt.Errorf("validate control-plane connection: %w (use --skip-check only when intentionally configuring an offline control plane)", err)
		}
	}
	path, err := config.InitializeClientContext(*contextName, *controlURL, credential, true)
	if err != nil {
		return err
	}
	result := map[string]any{"config_path": path, "context": *contextName, "control_url": *controlURL, "credential_stored": true}
	switch *output {
	case "json":
		encoded, _ := json.MarshalIndent(result, "", "  ")
		fmt.Println(string(encoded))
	case "human":
		fmt.Printf("InferCrane configured\nContext        %s\nControl plane  %s\nConfig         %s\nCredential     existing credential stored with mode 0600\n", *contextName, *controlURL, path)
	}
	return nil
}

func planCommand(ctx context.Context, cfg config.Config, args []string) error {
	const usage = "usage: infercrane plan MODEL [--name NAME] [--targets TARGETS | --cloud CLOUD --gpu GPU] [--output human|json]"
	model, err := commandSubject(args, 0, usage)
	if err != nil {
		return err
	}
	fs := newFlagSet("plan")
	name := fs.String("name", "", "deployment name")
	targets := fs.String("targets", "", "comma-separated existing targets")
	cloud := fs.String("cloud", "", "provider cloud")
	backend := fs.String("backend", "", "serving backend; use dynamo for a managed Dynamo graph")
	providerAdapter := fs.String("provider-adapter", "", "provider adapter profile (advanced)")
	gpu := fs.String("gpu", "", "GPU")
	gpuCount := fs.Int("gpu-count", 1, "GPUs allocated to each runtime replica")
	region := fs.String("region", "", "region")
	runtimeEngine := fs.String("runtime", "vllm", "runtime engine: vllm or sglang")
	computeMode := fs.String("compute", "elastic", "compute mode: elastic or serverless")
	minReplicas := fs.Int("min", 1, "minimum replicas")
	maxReplicas := fs.Int("max", 1, "maximum replicas")
	output := fs.String("output", "human", "human or json")
	if err := parseFlagsOnly(fs, args[1:], usage); err != nil {
		return err
	}
	if err := validateOutput(*output); err != nil {
		return err
	}
	minExplicit, gpuCountExplicit := false, false
	fs.Visit(func(item *flag.Flag) {
		switch item.Name {
		case "min":
			minExplicit = true
		case "gpu-count":
			gpuCountExplicit = true
		}
	})
	if *computeMode == "serverless" && !minExplicit {
		*minReplicas = 0
	}
	in := planning.Input{Name: *name, Model: model, Runtime: *runtimeEngine, ComputeMode: *computeMode, Cloud: *cloud, ProviderAdapter: *providerAdapter, GPU: *gpu, GPUCount: *gpuCount, Region: *region, MinReplicas: *minReplicas, MaxReplicas: *maxReplicas}
	if ext := filepath.Ext(model); ext == ".yaml" || ext == ".yml" {
		file, err := spec.Load(model)
		if err != nil {
			return err
		}
		if *name != "" || *targets != "" || *cloud != "" || *backend != "" || *providerAdapter != "" || *gpu != "" || gpuCountExplicit || *region != "" || *runtimeEngine != "vllm" {
			return errors.New("deployment YAML cannot be combined with deployment flags")
		}
		in = planning.Input{Name: file.Name, Model: file.Model.ID, ModelRevision: file.Model.Revision, ComputeMode: file.Compute.Mode, Cloud: file.Provider.Cloud, ProviderAdapter: file.Provider.Adapter,
			GPU: file.Resources.GPU, GPUCount: file.Resources.GPUCount, Region: file.Provider.Region, Runtime: file.Runtime.Engine,
			RuntimeVersion: file.Runtime.Version, RuntimeArgs: file.Runtime.Args, RuntimeEnv: file.Runtime.Env, Routing: file.Routing.Strategy,
			MinReplicas: file.Scaling.MinReplicas, MaxReplicas: file.Scaling.MaxReplicas, Serving: file.Serving}
	} else if *targets != "" {
		if *computeMode == "serverless" {
			return errors.New("--compute serverless cannot be combined with --targets")
		}
		if gpuCountExplicit {
			return errors.New("--gpu-count applies only to provisioned capacity and cannot be combined with --targets")
		}
		in.Targets = splitTargets(*targets)
	}
	if *backend != "" {
		if *backend != servingcontract.BackendDynamo {
			return errors.New("--backend currently supports dynamo; omit it for the standard provider path")
		}
		if *targets != "" || *computeMode != "elastic" || (*cloud != "" && *cloud != "kubernetes") || (*providerAdapter != "" && *providerAdapter != "kubernetes-dynamo") {
			return errors.New("--backend dynamo requires elastic Kubernetes capacity and cannot be combined with targets or another provider adapter")
		}
		if *gpu == "" {
			return errors.New("--backend dynamo requires --gpu; InferCrane will not guess cluster GPU labels")
		}
		in.Cloud, in.ProviderAdapter, in.MinReplicas, in.MaxReplicas = "kubernetes", "kubernetes-dynamo", 1, 1
		in.Serving = servingcontract.Topology{Backend: servingcontract.BackendDynamo, Profile: "baseline", Mode: servingcontract.ModeAggregated, Routing: servingcontract.RoutingDirect, Worker: servingcontract.Pool{Replicas: 1, TensorParallelism: 1}}
	}
	if len(in.Targets) == 0 && in.Cloud == "" && in.GPU == "" {
		in.Cloud, in.GPU = support.DefaultCloud, support.DefaultGPU
	}
	p, err := planning.Build(in)
	if err != nil {
		return err
	}
	current, lookupErr := fetchDeployment(ctx, cfg, p.Name)
	if lookupErr == nil {
		activeNumber := 0
		activeSpec := domain.DeploymentRevisionSpec{}
		for _, revision := range current.Revisions {
			if revision.ID == current.Deployment.ActiveRevisionID {
				activeNumber = revision.Number
				if len(revision.Spec) > 0 {
					if err := json.Unmarshal(revision.Spec, &activeSpec); err != nil {
						return fmt.Errorf("decode active revision for plan: %w", err)
					}
				}
				break
			}
		}
		p = planning.Compare(p, planning.Current{Model: current.Deployment.Model, Runtime: current.Deployment.Runtime, Routing: current.Deployment.RoutingStrategy, ComputeMode: activeSpec.ComputeMode, Cloud: activeSpec.Cloud, ProviderAdapter: activeSpec.ProviderAdapter, GPU: activeSpec.GPU, GPUCount: activeSpec.GPUCount, Region: activeSpec.Region, MinReplicas: current.Deployment.MinReplicas, MaxReplicas: current.Deployment.MaxReplicas, ActiveRevision: current.Deployment.ActiveRevisionID, ActiveRevisionNumber: activeNumber, Serving: activeSpec.Serving})
	} else {
		var controlErr *ControlError
		if !errors.As(lookupErr, &controlErr) || controlErr.Code != "not_found" {
			return fmt.Errorf("read current deployment for plan: %w", lookupErr)
		}
	}
	if p.Mode == "provisioned" {
		var response struct {
			Capacity []domain.CapacitySummary `json:"capacity"`
		}
		if evidenceErr := controlJSON(ctx, cfg, http.MethodGet, "/api/v1/capacity/intelligence?window_seconds=2592000", "", nil, &response); evidenceErr == nil {
			evidence := make([]planning.CapacityEvidence, 0, len(response.Capacity))
			for _, row := range response.Capacity {
				stages := make([]planning.StageEstimate, 0, len(row.StartupStages))
				for _, stage := range row.StartupStages {
					stages = append(stages, planning.StageEstimate{Name: stage.Name, SuccessfulSamples: stage.SuccessfulSamples, EstimateP50Seconds: stage.P50Seconds, EstimateP95Seconds: stage.P95Seconds})
				}
				evidence = append(evidence, planning.CapacityEvidence{Provider: row.Provider, Runtime: row.Runtime, RuntimeVersion: row.RuntimeVersion, RuntimeArgsDigest: row.RuntimeArgsDigest, ModelIdentity: row.ModelIdentity, ComputeMode: row.ComputeMode, Region: row.Region, GPU: row.GPU, GPUCount: row.GPUCount, Attempts: row.Attempts, Succeeded: row.Succeeded, Pending: row.Pending, SuccessRate: row.SuccessRate, DurationP50Seconds: row.DurationP50Seconds, DurationP95Seconds: row.DurationP95Seconds, StartupStages: stages})
			}
			p = planning.ApplyCapacityEvidence(p, evidence)
		}
	}
	switch *output {
	case "json":
		encoded, err := json.MarshalIndent(p, "", "  ")
		if err != nil {
			return err
		}
		fmt.Println(string(encoded))
	case "human":
		fmt.Printf("Deployment plan: %s\nModel:           %s\nMode:            %s\nRuntime:         %s\nRouting:         %s\n\n", p.Name, p.Model, p.Mode, p.Runtime, p.Routing)
		for _, change := range p.Changes {
			fmt.Printf("%-15s %s -> %s\n", change.Field, change.Before, change.After)
		}
		if len(p.Changes) > 0 {
			fmt.Println()
		}
		for _, action := range p.Actions {
			symbol := "+"
			if action.Kind == "drain" || action.Kind == "terminate" {
				symbol = "-"
			} else if action.Kind == "noop" {
				symbol = "="
			}
			fmt.Printf("%s %s\n", symbol, action.Summary)
		}
		for _, warning := range p.Warnings {
			fmt.Printf("\nWarning: %s\n", warning)
		}
		fmt.Printf("\nReadiness: %s — %s\n", p.Readiness.EstimateStatus, p.Readiness.Reason)
		if p.Readiness.EstimateP50Seconds != nil {
			fmt.Printf("Observed p50: %.0fs", *p.Readiness.EstimateP50Seconds)
			if p.Readiness.EstimateP95Seconds != nil {
				fmt.Printf(" · p95 %.0fs", *p.Readiness.EstimateP95Seconds)
			}
			fmt.Printf(" · %d successful samples\n", p.Readiness.SuccessfulSamples)
			fmt.Printf("Boundary:      %s\n", p.Readiness.EvidenceBoundary)
		}
		fmt.Printf("Artifact cache: %s\nCapacity:       %s\n", p.Readiness.ArtifactCacheState, p.Readiness.CapacityState)
		if len(p.Readiness.Stages) > 0 {
			fmt.Printf("Startup stages: %s\n", strings.Join(p.Readiness.Stages, " -> "))
		}
		for _, stage := range p.Readiness.StageEstimates {
			fmt.Printf("  %-22s observed p50 %.0fs", stage.Name, *stage.EstimateP50Seconds)
			if stage.EstimateP95Seconds != nil {
				fmt.Printf(" · p95 %.0fs", *stage.EstimateP95Seconds)
			}
			fmt.Printf(" · %d exact-tuple samples\n", stage.SuccessfulSamples)
		}
		fmt.Printf("\nCost: %s — %s\n", p.Cost.Status, p.Cost.Reason)
	default:
		return errors.New("--output must be human or json")
	}
	return nil
}

func endpointDoctorCommand(ctx context.Context, cfg config.Config, args []string) error {
	name := args[0]
	fs := newFlagSet("doctor endpoint")
	window := fs.Duration("window", time.Hour, "persisted evidence window")
	output := fs.String("output", "human", "human or json")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() != 0 || *window <= 0 || *window > 30*24*time.Hour {
		return errors.New("usage: infercrane doctor ENDPOINT [--window 1h] [--output human|json]")
	}
	var response struct {
		Data []map[string]any `json:"data"`
	}
	path := fmt.Sprintf("/api/v1/endpoints/%s/doctor?window_seconds=%d", url.PathEscape(name), int(window.Seconds()))
	if err := controlJSON(ctx, cfg, http.MethodPost, path, "", map[string]any{}, &response); err != nil {
		return err
	}
	if *output == "json" {
		return printJSON(response.Data)
	}
	for _, finding := range response.Data {
		fmt.Printf("%-8s %s\n         %s\n         Confidence %s · evidence %s\n", strings.ToUpper(fmt.Sprint(finding["severity"])), fmt.Sprint(finding["code"]), fmt.Sprint(finding["summary"]), strings.ToUpper(fmt.Sprint(finding["confidence"])), fmt.Sprint(finding["evidence_digest"]))
	}
	fmt.Printf("\nInspect evidence\n  infercrane request inspect REQUEST_ID\n  infercrane events %s\n", name)
	return nil
}

func splitTargets(raw string) []string {
	var names []string
	for _, item := range strings.Split(raw, ",") {
		if item = strings.TrimSpace(item); item != "" {
			names = append(names, item)
		}
	}
	return names
}

func validateOutput(output string) error {
	if output != "human" && output != "json" {
		return errors.New("--output must be human or json")
	}
	return nil
}

func printJSON(value any) error {
	encoded, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(encoded))
	return nil
}

func benchmarkCommand(ctx context.Context, cfg config.Config, args []string) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return errors.New("usage: infercrane benchmark DEPLOYMENT [flags]")
	}
	deployment := args[0]
	fs := newFlagSet("benchmark")
	requests := fs.Int("requests", 100, "request count")
	concurrency := fs.Int("concurrency", 10, "concurrent clients")
	inputTokens := fs.Int("input-tokens", 128, "mean input token count")
	outputTokens := fs.Int("output-tokens", 32, "maximum output token count")
	randomSeed := fs.Int64("random-seed", 17, "deterministic AIPerf dataset seed")
	profileRuns := fs.Int("runs", 1, "independent AIPerf profile runs (3 smoke, 5 publication)")
	warmupRequests := fs.Int("warmup-requests", 0, "warmup requests before each measured run")
	profileRunCooldown := fs.Int("run-cooldown-seconds", 0, "cooldown between independent runs")
	arrivalPattern := fs.String("arrival-pattern", "", "optional open-loop arrival pattern: constant, poisson, or gamma")
	requestRate := fs.Float64("request-rate", 0, "requests per second for an arrival pattern")
	profileName := fs.String("profile", "", "versioned workload profile: "+strings.Join(performanceprofile.Names(), ", "))
	revision := fs.String("revision", "active", "revision to benchmark: active, candidate, or revision ID")
	streaming := fs.Bool("streaming", true, "measure streaming responses; set false for buffered responses")
	ttftSLO := fs.Float64("ttft-slo-ms", 0, "optional TTFT SLO used to compute goodput")
	tPotSLO := fs.Float64("tpot-slo-ms", 0, "optional time-per-output-token SLO used to compute goodput")
	latencySLO := fs.Float64("latency-slo-ms", 0, "optional end-to-end latency SLO used to compute goodput")
	output := fs.String("output", "human", "human or json")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("usage: infercrane benchmark DEPLOYMENT [flags]")
	}
	if *profileName != "" {
		profile, profileErr := performanceprofile.Get(*profileName)
		if profileErr != nil {
			return profileErr
		}
		explicit := map[string]bool{}
		fs.Visit(func(value *flag.Flag) { explicit[value.Name] = true })
		if !explicit["requests"] {
			*requests = profile.Requests
		}
		if !explicit["concurrency"] {
			*concurrency = profile.Concurrency
		}
		if !explicit["input-tokens"] {
			*inputTokens = profile.InputTokens
		}
		if !explicit["output-tokens"] {
			*outputTokens = profile.OutputTokens
		}
		if !explicit["streaming"] {
			*streaming = profile.Streaming
		}
	}
	if err := validateOutput(*output); err != nil {
		return err
	}
	var response struct {
		Benchmark map[string]any `json:"benchmark"`
	}
	if *ttftSLO < 0 || *tPotSLO < 0 || *latencySLO < 0 {
		return errors.New("benchmark SLO thresholds cannot be negative")
	}
	*arrivalPattern = strings.ToLower(strings.TrimSpace(*arrivalPattern))
	if *profileRuns < 1 || *profileRuns > 10 || *warmupRequests < 0 || *warmupRequests > 100000 || *profileRunCooldown < 0 || *profileRunCooldown > 3600 {
		return errors.New("runs must be 1..10, warmup requests 0..100000, and cooldown 0..3600 seconds")
	}
	if *arrivalPattern != "" && *arrivalPattern != "constant" && *arrivalPattern != "poisson" && *arrivalPattern != "gamma" || (*arrivalPattern == "") != (*requestRate == 0) || *requestRate < 0 || math.IsNaN(*requestRate) || math.IsInf(*requestRate, 0) {
		return errors.New("arrival pattern and a finite positive request rate must be supplied together; pattern must be constant, poisson, or gamma")
	}
	request := map[string]any{"requests": *requests, "concurrency": *concurrency, "input_tokens": *inputTokens, "output_tokens": *outputTokens, "random_seed": *randomSeed, "runs": *profileRuns, "warmup_requests": *warmupRequests, "run_cooldown_seconds": *profileRunCooldown, "arrival_pattern": *arrivalPattern, "request_rate": *requestRate, "revision": *revision, "streaming": *streaming, "profile": *profileName, "profile_version": performanceprofile.Version, "ttft_slo_ms": *ttftSLO, "tpot_slo_ms": *tPotSLO, "latency_slo_ms": *latencySLO}
	if *revision != "active" {
		fmt.Fprintln(os.Stderr, "Notice: selected-revision validation sends an explicit AIPerf workload directly to revision capacity and may incur provider inference cost; it does not duplicate user traffic.")
	}
	// AIPerf runs can legitimately exceed the ordinary control request timeout.
	benchmarkTimeout := time.Duration(*profileRuns) * 35 * time.Minute
	if err := controlJSONWithTimeout(ctx, cfg, http.MethodPost, "/api/v1/deployments/"+url.PathEscape(deployment)+"/benchmarks", "", request, &response, benchmarkTimeout); err != nil {
		return err
	}
	if *output == "json" {
		encoded, _ := json.MarshalIndent(response.Benchmark, "", "  ")
		fmt.Println(string(encoded))
		return nil
	}
	if *output != "human" {
		return errors.New("--output must be human or json")
	}
	fmt.Printf("Benchmark     %s\nRevision      %s\nModel         %s\nRuntime       %s %s\nRuntime args  %s\nGPU           %s x %s\nProvider      %s\nRegion        %s\nCompute mode  %s\nWorkload      %s\nTTFT p50      %s ms\nTTFT p95      %s ms\nTPOT p95      %s ms\nOutput tok/s  %s\nGoodput       %s\nGPU util      %s\nErrors        %s\nCost          %s\n\nReproduce:\n  %s\n", benchmarkValue(response.Benchmark["id"]), benchmarkValue(response.Benchmark["revision_id"]), benchmarkValue(response.Benchmark["model_identity"]), benchmarkValue(response.Benchmark["runtime"]), benchmarkValue(response.Benchmark["runtime_version"]), benchmarkValue(response.Benchmark["runtime_configuration"]), benchmarkValue(response.Benchmark["gpu"]), benchmarkValue(response.Benchmark["gpu_count"]), benchmarkValue(response.Benchmark["provider"]), benchmarkValue(response.Benchmark["region"]), benchmarkValue(response.Benchmark["compute_mode"]), benchmarkValue(response.Benchmark["workload"]), benchmarkValue(response.Benchmark["ttft_p50_ms"]), benchmarkValue(response.Benchmark["ttft_p95_ms"]), benchmarkValue(response.Benchmark["tpot_p95_ms"]), benchmarkValue(response.Benchmark["output_token_throughput"]), benchmarkValue(response.Benchmark["goodput"]), benchmarkValue(response.Benchmark["gpu_utilization"]), benchmarkValue(response.Benchmark["failed"]), costWords(response.Benchmark["cost_metadata"]), benchmarkValue(response.Benchmark["reproduction_command"]))
	return nil
}

func replayCommand(ctx context.Context, cfg config.Config, args []string) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return errors.New("usage: infercrane replay DEPLOYMENT [flags]")
	}
	deployment := args[0]
	fs := newFlagSet("replay")
	windowText := fs.String("window", "24h", "production-shape capture window")
	maxRequests := fs.Int("max-requests", 1000, "maximum observations")
	execute := fs.Bool("execute", false, "run an explicit AIPerf approximation")
	acknowledge := fs.Bool("acknowledge-cost", false, "acknowledge provider cost")
	revision := fs.String("revision", "candidate", "revision for explicit execution")
	output := fs.String("output", "human", "human or json")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if err := validateOutput(*output); err != nil {
		return err
	}
	window, err := time.ParseDuration(*windowText)
	if err != nil || window <= 0 {
		return errors.New("--window must be a positive duration")
	}
	if *execute && !*acknowledge {
		return errors.New("--execute requires --acknowledge-cost because AIPerf consumes inference capacity")
	}
	var captured struct {
		Replay struct {
			ID           string          `json:"id"`
			ShapeDigest  string          `json:"shape_digest"`
			RequestCount int             `json:"request_count"`
			Summary      json.RawMessage `json:"summary"`
			WindowStart  time.Time       `json:"window_start"`
			WindowEnd    time.Time       `json:"window_end"`
		} `json:"replay"`
	}
	body := map[string]any{"window_seconds": int(window.Seconds()), "max_requests": *maxRequests}
	if err = controlJSON(ctx, cfg, http.MethodPost, "/api/v1/deployments/"+url.PathEscape(deployment)+"/replays", "", body, &captured); err != nil {
		return err
	}
	var summary struct{ Requests, InputTokensMean, OutputTokensMean, PeakConcurrency int }
	summaryJSON := captured.Replay.Summary
	if len(summaryJSON) > 0 && summaryJSON[0] == '"' {
		var encoded string
		if err = json.Unmarshal(summaryJSON, &encoded); err == nil {
			summaryJSON = []byte(encoded)
		}
	}
	if err = json.Unmarshal(summaryJSON, &summary); err != nil {
		return fmt.Errorf("decode replay summary: %w", err)
	}
	if *output == "json" && !*execute {
		return printJSON(captured.Replay)
	}
	fmt.Printf("Replay trace  %s\nDeployment    %s\nEvidence      production shape (prompt/output content not stored)\nWindow        %s → %s\nRequests      %d\nConcurrency   %d peak\nInput tokens  %d mean\nOutput tokens %d mean\nDigest        %s\n", captured.Replay.ID, deployment, captured.Replay.WindowStart.Format(time.RFC3339), captured.Replay.WindowEnd.Format(time.RFC3339), summary.Requests, summary.PeakConcurrency, summary.InputTokensMean, summary.OutputTokensMean, captured.Replay.ShapeDigest)
	if !*execute {
		fmt.Println("\nNo workload was sent. Add --execute --acknowledge-cost to run an AIPerf approximation.")
		return nil
	}
	if summary.Requests == 0 {
		return errors.New("captured replay has no requests to execute")
	}
	if summary.PeakConcurrency < 1 {
		summary.PeakConcurrency = 1
	}
	if summary.InputTokensMean < 1 {
		summary.InputTokensMean = 128
	}
	if summary.OutputTokensMean < 1 {
		summary.OutputTokensMean = 32
	}
	var measured map[string]any
	var response struct {
		Benchmark map[string]any `json:"benchmark"`
	}
	benchmarkRequest := map[string]any{"requests": summary.Requests, "concurrency": summary.PeakConcurrency, "input_tokens": summary.InputTokensMean, "output_tokens": summary.OutputTokensMean, "random_seed": 17, "revision": *revision}
	if err = controlJSONWithTimeout(ctx, cfg, http.MethodPost, "/api/v1/deployments/"+url.PathEscape(deployment)+"/benchmarks", "", benchmarkRequest, &response, 35*time.Minute); err != nil {
		return err
	}
	measured = response.Benchmark
	if *output == "json" {
		return printJSON(map[string]any{"replay": captured.Replay, "benchmark": measured, "execution": "explicit_aiperf_approximation"})
	}
	fmt.Printf("\nExecuted      explicit AIPerf approximation\nBenchmark     %s\nTTFT p95      %s ms\nOutput tok/s  %s\n", benchmarkValue(measured["id"]), benchmarkValue(measured["ttft_p95_ms"]), benchmarkValue(measured["output_token_throughput"]))
	return nil
}

func capacityCommand(ctx context.Context, cfg config.Config, args []string) error {
	fs := newFlagSet("capacity")
	windowText := fs.String("window", "720h", "observation window")
	output := fs.String("output", "human", "human or json")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("usage: infercrane capacity [--window DURATION] [--output human|json]")
	}
	if err := validateOutput(*output); err != nil {
		return err
	}
	window, err := time.ParseDuration(*windowText)
	if err != nil || window <= 0 {
		return errors.New("--window must be a positive duration")
	}
	var response struct {
		Capacity      []domain.CapacitySummary `json:"capacity"`
		Evidence      string                   `json:"evidence"`
		WindowSeconds int                      `json:"window_seconds"`
	}
	query := url.Values{"window_seconds": {strconv.Itoa(int(window.Seconds()))}}
	if err = controlJSON(ctx, cfg, http.MethodGet, "/api/v1/capacity/intelligence?"+query.Encode(), "", nil, &response); err != nil {
		return err
	}
	if *output == "json" {
		return printJSON(response)
	}
	fmt.Printf("GPU capacity · last %s\n\n", humanWindow(window))
	if len(response.Capacity) == 0 {
		fmt.Println("No capacity operations observed in this window.")
		return nil
	}
	for _, row := range response.Capacity {
		gpu := row.GPU
		if gpu == "" {
			gpu = "any"
		}
		fmt.Printf("%-14s %-10s %-10s %-12s attempts %-5d success %6.1f%% capacity failures %d\n", row.Provider, row.Runtime, row.ComputeMode, gpu, row.Attempts, row.SuccessRate*100, row.CapacityFailures)
	}
	return nil
}

func finOpsCommand(ctx context.Context, cfg config.Config, args []string) error {
	if len(args) > 0 && args[0] == "collect" {
		return finOpsCollectCommand(ctx, cfg, args[1:])
	}
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return errors.New("usage: infercrane finops DEPLOYMENT [--window DURATION] | infercrane finops collect opencost DEPLOYMENT [flags]")
	}
	name := args[0]
	fs := newFlagSet("finops")
	windowText := fs.String("window", "720h", "cost evidence window")
	output := fs.String("output", "human", "human or json")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if err := validateOutput(*output); err != nil {
		return err
	}
	window, err := time.ParseDuration(*windowText)
	if err != nil || window <= 0 {
		return errors.New("--window must be a positive duration")
	}
	var response struct {
		Report map[string]any `json:"report"`
	}
	if err = controlJSON(ctx, cfg, http.MethodPost, "/api/v1/deployments/"+url.PathEscape(name)+"/finops/reports", "", map[string]any{"window_seconds": int(window.Seconds())}, &response); err != nil {
		return err
	}
	if *output == "json" {
		return printJSON(response.Report)
	}
	knownCost := benchmarkValue(response.Report["known_cost"])
	if currency := benchmarkValue(response.Report["currency"]); knownCost != "unavailable" && currency != "unavailable" {
		knownCost += " " + currency
	}
	fmt.Printf("Cost report  %s\nDeployment   %s\nStatus       %s\nKnown cost   %s\nAvoidable    %s (shown only when measured)\n", benchmarkValue(response.Report["id"]), name, benchmarkValue(response.Report["status"]), knownCost, benchmarkValue(response.Report["estimated_avoidable_cost"]))
	return nil
}

func autopilotCommand(ctx context.Context, cfg config.Config, args []string) error {
	subject, err := commandSubject(args, 1, "usage: infercrane autopilot plan DEPLOYMENT | autopilot inspect PLAN_ID | autopilot approve PLAN_ID")
	if err != nil {
		return err
	}
	action := args[0]
	fs := newFlagSet("autopilot")
	objective := fs.String("objective", "minimize_cost", "advisory objective")
	output := fs.String("output", "human", "human or json")
	if err := fs.Parse(args[2:]); err != nil {
		return err
	}
	if err := validateOutput(*output); err != nil {
		return err
	}
	var response struct {
		Plan     map[string]any `json:"plan"`
		Mutation string         `json:"mutation"`
		Next     string         `json:"next"`
	}
	method, path, body := http.MethodGet, "", any(nil)
	switch action {
	case "plan":
		method = http.MethodPost
		path = "/api/v1/deployments/" + url.PathEscape(subject) + "/autopilot/plans"
		body = map[string]any{"objective": *objective}
	case "inspect":
		path = "/api/v1/autopilot/plans/" + url.PathEscape(subject)
	case "approve":
		method = http.MethodPost
		path = "/api/v1/autopilot/plans/" + url.PathEscape(subject) + "/approve"
		body = map[string]any{}
	default:
		return errors.New("usage: infercrane autopilot plan DEPLOYMENT | autopilot inspect PLAN_ID | autopilot approve PLAN_ID")
	}
	if err := controlJSON(ctx, cfg, method, path, "", body, &response); err != nil {
		return err
	}
	if *output == "json" {
		return printJSON(response)
	}
	fmt.Printf("Autopilot plan %s\nStatus         %s\nObjective      %s\nRecommendation %s\nMutation       none\n", benchmarkValue(response.Plan["id"]), benchmarkValue(response.Plan["status"]), benchmarkValue(response.Plan["objective"]), benchmarkValue(response.Plan["recommendation_id"]))
	if response.Next != "" {
		fmt.Printf("Next           %s\n", response.Next)
	}
	return nil
}

func sessionCommand(ctx context.Context, cfg config.Config, args []string) error {
	subject, err := commandSubject(args, 1, "usage: infercrane session create DEPLOYMENT | session inspect ID")
	if err != nil {
		return err
	}
	action := args[0]
	fs := newFlagSet("session")
	ttl := fs.String("ttl", "1h", "logical session expiry")
	preferredBinding := fs.String("preferred-binding", "", "best-effort binding hint")
	preferredTarget := fs.String("preferred-target", "", "best-effort target hint")
	output := fs.String("output", "human", "human or json")
	if err := fs.Parse(args[2:]); err != nil {
		return err
	}
	if err := validateOutput(*output); err != nil {
		return err
	}
	var response struct {
		Passport  map[string]any `json:"context_passport"`
		DurableKV bool           `json:"durable_kv"`
	}
	method, path, body := http.MethodGet, "/api/v1/context-passports/"+url.PathEscape(subject), any(nil)
	if action == "create" {
		duration, err := time.ParseDuration(*ttl)
		if err != nil || duration < time.Minute {
			return errors.New("--ttl must be at least one minute")
		}
		method, path = http.MethodPost, "/api/v1/context-passports"
		body = map[string]any{"deployment": subject, "ttl_seconds": int(duration.Seconds()), "preferred_binding_id": *preferredBinding, "preferred_target_id": *preferredTarget, "cache_hints": map[string]any{}, "metadata": map[string]any{}}
	} else if action != "inspect" {
		return errors.New("usage: infercrane session create DEPLOYMENT | session inspect ID")
	}
	if err := controlJSON(ctx, cfg, method, path, "", body, &response); err != nil {
		return err
	}
	if *output == "json" {
		return printJSON(response)
	}
	fmt.Printf("Context Passport %s\nStatus           %s\nExpires          %s\nPreferred binding %s\nPreferred target  %s\nDurable KV       no\n\nUse: X-InferCrane-Context-Passport: %s\n", benchmarkValue(response.Passport["id"]), benchmarkValue(response.Passport["status"]), benchmarkValue(response.Passport["expires_at"]), benchmarkValue(response.Passport["preferred_binding_id"]), benchmarkValue(response.Passport["preferred_target_id"]), benchmarkValue(response.Passport["id"]))
	return nil
}

func burstCommand(ctx context.Context, cfg config.Config, args []string) error {
	name, err := commandSubject(args, 0, "usage: infercrane burst DEPLOYMENT [flags]")
	if err != nil {
		return err
	}
	fs := newFlagSet("burst")
	queue := fs.Int("queue-depth", 0, "observed queue depth")
	breaches := fs.Int("breaches", 1, "consecutive breach intervals")
	cost := fs.Int64("incremental-cost-microusd-hour", 0, "sourced incremental hourly cost")
	maxCost := fs.Int64("max-incremental-cost-microusd-hour", 1, "hard incremental hourly budget")
	externalHealthy := fs.Bool("external-healthy", false, "fresh qualified overflow health evidence")
	output := fs.String("output", "human", "human or json")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if err := validateOutput(*output); err != nil {
		return err
	}
	body := map[string]any{"enabled": true, "queue_threshold": 4, "breach_intervals": 3, "recovery_intervals": 2, "cooldown_seconds": 60, "signal_max_age_seconds": 30, "max_incremental_cost_microusd_hour": *maxCost, "queue_depth": *queue, "consecutive_breaches": *breaches, "consecutive_recovery": 0, "incremental_cost_microusd_hour": *cost, "external_healthy": *externalHealthy, "observed_at": time.Now().UTC()}
	var response map[string]any
	if err := controlJSON(ctx, cfg, http.MethodPost, "/api/v1/deployments/"+url.PathEscape(name)+"/burst-guard/evaluate", "", body, &response); err != nil {
		return err
	}
	if *output == "json" {
		return printJSON(response)
	}
	decision, _ := response["decision"].(map[string]any)
	fmt.Printf("Burst Guard  %s\nReason       %s\nCost         %s microUSD/hour\nMutation     policy controller only\n", benchmarkValue(decision["action"]), benchmarkValue(decision["reason"]), benchmarkValue(decision["incremental_cost_microusd_hour"]))
	return nil
}

type cliPassport struct {
	ID         string          `json:"id"`
	RevisionID string          `json:"revision_id"`
	Digest     string          `json:"digest"`
	Signature  string          `json:"signature"`
	PublicKey  string          `json:"public_key"`
	Algorithm  string          `json:"algorithm"`
	KeyID      string          `json:"key_id"`
	Payload    json.RawMessage `json:"payload"`
	Verified   bool            `json:"verified"`
	Complete   bool            `json:"complete"`
	Missing    []string        `json:"missing_evidence"`
	CreatedAt  time.Time       `json:"created_at"`
}

func recipeCommand(ctx context.Context, cfg config.Config, args []string) error {
	deployment, err := commandSubject(args, 1, "usage: infercrane recipe create DEPLOYMENT --name NAME --version VERSION [--benchmark ID]")
	if err != nil || args[0] != "create" {
		return errors.New("usage: infercrane recipe create DEPLOYMENT --name NAME --version VERSION [--benchmark ID]")
	}
	fs := newFlagSet("recipe create")
	name := fs.String("name", "", "stable recipe name")
	recipeVersion := fs.String("version", "", "immutable recipe version")
	benchmarkID := fs.String("benchmark", "", "specific measured benchmark ID")
	output := fs.String("output", "human", "human or json")
	if err := fs.Parse(args[2:]); err != nil {
		return err
	}
	if fs.NArg() != 0 || *name == "" || *recipeVersion == "" {
		return errors.New("recipe name and version are required")
	}
	if err := validateOutput(*output); err != nil {
		return err
	}
	var response struct {
		Recipe map[string]any `json:"recipe"`
	}
	if err := controlJSON(ctx, cfg, http.MethodPost, "/api/v1/deployments/"+url.PathEscape(deployment)+"/recipes", "", map[string]any{"name": *name, "version": *recipeVersion, "benchmark_id": *benchmarkID}, &response); err != nil {
		return err
	}
	if *output == "json" {
		encoded, _ := json.MarshalIndent(response, "", "  ")
		fmt.Println(string(encoded))
		return nil
	}
	fmt.Printf("Recipe       %s@%s\nDigest       %s\nEvidence     measured · %s\nModel        %s\nRuntime      %s %s\nProvider     %s\nGPU          %s\n", benchmarkValue(response.Recipe["name"]), benchmarkValue(response.Recipe["version"]), benchmarkValue(response.Recipe["digest"]), nestedValue(response.Recipe, "payload", "benchmark_id"), nestedValue(response.Recipe, "payload", "model_identity"), nestedValue(response.Recipe, "payload", "runtime"), nestedValue(response.Recipe, "payload", "runtime_version"), nestedValue(response.Recipe, "payload", "provider"), nestedValue(response.Recipe, "payload", "gpu"))
	return nil
}

func recipesCommand(ctx context.Context, cfg config.Config, args []string) error {
	if len(args) > 0 && args[0] == "curated" {
		return curatedRecipesCommand(args[1:])
	}
	query := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		query, args = args[0], args[1:]
	}
	fs := newFlagSet("recipes")
	limit := fs.Int("limit", 20, "maximum results")
	output := fs.String("output", "human", "human or json")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("usage: infercrane recipes [QUERY] [--limit N]")
	}
	if *limit < 1 || *limit > 100 {
		return errors.New("limit must be between 1 and 100")
	}
	if err := validateOutput(*output); err != nil {
		return err
	}
	var response struct {
		Data []map[string]any `json:"data"`
	}
	path := "/api/v1/recipes?limit=" + strconv.Itoa(*limit) + "&query=" + url.QueryEscape(query)
	if err := controlJSON(ctx, cfg, http.MethodGet, path, "", nil, &response); err != nil {
		return err
	}
	if *output == "json" {
		encoded, _ := json.MarshalIndent(response, "", "  ")
		fmt.Println(string(encoded))
		return nil
	}
	if len(response.Data) == 0 {
		fmt.Println("No immutable recipes match. Capture one from a measured deployment with `infercrane recipe create`.")
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "RECIPE\tMODEL\tRUNTIME\tGPU\tEVIDENCE\tDIGEST")
	for _, row := range response.Data {
		fmt.Fprintf(w, "%s@%s\t%s\t%s %s\t%s\t%s\t%s\n", benchmarkValue(row["name"]), benchmarkValue(row["version"]), nestedValue(row, "payload", "model_identity"), nestedValue(row, "payload", "runtime"), nestedValue(row, "payload", "runtime_version"), nestedValue(row, "payload", "gpu"), nestedValue(row, "provenance", "evidence_class"), shortID(benchmarkValue(row["digest"])))
	}
	return w.Flush()
}

func curatedRecipesCommand(args []string) error {
	query := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		query, args = args[0], args[1:]
	}
	fs := newFlagSet("recipes curated")
	output := fs.String("output", "human", "human or json")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("usage: infercrane recipes curated [QUERY] [--output human|json]")
	}
	entries := curatedrecipe.Search(query)
	if *output == "json" {
		return printJSON(map[string]any{"data": entries, "evidence_class": "configuration-verified", "performance_claims": false})
	}
	if len(entries) == 0 {
		fmt.Println("No curated configuration recipes match.")
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "RECIPE\tMODEL\tPROTOCOL\tLICENSE\tACCESS\tEVIDENCE")
	for _, entry := range entries {
		access := "public"
		if entry.Gated {
			access = "gated"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", entry.Name, entry.Model, entry.Protocol, entry.License, access, entry.EvidenceClass)
	}
	if err := w.Flush(); err != nil {
		return err
	}
	fmt.Println("\nCreate a pinned project with: infercrane workload init --recipe NAME\nConfiguration recipes are reviewed starting points, not measured performance claims.")
	return nil
}

func modelsCommand(args []string) error {
	inspect := false
	query := ""
	if len(args) > 0 && args[0] == "inspect" {
		inspect = true
		args = args[1:]
	}
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		query, args = args[0], args[1:]
	}
	fs := newFlagSet("models")
	output := fs.String("output", "human", "human or json")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := validateOutput(*output); err != nil {
		return err
	}
	if fs.NArg() != 0 || (inspect && query == "") {
		return errors.New("usage: infercrane models [QUERY] | infercrane models inspect NAME | infercrane models check OWNER/NAME [--output human|json]")
	}
	if inspect {
		entry, found := curatedrecipe.Get(query)
		if !found {
			return fmt.Errorf("catalog model %q was not found", query)
		}
		if *output == "json" {
			return printJSON(map[string]any{"model": entry, "performance_claims": false})
		}
		access := "public"
		if entry.Gated {
			access = "gated"
		}
		fmt.Printf("%s\n\nModel       %s@%s\nPublisher   %s\nTasks       %s\nProtocol    %s\nCapabilities %s\nLicense     %s · %s\nAccess      %s\nEvidence    %s\nReviewed    %s\n\nServing profiles\n", entry.DisplayName, entry.Model, entry.Revision, entry.Publisher, strings.Join(entry.Tasks, ", "), entry.Protocol, strings.Join(entry.Capabilities, ", "), entry.License, entry.LicenseURL, access, entry.EvidenceClass, entry.ReviewedAt)
		for _, profile := range entry.Profiles {
			gpu := fmt.Sprintf("%d×%s", profile.GPUCount, profile.GPUHint)
			fmt.Printf("  %s  %s · %s · %s · replicas %d–%d\n    %s\n    Evidence: %s\n", profile.Name, profile.Runtime, profile.ComputeMode, gpu, profile.MinReplicas, profile.MaxReplicas, profile.Description, profile.QualificationScope)
			if !profile.Workload.Empty() {
				fmt.Printf("    Image: %s\n    Command: %s\n", profile.Workload.Image, strings.Join(profile.Workload.Command, " "))
			} else if len(profile.RuntimeArgs) > 0 {
				fmt.Printf("    Args: %s\n", strings.Join(profile.RuntimeArgs, " "))
			} else {
				fmt.Println("    Args: runtime defaults")
			}
			for _, limitation := range profile.Limitations {
				fmt.Printf("    Limitation: %s\n", limitation)
			}
		}
		fmt.Printf("\nCreate a project:\n  infercrane workload init --recipe %s --profile %s\n", entry.Name, entry.Profiles[0].Name)
		return nil
	}
	entries := curatedrecipe.Search(query)
	if *output == "json" {
		return printJSON(map[string]any{"data": entries, "performance_claims": false})
	}
	if len(entries) == 0 {
		fmt.Println("No reviewed model starting points match. Check any open Hugging Face model with `infercrane models check OWNER/NAME`.")
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "MODEL\tTASKS\tPROTOCOL\tLICENSE\tACCESS\tEVIDENCE")
	for _, entry := range entries {
		access := "public"
		if entry.Gated {
			access = "gated"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", entry.Name, strings.Join(entry.Tasks, ","), entry.Protocol, entry.License, access, entry.EvidenceClass)
	}
	if err := w.Flush(); err != nil {
		return err
	}
	fmt.Println("\nInspect details with: infercrane models inspect NAME")
	return nil
}

func labCommand(ctx context.Context, cfg config.Config, args []string) error {
	model, err := commandSubject(args, 0, "usage: infercrane lab MODEL_IDENTITY [flags]")
	if err != nil {
		return err
	}
	fs := newFlagSet("lab")
	objective := fs.String("objective", "latency", "interactive, latency, throughput, or cost-efficiency")
	workloadProfile := fs.String("profile", "", "optional benchmark workload profile")
	ttft := fs.String("max-ttft-p95-ms", "", "optional p95 TTFT constraint in milliseconds or duration form")
	tpot := fs.String("max-tpot-p95-ms", "", "optional p95 time-per-output-token constraint")
	maxErrorRate := fs.String("max-error-rate", "", "optional maximum failed-request ratio from 0 to 1")
	minGoodput := fs.String("min-goodput", "", "optional minimum requests per second satisfying benchmark SLOs")
	minOutputTPS := fs.String("min-output-tokens-second", "", "optional minimum output tokens per second")
	maxHourlyCost := fs.String("max-hourly-cost", "", "optional maximum sourced hourly cost")
	region := fs.String("region", "", "optional exact provider region constraint")
	maxGPUCount := fs.Int("max-gpu-count", 0, "optional maximum measured GPU count")
	workloadDigest := fs.String("workload-digest", "", "optional exact workload SHA-256")
	output := fs.String("output", "human", "human or json")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("usage: infercrane lab MODEL_IDENTITY [flags]")
	}
	if err := validateOutput(*output); err != nil {
		return err
	}
	if *objective != "interactive" && *objective != "latency" && *objective != "throughput" && *objective != "cost-efficiency" {
		return errors.New("objective must be interactive, latency, throughput, or cost-efficiency")
	}
	if *workloadProfile != "" {
		if _, err := performanceprofile.Get(*workloadProfile); err != nil {
			return err
		}
	}
	body := map[string]any{"model_identity": model, "objective": *objective, "workload_profile": *workloadProfile, "workload_digest": *workloadDigest, "region": *region}
	for key, value := range map[string]string{"max_error_rate": *maxErrorRate, "min_goodput": *minGoodput, "min_output_tokens_second": *minOutputTPS, "max_hourly_cost": *maxHourlyCost} {
		if value == "" {
			continue
		}
		parsed, err := strconv.ParseFloat(value, 64)
		if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) || parsed < 0 || key == "max_error_rate" && parsed > 1 {
			return fmt.Errorf("%s must be a bounded nonnegative number", strings.ReplaceAll(key, "_", " "))
		}
		body[key] = parsed
	}
	for key, value := range map[string]string{"max_ttft_p95_ms": *ttft, "max_tpot_p95_ms": *tpot} {
		if value == "" {
			continue
		}
		parsed, err := parseMilliseconds(value)
		if err != nil {
			return fmt.Errorf("%s must be a nonnegative millisecond value or duration: %w", strings.ReplaceAll(key, "_", " "), err)
		}
		body[key] = parsed
	}
	if *maxGPUCount < 0 {
		return errors.New("max GPU count must be positive")
	}
	if *maxGPUCount > 0 {
		body["max_gpu_count"] = *maxGPUCount
	}
	var response struct {
		Evaluation struct {
			ID          string           `json:"id"`
			InputDigest string           `json:"input_digest"`
			Results     []map[string]any `json:"results"`
		} `json:"evaluation"`
	}
	if err := controlJSON(ctx, cfg, http.MethodPost, "/api/v1/lab/evaluations", "", body, &response); err != nil {
		return err
	}
	if *output == "json" {
		encoded, _ := json.MarshalIndent(response, "", "  ")
		fmt.Println(string(encoded))
		return nil
	}
	fmt.Printf("Inference Lab · %s · optimize %s\nEvidence %s · persisted comparison %s\n\n", model, *objective, shortID(response.Evaluation.InputDigest), response.Evaluation.ID)
	if len(response.Evaluation.Results) == 0 {
		fmt.Println("No comparable measured benchmark evidence. InferCrane did not model or invent a result.")
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "CHOICE\tCLASS\tSETUP\tPROFILE\tTTFT P95\tTPOT P95\tOUTPUT TOK/S\tGOODPUT\tERRORS\tCONSTRAINTS\tCOST/H")
	for _, row := range response.Evaluation.Results {
		candidate := fmt.Sprintf("%s / %s / %s", benchmarkValue(row["provider"]), benchmarkValue(row["runtime"]), benchmarkValue(row["gpu"]))
		choice := ""
		if selected, _ := row["selected"].(bool); selected {
			choice = "RECOMMENDED"
		} else if comparable, _ := row["comparable"].(bool); !comparable {
			choice = "UNRANKED"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s ms\t%s ms\t%s\t%s\t%s\t%s\t%s\n", choice, strings.ToUpper(benchmarkValue(row["evidence_class"])), candidate, benchmarkValue(row["workload_profile"]), benchmarkValue(row["ttft_p95_ms"]), benchmarkValue(row["tpot_p95_ms"]), benchmarkValue(row["output_tokens_second"]), benchmarkValue(row["goodput"]), benchmarkValue(row["error_rate"]), benchmarkValue(row["meets_slo"]), nestedValue(row, "cost_metadata", "hourly"))
	}
	if err := w.Flush(); err != nil {
		return err
	}
	for _, row := range response.Evaluation.Results {
		if comparable, _ := row["comparable"].(bool); !comparable {
			fmt.Println("\nNo recommendation: results contain unlike workload shapes. Filter with --profile or --workload-digest.")
			break
		}
	}
	return nil
}

func parseMilliseconds(value string) (float64, error) {
	if strings.ContainsAny(value, "abcdefghijklmnopqrstuvwxyzµ") {
		duration, err := time.ParseDuration(value)
		if err != nil || duration < 0 {
			return 0, errors.New("invalid duration")
		}
		return float64(duration) / float64(time.Millisecond), nil
	}
	parsed, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) || parsed < 0 {
		return 0, errors.New("invalid number")
	}
	return parsed, nil
}

func nestedValue(row map[string]any, object, key string) string {
	nested, ok := row[object].(map[string]any)
	if !ok {
		return "unavailable"
	}
	if withheld, _ := nested["withheld"].(string); withheld != "" {
		return "not shown"
	}
	return benchmarkValue(nested[key])
}

// costWords is a benchmark's cost metadata for a person: the reason when the
// control plane withholds InferCrane's rate, otherwise the record itself.
func costWords(value any) string {
	if cost, ok := value.(map[string]any); ok {
		if withheld, _ := cost["withheld"].(string); withheld != "" {
			return pricewithheld.Text
		}
	}
	return benchmarkValue(value)
}

const passportUsage = "usage: infercrane passport keygen [--file PATH] | passport issue|list DEPLOYMENT [flags] | passport verify FILE"

func passportCommand(ctx context.Context, cfg config.Config, args []string) error {
	if len(args) < 1 {
		return errors.New(passportUsage)
	}
	action := args[0]
	if action == "keygen" {
		fs := newFlagSet("passport keygen")
		path := fs.String("file", "", "private-key destination")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 0 {
			return errors.New("usage: infercrane passport keygen [--file PATH]")
		}
		if *path == "" {
			configDir, err := os.UserConfigDir()
			if err != nil {
				return err
			}
			*path = filepath.Join(configDir, "infercrane", "passport-signing-key")
		}
		if err := os.MkdirAll(filepath.Dir(*path), 0o700); err != nil {
			return err
		}
		_, privateKey, err := passport.GenerateKey()
		if err != nil {
			return err
		}
		file, err := os.OpenFile(*path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("refusing to overwrite existing passport signing key %s", *path)
		}
		if err != nil {
			return err
		}
		if _, err = file.WriteString(passport.EncodePrivateKey(privateKey) + "\n"); err != nil {
			file.Close()
			return err
		}
		if err = file.Close(); err != nil {
			return err
		}
		publicKey := privateKey.Public().(ed25519.PublicKey)
		fmt.Printf("Passport signing key created\nFile        %s\nMode        0600\nKey ID      %s\nPublic key  %s\n\nSet INFERCRANE_PASSPORT_SIGNING_KEY_FILE to this path on the control plane. Back up the key securely; losing it prevents issuing evidence under the same key identity. Publish the public key so others can check what this key signs, for example with infercrane optimize report verify FILE --public-key KEY.\n", *path, passport.KeyID(publicKey), base64.StdEncoding.EncodeToString(publicKey))
		return nil
	}
	if action == "verify" {
		if len(args) != 2 {
			return errors.New("usage: infercrane passport verify FILE")
		}
		body, err := os.ReadFile(args[1])
		if err != nil {
			return err
		}
		var wrapper struct {
			Passport cliPassport `json:"passport"`
		}
		if err = json.Unmarshal(body, &wrapper); err != nil {
			return fmt.Errorf("decode passport: %w", err)
		}
		value := wrapper.Passport
		if value.Digest == "" {
			if err = json.Unmarshal(body, &value); err != nil {
				return fmt.Errorf("decode passport: %w", err)
			}
		}
		err = passport.Verify(passport.Envelope{PayloadJSON: string(value.Payload), Digest: value.Digest, Signature: value.Signature, PublicKey: value.PublicKey, Algorithm: value.Algorithm, KeyID: value.KeyID})
		if err != nil {
			return fmt.Errorf("passport verification failed: %w", err)
		}
		var signedPayload passport.Payload
		if err = json.Unmarshal(value.Payload, &signedPayload); err != nil || signedPayload.Schema != "infercrane.inference-passport/v1" {
			return errors.New("passport contains an unsupported signed payload")
		}
		complete := len(signedPayload.MissingEvidence) == 0
		fmt.Printf("VERIFIED  %s\nRevision  %s\nKey       %s\nComplete  %t\n", value.Digest, signedPayload.RevisionID, value.KeyID, complete)
		if !complete {
			fmt.Printf("Missing   %s\n", strings.Join(signedPayload.MissingEvidence, ", "))
		}
		return nil
	}
	usage := passportUsage
	switch action {
	case "issue":
		usage = "usage: infercrane passport issue DEPLOYMENT [--revision ID] [--file PATH] [--output human|json]"
	case "list":
		usage = "usage: infercrane passport list DEPLOYMENT [--output human|json]"
	}
	fs := newFlagSet("passport " + action)
	revisionID := fs.String("revision", "", "revision ID; defaults to active")
	output := fs.String("output", "human", "human or json")
	file := fs.String("file", "", "write passport JSON to file")
	name, err := parseSubjectFlags(fs, args, 1, usage)
	if err != nil {
		return err
	}
	if err := validateOutput(*output); err != nil {
		return err
	}
	switch action {
	case "issue":
		var response struct {
			Passport cliPassport `json:"passport"`
			Verified bool        `json:"verified"`
		}
		if err := controlJSON(ctx, cfg, http.MethodPost, "/api/v1/deployments/"+url.PathEscape(name)+"/passports", "", map[string]string{"revision_id": *revisionID}, &response); err != nil {
			return err
		}
		encoded, _ := json.MarshalIndent(response, "", "  ")
		if *file != "" {
			if err := os.WriteFile(*file, append(encoded, '\n'), 0o644); err != nil {
				return err
			}
		}
		if *output == "json" {
			fmt.Println(string(encoded))
		} else {
			fmt.Printf("Inference Passport\nDeployment  %s\nRevision    %s\nDigest      %s\nKey         %s\nVerified    %t\nComplete    %t\n", name, response.Passport.RevisionID, response.Passport.Digest, response.Passport.KeyID, response.Verified, response.Passport.Complete)
			if len(response.Passport.Missing) > 0 {
				fmt.Printf("Missing     %s\n", strings.Join(response.Passport.Missing, ", "))
			}
			if *file != "" {
				fmt.Printf("File        %s\n", *file)
			}
		}
		return nil
	case "list":
		var response struct {
			Data []cliPassport `json:"data"`
		}
		if err := controlJSON(ctx, cfg, http.MethodGet, "/api/v1/deployments/"+url.PathEscape(name)+"/passports", "", nil, &response); err != nil {
			return err
		}
		if *output == "json" {
			encoded, _ := json.MarshalIndent(response, "", "  ")
			fmt.Println(string(encoded))
			return nil
		}
		if len(response.Data) == 0 {
			fmt.Printf("%s has no signed inference passport yet\n", name)
			return nil
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "CREATED\tREVISION\tDIGEST\tKEY\tVERIFIED\tCOMPLETE")
		for _, row := range response.Data {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%t\t%t\n", row.CreatedAt.Format(time.RFC3339), shortID(row.RevisionID), row.Digest, row.KeyID, row.Verified, row.Complete)
		}
		return w.Flush()
	default:
		return fmt.Errorf("unknown passport action %q", action)
	}
}

func benchmarkValue(value any) string {
	if value == nil {
		return "unavailable"
	}
	if text, ok := value.(string); ok && text == "" {
		return "unavailable"
	}
	if encoded, err := json.Marshal(value); err == nil {
		if _, structured := value.(map[string]any); structured {
			return string(encoded)
		}
		if _, structured := value.([]any); structured {
			return string(encoded)
		}
	}
	return fmt.Sprint(value)
}

func recommendCommand(ctx context.Context, cfg config.Config, args []string) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return errors.New("usage: infercrane recommend DEPLOYMENT [--history] [--output human|json]")
	}
	deployment := args[0]
	fs := newFlagSet("recommend")
	history := fs.Bool("history", false, "list persisted history")
	output := fs.String("output", "human", "human or json")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("usage: infercrane recommend DEPLOYMENT [flags]")
	}
	if err := validateOutput(*output); err != nil {
		return err
	}
	if *history {
		var response struct {
			Data []map[string]any `json:"data"`
		}
		if err := controlJSON(ctx, cfg, http.MethodGet, "/api/v1/deployments/"+url.PathEscape(deployment)+"/recommendations", "", nil, &response); err != nil {
			return err
		}
		if *output == "json" {
			return printJSON(response)
		}
		if len(response.Data) == 0 {
			fmt.Println("No persisted recommendations.")
			return nil
		}
		for _, row := range response.Data {
			fmt.Printf("%-14s %-12s %s\n", benchmarkValue(row["status"]), benchmarkValue(row["id"]), benchmarkValue(row["reason"]))
		}
		return nil
	}
	var response struct {
		Recommendation map[string]any `json:"recommendation"`
	}
	if err := controlJSON(ctx, cfg, http.MethodPost, "/api/v1/deployments/"+url.PathEscape(deployment)+"/recommendations", "", map[string]any{}, &response); err != nil {
		return err
	}
	if *output == "json" {
		return printJSON(response.Recommendation)
	}
	fmt.Printf("Recommendation  %s\nEvidence        %s\nReason          %s\nAlgorithm       %s\nInput digest    %s\nMissing         %s\n", strings.ToUpper(benchmarkValue(response.Recommendation["status"])), benchmarkValue(response.Recommendation["selected_evidence_id"]), benchmarkValue(response.Recommendation["reason"]), benchmarkValue(response.Recommendation["algorithm_version"]), benchmarkValue(response.Recommendation["input_digest"]), benchmarkValue(response.Recommendation["missing"]))
	return nil
}

func sloCommand(ctx context.Context, cfg config.Config, args []string) error {
	const usage = "usage: infercrane slo get DEPLOYMENT | infercrane slo set DEPLOYMENT [threshold flags] | infercrane slo delete DEPLOYMENT"
	deployment, err := commandSubject(args, 1, usage)
	if err != nil || (args[0] != "get" && args[0] != "set" && args[0] != "delete") {
		return errors.New(usage)
	}
	action := args[0]
	fs := newFlagSet("slo " + action)
	ttft := fs.String("ttft-p95", "", "maximum p95 TTFT milliseconds")
	latency := fs.String("latency-p95", "", "maximum p95 latency milliseconds")
	errorRate := fs.String("error-rate", "", "maximum error ratio")
	throughput := fs.String("output-tokens-second", "", "minimum output tokens/second")
	hourly := fs.String("hourly-cost", "", "maximum sourced hourly cost")
	output := fs.String("output", "human", "human or json")
	if err := fs.Parse(args[2:]); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("unexpected SLO arguments")
	}
	if err := validateOutput(*output); err != nil {
		return err
	}
	path := "/api/v1/deployments/" + url.PathEscape(deployment) + "/slo-policy"
	if action == "delete" {
		if err := controlJSON(ctx, cfg, http.MethodDelete, path, "", nil, nil); err != nil {
			return err
		}
		if *output == "json" {
			return printJSON(map[string]any{"deleted": true, "deployment": deployment})
		}
		fmt.Printf("SLO policy for %s deleted\n", deployment)
		return nil
	}
	var response struct {
		Policy map[string]any `json:"policy"`
	}
	if action == "get" {
		if err := controlJSON(ctx, cfg, http.MethodGet, path, "", nil, &response); err != nil {
			return err
		}
	} else {
		request := map[string]any{}
		for key, raw := range map[string]string{"max_ttft_p95_ms": *ttft, "max_latency_p95_ms": *latency, "max_error_rate": *errorRate, "min_output_tokens_second": *throughput, "max_hourly_cost": *hourly} {
			if raw == "" {
				continue
			}
			value, err := strconv.ParseFloat(raw, 64)
			if err != nil {
				return fmt.Errorf("%s must be numeric: %w", key, err)
			}
			request[key] = value
		}
		if len(request) == 0 {
			return errors.New("slo set requires at least one threshold")
		}
		if err := controlJSON(ctx, cfg, http.MethodPut, path, "", request, &response); err != nil {
			return err
		}
	}
	if *output == "json" {
		return printJSON(response.Policy)
	}
	fmt.Printf("SLO policy for %s\nTTFT p95 max       %s ms\nLatency p95 max    %s ms\nError rate max     %s\nOutput tok/s min   %s\nHourly cost max    %s\n", deployment, benchmarkValue(response.Policy["max_ttft_p95_ms"]), benchmarkValue(response.Policy["max_latency_p95_ms"]), benchmarkValue(response.Policy["max_error_rate"]), benchmarkValue(response.Policy["min_output_tokens_second"]), benchmarkValue(response.Policy["max_hourly_cost"]))
	return nil
}
func targetAPICommand(ctx context.Context, cfg config.Config, args []string) error {
	if len(args) == 0 {
		return errors.New("target requires add or list")
	}
	if args[0] == "list" {
		fs := newFlagSet("target list")
		output := fs.String("output", "human", "human or json")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 0 {
			return errors.New("usage: infercrane target list [--output human|json]")
		}
		if err := validateOutput(*output); err != nil {
			return err
		}
		var response struct {
			Data []targetView `json:"data"`
		}
		if err := controlJSON(ctx, cfg, http.MethodGet, "/api/v1/targets", "", nil, &response); err != nil {
			return err
		}
		if *output == "json" {
			return printJSON(response)
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "NAME\tURL\tRUNTIME\tHEALTH")
		for _, target := range response.Data {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", target.Name, target.URL, target.Runtime, target.Health)
		}
		return w.Flush()
	}
	if args[0] != "add" || len(args) < 2 {
		return errors.New("usage: infercrane target add NAME --url URL")
	}
	fs := newFlagSet("target add")
	targetURL := fs.String("url", "", "target URL")
	provider := fs.String("provider", "existing", "existing, "+providerAdapterHelp)
	runtimeName := fs.String("runtime", "", "runtime identity; defaults to vllm for existing targets and openai-compatible-api for external targets")
	upstream := fs.String("upstream-model", "", "upstream model")
	output := fs.String("output", "human", "human or json")
	if err := fs.Parse(args[2:]); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("usage: infercrane target add NAME --url URL [--output human|json]")
	}
	if *targetURL == "" {
		return errors.New("--url is required")
	}
	if err := validateOutput(*output); err != nil {
		return err
	}
	request := map[string]string{"name": args[1], "url": *targetURL, "provider": *provider, "runtime": *runtimeName, "upstream_model": *upstream}
	var response map[string]any
	if err := controlJSON(ctx, cfg, http.MethodPost, "/api/v1/targets", "", request, &response); err != nil {
		return err
	}
	if *output == "json" {
		return printJSON(response)
	}
	fmt.Printf("target %s registered\n", args[1])
	return nil
}

// selfServeDeployment is one of the two targets a hosted workspace can
// deploy to without operator setup: its own RunPod account through a
// verified compute connection, or InferCrane Cloud on prepaid credits.
type selfServeDeployment struct {
	cloud, connectionID, billingMode string
	runtimeSeconds                   int
}

func (s selfServeDeployment) active() bool { return s.cloud != "" }

func selfServeTarget(ctx context.Context, cfg config.Config, connection string, cloud bool, stopAfter time.Duration, stopAfterExplicit bool) (selfServeDeployment, error) {
	if connection != "" && cloud {
		return selfServeDeployment{}, errors.New("choose either --compute-connection or --infercrane-cloud")
	}
	if stopAfterExplicit && !cloud {
		return selfServeDeployment{}, errors.New("--stop-after applies only with --infercrane-cloud")
	}
	if cloud {
		if stopAfter < 15*time.Minute || stopAfter > 24*time.Hour || stopAfter%time.Minute != 0 {
			return selfServeDeployment{}, errors.New("--stop-after must be whole minutes between 15m and 24h")
		}
		return selfServeDeployment{cloud: "runpod", billingMode: "customer_wallet", runtimeSeconds: int(stopAfter / time.Second)}, nil
	}
	if connection == "" {
		return selfServeDeployment{}, nil
	}
	var listed struct {
		Data []struct {
			ID       string `json:"id"`
			Name     string `json:"name"`
			Provider string `json:"provider"`
			Status   string `json:"status"`
		} `json:"data"`
	}
	if err := controlJSON(ctx, cfg, http.MethodGet, "/api/v1/compute/connections", "", nil, &listed); err != nil {
		return selfServeDeployment{}, fmt.Errorf("list compute connections: %w", err)
	}
	for _, item := range listed.Data {
		if item.ID == connection || item.Name == strings.ToLower(connection) {
			if item.Status != "verified" {
				return selfServeDeployment{}, fmt.Errorf("compute connection %s is %s, not verified", item.Name, item.Status)
			}
			return selfServeDeployment{cloud: item.Provider, connectionID: item.ID, billingMode: "provider_account"}, nil
		}
	}
	return selfServeDeployment{}, fmt.Errorf("no compute connection named %s; add your RunPod key in the dashboard under Settings → Connections", connection)
}

func deployAPICommand(ctx context.Context, cfg config.Config, operationKind string, args []string) error {
	model, err := commandSubject(args, 0, "usage: infercrane "+operationKind+" MODEL [--cloud CLOUD --gpu GPU | --targets TARGETS] [--output human|json]")
	if err != nil {
		return err
	}
	fs := newFlagSet("deploy")
	name := fs.String("name", "", "deployment name")
	endpointName := fs.String("endpoint", "", "stable application endpoint name (defaults to deployment name)")
	targets := fs.String("targets", "", "comma-separated targets")
	cloud := fs.String("cloud", "", "provider cloud")
	providerAdapter := fs.String("provider-adapter", "", "provider adapter profile (advanced)")
	backend := fs.String("backend", "", "serving backend; use dynamo for a managed Dynamo graph")
	gpu := fs.String("gpu", "", "GPU")
	gpuCount := fs.Int("gpu-count", 1, "GPUs allocated to each runtime replica")
	maxModelLen := fs.Int("max-model-len", 0, "context length in tokens; by default InferCrane bounds it when the model's own maximum does not fit the GPU")
	region := fs.String("region", "", "region")
	runtimeFlag := fs.String("runtime", "vllm", "runtime engine: vllm or sglang")
	computeMode := fs.String("compute", "elastic", "compute mode: elastic or serverless")
	minReplicas := fs.Int("min", 1, "minimum replicas")
	maxReplicas := fs.Int("max", 1, "maximum replicas")
	wait := fs.Bool("wait", false, "wait for the operation to finish")
	waitTimeout := fs.Duration("wait-timeout", 0, "stop waiting after this long; the operation keeps running")
	idempotencyKey := fs.String("idempotency-key", "", "safe retry key")
	computeConnection := fs.String("compute-connection", "", "deploy on your own RunPod account: a verified compute connection name or ID")
	modelSecret := fs.String("model-secret", "", "saved secret ID with the Hugging Face token for a private or gated model; your provider receives it natively")
	modelRevisionFlag := fs.String("model-revision", "", "commit of a Hugging Face model, or the sha256 manifest digest of imported s3:// or gs:// weights")
	adapterFlag := fs.String("adapter", "", "serve a LoRA adapter: NAME=OWNER/REPO@COMMIT or NAME=s3://BUCKET/PREFIX@sha256:DIGEST")
	infercraneCloud := fs.Bool("infercrane-cloud", false, "deploy on InferCrane's prepaid GPUs, paid from prepaid credits; not open on the hosted service yet, where a deployment needs --compute-connection")
	stopAfter := fs.Duration("stop-after", time.Hour, "with --infercrane-cloud: stop the deployment after this long (15m to 24h)")
	output := fs.String("output", "human", "human or json")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if *output != "human" && *output != "json" {
		return errors.New("--output must be human or json")
	}
	stopAfterExplicit := false
	fs.Visit(func(item *flag.Flag) {
		if item.Name == "stop-after" {
			stopAfterExplicit = true
		}
	})
	selfServe, err := selfServeTarget(ctx, cfg, *computeConnection, *infercraneCloud, *stopAfter, stopAfterExplicit)
	if err != nil {
		return err
	}
	if selfServe.active() {
		if *targets != "" || *backend != "" {
			return errors.New("--compute-connection and --infercrane-cloud cannot be combined with --targets or --backend")
		}
		if *computeMode != "elastic" {
			return errors.New("--compute-connection and --infercrane-cloud deploy elastic capacity only")
		}
		if *cloud == "" {
			*cloud = selfServe.cloud
		}
		if *gpu == "" {
			*gpu = support.DefaultGPU
		}
	}
	if *waitTimeout < 0 || (*waitTimeout > 0 && !*wait) {
		return errors.New("--wait-timeout must be non-negative and requires --wait")
	}
	minExplicit, gpuCountExplicit, maxModelLenExplicit := false, false, false
	fs.Visit(func(item *flag.Flag) {
		switch item.Name {
		case "min":
			minExplicit = true
		case "gpu-count":
			gpuCountExplicit = true
		case "max-model-len":
			maxModelLenExplicit = true
		}
	})
	strategy := "round-robin"
	runtimeArgs := []string{}
	var runtimeEnv map[string]string
	var kernelConfigs *domain.KernelConfigSet
	var runtimeWorkload runtimecontract.Workload
	var servingTopology servingcontract.Topology
	runtimeEngine := *runtimeFlag
	modelRevision := *modelRevisionFlag
	modelSecretReferenceID := *modelSecret
	var modelAdapters []domain.ModelAdapter
	if *adapterFlag != "" {
		adapter, adapterErr := parseAdapterFlag(*adapterFlag)
		if adapterErr != nil {
			return adapterErr
		}
		modelAdapters = []domain.ModelAdapter{adapter}
	}
	runtimeVersion := ""
	if ext := filepath.Ext(model); ext == ".yaml" || ext == ".yml" {
		file, err := spec.Load(model)
		if err != nil {
			return err
		}
		if *name != "" || *endpointName != "" || *targets != "" || *cloud != "" || *backend != "" || *providerAdapter != "" || *gpu != "" || gpuCountExplicit || maxModelLenExplicit || *region != "" || *runtimeFlag != "vllm" || *modelSecret != "" || *modelRevisionFlag != "" || *adapterFlag != "" {
			return errors.New("deployment YAML cannot be combined with deployment flags")
		}
		*name = file.Name
		*endpointName = file.Endpoint
		model = file.Model.ID
		modelRevision = file.Model.Revision
		modelSecretReferenceID = file.Model.SecretReferenceID
		modelAdapters = file.Model.Adapters
		runtimeVersion = file.Runtime.Version
		runtimeEngine = file.Runtime.Engine
		*computeMode = file.Compute.Mode
		*cloud = file.Provider.Cloud
		*providerAdapter = file.Provider.Adapter
		*gpu = file.Resources.GPU
		*gpuCount = file.Resources.GPUCount
		*region = file.Provider.Region
		strategy = file.Routing.Strategy
		runtimeArgs = file.Runtime.Args
		runtimeEnv = file.Runtime.Env
		kernelConfigs = file.Runtime.KernelConfigs
		runtimeWorkload = file.Runtime.Workload
		servingTopology = file.Serving
		*minReplicas, *maxReplicas = file.Scaling.MinReplicas, file.Scaling.MaxReplicas
	}
	if *backend != "" {
		if *backend != servingcontract.BackendDynamo {
			return errors.New("--backend currently supports dynamo; omit it for the standard provider path")
		}
		if *targets != "" || *computeMode != "elastic" || (*cloud != "" && *cloud != "kubernetes") || (*providerAdapter != "" && *providerAdapter != "kubernetes-dynamo") {
			return errors.New("--backend dynamo requires elastic Kubernetes capacity and cannot be combined with targets or another provider adapter")
		}
		if *gpu == "" {
			return errors.New("--backend dynamo requires --gpu; InferCrane will not guess cluster GPU labels")
		}
		*cloud, *providerAdapter, *minReplicas, *maxReplicas = "kubernetes", "kubernetes-dynamo", 1, 1
		servingTopology = servingcontract.Topology{Backend: servingcontract.BackendDynamo, Profile: "baseline", Mode: servingcontract.ModeAggregated, Routing: servingcontract.RoutingDirect, Worker: servingcontract.Pool{Replicas: 1, TensorParallelism: 1}}
	}
	if maxModelLenExplicit {
		contextFlag := optimizationcapability.ContextLengthFlag(runtimeEngine)
		switch {
		case *targets != "":
			return errors.New("--max-model-len applies to provisioned capacity and cannot be combined with --targets")
		case contextFlag == "":
			return errors.New("--max-model-len applies to the vllm and sglang runtimes")
		case *maxModelLen < modelcheck.MinContextTokens || *maxModelLen > modelcheck.MaxContextTokens:
			return fmt.Errorf("--max-model-len must be between %d and %d tokens", modelcheck.MinContextTokens, modelcheck.MaxContextTokens)
		}
		runtimeArgs = append(runtimeArgs, contextFlag, strconv.Itoa(*maxModelLen))
	}
	if *name == "" {
		*name = planning.DefaultName(model)
	}
	if *endpointName == "" {
		*endpointName = *name
	}
	if runtimeVersion == "" {
		switch runtimeEngine {
		case "vllm":
			runtimeVersion = support.DefaultRuntimeVersion
		case "sglang":
			runtimeVersion = support.SGLangRuntimeVersion
		}
	}
	if *targets == "" && *cloud == "" && *gpu == "" {
		*cloud, *gpu = support.DefaultCloud, support.DefaultGPU
	}
	if *computeMode == "serverless" && !minExplicit {
		*minReplicas = 0
	}
	if *computeMode != "elastic" && *computeMode != "serverless" {
		return errors.New("--compute must be elastic or serverless")
	}
	if (*computeMode == "elastic" && *minReplicas < 1) || (*computeMode == "serverless" && *minReplicas != 0) || *maxReplicas < 1 || *maxReplicas < *minReplicas {
		return errors.New("elastic requires 1 <= min <= max; serverless requires min=0 and max>=1")
	}
	if *idempotencyKey == "" {
		*idempotencyKey = fmt.Sprintf("cli-%s-%d", *name, time.Now().UnixNano())
	}
	path := "/api/v1/deployments"
	var request any
	if *targets != "" {
		if *computeMode != "elastic" {
			return errors.New("--compute serverless cannot be combined with --targets")
		}
		if gpuCountExplicit {
			return errors.New("--gpu-count applies only to provisioned capacity and cannot be combined with --targets")
		}
		if *cloud != "" || *gpu != "" {
			return errors.New("use either --targets or --cloud/--gpu")
		}
		path = "/api/v1/deployments/apply"
		request = workflows.ApplyExistingRequest{Name: *name, EndpointName: *endpointName, Model: model, Targets: splitTargets(*targets), RoutingStrategy: strategy, MinReplicas: *minReplicas, MaxReplicas: *maxReplicas, AutoscalingEnabled: *maxReplicas > *minReplicas}
	} else if *cloud != "" && *gpu != "" {
		request = workflows.CloudRequest{Name: *name, EndpointName: *endpointName, Model: model, ModelRevision: modelRevision, ModelSecretReferenceID: modelSecretReferenceID, ModelAdapters: modelAdapters, Runtime: runtimeEngine, RuntimeVersion: runtimeVersion, ComputeMode: *computeMode, Cloud: *cloud, ProviderAdapter: *providerAdapter, GPU: *gpu, GPUCount: *gpuCount, Region: *region, RuntimeArgs: runtimeArgs, RuntimeEnv: runtimeEnv, KernelConfigs: kernelConfigs, Workload: runtimeWorkload, Serving: servingTopology, MinReplicas: *minReplicas, MaxReplicas: *maxReplicas,
			ComputeConnectionID: selfServe.connectionID, BillingMode: selfServe.billingMode, ManagedRuntimeSeconds: selfServe.runtimeSeconds}
	} else {
		return errors.New("provide --targets or both --cloud and --gpu")
	}
	var response struct {
		Operation     domain.Operation     `json:"operation"`
		ContextLength *deployContextLength `json:"context_length"`
	}
	if err := controlJSON(ctx, cfg, http.MethodPost, path, *idempotencyKey, request, &response); err != nil {
		return fmt.Errorf("%w; safe retry key: %s", err, *idempotencyKey)
	}
	if *wait {
		if *output == "human" {
			fmt.Printf("Deployment  %s\nOperation   %s\nStatus      %s\n\nYou can close this terminal safely. Resume with:\n  infercrane operation watch %s\n\n", *name, response.Operation.ID, outputTheme(*output).badge(response.Operation.Status), response.Operation.ID)
		}
		operation, err := waitForOperationWithin(ctx, *waitTimeout, cfg, response.Operation.ID, progressFor(*output))
		if err != nil {
			return err
		}
		response.Operation = operation
	}
	logicalEndpoint := strings.TrimRight(cfg.ControlURL, "/") + "/v1"
	if *output == "json" {
		document := map[string]any{"deployment": *name, "endpoint": *endpointName, "base_url": logicalEndpoint, "model": model, "runtime": runtimeEngine, "provider": *cloud, "compute_mode": *computeMode, "idempotency_key": *idempotencyKey, "operation": response.Operation}
		if response.ContextLength != nil {
			document["context_length"] = response.ContextLength
		}
		encoded, _ := json.MarshalIndent(document, "", "  ")
		fmt.Println(string(encoded))
	} else if *output == "human" {
		fmt.Printf("Deployment       %s\nStable endpoint  %s\nBase URL         %s\nModel            %s\nRuntime          %s\nProvider         %s\nCompute          %s\n", *name, *endpointName, logicalEndpoint, model, runtimeEngine, displayValue(*cloud, "existing targets"), *computeMode)
		if response.ContextLength != nil {
			fmt.Printf("Context          %s\n", response.ContextLength.label())
		}
		fmt.Printf("Operation        %s\nStatus           %s\nRetry key        %s\n", response.Operation.ID, outputTheme(*output).badge(response.Operation.Status), *idempotencyKey)
		if response.ContextLength != nil && response.ContextLength.SetBy != "request" && response.ContextLength.Reason != "" {
			fmt.Printf("\n%s\n", response.ContextLength.Reason)
		}
		if response.Operation.Status == "succeeded" {
			fmt.Printf("\nNext\n  infercrane request %s --message \"Hello\"\n  infercrane status %s\n", *endpointName, *name)
		} else {
			fmt.Printf("\nFollow progress\n  infercrane operation watch %s\n  infercrane status %s --watch\n  infercrane events %s\n", response.Operation.ID, *name, *name)
		}
		printResourceLink(cfg, "deployment", *name)
	}
	_ = operationKind // deploy/apply share API semantics; retained for command UX.
	return nil
}

// deployContextLength is the context length the control plane reports for a
// new deployment: the bound in its engine arguments and who set it.
type deployContextLength struct {
	Tokens      *int   `json:"tokens"`
	ModelTokens *int   `json:"model_tokens"`
	SetBy       string `json:"set_by"`
	Reason      string `json:"reason"`
}

func (c deployContextLength) label() string {
	switch {
	case c.Tokens != nil && c.SetBy == "infercrane":
		return fmt.Sprintf("%d tokens, set by InferCrane", *c.Tokens)
	case c.Tokens != nil:
		return fmt.Sprintf("%d tokens", *c.Tokens)
	case c.ModelTokens != nil:
		return fmt.Sprintf("model maximum, %d tokens", *c.ModelTokens)
	}
	return "model maximum"
}

func displayValue(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}

type deploymentSummary struct {
	ID                  string    `json:"id"`
	Name                string    `json:"name"`
	Model               string    `json:"model"`
	Runtime             string    `json:"runtime"`
	RoutingStrategy     string    `json:"routing_strategy"`
	DesiredState        string    `json:"desired_state"`
	ObservedState       string    `json:"observed_state"`
	ActiveRevisionID    string    `json:"active_revision_id"`
	CandidateRevisionID string    `json:"candidate_revision_id"`
	MinReplicas         int       `json:"min_replicas"`
	MaxReplicas         int       `json:"max_replicas"`
	AutoscalingEnabled  bool      `json:"autoscaling_enabled"`
	UpdatedAt           time.Time `json:"updated_at"`
}
type targetView struct {
	ID                 string          `json:"id"`
	Name               string          `json:"name"`
	URL                string          `json:"url"`
	Provider           string          `json:"provider"`
	Runtime            string          `json:"runtime"`
	UpstreamModel      string          `json:"upstream_model"`
	Health             string          `json:"health"`
	ProviderResourceID string          `json:"provider_resource_id"`
	ProviderDetails    json.RawMessage `json:"provider_details"`
}
type replicaView struct {
	ID                 string          `json:"id"`
	RevisionID         string          `json:"revision_id"`
	ExternalKey        string          `json:"external_key"`
	LifecycleState     string          `json:"lifecycle_state"`
	Provider           string          `json:"provider"`
	ProviderRequestID  string          `json:"provider_request_id"`
	ProviderResourceID string          `json:"provider_resource_id"`
	Endpoint           string          `json:"endpoint"`
	Health             string          `json:"health"`
	Ordinal            int             `json:"ordinal"`
	ProviderDetails    json.RawMessage `json:"provider_details"`
}
type revisionView struct {
	ID               string          `json:"id"`
	Status           string          `json:"status"`
	SourceRevisionID string          `json:"source_revision_id"`
	Reason           string          `json:"reason"`
	Number           int             `json:"number"`
	Spec             json.RawMessage `json:"spec"`
}
type artifactView struct {
	ID                   string          `json:"id"`
	RevisionID           string          `json:"revision_id"`
	Source               string          `json:"source"`
	Repository           string          `json:"repository"`
	RequestedRevision    string          `json:"requested_revision"`
	ImmutableRevision    string          `json:"immutable_revision"`
	ModelIdentity        string          `json:"model_identity"`
	ApproximateSizeBytes *int64          `json:"approximate_size_bytes"`
	CacheState           string          `json:"cache_state"`
	RuntimeCompatibility json.RawMessage `json:"runtime_compatibility"`
	ResolvedAt           time.Time       `json:"resolved_at"`
}
type deploymentView struct {
	Deployment              deploymentSummary         `json:"deployment"`
	Targets                 []targetView              `json:"targets"`
	Replicas                []replicaView             `json:"replicas"`
	Revisions               []revisionView            `json:"revisions"`
	ModelArtifacts          []artifactView            `json:"model_artifacts"`
	RequestStats            domain.RequestStats       `json:"request_stats"`
	ColdStartStats          domain.ColdStartStats     `json:"cold_start_stats"`
	ReleaseGuardPolicy      domain.ReleaseGuardPolicy `json:"release_guard_policy"`
	ReleaseGuardEvaluations []releaseGuardView        `json:"release_guard_evaluations"`
	ActiveOperation         *domain.Operation         `json:"active_operation,omitempty"`
	LifecycleStatus         lifecycleStatusView       `json:"lifecycle_status"`
}

type lifecycleStatusView struct {
	ServingState          string `json:"serving_state"`
	ConvergenceState      string `json:"convergence_state"`
	CandidateState        string `json:"candidate_state"`
	ReadyReplicas         int    `json:"ready_replicas"`
	DesiredReplicas       int    `json:"desired_replicas"`
	ProvisioningReplicas  int    `json:"provisioning_replicas"`
	DrainingReplicas      int    `json:"draining_replicas"`
	UnhealthyTargets      int    `json:"unhealthy_targets"`
	BlockingOperationID   string `json:"blocking_operation_id"`
	BlockingOperationKind string `json:"blocking_operation_kind"`
}

type releaseGuardView struct {
	ID                  string          `json:"id"`
	ActiveRevisionID    string          `json:"active_revision_id"`
	CandidateRevisionID string          `json:"candidate_revision_id"`
	Decision            string          `json:"decision"`
	Reasons             json.RawMessage `json:"reasons"`
	Metrics             json.RawMessage `json:"metrics"`
	Policy              json.RawMessage `json:"policy"`
	CreatedAt           time.Time       `json:"created_at"`
}

// noDeploymentsLine and noEndpointsLine replace an empty table with what to
// run next.
const (
	noDeploymentsLine = "No deployments yet. Run infercrane start to pick a setup, or infercrane deploy MODEL."
	noEndpointsLine   = "No endpoints yet. Run infercrane deploy MODEL, or infercrane connect URL --as NAME for one you already run."
)

func listDeployments(ctx context.Context, cfg config.Config, args []string) error {
	// "deployments list" reads like "endpoints list", so it means the same,
	// before or after the flags.
	isList := func(arg string) bool { return arg == "list" || arg == "ls" }
	if len(args) > 0 && isList(args[0]) {
		args = args[1:]
	}
	fs := newFlagSet("deployments")
	output := fs.String("output", "human", "human or json")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 && isList(fs.Arg(0)) {
		if err := fs.Parse(fs.Args()[1:]); err != nil {
			return err
		}
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("infercrane deployments lists every deployment and takes no %q. Run `infercrane deployments`, or `infercrane status %s` for one deployment.\nusage: infercrane deployments [list] [--output human|json]", fs.Arg(0), fs.Arg(0))
	}
	if err := validateOutput(*output); err != nil {
		return err
	}
	var response struct {
		Data []deploymentSummary `json:"data"`
	}
	if err := controlJSON(ctx, cfg, http.MethodGet, "/api/v1/deployments", "", nil, &response); err != nil {
		return err
	}
	if *output == "json" {
		encoded, _ := json.MarshalIndent(response, "", "  ")
		fmt.Println(string(encoded))
		return nil
	}
	if *output != "human" {
		return errors.New("--output must be human or json")
	}
	if t := outputTheme(*output); t.styled {
		fmt.Print(renderDeploymentList(t, response.Data, time.Now()))
		return nil
	}
	if len(response.Data) == 0 {
		fmt.Println(noDeploymentsLine)
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tMODEL\tRUNTIME\tROUTING\tSTATUS")
	for _, r := range response.Data {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", r.Name, r.Model, r.Runtime, r.RoutingStrategy, r.ObservedState)
	}
	return w.Flush()
}
func routeAPICommand(ctx context.Context, cfg config.Config, args []string) error {
	const usage = "usage: infercrane route DEPLOYMENT --strategy STRATEGY [--output human|json]; infercrane deployments shows current routing"
	fs := newFlagSet("route")
	strategy := fs.String("strategy", "", "routing strategy")
	output := fs.String("output", "human", "human or json")
	name, err := parseSubjectFlags(fs, args, 0, usage)
	if err != nil {
		return err
	}
	if err = validateOutput(*output); err != nil {
		return err
	}
	if *strategy == "" {
		return errors.New(usage)
	}
	var response map[string]any
	if err = controlJSON(ctx, cfg, http.MethodPut, "/api/v1/deployments/"+url.PathEscape(name)+"/route", "", map[string]string{"strategy": *strategy}, &response); err != nil {
		return err
	}
	if *output == "json" {
		return printJSON(response)
	}
	fmt.Printf("%s routing set to %s\n", name, *strategy)
	return nil
}
func statusCommand(ctx context.Context, cfg config.Config, args []string) error {
	fs := newFlagSet("status")
	watch := fs.Bool("watch", false, "refresh until interrupted")
	output := fs.String("output", "human", "human or json")
	name, err := parseSubjectFlags(fs, args, 0, "usage: infercrane status DEPLOYMENT [--watch] [--output human|json]")
	if err != nil {
		return err
	}
	if err := validateOutput(*output); err != nil {
		return err
	}
	for {
		view, err := fetchDeployment(ctx, cfg, name)
		if err != nil {
			return err
		}
		if *output == "json" {
			encoded, _ := json.Marshal(view)
			fmt.Println(string(encoded))
		} else if *output == "human" {
			healthy := 0
			capacity := len(view.Replicas)
			if capacity > 0 {
				for _, replica := range view.Replicas {
					if replica.Health == "healthy" {
						healthy++
					}
				}
			} else {
				capacity = len(view.Targets)
				for _, target := range view.Targets {
					if target.Health == "healthy" {
						healthy++
					}
				}
			}
			d := view.Deployment
			lifecycle := view.LifecycleStatus
			if lifecycle.ServingState == "" { // Compatibility with older control planes.
				lifecycle.ServingState, lifecycle.ConvergenceState = d.ObservedState, "unknown"
				lifecycle.ReadyReplicas, lifecycle.DesiredReplicas = healthy, d.MinReplicas
			}
			t := outputTheme(*output)
			if t.styled && *watch {
				fmt.Print("\x1b[H\x1b[2J")
			}
			fmt.Print(renderDeploymentStatus(t, emptyAs(d.Name, name), view, lifecycle, capacity))
			if t.styled && *watch {
				fmt.Println("\n" + t.muted("Refreshing every 2s · Ctrl-C to stop"))
			}
		} else {
			return errors.New("--output must be human or json")
		}
		if !*watch {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(2 * time.Second):
		}
	}
}

// renderDeploymentStatus is the human view of one deployment. Plain output
// keeps the CLI's original lines so scripts reading it keep working.
func renderDeploymentStatus(t theme, name string, view deploymentView, lifecycle lifecycleStatusView, capacity int) string {
	d := view.Deployment
	serving, convergence := emptyAs(lifecycle.ServingState, "unknown"), emptyAs(lifecycle.ConvergenceState, "unknown")
	if !t.styled {
		out := fmt.Sprintf("%s  %s · %s\nModel        %s\nRuntime      %s\nServing      %s\nConvergence  %s\nReady        %d/%d\nCapacity     %d\nProvisioning %d\nDraining     %d\nCandidate    %s\nRouting      %s\nRevision     %s\nRequests/s   %.2f\nError rate   %.1f%%\n", name, t.badge(serving), t.badge(convergence), emptyAs(d.Model, "unknown"), emptyAs(d.Runtime, "unknown"), serving, convergence, lifecycle.ReadyReplicas, lifecycle.DesiredReplicas, capacity, lifecycle.ProvisioningReplicas, lifecycle.DrainingReplicas, emptyAs(lifecycle.CandidateState, "none"), emptyAs(d.RoutingStrategy, "unknown"), emptyAs(d.ActiveRevisionID, "none"), view.RequestStats.RequestsPerSecond, view.RequestStats.ErrorRate*100)
		if lifecycle.BlockingOperationID != "" {
			out += fmt.Sprintf("Operation    %s (%s)\n", lifecycle.BlockingOperationID, lifecycle.BlockingOperationKind)
		}
		return out
	}
	readyTone := toneWatch
	if lifecycle.DesiredReplicas > 0 && lifecycle.ReadyReplicas >= lifecycle.DesiredReplicas {
		readyTone = toneGood
	}
	var b strings.Builder
	b.WriteString(t.title(name) + "  " + t.badge(serving) + "  " + t.badge(convergence) + "\n")
	b.WriteString(t.muted(emptyAs(d.Model, "unknown")+" · "+emptyAs(d.Runtime, "unknown")) + "\n\n")
	names := []string{"Ready", "Capacity", "Provisioning", "Draining", "Candidate", "Routing", "Revision", "Requests/s", "Error rate"}
	values := []string{
		fmt.Sprintf("%d/%d replicas", lifecycle.ReadyReplicas, lifecycle.DesiredReplicas),
		strconv.Itoa(capacity), strconv.Itoa(lifecycle.ProvisioningReplicas), strconv.Itoa(lifecycle.DrainingReplicas),
		emptyAs(lifecycle.CandidateState, "none"), emptyAs(d.RoutingStrategy, "unknown"), emptyAs(d.ActiveRevisionID, "none"),
		fmt.Sprintf("%.2f", view.RequestStats.RequestsPerSecond), fmt.Sprintf("%.1f%%", view.RequestStats.ErrorRate*100),
	}
	if lifecycle.BlockingOperationID != "" {
		names = append(names, "Operation")
		values = append(values, lifecycle.BlockingOperationID+" ("+lifecycle.BlockingOperationKind+")")
	}
	b.WriteString(t.definitions(0, 12, names, values, func(index int, text string) string {
		switch names[index] {
		case "Ready":
			return t.tone(readyTone, text)
		case "Candidate", "Revision":
			if text == "none" {
				return t.muted(text)
			}
		case "Routing":
			if text == "unknown" {
				return t.muted(text)
			}
		}
		return text
	}))
	return b.String()
}

func fetchDeployment(ctx context.Context, cfg config.Config, name string) (deploymentView, error) {
	var view deploymentView
	err := controlJSON(ctx, cfg, http.MethodGet, "/api/v1/deployments/"+url.PathEscape(name), "", nil, &view)
	return view, err
}
func deleteAPICommand(ctx context.Context, cfg config.Config, args []string) error {
	fs := newFlagSet("delete")
	planOnly := fs.Bool("plan", false, "show deletion actions without mutating")
	yes := fs.Bool("yes", false, "confirm destructive deletion")
	wait := fs.Bool("wait", false, "wait for provider cleanup")
	waitTimeout := fs.Duration("wait-timeout", 0, "stop waiting after this duration; provider cleanup continues")
	idempotencyKey := fs.String("idempotency-key", "", "safe retry key")
	forgetUnreachable := fs.Bool("forget-unreachable", false, "after a delete failed with provider_backend_unavailable, remove replicas on a provider this control plane cannot reach from InferCrane's records only")
	output := fs.String("output", "human", "human or json")
	name, err := parseSubjectFlags(fs, args, 0, "usage: infercrane delete DEPLOYMENT [--plan | --yes] [--wait] [--forget-unreachable] [--output human|json]")
	if err != nil {
		return err
	}
	if *output != "human" && *output != "json" {
		return errors.New("--output must be human or json")
	}
	if *waitTimeout < 0 || (*waitTimeout > 0 && !*wait) {
		return errors.New("--wait-timeout must be non-negative and requires --wait")
	}
	actions := []string{"withdraw deployment from new routing", "delete every provider resource and verify inventory absence", "delete the endpoint InferCrane created for the deployment unless another backend is bound to it", "release the deployment name so it can be deployed again"}
	if *forgetUnreachable {
		actions = []string{"act only if an earlier delete of this deployment failed; a live deployment is refused with nothing changed, so delete it normally first", "retry that delete: delete every provider resource on a provider this control plane can reach, and verify inventory absence", "remove replicas on a provider this control plane cannot reach from InferCrane's records only; nothing at that provider is touched, so delete what is left there yourself", "delete the endpoint InferCrane created for the deployment unless another backend is bound to it", "release the deployment name so it can be deployed again"}
	}
	if *planOnly {
		if *output == "json" {
			encoded, _ := json.MarshalIndent(map[string]any{"deployment": name, "actions": actions}, "", "  ")
			fmt.Println(string(encoded))
		} else {
			fmt.Printf("Deletion plan: %s\n", name)
			for _, action := range actions {
				fmt.Printf("- %s\n", action)
			}
		}
		return nil
	}
	if !*yes {
		if !promptAllowed(*output) {
			return errors.New("deletion requires --yes; run with --plan first")
		}
		if err := confirmDeletion(ctx, cfg, outputTheme(*output), name, actions); err != nil {
			return err
		}
	}
	if *idempotencyKey == "" {
		*idempotencyKey = fmt.Sprintf("cli-delete-%s-%d", name, time.Now().UnixNano())
	}
	var response struct {
		Operation          domain.Operation  `json:"operation"`
		CancelledOperation *domain.Operation `json:"cancelled_operation"`
	}
	deletePath := "/api/v1/deployments/" + url.PathEscape(name)
	if *forgetUnreachable {
		deletePath += "?forget_unreachable=true"
	}
	if err := controlJSON(ctx, cfg, http.MethodDelete, deletePath, *idempotencyKey, nil, &response); err != nil {
		return fmt.Errorf("%w; safe retry key: %s", err, *idempotencyKey)
	}
	if response.CancelledOperation != nil && *output == "human" {
		fmt.Printf("Cancelled the unfinished deploy operation %s first; the deletion removes what it created.\n\n", response.CancelledOperation.ID)
	}
	if *wait {
		if *output == "human" {
			fmt.Printf("Deployment  %s\nOperation   %s\nStatus      %s\n\nYou can close this terminal safely. Resume with:\n  infercrane operation watch %s\n\n", name, response.Operation.ID, outputTheme(*output).badge(response.Operation.Status), response.Operation.ID)
		}
		operation, err := waitForOperationWithin(ctx, *waitTimeout, cfg, response.Operation.ID, progressFor(*output))
		if err != nil {
			return err
		}
		response.Operation = operation
	}
	if *output == "json" {
		document := map[string]any{"deployment": name, "idempotency_key": *idempotencyKey, "operation": response.Operation}
		if response.CancelledOperation != nil {
			document["cancelled_operation"] = response.CancelledOperation
		}
		encoded, _ := json.MarshalIndent(document, "", "  ")
		fmt.Println(string(encoded))
	} else if *output == "human" {
		fmt.Printf("Deployment  %s\nOperation   %s\nStatus      %s\nRetry key   %s\n", name, response.Operation.ID, outputTheme(*output).badge(response.Operation.Status), *idempotencyKey)
		if *forgetUnreachable && response.Operation.Status == "succeeded" {
			var finished struct {
				Result json.RawMessage `json:"result"`
			}
			if err := controlJSON(ctx, cfg, http.MethodGet, "/api/v1/operations/"+url.PathEscape(response.Operation.ID), "", nil, &finished); err == nil {
				fmt.Print(forgottenReplicasText(finished.Result))
			}
		}
	}
	return nil
}

// forgottenReplicasText says which replicas a delete removed from
// InferCrane's records only, and that nothing at their provider was touched.
// It is empty when the delete touched every provider it needed.
func forgottenReplicasText(resultJSON []byte) string {
	var result struct {
		RecordsOnly []struct {
			Ordinal            int    `json:"ordinal"`
			Provider           string `json:"provider"`
			ProviderResourceID string `json:"provider_resource_id"`
			ExternalKey        string `json:"external_key"`
		} `json:"records_only"`
	}
	if json.Unmarshal(resultJSON, &result) != nil || len(result.RecordsOnly) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\nRemoved from InferCrane's records only. Nothing at the provider was touched for:\n")
	for _, replica := range result.RecordsOnly {
		resource := emptyAs(replica.ProviderResourceID, emptyAs(replica.ExternalKey, "unknown resource"))
		fmt.Fprintf(&b, "  replica %d on %s: %s\n", replica.Ordinal, emptyAs(replica.Provider, "an unrecorded provider"), resource)
	}
	b.WriteString("Check that provider and delete anything still running there yourself.\n")
	return b.String()
}

func controlJSON(ctx context.Context, cfg config.Config, method, path, idempotencyKey string, requestBody, responseBody any) error {
	return controlJSONWithTimeout(ctx, cfg, method, path, idempotencyKey, requestBody, responseBody, 30*time.Second)
}

// rawRequestBody is sent byte for byte. Content addressed by its digest, such
// as an eval set, must not be re-encoded on the way.
type rawRequestBody []byte

func controlJSONWithTimeout(ctx context.Context, cfg config.Config, method, path, idempotencyKey string, requestBody, responseBody any, timeout time.Duration) error {
	var body io.Reader
	if raw, ok := requestBody.(rawRequestBody); ok {
		body = bytes.NewReader(raw)
	} else if requestBody != nil {
		encoded, err := json.Marshal(requestBody)
		if err != nil {
			return fmt.Errorf("encode control-plane request: %w", err)
		}
		body = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(cfg.ControlURL, "/")+path, body)
	if err != nil {
		return fmt.Errorf("create control-plane request: %w", err)
	}
	if cfg.APIKey != "" {
		request.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	}
	if requestBody != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if idempotencyKey != "" {
		request.Header.Set("Idempotency-Key", idempotencyKey)
	}
	client, err := controlHTTPClient(cfg, timeout)
	if err != nil {
		return err
	}
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("control plane %s is unreachable: %w", cfg.ControlURL, err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
		apiErr := &ControlError{StatusCode: response.StatusCode, Code: "http_error", Message: strings.TrimSpace(string(data))}
		var envelope struct {
			Error struct {
				Code        string `json:"code"`
				Category    string `json:"category"`
				Message     string `json:"message"`
				Retryable   bool   `json:"retryable"`
				Remediation string `json:"remediation"`
			} `json:"error"`
		}
		if json.Unmarshal(data, &envelope) == nil && envelope.Error.Code != "" {
			apiErr.Code, apiErr.Category, apiErr.Message = envelope.Error.Code, envelope.Error.Category, envelope.Error.Message
			apiErr.Retryable, apiErr.Remediation = envelope.Error.Retryable, envelope.Error.Remediation
		}
		return apiErr
	}
	if responseBody == nil || response.StatusCode == http.StatusNoContent {
		_, _ = io.Copy(io.Discard, response.Body)
		return nil
	}
	if err = json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(responseBody); err != nil {
		return fmt.Errorf("decode control-plane response: %w", err)
	}
	return nil
}

type ControlError struct {
	StatusCode  int
	Code        string
	Category    string
	Message     string
	Retryable   bool
	Remediation string
	// RequestID is the gateway's X-Request-ID for an inference call.
	RequestID string
}

// gatewayError turns an inference gateway refusal into one plain line and
// what to do next. The gateway answers in OpenAI's shape,
// {"error":{"message","type","code"}}; the raw body is never printed.
func gatewayError(cfg config.Config, endpoint string, status int, data []byte, requestID string) error {
	var envelope struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
			Code    any    `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(data, &envelope)
	code, _ := envelope.Error.Code.(string)
	if code == "" {
		code = envelope.Error.Type
	}
	if code == "" {
		code = fmt.Sprintf("http_%d", status)
	}
	message := strings.TrimSpace(envelope.Error.Message)
	if message == "" {
		message = fmt.Sprintf("the gateway refused the request (HTTP %d)", status)
	}
	apiErr := &ControlError{StatusCode: status, Code: code, Category: "inference", Message: message, RequestID: requestID}
	switch {
	case status == http.StatusPaymentRequired || code == "insufficient_balance":
		apiErr.Remediation = "Add credits under Billing in the dashboard, then send the request again."
		if link := dashboardURL(cfg, ""); link != "" {
			apiErr.Remediation = "Add credits under Billing in the dashboard (" + link + "), then send the request again."
		}
	case status == http.StatusUnauthorized:
		apiErr.Remediation = "Run infercrane login, or check INFERCRANE_API_KEY."
	case status == http.StatusForbidden:
		apiErr.Remediation = "This key may not call " + endpoint + ". Check its role and scopes with infercrane whoami."
	case status == http.StatusNotFound:
		apiErr.Remediation = "Check the name with infercrane endpoints."
	case status == http.StatusTooManyRequests:
		apiErr.Remediation, apiErr.Retryable = "Wait a moment and send the request again.", true
	case status >= 500:
		apiErr.Remediation, apiErr.Retryable = "Send the request again. If it keeps failing, run infercrane doctor "+endpoint+".", true
	default:
		apiErr.Remediation = "Change the request as the message says, then send it again."
	}
	return apiErr
}

func (e *ControlError) Error() string {
	detail := fmt.Sprintf("control plane %s", e.Code)
	if e.Category != "" {
		detail += " [" + e.Category + "]"
	}
	detail += ": " + e.Message
	if e.Remediation != "" {
		detail += "; next: " + e.Remediation
	}
	if e.Retryable {
		detail += " (retryable)"
	}
	return detail
}

func waitForOperation(ctx context.Context, cfg config.Config, id string, progress progressMode) (operation domain.Operation, err error) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var tracker *operationTracker
	if progress == progressLive {
		tracker = newOperationTracker(os.Stderr, themeFor(os.Stderr, "human"))
		defer func() { tracker.done(operation, time.Now()) }()
	}
	var lastRendered *domain.Operation
	var lastPrinted time.Time
	for {
		var current domain.Operation
		if err := controlJSON(ctx, cfg, http.MethodGet, "/api/v1/operations/"+url.PathEscape(id), "", nil, &current); err != nil {
			if ctx.Err() != nil {
				return current, watcherStoppedError(ctx.Err(), id)
			}
			return domain.Operation{}, err
		}
		operation = current
		now := time.Now()
		switch {
		case tracker != nil:
			tracker.update(operation, now)
		case progress == progressLines && shouldRenderOperationProgress(lastRendered, operation, lastPrinted, now):
			fmt.Fprintln(os.Stderr, renderOperationProgress(operation, now))
			copy := operation
			lastRendered = &copy
			lastPrinted = now
		}
		switch operation.Status {
		case "succeeded":
			return operation, nil
		case "failed":
			code := operation.ErrorCode
			if code == "" {
				code = "operation_failed"
			}
			return operation, fmt.Errorf("operation %s failed [%s] after %d/%d attempts: %s; inspect with: infercrane operation %s", id, code, operation.Attempt, operation.MaxAttempts, operation.Message, id)
		case "cancelled":
			return operation, fmt.Errorf("operation %s cancelled: %s", id, operation.Message)
		}
		select {
		case <-ctx.Done():
			return operation, watcherStoppedError(ctx.Err(), id)
		case <-ticker.C:
		}
	}
}

type WatcherStoppedError struct {
	Cause       error
	OperationID string
}

func (e *WatcherStoppedError) Error() string {
	return fmt.Sprintf("%v: watcher stopped; operation %s continues safely in the control plane (resume: infercrane operation watch %s; cancel: infercrane operation cancel %s)", e.Cause, e.OperationID, e.OperationID, e.OperationID)
}

func (e *WatcherStoppedError) Unwrap() error { return e.Cause }

func watcherStoppedError(cause error, id string) error {
	return &WatcherStoppedError{Cause: cause, OperationID: id}
}

func waitForOperationWithin(parent context.Context, timeout time.Duration, cfg config.Config, id string, progress progressMode) (domain.Operation, error) {
	if timeout <= 0 {
		return waitForOperation(parent, cfg, id, progress)
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	return waitForOperation(ctx, cfg, id, progress)
}

func operationCommand(ctx context.Context, cfg config.Config, args []string) error {
	if len(args) > 0 && args[0] == "list" {
		return operationListCommand(ctx, cfg, args[1:])
	}
	if len(args) > 0 && args[0] == "cancel" {
		operationID, err := commandSubject(args, 1, "usage: infercrane operation cancel ID")
		if err != nil || len(args) != 2 {
			return errors.New("usage: infercrane operation cancel ID")
		}
		if err := controlJSON(ctx, cfg, http.MethodPost, "/api/v1/operations/"+url.PathEscape(operationID)+"/cancel", "", nil, nil); err != nil {
			return err
		}
		fmt.Printf("cancellation requested for operation %s\n", operationID)
		return nil
	}
	watch, subjectIndex := false, 0
	usage := "usage: infercrane operation [inspect] ID [--output human|json] | operation list | operation watch ID | operation cancel ID"
	switch {
	case len(args) > 0 && args[0] == "inspect":
		subjectIndex = 1
	case len(args) > 0 && args[0] == "watch":
		watch, subjectIndex = true, 1
		usage = "usage: infercrane operation watch ID [--output human|json] [--wait-timeout DURATION]"
	}
	fs := newFlagSet("operation")
	output := fs.String("output", "human", "human or json")
	waitTimeout := fs.Duration("wait-timeout", 0, "stop watching locally after this duration without cancelling the operation")
	operationID, err := parseSubjectFlags(fs, args, subjectIndex, usage)
	if err != nil {
		return err
	}
	if err := validateOutput(*output); err != nil {
		return err
	}
	if *waitTimeout < 0 || (*waitTimeout > 0 && !watch) {
		return errors.New("--wait-timeout must be non-negative and requires operation watch")
	}
	var op domain.Operation
	if watch {
		op, err = waitForOperationWithin(ctx, *waitTimeout, cfg, operationID, progressFor(*output))
		if err != nil {
			return err
		}
	} else if err := controlJSON(ctx, cfg, http.MethodGet, "/api/v1/operations/"+url.PathEscape(operationID), "", nil, &op); err != nil {
		return err
	}
	if *output == "json" {
		encoded, _ := json.MarshalIndent(op, "", "  ")
		fmt.Println(string(encoded))
		return nil
	}
	elapsed := "unknown"
	if !op.CreatedAt.IsZero() {
		end := time.Now()
		if op.CompletedAt != nil {
			end = *op.CompletedAt
		}
		elapsed = end.Sub(op.CreatedAt).Round(time.Second).String()
	}
	updated := "unknown"
	if !op.UpdatedAt.IsZero() {
		updated = op.UpdatedAt.Format(time.RFC3339)
	}
	next := "not scheduled"
	if op.NextAttemptAt != nil {
		next = op.NextAttemptAt.Format(time.RFC3339)
	}
	fmt.Printf("%s  %s\nPhase      %s\nKind       %s\nResource   %s/%s\nProgress   %d%%\nChecks     %d/%d\nElapsed    %s\nUpdated    %s\nNext check %s\nMessage    %s\nRetryable  %t\nCancel     %t\n", op.ID, strings.ToUpper(op.Status), operationPhase(op), op.Kind, op.ResourceType, op.ResourceName, op.Progress, op.Attempt, op.MaxAttempts, elapsed, updated, next, op.Message, op.Retryable, op.CancelRequested)
	return nil
}

// operationListCommand shows recent durable operations, newest first, so an
// operation can be found without already knowing its ID.
func operationListCommand(ctx context.Context, cfg config.Config, args []string) error {
	const usage = "usage: infercrane operation list [--limit N] [--before RFC3339_TIME] [--output human|json]"
	fs := newFlagSet("operation list")
	limit := fs.Int("limit", 20, "maximum operations to list, newest first (1-500)")
	before := fs.String("before", "", "list only operations created before this RFC3339 time")
	output := fs.String("output", "human", "human or json")
	if err := parseFlagsOnly(fs, args, usage); err != nil {
		return err
	}
	if err := validateOutput(*output); err != nil {
		return err
	}
	if *limit < 1 || *limit > 500 {
		return errors.New("--limit must be between 1 and 500")
	}
	query := url.Values{"limit": {strconv.Itoa(*limit)}}
	if *before != "" {
		cursor, err := time.Parse(time.RFC3339Nano, *before)
		if err != nil {
			return errors.New("--before must be an RFC3339 time")
		}
		query.Set("before", cursor.UTC().Format(time.RFC3339Nano))
	}
	response := struct {
		Data []domain.Operation `json:"data"`
	}{}
	if err := controlJSON(ctx, cfg, http.MethodGet, "/api/v1/operations?"+query.Encode(), "", nil, &response); err != nil {
		return err
	}
	if response.Data == nil {
		response.Data = []domain.Operation{}
	}
	if *output == "json" {
		return printJSON(response)
	}
	if len(response.Data) == 0 {
		fmt.Println("No operations yet.")
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tKIND\tRESOURCE\tSTATUS\tPROGRESS\tCREATED")
	for _, op := range response.Data {
		resource := "unknown"
		if op.ResourceType != "" || op.ResourceName != "" {
			resource = emptyAs(op.ResourceType, "unknown") + "/" + emptyAs(op.ResourceName, "unknown")
		}
		created := "unknown"
		if !op.CreatedAt.IsZero() {
			created = op.CreatedAt.Format(time.RFC3339)
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d%%\t%s\n", op.ID, emptyAs(op.Kind, "unknown"), resource, emptyAs(op.Status, "unknown"), op.Progress, created)
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if last := response.Data[len(response.Data)-1]; len(response.Data) == *limit && !last.CreatedAt.IsZero() {
		fmt.Printf("\nOlder operations: infercrane operation list --before %s\n", last.CreatedAt.UTC().Format(time.RFC3339Nano))
	}
	fmt.Println("Inspect one: infercrane operation ID")
	return nil
}

func contextCommand(args []string) error {
	if len(args) == 0 || args[0] == "list" {
		settings, err := config.ClientConfiguration()
		if err != nil {
			return err
		}
		if len(settings.Contexts) == 0 {
			return errors.New("no contexts saved yet; run infercrane login")
		}
		names := make([]string, 0, len(settings.Contexts))
		for name := range settings.Contexts {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			marker := " "
			if name == settings.Current {
				marker = "*"
			}
			fmt.Printf("%s %-16s %s\n", marker, name, settings.Contexts[name].URL)
		}
		return nil
	}
	if args[0] == "use" {
		if len(args) != 2 {
			return errors.New("usage: infercrane context use NAME")
		}
		if err := config.SelectClientContext(args[1]); err != nil {
			return err
		}
		fmt.Printf("Current context  %s\n", args[1])
		return nil
	}
	if args[0] == "show" {
		settings, err := config.ClientConfiguration()
		if err != nil {
			return err
		}
		selected, ok := settings.Contexts[settings.Current]
		if !ok {
			return errors.New("no current context; run infercrane init")
		}
		fmt.Printf("Context        %s\nControl plane  %s\nCredential     configured\n", settings.Current, selected.URL)
		return nil
	}
	return errors.New("usage: infercrane context list | context show | context use NAME")
}

func authCommand(ctx context.Context, cfg config.Config, args []string) error {
	if len(args) == 0 || args[0] != "status" {
		return errors.New("usage: infercrane auth status|login|logout [--output human|json]")
	}
	fs := newFlagSet("auth status")
	output := fs.String("output", "human", "human or json")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if err := validateOutput(*output); err != nil {
		return err
	}
	var response struct {
		Principal struct {
			ID       string   `json:"id"`
			TenantID string   `json:"tenant_id"`
			Name     string   `json:"name"`
			Role     string   `json:"role"`
			Kind     string   `json:"kind"`
			Scopes   []string `json:"scopes"`
		} `json:"principal"`
	}
	if err := controlJSON(ctx, cfg, http.MethodGet, "/api/v1/whoami", "", nil, &response); err != nil {
		return err
	}
	if *output == "json" {
		encoded, _ := json.MarshalIndent(map[string]any{
			"principal": response.Principal, "context": cfg.ClientContextName, "control_url": cfg.ControlURL,
			"console_url": cfg.ConsoleURL, "credential_source": cfg.CredentialSource,
		}, "", "  ")
		fmt.Println(string(encoded))
		return nil
	}
	fmt.Printf("Authenticated  yes\nPrincipal      %s\nRole           %s\nScopes         %s\nTenant         %s\nControl plane  %s\n", response.Principal.Name, response.Principal.Role, strings.Join(response.Principal.Scopes, ","), response.Principal.TenantID, cfg.ControlURL)
	if cfg.CredentialSource != "" {
		fmt.Printf("Key from       %s\n", cfg.CredentialSource)
	}
	if response.Principal.Kind == clilogin.PrincipalKind {
		fmt.Println("Signed in by   infercrane login (revoke with infercrane logout)")
	}
	printDashboardLink(os.Stdout, dashboardURL(cfg, ""))
	return nil
}

func orphanAPICommand(ctx context.Context, cfg config.Config, args []string) error {
	fs := newFlagSet("orphans")
	output := fs.String("output", "human", "human or json")
	if err := parseFlagsOnly(fs, args, "usage: infercrane orphans [--output human|json]"); err != nil {
		return err
	}
	if err := validateOutput(*output); err != nil {
		return err
	}
	var response struct {
		Data []struct {
			Name               string    `json:"name"`
			Provider           string    `json:"provider"`
			ProviderResourceID string    `json:"provider_resource_id"`
			CreatedAt          time.Time `json:"created_at"`
		} `json:"data"`
	}
	if err := controlJSON(ctx, cfg, http.MethodGet, "/api/v1/orphans", "", nil, &response); err != nil {
		return err
	}
	if *output == "json" {
		encoded, _ := json.MarshalIndent(response, "", "  ")
		fmt.Println(string(encoded))
		return nil
	}
	if *output != "human" {
		return errors.New("--output must be human or json")
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tPROVIDER\tRESOURCE\tCREATED")
	for _, item := range response.Data {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", item.Name, item.Provider, item.ProviderResourceID, item.CreatedAt.Format(time.RFC3339))
	}
	return w.Flush()
}

func integrationsCommand(ctx context.Context, cfg config.Config, args []string) error {
	if len(args) > 0 && args[0] == "list" {
		args = args[1:]
	}
	fs := newFlagSet("integrations")
	output := fs.String("output", "human", "human or json")
	if err := parseFlagsOnly(fs, args, "usage: infercrane integrations [list] [--output human|json]"); err != nil {
		return err
	}
	if err := validateOutput(*output); err != nil {
		return err
	}
	var response struct {
		Data integration.Snapshot `json:"data"`
	}
	if err := controlJSON(ctx, cfg, http.MethodGet, "/api/v1/integrations", "", nil, &response); err != nil {
		return err
	}
	if *output == "json" {
		encoded, _ := json.MarshalIndent(response, "", "  ")
		fmt.Println(string(encoded))
		return nil
	}
	qualified := func(entries []integration.Qualification) string {
		states := make([]string, 0, len(entries))
		for _, entry := range entries {
			states = append(states, string(entry.State))
		}
		return strings.Join(states, ",")
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintf(w, "Provider contract\t%s\nRuntime contract\t%s\nComposition contract\t%s\n\n", response.Data.ProviderContract, response.Data.RuntimeContract, response.Data.CompositionContract)
	fmt.Fprintln(w, "TYPE\tADAPTER\tOWNER\tMODES/PROTOCOL\tQUALIFICATION")
	for _, provider := range response.Data.Providers {
		modes := make([]string, len(provider.Modes))
		for index, mode := range provider.Modes {
			modes[index] = string(mode)
		}
		fmt.Fprintf(w, "provider\t%s\t%s\t%s\t%s\n", provider.Adapter, provider.Cloud, strings.Join(modes, ","), qualified(provider.Qualification))
	}
	for _, runtime := range response.Data.Runtimes {
		fmt.Fprintf(w, "runtime\t%s\t%s\t%s\t%s\n", runtime.Runtime, runtime.EngineVersion, runtime.Protocol, qualified(runtime.Qualification))
	}
	for _, composition := range response.Data.Compositions {
		fmt.Fprintf(w, "%s\t%s\texternal\tcomposition\t%s\n", composition.Kind, composition.Adapter, qualified(composition.Qualification))
	}
	if len(response.Data.Compatibility) > 0 {
		fmt.Fprintln(w, "\nRUNTIME\tCLOUD\tMODE\tEVIDENCE STATE")
		for _, item := range response.Data.Compatibility {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", item.Runtime, item.Cloud, item.Mode, item.State)
		}
	}
	return w.Flush()
}

func systemCommand(ctx context.Context, cfg config.Config, args []string) error {
	if len(args) == 0 || args[0] != "instances" {
		return errors.New("usage: infercrane system instances [--output human|json]")
	}
	fs := newFlagSet("system instances")
	output := fs.String("output", "human", "human or json")
	if err := parseFlagsOnly(fs, args[1:], "usage: infercrane system instances [--output human|json]"); err != nil {
		return err
	}
	if err := validateOutput(*output); err != nil {
		return err
	}
	var response struct {
		Data              []domain.ControlPlaneInstance `json:"data"`
		Count             int                           `json:"count"`
		LiveWindowSeconds int                           `json:"live_window_seconds"`
	}
	if err := controlJSON(ctx, cfg, http.MethodGet, "/api/v1/system/instances", "", nil, &response); err != nil {
		return err
	}
	if *output == "json" {
		encoded, _ := json.MarshalIndent(response, "", "  ")
		fmt.Println(string(encoded))
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintf(w, "INSTANCE\tVERSION\tPROTOCOL\tHEARTBEAT\n")
	for _, instance := range response.Data {
		fmt.Fprintf(w, "%s\t%s\t%d..%d\t%s\n", instance.ID, instance.BinaryVersion, instance.ProtocolMin, instance.ProtocolMax, instance.HeartbeatAt.Format(time.RFC3339))
	}
	if len(response.Data) == 0 {
		fmt.Fprintln(w, "-\t-\t-\tno live instances")
	}
	return w.Flush()
}

func tenantAPICommand(ctx context.Context, cfg config.Config, args []string) error {
	if len(args) < 2 || args[0] != "create" {
		return errors.New("usage: infercrane tenant create ID [--name NAME]")
	}
	fs := newFlagSet("tenant create")
	name := fs.String("name", args[1], "tenant display name")
	if err := fs.Parse(args[2:]); err != nil {
		return err
	}
	var response map[string]any
	if err := controlJSON(ctx, cfg, http.MethodPost, "/api/v1/tenants", "", map[string]string{"id": args[1], "name": *name}, &response); err != nil {
		return err
	}
	fmt.Printf("tenant %s created\n", args[1])
	return nil
}

const principalUsage = "usage: infercrane principal list [--output human|json] | principal create NAME --role ROLE | principal rotate ID | principal revoke ID"

// principalSummary is one API key or service account as `principal list`
// shows it. The list API never returns a credential, so none is printed.
type principalSummary struct {
	ID            string     `json:"id"`
	Name          string     `json:"name"`
	Role          string     `json:"role"`
	Kind          string     `json:"kind"`
	Scopes        []string   `json:"scopes"`
	EndpointNames []string   `json:"endpoint_names,omitempty"`
	Disabled      bool       `json:"disabled"`
	CreatedAt     time.Time  `json:"created_at"`
	ExpiresAt     *time.Time `json:"expires_at,omitempty"`
}

func principalListCommand(ctx context.Context, cfg config.Config, args []string) error {
	fs := newFlagSet("principal list")
	output := fs.String("output", "human", "human or json")
	if err := parseFlagsOnly(fs, args, "usage: infercrane principal list [--output human|json]"); err != nil {
		return err
	}
	if err := validateOutput(*output); err != nil {
		return err
	}
	var response struct {
		Data []principalSummary `json:"data"`
	}
	if err := controlJSON(ctx, cfg, http.MethodGet, "/api/v1/principals", "", nil, &response); err != nil {
		return err
	}
	if *output == "json" {
		if response.Data == nil {
			response.Data = []principalSummary{}
		}
		return printJSON(response)
	}
	if len(response.Data) == 0 {
		fmt.Println("No API keys or service accounts yet. Create one with infercrane principal create NAME --role viewer.")
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tNAME\tKIND\tROLE\tSTATE\tCREATED\tEXPIRES")
	for _, item := range response.Data {
		state, expires := "active", "never"
		if item.Disabled {
			state = "revoked"
		}
		if item.ExpiresAt != nil {
			expires = item.ExpiresAt.UTC().Format("2006-01-02")
			if !item.Disabled && item.ExpiresAt.Before(time.Now()) {
				state = "expired"
			}
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", item.ID, item.Name, emptyAs(item.Kind, "unknown"), item.Role, state, item.CreatedAt.UTC().Format("2006-01-02"), expires)
	}
	return w.Flush()
}

func principalAPICommand(ctx context.Context, cfg config.Config, args []string) error {
	if len(args) == 0 {
		return errors.New(principalUsage)
	}
	switch args[0] {
	case "list", "ls":
		return principalListCommand(ctx, cfg, args[1:])
	case "create":
		if len(args) < 2 {
			return errors.New("usage: infercrane principal create NAME --role ROLE")
		}
		fs := newFlagSet("principal create")
		role := fs.String("role", "", "principal role")
		scopes := fs.String("scopes", "", "comma-separated scopes (defaults to the role ceiling)")
		if err := fs.Parse(args[2:]); err != nil {
			return err
		}
		if *role == "" {
			return errors.New("--role is required")
		}
		var response struct {
			Principal struct {
				ID, Name, Role, Kind, TenantID string
				Scopes                         []string `json:"scopes"`
			} `json:"principal"`
			Credential string `json:"credential"`
		}
		request := map[string]any{"name": args[1], "role": *role}
		if *scopes != "" {
			requested := strings.Split(*scopes, ",")
			for i := range requested {
				requested[i] = strings.TrimSpace(requested[i])
			}
			request["scopes"] = requested
		}
		if err := controlJSON(ctx, cfg, http.MethodPost, "/api/v1/principals", "", request, &response); err != nil {
			return err
		}
		fmt.Printf("service account %s created with role %s and scopes %s\nCredential  %s\n", response.Principal.ID, response.Principal.Role, strings.Join(response.Principal.Scopes, ","), response.Credential)
		return nil
	case "rotate":
		if len(args) != 2 {
			return errors.New("usage: infercrane principal rotate ID")
		}
		var response struct {
			Credential string `json:"credential"`
		}
		if err := controlJSON(ctx, cfg, http.MethodPost, "/api/v1/principals/"+url.PathEscape(args[1])+"/rotate", "", nil, &response); err != nil {
			return err
		}
		fmt.Printf("principal %s credential rotated\nCredential  %s\n", args[1], response.Credential)
		return nil
	case "revoke":
		if len(args) != 2 {
			return errors.New("usage: infercrane principal revoke ID")
		}
		if err := controlJSON(ctx, cfg, http.MethodDelete, "/api/v1/principals/"+url.PathEscape(args[1]), "", nil, nil); err != nil {
			return err
		}
		fmt.Printf("principal %s revoked\n", args[1])
		return nil
	default:
		return errors.New(principalUsage)
	}
}

func secretAPICommand(ctx context.Context, cfg config.Config, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: infercrane secret create NAME --sealed-from-env VARIABLE | --from-env VARIABLE | --kubernetes SECRET/KEY | --aws-secret ARN | secret list [--output human|json] | secret delete ID --yes")
	}
	switch args[0] {
	case "create":
		if len(args) < 2 {
			return errors.New("usage: infercrane secret create NAME --sealed-from-env VARIABLE | --from-env VARIABLE | --kubernetes SECRET/KEY | --aws-secret ARN")
		}
		fs := newFlagSet("secret create")
		sealedFromEnv := fs.String("sealed-from-env", "", "seal the value of this local environment variable in InferCrane; it is never shown again")
		fromEnv := fs.String("from-env", "", "operator only: reference a variable of the control plane's own environment")
		kubernetesSecret := fs.String("kubernetes", "", "name a Secret in the cluster's InferCrane namespace as SECRET/KEY; workers read it")
		awsSecret := fs.String("aws-secret", "", "name a Secrets Manager ARN; the worker's instance profile reads it")
		output := fs.String("output", "human", "human or json")
		if err := fs.Parse(args[2:]); err != nil {
			return err
		}
		chosen := 0
		for _, value := range []string{*sealedFromEnv, *fromEnv, *kubernetesSecret, *awsSecret} {
			if value != "" {
				chosen++
			}
		}
		if chosen != 1 {
			return errors.New("choose one of --sealed-from-env, --from-env, --kubernetes, or --aws-secret; raw secret values are never accepted as arguments")
		}
		if err := validateOutput(*output); err != nil {
			return err
		}
		var response struct {
			Secret domain.SecretReference `json:"secret"`
		}
		request := map[string]string{"name": args[1], "resolver": "env", "reference": *fromEnv}
		switch {
		case *sealedFromEnv != "":
			value, found := os.LookupEnv(*sealedFromEnv)
			if !found || strings.TrimSpace(value) == "" {
				return fmt.Errorf("environment variable %s is not set", *sealedFromEnv)
			}
			request = map[string]string{"name": args[1], "resolver": "sealed", "value": strings.TrimSpace(value)}
		case *kubernetesSecret != "":
			request = map[string]string{"name": args[1], "resolver": "kubernetes", "reference": *kubernetesSecret}
		case *awsSecret != "":
			request = map[string]string{"name": args[1], "resolver": "aws-secrets-manager", "reference": *awsSecret}
		}
		if err := controlJSON(ctx, cfg, http.MethodPost, "/api/v1/secrets", "", request, &response); err != nil {
			return err
		}
		if *output == "json" {
			return printJSON(response)
		}
		if response.Secret.Resolver == "sealed" {
			fmt.Printf("secret %s created\nSealed    the value is stored encrypted and never shown again\n", response.Secret.ID)
		} else {
			fmt.Printf("secret reference %s created\nResolver  %s:%s\n", response.Secret.ID, response.Secret.Resolver, response.Secret.Reference)
		}
		return nil
	case "list":
		fs := newFlagSet("secret list")
		output := fs.String("output", "human", "human or json")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if err := validateOutput(*output); err != nil {
			return err
		}
		var response struct {
			Data []domain.SecretReference `json:"data"`
		}
		if err := controlJSON(ctx, cfg, http.MethodGet, "/api/v1/secrets", "", nil, &response); err != nil {
			return err
		}
		if *output == "json" {
			return printJSON(response)
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "ID\tNAME\tRESOLVER\tREFERENCE")
		for _, item := range response.Data {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", item.ID, item.Name, item.Resolver, item.Reference)
		}
		return w.Flush()
	case "delete":
		if len(args) < 2 {
			return errors.New("usage: infercrane secret delete ID --yes")
		}
		fs := newFlagSet("secret delete")
		yes := fs.Bool("yes", false, "confirm deletion")
		if err := fs.Parse(args[2:]); err != nil {
			return err
		}
		if !*yes {
			return errors.New("secret reference deletion requires --yes")
		}
		if err := controlJSON(ctx, cfg, http.MethodDelete, "/api/v1/secrets/"+url.PathEscape(args[1]), "", nil, nil); err != nil {
			return err
		}
		fmt.Printf("secret reference %s deleted\n", args[1])
		return nil
	default:
		return errors.New("usage: infercrane secret create NAME --from-env VARIABLE | secret list | secret delete ID --yes")
	}
}

func externalAPICommand(ctx context.Context, cfg config.Config, args []string) error {
	deployment, err := commandSubject(args, 1, "usage: infercrane external configure DEPLOYMENT [flags] | external inspect DEPLOYMENT [--output human|json]")
	if err != nil {
		return err
	}
	switch args[0] {
	case "configure":
		fs := newFlagSet("external configure")
		target := fs.String("target", "", "attached external target name")
		adapter := fs.String("adapter", "openrouter", providerAdapterHelp)
		secretReference := fs.String("secret-reference", "", "secret reference ID")
		requestLimit := fs.Int64("request-limit", 0, "hard maximum reserved requests")
		costLimit := fs.String("cost-limit-usd", "", "hard USD reservation budget")
		maxRequestCost := fs.String("max-request-cost-usd", "", "worst-case USD reserved per request")
		overflowMode := fs.String("mode", "health", "health or health_and_queue")
		queueThreshold := fs.String("queue-threshold", "", "waiting-request threshold for queue overflow")
		breachIntervals := fs.Int("breach-intervals", 2, "consecutive queue breaches before overflow")
		recoveryIntervals := fs.Int("recovery-intervals", 2, "consecutive healthy observations before recovery")
		cooldownSeconds := fs.Int("cooldown-seconds", 60, "minimum seconds between route changes")
		signalMaxAgeSeconds := fs.Int("signal-max-age-seconds", 30, "maximum queue evidence age")
		acknowledge := fs.Bool("acknowledge-external-data", false, "acknowledge prompts and outputs leave controlled infrastructure")
		enable := fs.Bool("enable", false, "enable fallback after validation")
		output := fs.String("output", "human", "human or json")
		if err := fs.Parse(args[2:]); err != nil {
			return err
		}
		if *target == "" || *secretReference == "" || *requestLimit < 1 || *costLimit == "" || *maxRequestCost == "" {
			return errors.New("--target, --secret-reference, --request-limit, --cost-limit-usd, and --max-request-cost-usd are required")
		}
		if *enable && !*acknowledge {
			return errors.New("--enable requires --acknowledge-external-data")
		}
		if err := validateOutput(*output); err != nil {
			return err
		}
		costMicrousd, err := parseMicrousd(*costLimit)
		if err != nil {
			return fmt.Errorf("--cost-limit-usd: %w", err)
		}
		maxMicrousd, err := parseMicrousd(*maxRequestCost)
		if err != nil {
			return fmt.Errorf("--max-request-cost-usd: %w", err)
		}
		request := map[string]any{"target": *target, "adapter": *adapter, "secret_reference_id": *secretReference, "enabled": *enable, "privacy_acknowledged": *acknowledge, "request_limit": *requestLimit, "cost_limit_microusd": costMicrousd, "max_request_cost_microusd": maxMicrousd, "overflow_mode": *overflowMode, "breach_intervals": *breachIntervals, "recovery_intervals": *recoveryIntervals, "cooldown_seconds": *cooldownSeconds, "signal_max_age_seconds": *signalMaxAgeSeconds}
		if *overflowMode == "health_and_queue" {
			if *queueThreshold == "" {
				return errors.New("--queue-threshold is required for health_and_queue mode")
			}
			threshold, parseErr := strconv.ParseFloat(*queueThreshold, 64)
			if parseErr != nil || threshold <= 0 {
				return errors.New("--queue-threshold must be positive")
			}
			request["queue_threshold"] = threshold
		}
		var response struct {
			Policy domain.ExternalTargetPolicy `json:"policy"`
		}
		if err := controlJSON(ctx, cfg, http.MethodPut, "/api/v1/deployments/"+url.PathEscape(deployment)+"/external-policy", "", request, &response); err != nil {
			return err
		}
		if *output == "json" {
			return printJSON(response)
		}
		state := "configured (disabled)"
		if response.Policy.Enabled {
			state = "enabled"
		}
		fmt.Printf("External fallback %s\nDeployment       %s\nAdapter          %s\nMode             %s\nRequests         %d hard limit\nCost reservation $%s hard limit\nPrivacy          acknowledged\n", state, deployment, response.Policy.Adapter, response.Policy.OverflowMode, response.Policy.RequestLimit, formatMicrousd(response.Policy.CostLimitMicrousd))
		return nil
	case "inspect":
		fs := newFlagSet("external inspect")
		output := fs.String("output", "human", "human or json")
		if err := fs.Parse(args[2:]); err != nil {
			return err
		}
		if err := validateOutput(*output); err != nil {
			return err
		}
		var response struct {
			Policy domain.ExternalTargetPolicy `json:"policy"`
		}
		if err := controlJSON(ctx, cfg, http.MethodGet, "/api/v1/deployments/"+url.PathEscape(deployment)+"/external-policy", "", nil, &response); err != nil {
			return err
		}
		if *output == "json" {
			return printJSON(response)
		}
		fmt.Printf("Deployment       %s\nAdapter          %s\nEnabled          %t\nPrivacy          %t\nRequests         %d/%d reserved\nCost reservation $%s/$%s\n", deployment, response.Policy.Adapter, response.Policy.Enabled, response.Policy.PrivacyAcknowledged, response.Policy.RequestsReserved, response.Policy.RequestLimit, formatMicrousd(response.Policy.CostReservedMicrousd), formatMicrousd(response.Policy.CostLimitMicrousd))
		return nil
	default:
		return errors.New("usage: infercrane external configure DEPLOYMENT [flags] | external inspect DEPLOYMENT")
	}
}

func parseMicrousd(value string) (int64, error) {
	value = strings.TrimSpace(value)
	parts := strings.Split(value, ".")
	if len(parts) > 2 || parts[0] == "" || len(parts) == 2 && len(parts[1]) > 6 {
		return 0, errors.New("use a positive decimal with at most six fractional digits")
	}
	for _, part := range parts {
		for _, digit := range part {
			if digit < '0' || digit > '9' {
				return 0, errors.New("use a positive decimal with at most six fractional digits")
			}
		}
	}
	whole, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || whole > (1<<63-1)/1_000_000 {
		return 0, errors.New("USD amount is too large")
	}
	fraction := ""
	if len(parts) == 2 {
		fraction = parts[1]
	}
	fraction += strings.Repeat("0", 6-len(fraction))
	fractional, _ := strconv.ParseInt(fraction, 10, 64)
	result := whole*1_000_000 + fractional
	if result < 1 {
		return 0, errors.New("amount must be positive")
	}
	return result, nil
}

func formatMicrousd(value int64) string {
	return fmt.Sprintf("%d.%06d", value/1_000_000, value%1_000_000)
}

func inspectCommand(ctx context.Context, cfg config.Config, args []string) error {
	fs := newFlagSet("inspect")
	output := fs.String("output", "human", "human or json")
	name, err := parseSubjectFlags(fs, args, 0, "usage: infercrane inspect DEPLOYMENT [--output human|json]")
	if err != nil {
		return err
	}
	if err := validateOutput(*output); err != nil {
		return err
	}
	view, err := fetchDeployment(ctx, cfg, name)
	if err != nil {
		return err
	}
	if *output == "json" {
		encoded, _ := json.MarshalIndent(view, "", "  ")
		fmt.Println(string(encoded))
		return nil
	}
	if *output != "human" {
		return errors.New("--output must be human or json")
	}
	fmt.Printf("%s\nModel      %s\nRuntime    %s\nActive     %s\nCandidate  %s\n", emptyAs(view.Deployment.Name, name), emptyAs(view.Deployment.Model, "unknown"), emptyAs(view.Deployment.Runtime, "unknown"), emptyAs(view.Deployment.ActiveRevisionID, "none"), emptyAs(view.Deployment.CandidateRevisionID, "none"))
	for _, modelArtifact := range view.ModelArtifacts {
		if modelArtifact.RevisionID == view.Deployment.ActiveRevisionID {
			fmt.Printf("Artifact   %s\nCache      %s\n", modelArtifact.ModelIdentity, modelArtifact.CacheState)
		}
	}
	for _, replica := range view.Replicas {
		fmt.Printf("\nReplica    %s\nProvider   %s\nRequest    %s\nResource   %s\nEndpoint   %s\nState      %s/%s\n", replica.ID, replica.Provider, emptyAs(replica.ProviderRequestID, "none"), emptyAs(replica.ProviderResourceID, "none"), emptyAs(replica.Endpoint, "pending"), replica.LifecycleState, replica.Health)
		if len(replica.ProviderDetails) > 0 && string(replica.ProviderDetails) != "{}" {
			for _, line := range startupEvidenceLines(replica.ProviderDetails) {
				fmt.Println(line)
			}
			fmt.Printf("Details    %s\n", replica.ProviderDetails)
		}
	}
	return nil
}

func startupEvidenceLines(raw json.RawMessage) []string {
	var details struct {
		RuntimeReadyAt time.Time `json:"runtime_ready_at"`
		Startup        struct {
			CurrentStage  string `json:"current_stage"`
			ImageCache    string `json:"image_cache"`
			ArtifactCache string `json:"artifact_cache"`
			Stages        []struct {
				Name string    `json:"name"`
				At   time.Time `json:"at"`
			} `json:"stages"`
		} `json:"startup_evidence"`
	}
	if json.Unmarshal(raw, &details) != nil || len(details.Startup.Stages) == 0 {
		return nil
	}
	labels := map[string]string{
		"identity_start": "machine bootstrap", "identity_ready": "workload identity", "image_check": "image check",
		"accelerator_check": "accelerator check", "accelerator_ready": "accelerator ready", "gpu_driver_start": "GPU driver setup", "gpu_driver_ready": "GPU driver ready",
		"image_cache_hit": "image cache hit", "image_cache_miss_required": "required image cache miss", "image_pull_start": "image pull", "image_pull_complete": "image pulled",
		"artifact_check": "artifact check", "artifact_cache_unconfigured": "artifact cache unavailable", "artifact_cache_hit": "artifact cache hit", "artifact_cache_mount_failed": "artifact cache mount failed",
		"runtime_start": "runtime start", "runtime_container_started": "container started",
	}
	start := details.Startup.Stages[0].At
	lines := []string{fmt.Sprintf("Image      cache %s", emptyAs(details.Startup.ImageCache, "unknown")), fmt.Sprintf("Artifact   cache %s", emptyAs(details.Startup.ArtifactCache, "unknown")), "Startup    measured provider waterfall"}
	for _, stage := range details.Startup.Stages {
		label := labels[stage.Name]
		if label == "" {
			continue
		}
		lines = append(lines, fmt.Sprintf("  +%-8s %s", compactDuration(stage.At.Sub(start)), label))
	}
	if !details.RuntimeReadyAt.IsZero() && !start.IsZero() && !details.RuntimeReadyAt.Before(start) {
		lines = append(lines, fmt.Sprintf("  +%-8s runtime ready", compactDuration(details.RuntimeReadyAt.Sub(start))))
	}
	stageAt := map[string]time.Time{}
	for _, stage := range details.Startup.Stages {
		stageAt[stage.Name] = stage.At
	}
	phase := func(name, from, to string) {
		fromAt, fromOK := stageAt[from]
		toAt, toOK := stageAt[to]
		if fromOK && toOK && !toAt.Before(fromAt) {
			lines = append(lines, fmt.Sprintf("  %-18s %s", name, compactDuration(toAt.Sub(fromAt))))
		}
	}
	lines = append(lines, "Phases     measured boundaries")
	phase("workload identity", "identity_start", "identity_ready")
	phase("accelerator check", "accelerator_check", "accelerator_ready")
	phase("GPU driver setup", "gpu_driver_start", "gpu_driver_ready")
	phase("container transfer", "image_pull_start", "image_pull_complete")
	phase("artifact attach", "artifact_check", "artifact_cache_hit")
	phase("container launch", "runtime_start", "runtime_container_started")
	if containerAt, ok := stageAt["runtime_container_started"]; ok && !details.RuntimeReadyAt.IsZero() && !details.RuntimeReadyAt.Before(containerAt) {
		lines = append(lines, fmt.Sprintf("  %-18s %s", "model + runtime ready", compactDuration(details.RuntimeReadyAt.Sub(containerAt))))
	}
	lines = append(lines, "  provider allocation unavailable (provider boundary precedes machine bootstrap)")
	if details.Startup.ArtifactCache != "hit" {
		lines = append(lines, "  model download      unavailable (runtime does not expose a qualified artifact boundary)")
	} else {
		lines = append(lines, "  model materialize   included in model + runtime ready")
	}
	return lines
}

func compactDuration(value time.Duration) string {
	if value < 0 {
		return "unknown"
	}
	if value < time.Second {
		return value.Round(time.Millisecond).String()
	}
	return value.Round(time.Second).String()
}

type cliEvent struct {
	Type      string          `json:"type"`
	Summary   string          `json:"summary"`
	Payload   json.RawMessage `json:"payload"`
	CreatedAt time.Time       `json:"created_at"`
}

func deploymentEvents(ctx context.Context, cfg config.Config, name string) ([]cliEvent, error) {
	var response struct {
		Data []cliEvent `json:"data"`
	}
	err := controlJSON(ctx, cfg, http.MethodGet, "/api/v1/deployments/"+url.PathEscape(name)+"/events", "", nil, &response)
	return response.Data, err
}

func eventsCommand(ctx context.Context, cfg config.Config, args []string) error {
	fs := newFlagSet("events")
	output := fs.String("output", "human", "human or json")
	name, err := parseSubjectFlags(fs, args, 0, "usage: infercrane events DEPLOYMENT [--output human|json]")
	if err != nil {
		return err
	}
	if err := validateOutput(*output); err != nil {
		return err
	}
	events, err := deploymentEvents(ctx, cfg, name)
	if err != nil {
		return err
	}
	if *output == "json" {
		encoded, _ := json.MarshalIndent(map[string]any{"data": events}, "", "  ")
		fmt.Println(string(encoded))
		return nil
	}
	if *output != "human" {
		return errors.New("--output must be human or json")
	}
	for _, event := range events {
		fmt.Printf("%s  %-24s %s\n", event.CreatedAt.Format(time.RFC3339), event.Type, event.Summary)
	}
	return nil
}

func logsCommand(ctx context.Context, cfg config.Config, args []string) error {
	fs := newFlagSet("logs")
	follow := fs.Bool("follow", false, "continue streaming new events")
	since := fs.Duration("since", 0, "show events newer than this duration")
	eventType := fs.String("type", "", "filter by event type or type prefix")
	output := fs.String("output", "human", "human, or json for JSON Lines: one event object per line")
	name, err := parseSubjectFlags(fs, args, 0, "usage: infercrane logs DEPLOYMENT [--follow] [--since DURATION] [--type TYPE] [--output human|json]")
	if err != nil {
		return err
	}
	if err := validateOutput(*output); err != nil {
		return err
	}
	seen := map[string]struct{}{}
	for {
		events, err := deploymentEvents(ctx, cfg, name)
		if err != nil {
			return err
		}
		cutoff := time.Time{}
		if *since > 0 {
			cutoff = time.Now().Add(-*since)
		}
		for _, event := range events {
			if !cutoff.IsZero() && event.CreatedAt.Before(cutoff) {
				continue
			}
			if *eventType != "" && event.Type != *eventType && !strings.HasPrefix(event.Type, *eventType+".") {
				continue
			}
			identity := event.CreatedAt.Format(time.RFC3339Nano) + "\x00" + event.Type + "\x00" + event.Summary
			if _, exists := seen[identity]; exists {
				continue
			}
			seen[identity] = struct{}{}
			if *output == "json" {
				encoded, err := json.Marshal(event)
				if err != nil {
					return err
				}
				fmt.Println(string(encoded))
			} else {
				fmt.Printf("%s  %-24s %s\n", event.CreatedAt.Format("15:04:05"), event.Type, event.Summary)
			}
		}
		if !*follow {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(2 * time.Second):
		}
	}
}

func requestCommand(ctx context.Context, cfg config.Config, args []string) error {
	if len(args) > 0 && args[0] == "inspect" {
		return requestInspectCommand(ctx, cfg, args[1:])
	}
	fs := newFlagSet("request")
	message := fs.String("message", "Say hello in one sentence.", "user message")
	protocol := fs.String("protocol", "chat", "chat, responses, embeddings, completions, or batch")
	stream := fs.Bool("stream", false, "stream response text as it arrives")
	output := fs.String("output", "human", "human or json")
	name, err := parseSubjectFlags(fs, args, 0, "usage: infercrane request ENDPOINT [--protocol chat|responses|embeddings|completions|batch] [--message TEXT] [--stream] [--output human|json]")
	if err != nil {
		return err
	}
	if err := validateOutput(*output); err != nil {
		return err
	}
	if strings.TrimSpace(*message) == "" {
		return errors.New("--message cannot be empty")
	}
	if *stream && *output == "json" {
		return errors.New("--stream cannot be combined with --output json")
	}
	path := ""
	payload := map[string]any{"model": name}
	switch *protocol {
	case "chat":
		path = "/v1/chat/completions"
		payload["messages"] = []map[string]string{{"role": "user", "content": *message}}
		payload["stream"] = *stream
	case "responses":
		path = "/v1/responses"
		payload["input"] = *message
	case "embeddings":
		path = "/v1/embeddings"
		payload["input"] = *message
		if *stream {
			return errors.New("--stream is not supported with --protocol embeddings")
		}
	case "completions":
		path = "/v1/completions"
		payload["prompt"] = *message
	case "batch":
		path = "/v1/chat/completions/batch"
		payload["messages"] = [][]map[string]string{{{"role": "user", "content": *message}}}
		if *stream {
			return errors.New("--stream is not supported with --protocol batch")
		}
	default:
		return errors.New("--protocol must be chat, responses, embeddings, completions, or batch")
	}
	if *stream {
		payload["stream"] = true
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encode inference request: %w", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(cfg.ControlURL, "/")+path, bytes.NewReader(encoded))
	if err != nil {
		return fmt.Errorf("create inference request: %w", err)
	}
	request.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	request.Header.Set("Content-Type", "application/json")
	requestClient, err := controlHTTPClient(cfg, 0)
	if err != nil {
		return err
	}
	response, err := requestClient.Do(request)
	if err != nil {
		return fmt.Errorf("inference endpoint %s is unreachable: %w", cfg.ControlURL, err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
		return gatewayError(cfg, name, response.StatusCode, data, strings.TrimSpace(response.Header.Get("X-Request-ID")))
	}
	responseBody, err := decodedInferenceBody(response.Body)
	if err != nil {
		return fmt.Errorf("decode inference response body: %w", err)
	}
	// The gateway's own request ID finds this call again with
	// infercrane request inspect. It goes to stderr in human output so the
	// answer on stdout stays clean for pipes.
	requestID := strings.TrimSpace(response.Header.Get("X-Request-ID"))
	if *stream {
		if err = printStream(responseBody); err != nil {
			return err
		}
		printRequestID(requestID)
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(responseBody, 8<<20))
	if err != nil {
		return fmt.Errorf("read inference response: %w", err)
	}
	var result struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage json.RawMessage `json:"usage,omitempty"`
	}
	if err = json.Unmarshal(data, &result); err != nil {
		return fmt.Errorf("decode inference response: %w", err)
	}
	if *output == "json" {
		var complete any
		if err = json.Unmarshal(data, &complete); err != nil {
			return fmt.Errorf("decode inference JSON: %w", err)
		}
		if object, isObject := complete.(map[string]any); isObject && requestID != "" {
			// The upstream "id" belongs to the model server; this is
			// InferCrane's, the one request inspect and Activity find.
			object["infercrane_request_id"] = requestID
		}
		out, _ := json.MarshalIndent(complete, "", "  ")
		fmt.Println(string(out))
		return nil
	}
	if *protocol != "chat" {
		var complete any
		if err = json.Unmarshal(data, &complete); err != nil {
			return fmt.Errorf("decode inference JSON: %w", err)
		}
		out, _ := json.MarshalIndent(complete, "", "  ")
		fmt.Println(string(out))
		printRequestID(requestID)
		return nil
	}
	if len(result.Choices) == 0 {
		return errors.New("inference response contained no choices")
	}
	fmt.Println(result.Choices[0].Message.Content)
	printRequestID(requestID)
	return nil
}

// printRequestID names the gateway request ID on stderr, with the command
// that finds the call again.
func printRequestID(requestID string) {
	if requestID == "" {
		return
	}
	fmt.Fprintf(os.Stderr, "\nRequest ID  %s  (infercrane request inspect %s)\n", requestID, requestID)
}

func decodedInferenceBody(body io.Reader) (io.Reader, error) {
	buffered := bufio.NewReader(body)
	prefix, err := buffered.Peek(2)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, bufio.ErrBufferFull) {
		return nil, err
	}
	if len(prefix) != 2 || prefix[0] != 0x1f || prefix[1] != 0x8b {
		return buffered, nil
	}
	decoded, err := gzip.NewReader(buffered)
	if err != nil {
		return nil, err
	}
	return decoded, nil
}

func requestInspectCommand(ctx context.Context, cfg config.Config, args []string) error {
	fs := newFlagSet("request inspect")
	output := fs.String("output", "human", "human or json")
	requestID, err := parseSubjectFlags(fs, args, 0, "usage: infercrane request inspect REQUEST_ID [--output human|json]")
	if err != nil {
		return err
	}
	var response map[string]any
	if err := controlJSON(ctx, cfg, http.MethodGet, "/api/v1/requests/"+url.PathEscape(requestID), "", nil, &response); err != nil {
		return err
	}
	if *output == "json" {
		return printJSON(response)
	}
	if response["kind"] == "hosted_model_api" {
		fmt.Print(hostedRequestInspectionText(response))
		return nil
	}
	fmt.Printf("Request        %s\n\nResolution\n  Logical model  %v\n  Endpoint       %v\n  Environment    %v\n  Binding        %v\n  Deployment     %s\n  Revision       %s\n  Target         %s\n  Provider       %v\n  Runtime        %v\n\nTiming\n  Queue          %s\n  TTFT           %s\n  Generation     %s\n  Total          %s\n\nUsage\n  Input          %s\n  Output         %s\n  Streaming      %v\n\nOutcome\n  Status         %v\n  Retries        %v\n  Fallback       %s\n  Error          %s\n\nPrivacy\n  Content        not recorded\n", response["request_id"], response["logical_model"], response["endpoint"], response["environment"], response["binding"], inspectionValue(response["deployment"]), inspectionValue(response["revision"]), inspectionValue(response["target"]), response["provider"], response["runtime"], inspectionMetric(response["queue_ms"], "ms"), inspectionMetric(response["ttft_ms"], "ms"), inspectionMetric(response["generation_ms"], "ms"), inspectionMetric(response["latency_ms"], "ms"), inspectionMetric(response["input_tokens"], "tokens"), inspectionMetric(response["output_tokens"], "tokens"), response["streaming"], response["status_code"], response["retry_count"], inspectionValue(response["fallback_reason"]), inspectionValue(response["error_type"]))
	return nil
}

// hostedRequestInspectionText is the human view of a hosted Model API call.
// The request log has no row for it, so it shows the billing record and says
// what is not recorded.
func hostedRequestInspectionText(response map[string]any) string {
	charged := "not charged yet"
	if value, ok := response["charged_microusd"].(float64); ok {
		charged = fmt.Sprintf("%.6f USD", value/1_000_000)
	} else if response["billing_state"] == "released" {
		charged = "not charged"
	}
	return fmt.Sprintf("Request        %s\nKind           hosted Model API call\nModel          %s\n\nBilling\n  State          %s\n  Charged        %s\n  Input          %s\n  Output         %s\n\nTiming\n  Reserved       %s\n  Sent           %s\n  First byte     %s\n\nNot recorded\n  The request log has no entry for hosted Model API calls. Status code,\n  latency, time to first token, and routing are not recorded for them.\n\nPrivacy\n  Content        not recorded\n",
		inspectionValue(response["request_id"]), inspectionValue(response["model"]), inspectionValue(response["billing_state"]), charged,
		inspectionMetric(response["input_tokens"], "tokens"), inspectionMetric(response["output_tokens"], "tokens"),
		inspectionValue(response["reserved_at"]), inspectionValue(response["sent_at"]), inspectionValue(response["response_started_at"]))
}

func inspectionValue(value any) string {
	if value == nil || strings.TrimSpace(fmt.Sprint(value)) == "" || fmt.Sprint(value) == "<nil>" {
		return "—"
	}
	return fmt.Sprint(value)
}

func inspectionMetric(value any, unit string) string {
	if inspectionValue(value) == "—" {
		return "unavailable"
	}
	return fmt.Sprintf("%v %s", value, unit)
}

func printStream(body io.Reader) error {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 64*1024), 1<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			fmt.Println()
			return nil
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if json.Unmarshal([]byte(data), &chunk) != nil {
			continue
		}
		for _, choice := range chunk.Choices {
			fmt.Print(choice.Delta.Content)
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read inference stream: %w", err)
	}
	return errors.New("inference stream ended before [DONE]")
}

func explainCommand(ctx context.Context, cfg config.Config, args []string) error {
	if len(args) > 0 && args[0] == "scaling" {
		return explainScalingCommand(ctx, cfg, args[1:])
	}
	if len(args) > 0 && args[0] == "cold-start" {
		fs := newFlagSet("explain cold-start")
		output := fs.String("output", "human", "human or json")
		name, err := parseSubjectFlags(fs, args, 1, "usage: infercrane explain cold-start DEPLOYMENT [--output human|json]")
		if err != nil {
			return err
		}
		if err := validateOutput(*output); err != nil {
			return err
		}
		view, err := fetchDeployment(ctx, cfg, name)
		if err != nil {
			return err
		}
		stats := view.ColdStartStats
		if *output == "json" {
			encoded, _ := json.MarshalIndent(map[string]any{"deployment": name, "cold_start": stats}, "", "  ")
			fmt.Println(string(encoded))
			return nil
		}
		if *output != "human" {
			return errors.New("--output must be human or json")
		}
		fmt.Printf("%s cold-start evidence\nClassified requests  %d\nCold starts          %d\nWarm requests        %d\n", name, stats.ClassifiedRequests, stats.ColdStarts, stats.WarmRequests)
		if stats.ColdTTFTP50MS != nil {
			fmt.Printf("Cold TTFT p50        %.1fms\n", *stats.ColdTTFTP50MS)
		}
		if stats.ColdTTFTP95MS != nil {
			fmt.Printf("Cold TTFT p95        %.1fms\n", *stats.ColdTTFTP95MS)
		} else if stats.ColdStarts > 0 {
			fmt.Println("Cold TTFT p95        unavailable (requires at least 20 classified cold starts)")
		}
		if stats.WarmTTFTP50MS != nil {
			fmt.Printf("Warm TTFT p50        %.1fms\n", *stats.WarmTTFTP50MS)
		}
		if stats.WarmTTFTP95MS != nil {
			fmt.Printf("Warm TTFT p95        %.1fms\n", *stats.WarmTTFTP95MS)
		} else if stats.WarmRequests > 0 {
			fmt.Println("Warm TTFT p95        unavailable (requires at least 20 classified warm requests)")
		}
		if stats.TimeToReadyP50MS != nil {
			fmt.Printf("Time-to-ready p50    %.1fms\n", *stats.TimeToReadyP50MS)
		} else {
			fmt.Println("Time-to-ready        unavailable (provider does not expose a trustworthy readiness boundary)")
		}
		if stats.BottleneckCode != "" {
			fmt.Printf("Bottleneck           %s\n", stats.BottleneckCode)
		}
		if len(stats.UnavailableBoundaries) > 0 {
			fmt.Printf("Unavailable          %s\n", strings.Join(stats.UnavailableBoundaries, ", "))
		}
		fmt.Printf("Evidence             %s\n", stats.Evidence)
		return nil
	}
	if len(args) > 0 && args[0] == "rollout" {
		return explainRolloutCommand(ctx, cfg, args[1:])
	}
	fs := newFlagSet("explain")
	output := fs.String("output", "human", "human or json")
	name, err := parseSubjectFlags(fs, args, 0, "usage: infercrane explain [scaling|rollout|cold-start] DEPLOYMENT [--output human|json]")
	if err != nil {
		return err
	}
	if err := validateOutput(*output); err != nil {
		return err
	}
	view, err := fetchDeployment(ctx, cfg, name)
	if err != nil {
		return err
	}
	reasons := []string{}
	if view.ActiveOperation != nil {
		reason := fmt.Sprintf("operation %s (%s) is %s at %d%%", view.ActiveOperation.ID, view.ActiveOperation.Kind, view.ActiveOperation.Status, view.ActiveOperation.Progress)
		if view.ActiveOperation.Message != "" {
			reason += ": " + view.ActiveOperation.Message
		}
		if view.ActiveOperation.ErrorCode != "" {
			reason += " [" + view.ActiveOperation.ErrorCode + "]"
		}
		reasons = append(reasons, reason)
	}
	for _, replica := range view.Replicas {
		if replica.Health != "healthy" {
			reasons = append(reasons, fmt.Sprintf("replica %s is %s (%s)", replica.ID, replica.LifecycleState, replica.Health))
		}
	}
	if len(reasons) == 0 {
		reasons = append(reasons, "all persisted replicas are healthy")
	}
	result := map[string]any{"deployment": view.Deployment.Name, "state": view.Deployment.ObservedState, "reasons": reasons, "active_revision_id": view.Deployment.ActiveRevisionID, "candidate_revision_id": view.Deployment.CandidateRevisionID, "blocking_operation": view.ActiveOperation}
	if *output == "json" {
		encoded, _ := json.MarshalIndent(result, "", "  ")
		fmt.Println(string(encoded))
		return nil
	}
	if *output != "human" {
		return errors.New("--output must be human or json")
	}
	fmt.Printf("%s is %s\n", view.Deployment.Name, view.Deployment.ObservedState)
	for _, reason := range reasons {
		fmt.Printf("- %s\n", reason)
	}
	return nil
}

func explainRolloutCommand(ctx context.Context, cfg config.Config, args []string) error {
	fs := newFlagSet("explain rollout")
	output := fs.String("output", "human", "human or json")
	name, err := parseSubjectFlags(fs, args, 0, "usage: infercrane explain rollout DEPLOYMENT [--output human|json]")
	if err != nil {
		return err
	}
	if err := validateOutput(*output); err != nil {
		return err
	}
	view, err := fetchDeployment(ctx, cfg, name)
	if err != nil {
		return err
	}
	result := map[string]any{"deployment": view.Deployment.Name, "active_revision_id": view.Deployment.ActiveRevisionID, "candidate_revision_id": view.Deployment.CandidateRevisionID, "explanation_code": "no_candidate", "reasons": []any{}}
	if view.Deployment.CandidateRevisionID != "" {
		result["explanation_code"] = "candidate_pending_evaluation"
		for _, revision := range view.Revisions {
			if revision.ID == view.Deployment.CandidateRevisionID && revision.Reason != "" {
				result["candidate_status"] = revision.Status
				result["reasons"] = []any{map[string]any{"code": "revision_reason", "message": revision.Reason}}
			}
		}
	}
	if len(view.ReleaseGuardEvaluations) > 0 {
		latest := view.ReleaseGuardEvaluations[0]
		result["evaluation_id"], result["decision"], result["evaluated_at"] = latest.ID, latest.Decision, latest.CreatedAt
		result["active_revision_id"], result["candidate_revision_id"] = latest.ActiveRevisionID, latest.CandidateRevisionID
		var reasons any = []any{}
		if len(latest.Reasons) > 0 {
			_ = json.Unmarshal(latest.Reasons, &reasons)
		}
		result["reasons"] = reasons
		var metrics any = map[string]any{}
		if len(latest.Metrics) > 0 {
			_ = json.Unmarshal(latest.Metrics, &metrics)
		}
		result["metrics"] = metrics
		var policy any = map[string]any{}
		if len(latest.Policy) > 0 {
			_ = json.Unmarshal(latest.Policy, &policy)
		}
		result["policy"] = policy
		result["explanation_code"] = "release_guard_" + strings.ToLower(latest.Decision)
	}
	if *output == "json" {
		encoded, _ := json.MarshalIndent(result, "", "  ")
		fmt.Println(string(encoded))
		return nil
	}
	if *output != "human" {
		return errors.New("--output must be human or json")
	}
	fmt.Printf("%s rollout\nActive       %s\nCandidate    %s\nExplanation  %s\n", view.Deployment.Name, emptyAs(result["active_revision_id"].(string), "none"), emptyAs(result["candidate_revision_id"].(string), "none"), result["explanation_code"])
	if decision, ok := result["decision"].(string); ok {
		fmt.Printf("Guard        %s\n", decision)
	}
	encoded, _ := json.Marshal(result["reasons"])
	fmt.Printf("Reasons      %s\n", encoded)
	if evaluated, ok := result["evaluated_at"].(time.Time); ok {
		fmt.Printf("Evaluated    %s\n", evaluated.Format(time.RFC3339))
	}
	return nil
}

func explainScalingCommand(ctx context.Context, cfg config.Config, args []string) error {
	fs := newFlagSet("explain scaling")
	output := fs.String("output", "human", "human or json")
	name, err := parseSubjectFlags(fs, args, 0, "usage: infercrane explain scaling DEPLOYMENT [--output human|json]")
	if err != nil {
		return err
	}
	if err := validateOutput(*output); err != nil {
		return err
	}
	var response struct {
		Data []struct {
			ID          string          `json:"id"`
			Action      string          `json:"action"`
			OldReplicas int             `json:"old_replicas"`
			NewReplicas int             `json:"new_replicas"`
			Reason      string          `json:"reason"`
			Signals     json.RawMessage `json:"signals"`
			CreatedAt   time.Time       `json:"created_at"`
		} `json:"data"`
	}
	if err := controlJSON(ctx, cfg, http.MethodGet, "/api/v1/deployments/"+url.PathEscape(name)+"/scaling-decisions?limit=20", "", nil, &response); err != nil {
		return err
	}
	if *output == "json" {
		encoded, _ := json.MarshalIndent(response, "", "  ")
		fmt.Println(string(encoded))
		return nil
	}
	if *output != "human" {
		return errors.New("--output must be human or json")
	}
	if len(response.Data) == 0 {
		fmt.Printf("%s has no persisted scaling evaluation yet\n", name)
		return nil
	}
	latest := response.Data[0]
	fmt.Printf("%s scaling: %s\nReplicas    %d -> %d\nReason      %s\nSignals     %s\nEvaluated   %s\n", name, latest.Action, latest.OldReplicas, latest.NewReplicas, latest.Reason, latest.Signals, latest.CreatedAt.Format(time.RFC3339))
	return nil
}

func emptyAs(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

func rolloutCommand(ctx context.Context, cfg config.Config, args []string) error {
	if _, err := commandSubject(args, 1, "usage: infercrane rollout inspect|policy|create|provision|validate|evaluate|promote|reject|rollback DEPLOYMENT [REVISION] [flags]"); err != nil {
		return err
	}
	if args[0] == "policy" && args[1] == "set" {
		name, err := commandSubject(args, 2, "usage: infercrane rollout policy set DEPLOYMENT [policy flags]")
		if err != nil {
			return err
		}
		var policy domain.ReleaseGuardPolicy
		if err := controlJSON(ctx, cfg, http.MethodGet, "/api/v1/deployments/"+url.PathEscape(name)+"/release-guard/policy", "", nil, &policy); err != nil {
			return err
		}
		fs := newFlagSet("rollout policy set")
		enabled := fs.Bool("enabled", policy.Enabled, "enable Release Guard")
		compatibility := fs.Bool("require-compatibility", policy.RequireCompatibilityEvidence, "require comparable model/runtime evidence")
		synthetic := fs.Bool("require-synthetic", policy.RequireSyntheticEvidence, "require bounded AIPerf validation")
		quality := fs.Bool("require-quality", policy.RequireQualityEvidence, "require signed comparable semantic quality evidence")
		autoRollback := fs.Bool("auto-rollback", policy.AutoRollbackEnabled, "monitor the rolled-out revision and roll it back automatically when Release Guard rejects it")
		minimum := fs.Int("minimum-requests", policy.MinimumRequests, "minimum measured requests per revision")
		maxCost := fs.String("max-cost-regression", "", "maximum sourced cost regression percent; omit to preserve")
		minimumQuality := fs.String("minimum-quality-score", "", "minimum candidate score from 0 to 1; omit to preserve")
		maxQualityRegression := fs.String("max-quality-regression", "", "maximum comparable score regression percent; omit to preserve")
		qualityMode := fs.String("quality-comparison", policy.QualityComparisonMode, "quality comparison mode: threshold or bootstrap")
		bootstrapAlpha := fs.Float64("quality-bootstrap-alpha", policy.QualityBootstrapAlpha, "paired-bootstrap alpha")
		bootstrapMinimum := fs.Int("quality-bootstrap-min-samples", policy.QualityBootstrapMinSamples, "minimum paired quality samples")
		bootstrapSeed := fs.Int64("quality-bootstrap-seed", policy.QualityBootstrapSeed, "deterministic paired-bootstrap seed")
		window := fs.Int("auto-rollback-window", policy.AutoRollbackWindowSeconds, "observation window after a rollout, in seconds")
		maxRequests := fs.Int("validation-max-requests", policy.ValidationMaxRequests, "hard validation request bound")
		maxConcurrency := fs.Int("validation-max-concurrency", policy.ValidationMaxConcurrency, "hard validation concurrency bound")
		output := fs.String("output", "human", "human or json")
		if err := fs.Parse(args[3:]); err != nil {
			return err
		}
		policy.Enabled = *enabled
		policy.RequireCompatibilityEvidence = *compatibility
		policy.RequireSyntheticEvidence = *synthetic
		policy.RequireQualityEvidence = *quality
		policy.AutoRollbackEnabled = *autoRollback
		policy.MinimumRequests = *minimum
		policy.AutoRollbackWindowSeconds = *window
		policy.ValidationMaxRequests = *maxRequests
		policy.ValidationMaxConcurrency = *maxConcurrency
		policy.QualityComparisonMode = *qualityMode
		policy.QualityBootstrapAlpha = *bootstrapAlpha
		policy.QualityBootstrapMinSamples = *bootstrapMinimum
		policy.QualityBootstrapSeed = *bootstrapSeed
		if *maxCost != "" {
			value, err := strconv.ParseFloat(*maxCost, 64)
			if err != nil {
				return fmt.Errorf("--max-cost-regression: %w", err)
			}
			policy.MaxCostRegressionPercent = &value
		}
		if *minimumQuality != "" {
			value, err := strconv.ParseFloat(*minimumQuality, 64)
			if err != nil {
				return fmt.Errorf("--minimum-quality-score: %w", err)
			}
			policy.MinimumQualityScore = &value
		}
		if *maxQualityRegression != "" {
			value, err := strconv.ParseFloat(*maxQualityRegression, 64)
			if err != nil {
				return fmt.Errorf("--max-quality-regression: %w", err)
			}
			policy.MaxQualityRegressionPercent = &value
		}
		if err := controlJSON(ctx, cfg, http.MethodPut, "/api/v1/deployments/"+url.PathEscape(name)+"/release-guard/policy", "", policy, &policy); err != nil {
			return err
		}
		if *output == "json" {
			return printJSON(policy)
		}
		fmt.Printf("%s Release Guard policy updated\nCompatibility evidence  %t\nSynthetic validation    %t\nSemantic quality         %t (%s)\nQuality bootstrap        alpha %.3f · min %d · seed %d\nAutomatic rollback      %t (%ds)\nValidation bound        %d requests x %d concurrency\n", name, policy.RequireCompatibilityEvidence, policy.RequireSyntheticEvidence, policy.RequireQualityEvidence, policy.QualityComparisonMode, policy.QualityBootstrapAlpha, policy.QualityBootstrapMinSamples, policy.QualityBootstrapSeed, policy.AutoRollbackEnabled, policy.AutoRollbackWindowSeconds, policy.ValidationMaxRequests, policy.ValidationMaxConcurrency)
		return nil
	}
	if args[0] == "policy" && args[1] == "get" {
		if len(args) < 3 {
			return errors.New("deployment name is required")
		}
		args = append([]string{"policy", args[2]}, args[3:]...)
	}
	action, name := args[0], args[1]
	if action == "inspect" || action == "policy" {
		fs := newFlagSet("rollout inspect")
		output := fs.String("output", "human", "human or json")
		if err := fs.Parse(args[2:]); err != nil {
			return err
		}
		if err := validateOutput(*output); err != nil {
			return err
		}
		var view deploymentView
		if err := controlJSON(ctx, cfg, http.MethodGet, "/api/v1/deployments/"+url.PathEscape(name), "", nil, &view); err != nil {
			return err
		}
		if *output == "json" {
			if action == "policy" {
				encoded, _ := json.MarshalIndent(view.ReleaseGuardPolicy, "", "  ")
				fmt.Println(string(encoded))
				return nil
			}
			encoded, _ := json.MarshalIndent(map[string]any{"deployment": view.Deployment.Name, "active_revision_id": view.Deployment.ActiveRevisionID, "candidate_revision_id": view.Deployment.CandidateRevisionID, "revisions": view.Revisions, "request_stats": view.RequestStats, "release_guard_policy": view.ReleaseGuardPolicy, "release_guard_evaluations": view.ReleaseGuardEvaluations}, "", "  ")
			fmt.Println(string(encoded))
			return nil
		}
		if *output != "human" {
			return errors.New("--output must be human or json")
		}
		if action == "policy" {
			policy := view.ReleaseGuardPolicy
			fmt.Printf("%s Release Guard policy\nEnabled                %t\nMinimum requests       %d\nMax TTFT regression    %.1f%%\nMax latency regression %.1f%%\nMax error increase     %.2f%%\nMax throughput drop    %.1f%%\nCompatibility evidence %t\nSynthetic validation   %t\nSemantic quality       %t\nQuality comparison     %s\nQuality bootstrap      alpha %.3f · min %d · seed %d\nMinimum quality        %s\nMax quality regression %s\nAutomatic rollback     %t (%ds)\nValidation bound       %d requests x %d concurrency\n", name, policy.Enabled, policy.MinimumRequests, policy.MaxTTFTRegressionPercent, policy.MaxLatencyRegressionPercent, policy.MaxErrorRateIncrease*100, policy.MaxOutputThroughputDropPercent, policy.RequireCompatibilityEvidence, policy.RequireSyntheticEvidence, policy.RequireQualityEvidence, policy.QualityComparisonMode, policy.QualityBootstrapAlpha, policy.QualityBootstrapMinSamples, policy.QualityBootstrapSeed, formatGuardMetric(policy.MinimumQualityScore, ""), formatGuardMetric(policy.MaxQualityRegressionPercent, "%"), policy.AutoRollbackEnabled, policy.AutoRollbackWindowSeconds, policy.ValidationMaxRequests, policy.ValidationMaxConcurrency)
			return nil
		}
		fmt.Printf("%s rollout\nACTIVE       %s\nCANDIDATE    %s\n\n", name, emptyAs(view.Deployment.ActiveRevisionID, "none"), emptyAs(view.Deployment.CandidateRevisionID, "none"))
		for _, revision := range view.Revisions {
			fmt.Printf("rev-%d  %-10s %s", revision.Number, strings.ToUpper(revision.Status), revision.ID)
			if revision.Reason != "" {
				fmt.Printf("  %s", revision.Reason)
			}
			fmt.Println()
		}
		if len(view.ReleaseGuardEvaluations) > 0 {
			guard := view.ReleaseGuardEvaluations[0]
			var metrics struct {
				Active    domain.RevisionMetrics `json:"active"`
				Candidate domain.RevisionMetrics `json:"candidate"`
			}
			if err := json.Unmarshal(guard.Metrics, &metrics); err != nil {
				return fmt.Errorf("decode persisted Release Guard metrics: %w", err)
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "\nMetric\tActive\tCandidate")
			fmt.Fprintf(w, "Evidence\t%s\t%s\n", formatGuardEvidence(metrics.Active), formatGuardEvidence(metrics.Candidate))
			fmt.Fprintf(w, "Ready replicas\t%d\t%d\n", metrics.Active.ReadyReplicas, metrics.Candidate.ReadyReplicas)
			fmt.Fprintf(w, "Requests\t%d\t%d\n", metrics.Active.Requests, metrics.Candidate.Requests)
			fmt.Fprintf(w, "TTFT p95\t%s\t%s\n", formatGuardMetric(metrics.Active.P95TTFTMS, "ms"), formatGuardMetric(metrics.Candidate.P95TTFTMS, "ms"))
			fmt.Fprintf(w, "Latency p95\t%s\t%s\n", formatGuardMetric(metrics.Active.P95LatencyMS, "ms"), formatGuardMetric(metrics.Candidate.P95LatencyMS, "ms"))
			fmt.Fprintf(w, "Error rate\t%.2f%%\t%.2f%%\n", metrics.Active.ErrorRate*100, metrics.Candidate.ErrorRate*100)
			fmt.Fprintf(w, "Output tok/s\t%s\t%s\n", formatGuardMetric(metrics.Active.OutputTokensPerSecond, ""), formatGuardMetric(metrics.Candidate.OutputTokensPerSecond, ""))
			fmt.Fprintf(w, "Semantic quality\t%s\t%s\n", formatGuardMetric(metrics.Active.QualityScore, ""), formatGuardMetric(metrics.Candidate.QualityScore, ""))
			if err := w.Flush(); err != nil {
				return err
			}
			fmt.Printf("\nGuard: %s\n", guard.Decision)
			var reasons []struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			}
			if err := json.Unmarshal(guard.Reasons, &reasons); err != nil {
				return fmt.Errorf("decode persisted Release Guard reasons: %w", err)
			}
			for _, reason := range reasons {
				fmt.Printf("- %s: %s\n", reason.Code, reason.Message)
			}
			fmt.Printf("Evaluation: %s at %s\n", guard.ID, guard.CreatedAt.Format(time.RFC3339))
		}
		return nil
	}

	fs := newFlagSet("rollout " + action)
	output := fs.String("output", "human", "human or json")
	wait := fs.Bool("wait", false, "wait for the operation to finish")
	waitTimeout := fs.Duration("wait-timeout", 0, "stop waiting after this long; the operation keeps running")
	key := fs.String("idempotency-key", "", "safe retry key")
	reason := fs.String("reason", "", "persisted reason for the transition")
	model := fs.String("model", "", "candidate model")
	candidateFile := fs.String("file", "", "candidate DeploymentSpec YAML")
	runtimeName := fs.String("runtime", "vllm", "candidate runtime")
	routing := fs.String("routing", "round-robin", "candidate routing strategy")
	minReplicas := fs.Int("min", 1, "candidate minimum replicas")
	maxReplicas := fs.Int("max", 1, "candidate maximum replicas")
	cloud := fs.String("cloud", "", "candidate provider cloud")
	providerAdapter := fs.String("provider-adapter", "", "candidate provider adapter profile (advanced)")
	gpu := fs.String("gpu", "", "candidate GPU")
	gpuCount := fs.Int("gpu-count", 1, "candidate GPUs allocated to each runtime replica")
	region := fs.String("region", "", "candidate region")
	modelRevision := fs.String("model-revision", "", "candidate model revision")
	runtimeVersion := fs.String("runtime-version", "", "candidate runtime version")
	runtimeArgs := fs.String("runtime-args", "", "comma-separated candidate runtime arguments")
	validationRequests := fs.Int("requests", 20, "bounded AIPerf requests per revision")
	validationConcurrency := fs.Int("concurrency", 1, "bounded AIPerf concurrency")
	acknowledgeValidationCost := fs.Bool("acknowledge-validation-cost", false, "confirm direct active/candidate validation may incur provider cost")
	rest := args[2:]
	revisionID := ""
	if action != "create" && action != "evaluate" && action != "validate" {
		if len(rest) == 0 || strings.HasPrefix(rest[0], "-") {
			return errors.New("revision ID is required")
		}
		revisionID, rest = rest[0], rest[1:]
	}
	if err := fs.Parse(rest); err != nil {
		return err
	}
	gpuCountExplicit := false
	fs.Visit(func(item *flag.Flag) {
		if item.Name == "gpu-count" {
			gpuCountExplicit = true
		}
	})
	if *output != "human" && *output != "json" {
		return errors.New("--output must be human or json")
	}
	if *waitTimeout < 0 || (*waitTimeout > 0 && !*wait) {
		return errors.New("--wait-timeout must be non-negative and requires --wait")
	}
	if *key == "" {
		*key = fmt.Sprintf("cli-rollout-%s-%s-%d", action, name, time.Now().UnixNano())
	}
	if action == "validate" {
		if !*acknowledgeValidationCost {
			return errors.New("rollout validate requires --acknowledge-validation-cost because it sends explicit measured traffic to both revisions")
		}
		var view deploymentView
		if err := controlJSON(ctx, cfg, http.MethodGet, "/api/v1/deployments/"+url.PathEscape(name), "", nil, &view); err != nil {
			return err
		}
		if view.Deployment.CandidateRevisionID == "" {
			return errors.New("deployment has no candidate revision")
		}
		if *validationRequests < 1 || *validationRequests > view.ReleaseGuardPolicy.ValidationMaxRequests || *validationConcurrency < 1 || *validationConcurrency > view.ReleaseGuardPolicy.ValidationMaxConcurrency {
			return fmt.Errorf("validation exceeds persisted bounds: requests <= %d and concurrency <= %d", view.ReleaseGuardPolicy.ValidationMaxRequests, view.ReleaseGuardPolicy.ValidationMaxConcurrency)
		}
		fmt.Fprintln(os.Stderr, "Notice: sending explicit bounded AIPerf validation to active and candidate revisions; provider inference cost may be incurred. User traffic is never duplicated.")
		for _, selector := range []string{"active", "candidate"} {
			var benchmarkResponse map[string]any
			if err := controlJSONWithTimeout(ctx, cfg, http.MethodPost, "/api/v1/deployments/"+url.PathEscape(name)+"/benchmarks", "", map[string]any{"requests": *validationRequests, "concurrency": *validationConcurrency, "random_seed": 17, "revision": selector}, &benchmarkResponse, 35*time.Minute); err != nil {
				return fmt.Errorf("%s revision validation: %w", selector, err)
			}
		}
		var response struct {
			Operation domain.Operation `json:"operation"`
		}
		if err := controlJSON(ctx, cfg, http.MethodPost, "/api/v1/deployments/"+url.PathEscape(name)+"/rollouts/guard/evaluate", *key, struct{}{}, &response); err != nil {
			return err
		}
		if *wait {
			operation, err := waitForOperationWithin(ctx, *waitTimeout, cfg, response.Operation.ID, progressForHuman(*output))
			if err != nil {
				return err
			}
			response.Operation = operation
		}
		if *output == "json" {
			encoded, _ := json.MarshalIndent(response, "", "  ")
			fmt.Println(string(encoded))
		} else {
			fmt.Printf("Deployment  %s\nAction      validate\nOperation   %s\nStatus      %s\n", name, response.Operation.ID, response.Operation.Status)
			printResourceLink(cfg, "deployment", name)
		}
		return nil
	}
	path := ""
	var request any = struct{}{}
	switch action {
	case "create":
		path = "/api/v1/deployments/" + url.PathEscape(name) + "/rollouts"
		var revisionSpec domain.DeploymentRevisionSpec
		if *candidateFile != "" {
			conflicting := ""
			fs.Visit(func(item *flag.Flag) {
				switch item.Name {
				case "file", "output", "wait", "wait-timeout", "idempotency-key":
				default:
					conflicting = item.Name
				}
			})
			if conflicting != "" {
				return fmt.Errorf("--file cannot be combined with --%s", conflicting)
			}
			candidate, loadErr := spec.Load(*candidateFile)
			if loadErr != nil {
				return loadErr
			}
			if candidate.Name != name {
				return fmt.Errorf("candidate DeploymentSpec name %q must match rollout deployment %q", candidate.Name, name)
			}
			if candidate.Compute.Mode != "elastic" {
				return errors.New("candidate DeploymentSpec must use elastic compute")
			}
			revisionSpec = domain.DeploymentRevisionSpec{
				Model: candidate.Model.ID, ModelRevision: candidate.Model.Revision,
				Runtime: candidate.Runtime.Engine, RuntimeVersion: candidate.Runtime.Version, RuntimeArgs: candidate.Runtime.Args, RuntimeEnv: candidate.Runtime.Env,
				KernelConfigs: candidate.Runtime.KernelConfigs, RoutingStrategy: candidate.Routing.Strategy, MinReplicas: candidate.Scaling.MinReplicas, MaxReplicas: candidate.Scaling.MaxReplicas,
				AutoscalingEnabled: candidate.Scaling.MaxReplicas > candidate.Scaling.MinReplicas, ComputeMode: candidate.Compute.Mode,
				Cloud: candidate.Provider.Cloud, ProviderAdapter: candidate.Provider.Adapter, GPU: candidate.Resources.GPU, GPUCount: candidate.Resources.GPUCount, Region: candidate.Provider.Region,
				Workload: candidate.Runtime.Workload, Serving: candidate.Serving,
			}
		} else {
			if *model == "" {
				return errors.New("--model or --file is required")
			}
			if *minReplicas < 1 || *maxReplicas < *minReplicas {
				return errors.New("replica bounds must satisfy 1 <= min <= max")
			}
			if (*cloud == "") != (*gpu == "") {
				return errors.New("--cloud and --gpu must be provided together")
			}
			if *cloud == "" && gpuCountExplicit {
				return errors.New("--gpu-count applies only to provisioned candidate capacity and requires --cloud and --gpu")
			}
			computeMode := "existing"
			revisionGPUCount := 0
			if *cloud != "" {
				computeMode = "elastic"
				revisionGPUCount = *gpuCount
			}
			revisionSpec = domain.DeploymentRevisionSpec{Model: *model, ModelRevision: *modelRevision, Runtime: *runtimeName, RuntimeVersion: *runtimeVersion, RoutingStrategy: *routing, MinReplicas: *minReplicas, MaxReplicas: *maxReplicas, AutoscalingEnabled: *maxReplicas > *minReplicas, ComputeMode: computeMode, Cloud: *cloud, ProviderAdapter: *providerAdapter, GPU: *gpu, GPUCount: revisionGPUCount, Region: *region}
			if *runtimeArgs != "" {
				revisionSpec.RuntimeArgs = splitTargets(*runtimeArgs)
			}
		}
		request = map[string]any{"spec": revisionSpec}
	case "provision":
		path = "/api/v1/deployments/" + url.PathEscape(name) + "/rollouts/" + url.PathEscape(revisionID) + "/provision"
	case "evaluate":
		path = "/api/v1/deployments/" + url.PathEscape(name) + "/rollouts/guard/evaluate"
	case "promote":
		path = "/api/v1/deployments/" + url.PathEscape(name) + "/rollouts/" + url.PathEscape(revisionID) + "/promote"
	case "reject":
		if *reason == "" {
			return errors.New("--reason is required")
		}
		path = "/api/v1/deployments/" + url.PathEscape(name) + "/rollouts/" + url.PathEscape(revisionID) + "/reject"
		request = map[string]string{"reason": *reason}
	case "rollback":
		if *reason == "" {
			return errors.New("--reason is required")
		}
		path = "/api/v1/deployments/" + url.PathEscape(name) + "/rollback"
		request = map[string]string{"revision_id": revisionID, "reason": *reason}
	default:
		return fmt.Errorf("unknown rollout action %q", action)
	}
	var response struct {
		Operation domain.Operation `json:"operation"`
	}
	if err := controlJSON(ctx, cfg, http.MethodPost, path, *key, request, &response); err != nil {
		return err
	}
	if *wait {
		operation, err := waitForOperationWithin(ctx, *waitTimeout, cfg, response.Operation.ID, progressForHuman(*output))
		if err != nil {
			return err
		}
		response.Operation = operation
	}
	if *output == "json" {
		encoded, _ := json.MarshalIndent(response, "", "  ")
		fmt.Println(string(encoded))
	} else if *output == "human" {
		fmt.Printf("Deployment  %s\nAction      %s\nOperation   %s\nStatus      %s\n", name, action, response.Operation.ID, response.Operation.Status)
		printResourceLink(cfg, "deployment", name)
	}
	return nil
}

func formatGuardMetric(value *float64, suffix string) string {
	if value == nil {
		return "unavailable"
	}
	return fmt.Sprintf("%.1f%s", *value, suffix)
}

func formatGuardEvidence(metrics domain.RevisionMetrics) string {
	if metrics.EvidenceSource == "" {
		return "unavailable"
	}
	if metrics.EvidenceID == "" {
		return metrics.EvidenceSource
	}
	return metrics.EvidenceSource + ":" + metrics.EvidenceID
}

// environmentSecrets resolves "env" secret references for the operator's
// workspaces only: the operator API key's workspace, the Model API operator
// workspace, and INFERCRANE_ENV_SECRET_TENANTS. This process's environment
// holds the operator's own keys, so any other workspace is refused.
func environmentSecrets(cfg config.Config) secrets.Environment {
	tenants := append([]string{secrets.BootstrapTenant, cfg.ModelAPIOperatorTenantID}, cfg.EnvSecretTenants...)
	return secrets.Environment{Tenants: secrets.NewTenantPolicy(tenants...)}
}

// workspaceSecrets resolves every secret kind the control plane may read: the
// operator's env references and each workspace's sealed values. Kubernetes and
// aws-secrets-manager references stay with the workers and never resolve here.
func workspaceSecrets(cfg config.Config) (secrets.Resolvers, error) {
	resolvers := secrets.Resolvers{Environment: environmentSecrets(cfg)}
	if cfg.CredentialEncryptionKey == "" {
		return resolvers, nil
	}
	cipher, err := secretcipher.New(cfg.CredentialEncryptionKey)
	if err != nil {
		return secrets.Resolvers{}, fmt.Errorf("configure sealed secrets: %w", err)
	}
	resolvers.Sealed = secrets.Sealed{Cipher: &cipher, KeyReference: cfg.CredentialEncryptionKeyReference}
	return resolvers, nil
}

func serve(parent context.Context, cfg config.Config, s *store.Store) error {
	ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stop()
	secretResolvers, err := workspaceSecrets(cfg)
	if err != nil {
		return err
	}
	const membershipLiveFor = 45 * time.Second
	if err := s.RegisterControlPlaneInstance(ctx, domain.ControlPlaneInstance{ID: cfg.InstanceID, BinaryVersion: version, ProtocolMin: controlPlaneProtocolMin, ProtocolMax: controlPlaneProtocolMax}, membershipLiveFor); err != nil {
		return fmt.Errorf("register control-plane instance: %w", err)
	}
	defer func() {
		unregisterCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if unregisterErr := unregisterControlPlaneInstance(unregisterCtx, s, cfg.InstanceID, 100*time.Millisecond); unregisterErr != nil {
			slog.Error("control-plane membership withdrawal failed", "instance_id", cfg.InstanceID, "error", unregisterErr)
		}
	}()
	go heartbeatControlPlane(ctx, s, cfg.InstanceID, 10*time.Second)
	integrationRegistry, err := integration.V1Catalog()
	if err != nil {
		return fmt.Errorf("configure integration contracts: %w", err)
	}
	configuredSkyPilotProviders := cfg.ConfiguredSkyPilotProviders()
	if err = registerSkyPilotPlanningCandidates(integrationRegistry, cfg.SkyPilotProviders); err != nil {
		return err
	}
	if err = configureDynamoPlanning(integrationRegistry, cfg); err != nil {
		return err
	}
	directory := routes.New()
	contextPassports := contextpassport.New()
	if err := refreshContextPassports(ctx, s, contextPassports); err != nil {
		return fmt.Errorf("load Context Passport snapshot: %w", err)
	}
	go runContextPassportRefresh(ctx, s, contextPassports, 10*time.Second, slog.Default())
	backend := router.NewVLLM(cfg.RouterBinary, cfg.APIKey)
	runtime := runtimeadapter.OpenAI{APIKey: cfg.APIKey}
	runtimeBackends, err := bindRuntimeBackends(integrationRegistry, runtime)
	if err != nil {
		return fmt.Errorf("bind runtime adapter: %w", err)
	}
	serverless := provision.RunPodServerless{APIKey: cfg.RunPodAPIKey, BaseURL: cfg.RunPodRESTURL, TemplateID: cfg.RunPodServerlessTemplateID}
	externalBudgets := external.NewBudgetPool()
	externalCoordinator := &external.Coordinator{Store: s, Secrets: secretResolvers, Budgets: externalBudgets}
	logger := slog.Default()
	recorder := accounting.New(s, logger, 8192, 4)
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
		defer cancel()
		_ = recorder.Close(closeCtx)
	}()
	// Anything that calls a worker directly presents the credential that worker
	// was started with; the control-plane API key reaches only workers on
	// operator compute that share it. A development control plane with no
	// credential at all keeps scraping its local workers without one.
	var engineCredential func(string, autoscale.Target) string
	if cfg.APIKey != "" || cfg.WorkerCredentialKey != "" {
		engineCredential = func(deploymentID string, target autoscale.Target) string {
			return workercredential.Source{Master: cfg.WorkerCredentialKey, Shared: cfg.APIKey}.Credential(target.TenantID, deploymentID, target.ComputeConnectionID, target.ProviderDetails)
		}
	}
	rec := &reconcile.Reconciler{Store: s, Routes: directory, Router: backend, RouterAPIKey: cfg.APIKey, WorkerCredential: func(tenant, deploymentID, version string) string {
		if version != workercredential.Version {
			return ""
		}
		return workercredential.Derive(cfg.WorkerCredentialKey, tenant, deploymentID)
	}, Runtimes: runtimeBackends, Interval: cfg.HealthInterval, RouterStartPort: cfg.RouterStartPort, InstanceID: cfg.InstanceID, Logger: logger, DirectTargets: map[string]reconcile.DirectTargetBackend{"runpod-serverless": {Provider: "runpod", APIKey: cfg.RunPodAPIKey, Status: serverless}}, ExternalFallback: externalCoordinator, QueueSignals: autoscale.VLLMSignals{Targets: s, Credential: engineCredential}}
	go purgeRequests(ctx, s, cfg.RequestRetention, logger)
	go func() {
		_ = rec.Run(ctx)
	}()
	transport := &http.Transport{Proxy: http.ProxyFromEnvironment, DialContext: (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext, MaxIdleConns: 1024, MaxIdleConnsPerHost: 256, IdleConnTimeout: 90 * time.Second, ResponseHeaderTimeout: cfg.UpstreamTimeout, ForceAttemptHTTP2: true}
	client := &http.Client{Transport: transport}
	var nativeSandboxProvider sandboxprovider.Provider
	if cfg.BrezelSandboxEnabled() {
		provider, providerErr := brezelsandbox.NewFromTokenFile(brezelsandbox.Config{
			BaseURL: cfg.BrezelSandboxURL, ProjectID: cfg.BrezelSandboxProjectID, AllowedTenant: cfg.BrezelSandboxTenantID,
			AllowAllTenants: cfg.ManagedSandboxPolicy().Enabled,
			Templates:       cfg.BrezelSandboxTemplates, DefaultTemplate: cfg.BrezelSandboxDefaultTemplate, Client: client,
		}, cfg.BrezelSandboxTokenFile)
		if providerErr != nil {
			return fmt.Errorf("configure Brezel sandbox provider: %w", providerErr)
		}
		nativeSandboxProvider = provider
	}
	var acceleratorEngine *acceleratorlab.Engine
	var acceleratorCatalog acceleratorlab.CapabilityCatalog
	if cfg.AcceleratorLabEnabled() {
		worker, workerErr := acceleratorlab.NewWorkerClientFromTokenFile(acceleratorlab.WorkerConfig{
			BaseURL: cfg.AcceleratorWorkerURL,
			Client:  client,
		}, cfg.AcceleratorWorkerTokenFile)
		if workerErr != nil {
			return fmt.Errorf("configure Accelerator Lab target worker: %w", workerErr)
		}
		buildRunner, runnerErr := brezelexecutor.NewFromTokenFile(brezelexecutor.Config{
			BaseURL:             cfg.BrezelSandboxURL,
			ProjectID:           cfg.BrezelSandboxProjectID,
			EnvironmentRevision: cfg.BrezelOptimizationEnvironment,
			Client:              client,
			InputResolver:       worker,
			ArtifactPublisher:   worker,
		}, cfg.BrezelSandboxTokenFile)
		if runnerErr != nil {
			return fmt.Errorf("configure Accelerator Lab Brezel builder: %w", runnerErr)
		}
		capabilityCtx, cancelCapabilities := context.WithTimeout(ctx, 15*time.Second)
		acceleratorCatalog, workerErr = worker.Capabilities(capabilityCtx)
		cancelCapabilities()
		if workerErr != nil {
			return fmt.Errorf("load Accelerator Lab worker capabilities: %w", workerErr)
		}
		acceleratorEngine = &acceleratorlab.Engine{
			Profiler:     worker,
			Generator:    worker,
			Builder:      acceleratorlab.BrezelBuilder{Runner: buildRunner, BuilderVersion: "infercrane-optimization-runner/" + version, EnvironmentRevision: cfg.BrezelOptimizationEnvironment},
			Qualifier:    worker,
			Capabilities: acceleratorCatalog,
		}
	}
	credentialCache := &authn.Cache{Source: s, Interval: time.Second}
	if err := credentialCache.Refresh(ctx); err != nil {
		return fmt.Errorf("load credential snapshot: %w", err)
	}
	go func() { _ = credentialCache.Run(ctx) }()
	workspaceSuspensions := &authn.Suspensions{Source: s, Interval: 5 * time.Second}
	if err := workspaceSuspensions.Refresh(ctx); err != nil {
		return fmt.Errorf("load workspace suspensions: %w", err)
	}
	go workspaceSuspensions.Run(ctx)
	controlAuthenticator := authn.Chain{Authenticators: []authn.PrincipalAuthenticator{credentialCache}}
	if cfg.HostedAuthEnabled() {
		jwtKey := cfg.HostedAuthJWTKey
		if cfg.HostedAuthJWTKeyFile != "" {
			keyBytes, readErr := os.ReadFile(cfg.HostedAuthJWTKeyFile)
			if readErr != nil {
				return fmt.Errorf("read hosted auth JWT public key: %w", readErr)
			}
			jwtKey = string(keyBytes)
		}
		hosted, hostedErr := authn.NewClerkAuthenticator(authn.ClerkVerifierConfig{JWTKey: jwtKey, Issuer: cfg.HostedAuthIssuer, Audience: cfg.HostedAuthAudience, AuthorizedParties: cfg.HostedAuthAuthorizedParties, AutoProvision: cfg.HostedAuthAutoProvision}, s, store.WebConsoleAccess)
		if hostedErr != nil {
			return fmt.Errorf("configure hosted authentication: %w", hostedErr)
		}
		hosted.ProvisionLimiter = &authn.ProvisionLimiter{PerMinute: cfg.HostedSignupsPerMinute, Burst: cfg.HostedSignupBurst, PerUserPerHour: cfg.HostedSignupsPerUserPerHour}
		controlAuthenticator.Authenticators = append(controlAuthenticator.Authenticators, hosted)
	}
	requestQuotas := requestquota.New(s)
	if err := requestQuotas.Refresh(ctx); err != nil {
		return fmt.Errorf("load request quota leases: %w", err)
	}
	go func() {
		if err := requestQuotas.Run(ctx); err != nil && ctx.Err() == nil {
			logger.Error("request quota lease worker stopped", "error", err)
		}
	}()
	admissionPool := admission.New()
	if err := admissionPool.Refresh(ctx, s); err != nil {
		return fmt.Errorf("load admission policy snapshot: %w", err)
	}
	go func() {
		if err := admissionPool.Run(ctx, s, time.Second); err != nil && ctx.Err() == nil {
			logger.Error("admission policy refresh stopped", "error", err)
		}
	}()
	diagnostics := func(checkCtx context.Context, cloud, checkServerless, checkAWS, checkGCP, checkKubernetes bool, gpu string) doctor.Report {
		report := doctor.Run(checkCtx, cfg, doctor.Dependencies{})
		if cloud {
			report.Add(doctor.CheckCloudCredentials(checkCtx, doctor.Dependencies{}))
			report.Add(doctor.CheckCapacity(checkCtx, "runpod", gpu, provision.RunPodAvailability{APIKey: cfg.RunPodAPIKey}))
			report.Capabilities = append(report.Capabilities,
				doctor.Capability{Adapter: "skypilot", Name: "durable_replica_lifecycle", State: "supported", Detail: "create, observe, adopt, and delete through a deterministic resource identity"},
				doctor.Capability{Adapter: "runpod", Name: "availability_probe", State: "supported", Detail: "advisory secure-capacity stock signal; not a reservation"},
				doctor.Capability{Adapter: "runpod", Name: "image_streaming", State: "unknown", Detail: "not exposed by the configured elastic provider API"},
				doctor.Capability{Adapter: "runpod", Name: "model_cache", State: "unknown", Detail: "cache locality is not reported for elastic replicas"},
			)
		}
		if checkServerless {
			report.Add(doctor.CheckRunPodServerless(checkCtx, cfg, doctor.Dependencies{}))
			report.Capabilities = append(report.Capabilities,
				doctor.Capability{Adapter: "runpod-serverless", Name: "scale_to_zero", State: "supported", Detail: "zero active workers with provider-native wake-up"},
				doctor.Capability{Adapter: "runpod-serverless", Name: "warm_workers", State: "supported", Detail: "minimum active workers are provider managed"},
				doctor.Capability{Adapter: "runpod-serverless", Name: "fast_resume", State: "unknown", Detail: "FlashBoot state is not exposed by the configured endpoint API"},
				doctor.Capability{Adapter: "runpod-serverless", Name: "model_cache", State: "unknown", Detail: "template cache locality is not exposed by the configured endpoint API"},
			)
		}
		if checkAWS {
			report.Add(doctor.CheckAWSBYOC(checkCtx, cfg, doctor.Dependencies{}))
		}
		if checkGCP {
			report.Add(doctor.CheckGCPBYOC(checkCtx, cfg, doctor.Dependencies{}))
		}
		if checkKubernetes {
			report.Add(doctor.CheckKubernetes(checkCtx, cfg, doctor.Dependencies{}))
			report.Capabilities = append(report.Capabilities,
				doctor.Capability{Adapter: "kubernetes", Name: "server_side_apply", State: "supported", Detail: "strict server-side validation and apply without force-conflicts"},
				doctor.Capability{Adapter: "kubernetes", Name: "namespaced_ownership", State: "supported", Detail: "InferCrane owns a bounded Deployment/Service set or one KServe InferenceService"},
			)
			if cfg.DynamoEnabled() {
				report.Add(doctor.CheckDynamo(checkCtx, cfg, doctor.Dependencies{}))
				report.Capabilities = append(report.Capabilities,
					doctor.Capability{Adapter: "kubernetes-dynamo", Name: "graph_ownership", State: "supported", Detail: "InferCrane owns one DGD parent; Dynamo owns the internal graph"},
					doctor.Capability{Adapter: "kubernetes-dynamo", Name: "real_gpu_qualification", State: "unknown", Detail: "doctor proves API and RBAC only; GPU/runtime evidence remains separate"},
				)
			}
		}
		return report
	}
	passportKey, err := loadPassportSigningKey(cfg.PassportSigningKeyFile)
	if err != nil {
		return err
	}
	benchmarkBackends := baseBenchmarkBackends(cfg)
	for _, manifest := range configuredSkyPilotProviders {
		benchmarkBackends[skyPilotAdapter(manifest.Cloud)] = controlapi.BackendMetadata{APIKey: cfg.APIKey, APIKeyEnv: "INFERCRANE_WORKER_API_KEY"}
	}
	if cfg.AWSEnabled() {
		benchmarkBackends["aws-ec2"] = controlapi.BackendMetadata{APIKey: cfg.APIKey, APIKeyEnv: "INFERCRANE_WORKER_API_KEY"}
	}
	if cfg.GCPEnabled() {
		benchmarkBackends["gcp-compute"] = controlapi.BackendMetadata{APIKey: cfg.APIKey, APIKeyEnv: "INFERCRANE_WORKER_API_KEY"}
	}
	if cfg.KubernetesEnabled() {
		benchmarkBackends["kubernetes"] = controlapi.BackendMetadata{APIKey: cfg.APIKey, APIKeyEnv: "INFERCRANE_WORKER_API_KEY"}
	}
	manualPrices := manualOptimizationPrices(cfg.OptimizationPrices)
	priceCatalog := pricing.NewDynamicCatalog(manualPrices)
	// Spend approvals fetch a missing row on demand from the feed that owns it.
	priceWarmers := map[string]pricing.Warmer{}
	if cfg.GPUPriceSyncInterval > 0 {
		// Dynamic marketplace prices must come from the provider itself. Static
		// third-party catalogs are intentionally excluded from this live catalog.
		priceSyncInterval := cfg.GPUPriceSyncInterval
		runPodValidFor := 2 * priceSyncInterval
		if runPodValidFor < 2*time.Minute {
			runPodValidFor = 2 * time.Minute
		}
		runPodFeed := priceingest.RunPodFeed{APIKey: cfg.RunPodAPIKey, ValidFor: runPodValidFor}
		runPodCtx, runPodCancel := context.WithTimeout(ctx, 20*time.Second)
		runPodErr := runPodFeed.Refresh(runPodCtx, priceCatalog)
		runPodCancel()
		if runPodErr != nil {
			logger.Warn("initial provider-native RunPod price refresh failed", "error", runPodErr)
		}
		go priceingest.RunProviderFeed(ctx, func(refreshCtx context.Context) error {
			return runPodFeed.Refresh(refreshCtx, priceCatalog)
		}, priceSyncInterval, func(err error) {
			logger.Warn("provider-native RunPod price refresh failed", "error", err)
		})
		// Four exact Vast GPU shards are refreshed per rate-limit window. A full
		// reviewed catalog rotation is nine windows, so validity covers two full
		// rotations plus retry headroom without pretending an expired row is live.
		vastFeed := priceingest.VastFeed{APIKey: os.Getenv("VAST_API_KEY"), ValidFor: 20 * priceSyncInterval, Interval: priceSyncInterval}
		priceWarmers["vast"] = func(warmCtx context.Context, request pricing.Request) pricing.WarmResult {
			warmCtx, cancel := context.WithTimeout(warmCtx, 20*time.Second)
			defer cancel()
			return vastFeed.Warm(warmCtx, priceCatalog, request)
		}
		vastCtx, vastCancel := context.WithTimeout(ctx, 75*time.Second)
		vastErr := vastFeed.Refresh(vastCtx, priceCatalog)
		vastCancel()
		if vastErr != nil {
			logger.Warn("initial provider-native Vast offer refresh failed", "error", vastErr)
		}
		go priceingest.RunProviderFeed(ctx, func(refreshCtx context.Context) error {
			refreshCtx, cancel := context.WithTimeout(refreshCtx, 75*time.Second)
			defer cancel()
			return vastFeed.Refresh(refreshCtx, priceCatalog)
		}, priceSyncInterval, func(err error) {
			logger.Warn("provider-native Vast offer refresh failed", "error", err)
		})
		// Hyperscaler retail catalogs publish current list prices, not live stock.
		// Refresh them on a catalog cadence and keep deployability as a separate
		// launch-time probe. This avoids hammering public catalog APIs every 75s.
		hyperscalerSyncInterval := priceSyncInterval
		if hyperscalerSyncInterval < 6*time.Hour {
			hyperscalerSyncInterval = 6 * time.Hour
		}
		hyperscalerValidFor := 2 * hyperscalerSyncInterval
		azureFeed := priceingest.AzureFeed{ValidFor: hyperscalerValidFor}
		azureCtx, azureCancel := context.WithTimeout(ctx, 35*time.Second)
		azureErr := azureFeed.Refresh(azureCtx, priceCatalog)
		azureCancel()
		if azureErr != nil {
			logger.Warn("initial provider-native Azure Retail Prices refresh failed", "error", azureErr)
		}
		go priceingest.RunProviderFeed(ctx, func(refreshCtx context.Context) error {
			refreshCtx, cancel := context.WithTimeout(refreshCtx, 35*time.Second)
			defer cancel()
			return azureFeed.Refresh(refreshCtx, priceCatalog)
		}, hyperscalerSyncInterval, func(err error) {
			logger.Warn("provider-native Azure Retail Prices refresh failed", "error", err)
		})
		// Google requires a restricted API key even for its public Billing
		// Catalog. The full Compute Engine catalog is paginated, so refresh it in
		// the background and publish only after every bounded page succeeds.
		// Catalog prices are GPU billing components, never stock evidence.
		if gcpBillingAPIKey := strings.TrimSpace(os.Getenv("GOOGLE_CLOUD_BILLING_API_KEY")); gcpBillingAPIKey != "" {
			gcpFeed := priceingest.GCPFeed{APIKey: gcpBillingAPIKey, ValidFor: hyperscalerValidFor}
			go func() {
				gcpCtx, gcpCancel := context.WithTimeout(ctx, 2*time.Minute)
				gcpErr := gcpFeed.Refresh(gcpCtx, priceCatalog)
				gcpCancel()
				if gcpErr != nil {
					logger.Warn("initial provider-native Google Cloud Billing Catalog refresh failed", "error", gcpErr)
				}
				priceingest.RunProviderFeed(ctx, func(refreshCtx context.Context) error {
					refreshCtx, cancel := context.WithTimeout(refreshCtx, 2*time.Minute)
					defer cancel()
					return gcpFeed.Refresh(refreshCtx, priceCatalog)
				}, hyperscalerSyncInterval, func(err error) {
					logger.Warn("provider-native Google Cloud Billing Catalog refresh failed", "error", err)
				})
			}()
		}
		// AWS's official regional EC2 catalog is hundreds of MB. Stream it in the
		// background so a cold catalog download can never delay API readiness.
		awsFeed := priceingest.AWSFeed{Regions: []string{"us-east-1"}, ValidFor: hyperscalerValidFor}
		go func() {
			awsCtx, awsCancel := context.WithTimeout(ctx, 6*time.Minute)
			awsErr := awsFeed.Refresh(awsCtx, priceCatalog)
			awsCancel()
			if awsErr != nil {
				logger.Warn("initial provider-native AWS Price List refresh failed", "error", awsErr)
			}
			priceingest.RunProviderFeed(ctx, func(refreshCtx context.Context) error {
				refreshCtx, cancel := context.WithTimeout(refreshCtx, 6*time.Minute)
				defer cancel()
				return awsFeed.Refresh(refreshCtx, priceCatalog)
			}, hyperscalerSyncInterval, func(err error) {
				logger.Warn("provider-native AWS Price List refresh failed", "error", err)
			})
		}()
	}
	_, aiperfErr := exec.LookPath(cfg.AIPerfBinary)
	var optimizationCosts optimizationcampaign.CostAuthority
	if aiperfErr == nil {
		optimizationCosts = optimizationcampaign.PricingAuthority{Provider: pricing.WarmingProvider{Delegate: pricing.ReplicaScalingProvider{Delegate: priceCatalog}, Warmers: priceWarmers}}
	} else {
		logger.Warn("optimization execution disabled because AIPerf is unavailable", "binary", cfg.AIPerfBinary)
	}
	var asyncService *asyncinference.Service
	if cfg.AsyncEncryptionKey != "" {
		cipher, cipherErr := asyncinference.NewCipher(cfg.AsyncEncryptionKey)
		if cipherErr != nil {
			return fmt.Errorf("configure async inference encryption: %w", cipherErr)
		}
		asyncService = &asyncinference.Service{Store: s, Cipher: cipher, KeyReference: cfg.AsyncEncryptionKeyReference, GatewayURL: cfg.ControlURL, APIKey: cfg.APIKey, Owner: cfg.InstanceID + ":async", Lease: time.Minute, Secrets: secretResolvers}
	}
	computeConnectionService, err := newComputeConnectionService(cfg, s)
	if err != nil {
		return err
	}
	notificationService, err := newNotificationService(cfg, s)
	if err != nil {
		return err
	}
	if optimizationCosts != nil && computeConnectionService != nil {
		managedOptimizationCosts := optimizationCosts
		optimizationCosts = optimizationcampaign.ConnectionPricingAuthority{
			Managed:     managedOptimizationCosts,
			Connections: computeConnectionService,
			Providers: map[string]func(string) optimizationcampaign.CostAuthority{
				"runpod": func(credential string) optimizationcampaign.CostAuthority {
					catalog := pricing.NewDynamicCatalog(nil)
					feed := priceingest.RunPodFeed{APIKey: credential, ValidFor: 2 * time.Minute}
					// RunPod keys can be limited to some APIs: a key that deploys
					// may be refused on the price query. RunPod's secure-cloud
					// list price is public and the same for every account, so a
					// refused key reads the public list, and each price says so.
					// The launch itself still proves the key.
					public := priceingest.RunPodFeed{ValidFor: 2 * time.Minute, SourceNote: "public-list-price;account-key-refused-for-price-reads"}
					return optimizationcampaign.RefreshingPricingAuthority{
						Refresh: optimizationcampaign.PublicPriceFallback(
							func(refreshCtx context.Context) error { return feed.Refresh(refreshCtx, catalog) },
							func(refreshCtx context.Context) error { return public.Refresh(refreshCtx, catalog) },
						),
						Delegate: optimizationcampaign.PricingAuthority{Provider: pricing.ReplicaScalingProvider{Delegate: catalog}},
					}
				},
			},
		}
	}
	artifactCacheAdapters := map[string]artifactcache.Adapter{}
	modelAPICatalog, catalogErr := modelapicatalog.Load(cfg.ModelAPICatalogFile)
	if catalogErr != nil {
		return fmt.Errorf("configure Model API catalog: %w", catalogErr)
	}
	computeProviders := computeProviderInventory(cfg, configuredSkyPilotProviders)
	var gcpProvider provision.GCPCompute
	if cfg.GCPEnabled() {
		gcpProvider = provision.GCPCompute{Project: cfg.GCPProject, Zone: cfg.GCPZone, Subnet: cfg.GCPSubnet, MachineType: cfg.GCPMachineType, GPUType: cfg.GCPGPU, ServiceAccount: cfg.GCPServiceAccount, VMImage: cfg.GCPVMImage, ContainerImage: cfg.GCPContainerImage, WorkerSecret: cfg.GCPWorkerSecret, BootDiskGiB: cfg.GCPBootDiskGiB, ArtifactCachePolicy: cfg.GCPArtifactCachePolicy, ArtifactDisks: cfg.GCPArtifactDisks}
	}
	launchProbers := map[string]provision.LaunchProber{
		"runpod": provision.RunPodAvailability{APIKey: cfg.RunPodAPIKey},
	}
	credentialLaunchProbers := map[string]func(string) provision.LaunchProber{
		"runpod": func(credential string) provision.LaunchProber {
			return provision.RunPodAvailability{APIKey: credential}
		},
	}
	if cfg.AWSConnectionPrincipalARN != "" {
		credentialLaunchProbers["aws"] = func(credential string) provision.LaunchProber {
			access, decodeErr := computeconnection.DecodeAWSAccess(credential)
			if decodeErr != nil {
				return nil
			}
			return provision.AWSLaunchProbe{Access: access}
		}
	}
	if cfg.GCPEnabled() {
		launchProbers["gcp"] = gcpProvider
	}
	defaultProviderAdapters := make(map[string]string, len(configuredSkyPilotProviders))
	for _, manifest := range configuredSkyPilotProviders {
		if manifest.Cloud != "runpod" && manifest.Cloud != "aws" && manifest.Cloud != "gcp" && manifest.Cloud != "kubernetes" {
			defaultProviderAdapters[manifest.Cloud] = skyPilotAdapter(manifest.Cloud)
		}
	}
	for _, provider := range computeProviders {
		if provider.State == "ready" && launchProbers[provider.ID] == nil {
			launchProbers[provider.ID] = provision.ConfiguredLaunchProbe{Provider: provider.ID}
		}
	}
	var hostedModels *modelapirouting.Runtime
	hostedModelTelemetry := &modelapirouting.Telemetry{}
	reconcileModelAPIUsageNow := make(chan struct{}, 1)
	if len(cfg.HostedModelAPIEndpoints) > 0 {
		hostedRoutes := modelapirouting.NewDirectory()
		targetResolver, resolverErr := modelapirouting.NewRegistryTargetResolver(cfg.HostedModelAPIEndpoints, s, secretResolvers)
		if resolverErr != nil {
			return fmt.Errorf("configure hosted Model API targets: %w", resolverErr)
		}
		supplierAdapters, adapterErr := supplieradapter.NewRegistry(
			supplieradapter.NewDeepSeekAdapter(client),
			supplieradapter.NewRunPodVLLMAdapter(client),
			supplieradapter.NewRunPodSGLangLBAdapter(client),
			supplieradapter.NewZAIAdapter(client),
		)
		if adapterErr != nil {
			return fmt.Errorf("configure hosted Model API supplier adapters: %w", adapterErr)
		}
		publisher := &modelapirouting.Publisher{Store: s, Resolver: targetResolver, Adapters: supplierAdapters, Directory: hostedRoutes, Interval: 15 * time.Second, Logger: logger}
		publishCtx, publishCancel := context.WithTimeout(ctx, 15*time.Second)
		publishErr := publisher.PublishOnce(publishCtx)
		publishCancel()
		if publishErr != nil {
			// Supplier qualification is a fail-closed boundary for Model API
			// traffic, not a reason to take the control plane, billing, and
			// sandbox products offline. The empty directory rejects model
			// requests while the publisher keeps retrying in the background.
			logger.Error("hosted Model API routes unavailable at startup; serving control plane without callable model routes", "error", publishErr)
		}
		go publisher.Run(ctx)
		hostedModels = &modelapirouting.Runtime{
			Routes:      hostedRoutes,
			Billing:     store.ModelAPIBillingAdapter{Store: s},
			Client:      client,
			Logger:      logger,
			Adapters:    supplierAdapters,
			Credentials: targetResolver,
			Circuit:     modelapirouting.NewCircuitBreaker(3, 30*time.Second),
			Limiter:     &modelapirouting.WorkspaceLimiter{RequestsPerMinute: cfg.HostedModelAPIRequestsPerMinute, MaxConcurrent: cfg.HostedModelAPIConcurrentRequests},
			Telemetry:   hostedModelTelemetry,
			ReconcileNow: func() {
				select {
				case reconcileModelAPIUsageNow <- struct{}{}:
				default:
				}
			},
		}
	}
	modelAPIUsageResolvers, resolverRegistryErr := reconcile.NewSupplierUsageResolverRegistry(
		reconcile.StoredSupplierUsageResolver{Supplier: supplieradapter.DeepSeekSupplier, Source: s},
		reconcile.StoredSupplierUsageResolver{Supplier: supplieradapter.RunPodSupplier, Source: s},
		reconcile.StoredSupplierUsageResolver{Supplier: supplieradapter.ZAISupplier, Source: s},
	)
	if resolverRegistryErr != nil {
		return fmt.Errorf("configure hosted Model API usage reconciliation: %w", resolverRegistryErr)
	}
	modelAPIUsageTelemetry := &reconcile.ModelAPIUsageTelemetry{}
	go runModelAPIUsageReconciliation(ctx, reconcile.ModelAPIUsageReconciler{
		Store: s, Resolver: modelAPIUsageResolvers, Logger: logger, Telemetry: modelAPIUsageTelemetry,
		Limit: 100, InFlightGrace: 10 * time.Minute, HoldExpiry: reconcile.DefaultModelAPIUsageHoldExpiry,
	}, 30*time.Second, reconcileModelAPIUsageNow, logger)
	controlAPI := controlapi.API{AWSConnectionPrincipalARN: cfg.AWSConnectionPrincipalARN, AWSConnectionTemplateURL: cfg.AWSConnectionTemplateURL, Store: s, APIKey: cfg.APIKey, Authenticator: authn.SuspensionGuard{Next: controlAuthenticator, Suspensions: workspaceSuspensions}, SuspensionRefresh: workspaceSuspensions.Refresh, BenchmarkRunner: benchmark.Runner{}, Diagnostics: diagnostics, Backends: benchmarkBackends, Integrations: integrationRegistry.Snapshot(), GatewayURL: cfg.ControlURL, AIPerfBinary: cfg.AIPerfBinary, PassportPrivateKey: passportKey, EndpointRefresh: rec.RefreshEndpoints, CredentialRefresh: credentialCache.Refresh, DiscoveryClient: nil, Secrets: secretResolvers, SealedSecrets: secretResolvers.Sealed, AlertDeliverer: alert.Deliverer{Store: s, Secrets: secretResolvers}, ContextPassports: contextPassports, ArtifactCacheAdapters: artifactCacheAdapters, ProductVersion: version, GatewayInstanceID: cfg.InstanceID, AdmissionState: admissionPool, OptimizationCosts: optimizationCosts, AcceleratorLabEnabled: acceleratorEngine != nil, AcceleratorLabCatalog: acceleratorCatalog, ModelAPICatalog: modelAPICatalog, ModelAPIProducts: s, SandboxProvider: nativeSandboxProvider, SandboxBilling: cfg.ManagedSandboxPolicy(), SandboxProjectID: cfg.BrezelSandboxProjectID, SandboxPreviews: controlapi.NewSandboxPreviewBroker(), SandboxDefaultTemplate: cfg.BrezelSandboxDefaultTemplate, SandboxModelConnectors: cfg.BrezelSandboxModelConnectors, ModelAPIOperatorTenantID: cfg.ModelAPIOperatorTenantID, ComputeProviders: computeProviders, GPUPriceCatalog: priceCatalog, LaunchProbers: launchProbers, CredentialLaunchProbers: credentialLaunchProbers, DefaultProviderAdapters: defaultProviderAdapters, ManagedDeployments: managedbilling.DeploymentPolicy{Enabled: cfg.ManagedDeploymentsEnabled, Provider: "runpod"}, ConsoleURL: cfg.ConsoleURL, CLISessionUsage: &controlapi.CLISessionUsage{Store: s}, OperatorComputeTenants: cfg.OperatorComputeTenants}
	controlAPI.ResultReports = &controlapi.ResultReports{}
	huggingFaceSearch, huggingFaceSearchErr := huggingfacesearch.New(huggingfacesearch.Options{})
	if huggingFaceSearchErr != nil {
		return fmt.Errorf("configure Hugging Face model search: %w", huggingFaceSearchErr)
	}
	controlAPI.HuggingFaceSearch = huggingFaceSearch
	if cfg.HuggingFaceMetadataEnabled {
		modelCheck, modelCheckErr := modelcheck.New(modelcheck.ResolverOptions{})
		if modelCheckErr != nil {
			return fmt.Errorf("configure Hugging Face model checks: %w", modelCheckErr)
		}
		controlAPI.ModelCheck = modelCheck
	}
	if cfg.StripeEnabled() {
		stripeBilling, stripeErr := managedbilling.NewStripe(cfg.StripeSecretKey, cfg.StripeWebhookSecret, cfg.StripeBillingReturnURL, cfg.StripePriceIDs, cfg.StripeLivemode)
		if stripeErr != nil {
			return fmt.Errorf("configure Stripe prepaid funding: %w", stripeErr)
		}
		controlAPI.BillingCheckout = stripeBilling
	}
	bindOptionalControlServices(&controlAPI, asyncService, computeConnectionService, notificationService)
	upstreamCredentials, err := newUpstreamCredentialSealer(cfg, s)
	if err != nil {
		return err
	}
	bindUpstreamCredentials(&controlAPI, rec, upstreamCredentials)
	// The agent protocol is part of the open-source core: any control plane
	// can accept agents. Agents only ever dial in; nothing here dials them.
	dataPlaneValidity, err := agentDataPlaneValidity()
	if err != nil {
		return err
	}
	agentService := &agentrelay.Service{Store: s, RecommendedAgentVersion: version, DataPlaneValidity: dataPlaneValidity, RefreshEndpoints: rec.RefreshEndpoints, Capabilities: func(runtime string) runtimecontract.ProtocolCapabilities {
		backend, err := runtimeBackends.ForRuntime(runtime)
		if err != nil {
			return runtimecontract.ProtocolCapabilities{}
		}
		return backend.Profile.ProtocolCapabilities()
	}}
	controlAPI.Agents = agentService
	operationTelemetry := &operations.Telemetry{}
	handlers := workflows.DeploymentHandlers(s)
	if acceleratorEngine != nil {
		for kind, handler := range acceleratorlab.Handlers(*acceleratorEngine, s) {
			handlers[kind] = handler
		}
	}
	for kind, handler := range workflows.RolloutHandlers(s) {
		handlers[kind] = handler
	}
	for kind, handler := range workflows.ReleaseGuardHandlers(s, cfg.ManagedDeploymentsEnabled) {
		handlers[kind] = handler
	}
	capacity := provision.RunPodAvailability{APIKey: cfg.RunPodAPIKey}
	elasticBackends := make([]workflows.ReplicaBackend, 0, 12)
	skyPilotRuntime := map[string]bool{}
	if cfg.SkyPilotEnabled() {
		skyProvider := provision.SkyPilot{APIKey: cfg.APIKey}
		for _, manifest := range configuredSkyPilotProviders {
			adapter := skyPilotAdapter(manifest.Cloud)
			profile, profileErr := integrationRegistry.Provider(adapter)
			if profileErr != nil {
				return fmt.Errorf("configure SkyPilot integration %q: %w", manifest.Cloud, profileErr)
			}
			for _, runtimeName := range manifest.Runtimes {
				skyPilotRuntime[manifest.Cloud+"\x00"+runtimeName] = true
				var advisor workflows.CapacityAdvisor
				if manifest.Cloud == "runpod" {
					advisor = capacity
				}
				defaultBackend := manifest.Cloud == "runpod" || manifest.Cloud == "aws" && !cfg.AWSEnabled() || manifest.Cloud == "gcp" && !cfg.GCPEnabled() || manifest.Cloud == "kubernetes" && !cfg.KubernetesEnabled() || manifest.Cloud != "runpod" && manifest.Cloud != "aws" && manifest.Cloud != "gcp" && manifest.Cloud != "kubernetes"
				cloudProvider := skyProvider
				cloudProvider.ServicePort = provision.SkyPilotServicePort(manifest.Cloud)
				elasticBackends = append(elasticBackends, workflows.ReplicaBackend{Name: adapter, Cloud: manifest.Cloud, Runtime: runtimeName, Default: defaultBackend, Profile: profile, Provider: cloudProvider, Capacity: advisor})
			}
		}
	}
	runPodPodsProfile, err := integrationRegistry.Provider("runpod-pods")
	if err != nil {
		return fmt.Errorf("configure native RunPod Pods integration: %w", err)
	}
	runPodPods := provision.RunPodPods{APIKey: cfg.RunPodAPIKey, WorkerAPIKey: cfg.APIKey, BaseURL: cfg.RunPodRESTURL, ContainerDiskGiB: cfg.RunPodContainerDiskGiB, ArtifactCachePolicy: cfg.RunPodArtifactCachePolicy, NetworkVolumes: cfg.RunPodNetworkVolumes, HFTokenSecret: cfg.RunPodHFTokenSecret}
	resolveTenantRunPod := func(ctx context.Context, tenant, connectionID, deploymentID string) (workflows.ReplicaProvider, workflows.CapacityAdvisor, string, error) {
		if computeConnectionService == nil {
			return nil, nil, "", errors.New("tenant compute credential storage is not configured")
		}
		_, providerKey, resolveErr := computeConnectionService.Resolve(ctx, tenant, connectionID, "runpod")
		if resolveErr != nil {
			return nil, nil, "", resolveErr
		}
		workerKey := workercredential.Derive(cfg.WorkerCredentialKey, tenant, deploymentID)
		if workerKey == "" {
			return nil, nil, "", errors.New("tenant worker credential derivation is not configured")
		}
		provider := runPodPods
		provider.APIKey = providerKey
		provider.WorkerAPIKey = workerKey
		provider.WorkerCredentialVersion = workercredential.Version
		// Operator-owned network volumes and provider secrets are never carried
		// into a tenant account. BYOC starts from the portable OCI contract.
		provider.ArtifactCachePolicy = "disabled"
		provider.NetworkVolumes = nil
		provider.HFTokenSecret = ""
		return provider, provision.RunPodAvailability{APIKey: providerKey}, workerKey, nil
	}
	resolveOperatorRunPod := operatorRunPodResolver(cfg.WorkerCredentialKey, runPodPods, capacity)
	artifactCacheAdapters["runpod"] = runPodPods
	for _, runtimeName := range []string{"vllm", "sglang", "custom-oci"} {
		// A configured SkyPilot manifest is the default only for the runtimes it
		// explicitly lists. Native RunPod Pods remains available as an exact
		// adapter and owns every undeclared runtime.
		elasticBackends = append(elasticBackends, workflows.ReplicaBackend{Name: "runpod-pods", Cloud: "runpod", Runtime: runtimeName, Default: !skyPilotRuntime["runpod\x00"+runtimeName], Profile: runPodPodsProfile, Provider: runPodPods, Capacity: capacity, ResolveProvider: resolveTenantRunPod, ResolveOperatorProvider: resolveOperatorRunPod})
	}
	if cfg.AWSEnabled() {
		awsProfile, profileErr := integrationRegistry.Provider("aws-ec2")
		if profileErr != nil {
			return fmt.Errorf("configure AWS integration: %w", profileErr)
		}
		awsProvider := provision.AWSEC2{
			RoleARN: cfg.AWSRoleARN, ExternalID: cfg.AWSExternalID, Region: cfg.AWSRegion,
			SubnetID: cfg.AWSSubnetID, SubnetIDs: cfg.AWSSubnetIDs, SecurityGroupIDs: cfg.AWSSecurityGroupIDs,
			AMIID: cfg.AWSAMIID, InstanceType: cfg.AWSInstanceType, GPU: cfg.AWSGPU, GPUCount: cfg.AWSGPUCount,
			InstanceProfileARN: cfg.AWSInstanceProfileARN, WorkerSecretARN: cfg.AWSWorkerSecretARN,
			ImageDigest: cfg.AWSImageDigest, RootVolumeGiB: cfg.AWSRootVolumeGiB, GP3IOPS: cfg.AWSGP3IOPS, GP3Throughput: cfg.AWSGP3Throughput, ImageCachePolicy: cfg.AWSImageCachePolicy,
			ArtifactCachePolicy: cfg.AWSArtifactCachePolicy, ArtifactSnapshots: cfg.AWSArtifactSnapshots,
			ArtifactVolumeInitializationRate: cfg.AWSArtifactVolumeInitializationRate,
		}
		artifactCacheAdapters["aws"] = awsProvider
		elasticBackends = append(elasticBackends, workflows.ReplicaBackend{Name: "aws-ec2", Cloud: "aws", Runtime: "vllm", Default: true, Profile: awsProfile, Provider: awsProvider})
		elasticBackends = append(elasticBackends,
			workflows.ReplicaBackend{Name: "aws-ec2", Cloud: "aws", Runtime: "sglang", Default: true, Profile: awsProfile, Provider: awsProvider},
			workflows.ReplicaBackend{Name: "aws-ec2", Cloud: "aws", Runtime: "custom-oci", Default: true, Profile: awsProfile, Provider: awsProvider},
		)
	}
	if cfg.GCPEnabled() {
		gcpProfile, profileErr := integrationRegistry.Provider("gcp-compute")
		if profileErr != nil {
			return fmt.Errorf("configure GCP integration: %w", profileErr)
		}
		artifactCacheAdapters["gcp"] = gcpProvider
		for _, runtimeName := range []string{"vllm", "sglang", "custom-oci"} {
			elasticBackends = append(elasticBackends, workflows.ReplicaBackend{Name: "gcp-compute", Cloud: "gcp", Runtime: runtimeName, Default: true, Profile: gcpProfile, Provider: gcpProvider})
		}
	}
	if cfg.KubernetesEnabled() {
		kubernetesProfile, profileErr := integrationRegistry.Provider("kubernetes")
		if profileErr != nil {
			return fmt.Errorf("configure Kubernetes integration: %w", profileErr)
		}
		engineIngress, _, _ := engineingress.Parse(cfg.KubernetesEngineIngress)
		kubernetesProvider := provision.Kubernetes{EngineIngress: engineIngress, Context: cfg.KubernetesContext, Namespace: cfg.KubernetesNamespace, WorkloadAPI: cfg.KubernetesWorkloadAPI, ServiceAccount: cfg.KubernetesServiceAccount, WorkerSecretName: cfg.KubernetesWorkerSecretName, WorkerSecretKey: cfg.KubernetesWorkerSecretKey, ImageDigest: cfg.KubernetesImageDigest, GPUResource: cfg.KubernetesGPUResource, GPUProductLabel: cfg.KubernetesGPUProductLabel, ImageCachePolicy: cfg.KubernetesImageCachePolicy, ArtifactCachePolicy: cfg.KubernetesArtifactCachePolicy, ArtifactPVCs: cfg.KubernetesArtifactPVCs, ObjectStoreSecretName: cfg.KubernetesObjectStoreSecret, S3FetchImage: cfg.KubernetesS3FetchImage, GCSFetchImage: cfg.KubernetesGCSFetchImage, Tolerations: cfg.KubernetesTolerations}
		artifactCacheAdapters["kubernetes"] = kubernetesProvider
		for _, runtimeName := range []string{"vllm", "sglang", "custom-oci"} {
			elasticBackends = append(elasticBackends, workflows.ReplicaBackend{Name: "kubernetes", Cloud: "kubernetes", Runtime: runtimeName, Profile: kubernetesProfile, Provider: kubernetesProvider})
		}
	}
	if cfg.DynamoEnabled() {
		dynamoProfile, profileErr := integrationRegistry.Provider("kubernetes-dynamo")
		if profileErr != nil {
			return fmt.Errorf("configure Dynamo integration: %w", profileErr)
		}
		dynamoProvider := provision.KubernetesDynamo{
			Context: cfg.KubernetesContext, Namespace: cfg.KubernetesNamespace,
			ServiceAccount:  cfg.KubernetesServiceAccount,
			VLLMImageDigest: cfg.DynamoVLLMImageDigest, VLLMRuntimeVersion: cfg.DynamoVLLMRuntimeVersion,
			SGLangImageDigest: cfg.DynamoSGLangImageDigest, SGLangRuntimeVersion: cfg.DynamoSGLangRuntimeVersion,
			ModelSecretName: cfg.DynamoModelSecretName, GPUResource: cfg.KubernetesGPUResource,
			GPUProductLabel: cfg.KubernetesGPUProductLabel,
		}
		for _, runtimeName := range configuredDynamoRuntimes(cfg) {
			elasticBackends = append(elasticBackends, workflows.ReplicaBackend{Name: "kubernetes-dynamo", Cloud: "kubernetes", Runtime: runtimeName, Profile: dynamoProfile, Provider: dynamoProvider})
		}
	}
	replicaBackends, err := workflows.NewReplicaBackends(elasticBackends...)
	if err != nil {
		return fmt.Errorf("configure replica backends: %w", err)
	}
	huggingFaceResolver := artifact.TenantHuggingFace{Public: artifact.HuggingFace{}, Store: s, Secrets: secretResolvers}
	for kind, handler := range workflows.CloudHandlersWithBackendsAndDrain(s, replicaBackends, runtimeBackends, directory, huggingFaceResolver) {
		handlers[kind] = handler
	}
	serverlessProfile, err := integrationRegistry.Provider("runpod-serverless")
	if err != nil {
		return fmt.Errorf("configure serverless integration: %w", err)
	}
	serverlessBackend := workflows.ServerlessBackend{Name: "runpod-serverless", Cloud: "runpod", Runtime: "vllm", Profile: serverlessProfile, Provider: serverless}
	for kind, handler := range workflows.ServerlessHandlers(s, serverlessBackend, huggingFaceResolver) {
		handlers[kind] = handler
	}
	candidateBackends := make(map[string]optimizationcampaign.BenchmarkBackend, len(benchmarkBackends))
	for name, backend := range benchmarkBackends {
		candidateBackends[name] = optimizationcampaign.BenchmarkBackend{APIKey: backend.APIKey, APIKeyEnv: backend.APIKeyEnv, WorkerMaster: backend.WorkerMaster}
	}
	// A configured prompt corpus that cannot be read stops the start: falling
	// back to synthetic text would measure another workload than the operator
	// asked for.
	var promptCorpus *replay.PromptCorpus
	if cfg.ReplayPromptCorpusFile != "" {
		if promptCorpus, err = replay.LoadPromptCorpus(cfg.ReplayPromptCorpusFile); err != nil {
			return fmt.Errorf("INFERCRANE_REPLAY_PROMPT_CORPUS_FILE: %w", err)
		}
		identity := promptCorpus.Identity()
		logger.Info("replay measurement composes prompts from the operator's corpus", "name", identity.Name, "digest", identity.Digest, "license", identity.License, "passages", identity.Passages, "prompts", identity.Prompts)
	}
	candidateBenchmark := optimizationcampaign.BenchmarkExecutor{Store: s, Runner: benchmark.Runner{}, Costs: optimizationCosts, Replays: s, PromptCorpus: promptCorpus, Backends: candidateBackends, AIPerfBinary: cfg.AIPerfBinary, Progress: s, Checkpoints: s}
	qualitySigner, err := builtinQualitySigner(passportKey, logger)
	if err != nil {
		return err
	}
	qualityCheck := optimizationcampaign.BuiltinQualityCheck{Store: s, Backends: candidateBackends, Completer: qualitycheck.HTTPCompleter{}, Signer: qualitySigner}
	migrationCheck := optimizationcampaign.MigrationQualityCheck{Store: s, Backends: candidateBackends, Completer: qualitycheck.HTTPCompleter{}, Credentials: closedAPICredentials{upstreamCredentials}, Signer: qualitySigner}
	composite := optimizationcampaign.CompositeDriver{Store: s, Costs: optimizationCosts, Benchmark: candidateBenchmark, Ranker: optimizationcampaign.PersistedRanker{Store: s}, Quality: qualityCheck, Migration: migrationCheck, Replays: s, PromptCorpus: promptCorpus, FitContext: controlAPI.FitCandidateContext}
	// A run on an agent's endpoint is measured by its agent in the customer's
	// cluster; the control plane only judges the numbers it reports.
	providerProfiles := integrationRegistry.Snapshot().Providers
	agentDriver := optimizationcampaign.AgentDriver{Store: s, Windows: agentrelay.CampaignWindows{Service: agentService}, Ranker: optimizationcampaign.PersistedRanker{Store: s}, Signer: qualitySigner, Providers: providerProfiles}
	driver := optimizationcampaign.SiteDriver{Repository: s, Control: composite, Agent: agentDriver}
	for kind, handler := range optimizationcampaign.Handlers(optimizationcampaign.Coordinator{Repository: s, Driver: driver}) {
		handlers[kind] = handler
	}
	// The winner of a run on an agent's endpoint is rolled out there: the
	// agent starts it, the endpoint switches on Release Guard's PASS, and a
	// watch window promotes it or rolls it back.
	agentRollout := &optimizationcampaign.AgentRollout{Store: s, Commands: agentrelay.CampaignWindows{Service: agentService}, Providers: providerProfiles}
	for kind, handler := range optimizationcampaign.ActivationHandlersWith(s, rec.RefreshEndpoints, nil, agentRollout) {
		handlers[kind] = handler
	}
	// The gateway exists before the control API's handler so the dashboard's
	// playground route can hand an authenticated member to the gateway's own
	// inference path. Its remaining fields are bound below, before it serves.
	inferenceGateway := &gateway.Gateway{Routes: directory, APIKey: cfg.APIKey, Authenticator: authn.SuspensionGuard{Next: credentialCache, Suspensions: workspaceSuspensions}, Recorder: recorder, Logger: logger, Client: client, CapacityObservers: map[string]gateway.CapacityObserver{"runpod": serverless.ActiveWorkers}, ExternalAuthorizer: externalBudgets, ManagedBilling: s, HostedModels: hostedModels, RequestAuthorizer: requestQuotas, AdmissionAuthorizer: admissionPool, ContextPassports: contextPassports, OpenRouterModelAliases: cfg.OpenRouterModelAliases}
	controlAPI.Inference, controlAPI.CandidatePrompts = inferenceGateway, controlapi.NewCandidatePrompts()
	control := controlAPI.Handler()
	operationWorker := operations.Worker{Repository: s, Handlers: handlers, Owner: cfg.InstanceID, Lease: 30 * time.Second, PollInterval: time.Second, BaseBackoff: 2 * time.Second, MaxBackoff: time.Minute, Telemetry: operationTelemetry, Logger: logger}
	go func() {
		if err := operationWorker.Run(ctx); err != nil && ctx.Err() == nil {
			logger.Error("operation worker stopped", "error", err)
		}
	}()
	if notificationService != nil {
		go notification.Notifier{Service: *notificationService, Store: s, Reports: s, ReportOptions: optimizationreport.Options{ManagedCompute: cfg.ManagedDeploymentsEnabled}, Logger: logger}.Run(ctx)
	}
	// Stay optimized checks run off the inference path. They propose runs
	// that wait for approval; a lease keeps one check per endpoint at a time.
	go controlapi.StayOptimized{API: controlAPI, Owner: cfg.InstanceID, Logger: logger}.Run(ctx)
	if controlAPI.ManagedDeployments.Enabled {
		var held heldDeploymentNotifier
		if notificationService != nil {
			held = notificationService
		}
		go runManagedDeploymentExpiry(ctx, s, time.Minute, logger, held)
	}
	if nativeSandboxProvider != nil {
		go runManagedSandboxReconciliation(ctx, managedsandbox.Reconciler{Store: s, Provider: nativeSandboxProvider, Limit: 100}, time.Minute, logger)
	}
	if asyncService != nil {
		go func() {
			if err := asyncService.Run(ctx); err != nil && ctx.Err() == nil {
				logger.Error("async inference worker stopped", "error", err)
			}
		}()
	}
	autoscaler := autoscale.Controller{Repository: s, Signals: autoscale.VLLMSignals{Targets: s, Client: client, Credential: engineCredential}, Fleet: s}
	go runAutoscaler(ctx, autoscaler, cfg.HealthInterval, logger)
	go (&enginetelemetry.Collector{Targets: rec, Recorder: s, Client: client, Logger: logger}).Run(ctx)
	gatewayTelemetry := &gateway.Telemetry{Extra: func(w io.Writer) {
		operationTelemetry.WritePrometheus(w)
		recorder.WritePrometheus(w)
		admissionPool.WritePrometheus(w)
		modelAPIUsageTelemetry.WritePrometheus(w)
		hostedModelTelemetry.WritePrometheus(w)
		controlapi.WriteStripeWebhookPrometheus(w)
	}}
	serverTLS, err := serverTLSConfig(cfg)
	if err != nil {
		return err
	}
	databaseReadiness := &readiness.Gate{Probe: s.Ping, StaleAfter: 30 * time.Second}
	var openRouterCatalog *openrouterprovider.Catalog
	if cfg.OpenRouterProviderCatalogFile != "" {
		openRouterCatalog, err = openrouterprovider.Load(cfg.OpenRouterProviderCatalogFile)
		if err != nil {
			return fmt.Errorf("configure OpenRouter provider catalog: %w", err)
		}
	}
	inferenceGateway.Ready, inferenceGateway.Control, inferenceGateway.Telemetry, inferenceGateway.OpenRouterCatalog = databaseReadiness.Check, control, gatewayTelemetry, openRouterCatalog
	server := &http.Server{Addr: fmt.Sprintf("%s:%d", cfg.Host, cfg.Port), Handler: inferenceGateway.Handler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 1 << 20, TLSConfig: serverTLS}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
		defer cancel()
		_ = server.Shutdown(shutdown)
	}()
	scheme := "http"
	if cfg.TLSCertFile != "" {
		scheme = "https"
	}
	fmt.Printf("InferCrane gateway listening on %s://%s/v1\n", scheme, server.Addr)
	if cfg.TLSCertFile != "" {
		err = server.ListenAndServeTLS(cfg.TLSCertFile, cfg.TLSKeyFile)
	} else {
		err = server.ListenAndServe()
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// operatorRunPodResolver returns the provider for one deployment on the
// operator's RunPod account. A Pod there serves one workspace's deployment and
// may run that workspace's own image, so it is started with a credential
// scoped to that workspace and deployment and never with the control-plane API
// key. Without INFERCRANE_WORKER_CREDENTIAL_KEY only the bootstrap operator
// may start Pods there, on the one credential that operator already holds.
func operatorRunPodResolver(workerCredentialKey string, pods provision.RunPodPods, capacity workflows.CapacityAdvisor) func(context.Context, string, string) (workflows.ReplicaProvider, workflows.CapacityAdvisor, string, error) {
	return func(_ context.Context, tenant, deploymentID string) (workflows.ReplicaProvider, workflows.CapacityAdvisor, string, error) {
		if tenant == "" {
			// A deployment stored without a workspace belongs to the bootstrap one.
			tenant = secrets.BootstrapTenant
		}
		if workerCredentialKey == "" {
			if tenant != secrets.BootstrapTenant {
				return nil, nil, "", errors.New("operator RunPod capacity needs INFERCRANE_WORKER_CREDENTIAL_KEY before another workspace's deployment can run on it")
			}
			return pods, capacity, "", nil
		}
		workerKey := workercredential.Derive(workerCredentialKey, tenant, deploymentID)
		if workerKey == "" {
			return nil, nil, "", errors.New("worker credential derivation needs the deployment's workspace and identity")
		}
		provider := pods
		provider.WorkerAPIKey = workerKey
		provider.WorkerCredentialVersion = workercredential.Version
		return provider, capacity, workerKey, nil
	}
}

func baseBenchmarkBackends(cfg config.Config) map[string]controlapi.BackendMetadata {
	return map[string]controlapi.BackendMetadata{
		"runpod-serverless": {APIKey: cfg.RunPodAPIKey, APIKeyEnv: "RUNPOD_API_KEY", Serverless: true},
		// Native RunPod Pods expose the InferCrane worker API directly. The
		// provider credential is only used to create and destroy the pod; direct
		// revision benchmarks must authenticate with the worker credential just
		// like AWS, GCP, Kubernetes, and SkyPilot elastic backends. A Pod is
		// started with a credential scoped to its tenant and deployment, so a
		// benchmark derives that one; APIKey reaches only Pods the bootstrap
		// operator started without one.
		"runpod-pods": {APIKey: cfg.APIKey, APIKeyEnv: "INFERCRANE_WORKER_API_KEY", WorkerMaster: cfg.WorkerCredentialKey},
	}
}

func manualOptimizationPrices(rows []config.OptimizationPrice) map[pricing.Request]pricing.Estimate {
	prices := make(map[pricing.Request]pricing.Estimate, len(rows))
	for _, row := range rows {
		prices[pricing.Request{
			Cloud: row.Cloud, Region: provideridentity.PriceRegion(row.Cloud, row.Region),
			GPU: provideridentity.GPUTypeID(row.Cloud, row.GPU), GPUCount: row.GPUCount, Replicas: row.Replicas,
		}] = optimizationPriceEstimate(row)
	}
	return prices
}

func controlHTTPClient(cfg config.Config, timeout time.Duration) (*http.Client, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if cfg.ClientTLSCAFile != "" || cfg.ClientTLSCertFile != "" {
		tlsConfig := &tls.Config{MinVersion: tls.VersionTLS13}
		if cfg.ClientTLSCAFile != "" {
			body, err := os.ReadFile(cfg.ClientTLSCAFile)
			if err != nil {
				return nil, fmt.Errorf("read control-plane CA: %w", err)
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(body) {
				return nil, errors.New("control-plane CA file contains no certificates")
			}
			tlsConfig.RootCAs = pool
		}
		if cfg.ClientTLSCertFile != "" {
			certificate, err := tls.LoadX509KeyPair(cfg.ClientTLSCertFile, cfg.ClientTLSKeyFile)
			if err != nil {
				return nil, fmt.Errorf("load control-plane client identity: %w", err)
			}
			tlsConfig.Certificates = []tls.Certificate{certificate}
		}
		transport.TLSClientConfig = tlsConfig
	}
	return &http.Client{Transport: cliUserAgent{next: transport}, Timeout: timeout}, nil
}

// cliUserAgent names this CLI and its version on every control-plane call
// that does not name itself, so a signed-in CLI session records the version
// that last used it, not only the one that signed in.
type cliUserAgent struct{ next http.RoundTripper }

func (c cliUserAgent) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.Header.Get("User-Agent") == "" {
		request = request.Clone(request.Context())
		request.Header.Set("User-Agent", clilogin.UserAgent(version))
	}
	return c.next.RoundTrip(request)
}

func serverTLSConfig(cfg config.Config) (*tls.Config, error) {
	if cfg.TLSCertFile == "" {
		return nil, nil
	}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS13}
	if cfg.TLSClientCAFile == "" {
		return tlsConfig, nil
	}
	body, err := os.ReadFile(cfg.TLSClientCAFile)
	if err != nil {
		return nil, fmt.Errorf("read TLS client CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(body) {
		return nil, errors.New("TLS client CA file contains no certificates")
	}
	tlsConfig.ClientCAs = pool
	tlsConfig.ClientAuth = tls.RequireAndVerifyClientCert
	return tlsConfig, nil
}

type controlPlaneUnregisterer interface {
	UnregisterControlPlaneInstance(context.Context, string) error
}

func unregisterControlPlaneInstance(ctx context.Context, membership controlPlaneUnregisterer, instanceID string, retryInterval time.Duration) error {
	if retryInterval <= 0 {
		return errors.New("positive membership withdrawal retry interval is required")
	}
	var lastErr error
	for {
		if err := membership.UnregisterControlPlaneInstance(ctx, instanceID); err == nil {
			return nil
		} else {
			lastErr = err
		}
		timer := time.NewTimer(retryInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("withdraw control-plane membership after retry: %w", errors.Join(lastErr, ctx.Err()))
		case <-timer.C:
		}
	}
}

func heartbeatControlPlane(ctx context.Context, s *store.Store, instanceID string, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := s.HeartbeatControlPlaneInstance(ctx, instanceID); err != nil && ctx.Err() == nil {
				slog.Error("control-plane membership heartbeat failed", "instance_id", instanceID, "error", err)
			}
		}
	}
}

func refreshContextPassports(ctx context.Context, s *store.Store, directory *contextpassport.Directory) error {
	rows, err := s.ActiveContextPassports(ctx, time.Now().UTC(), 10000)
	if err != nil {
		return err
	}
	hints := make([]contextpassport.Hint, 0, len(rows))
	for _, row := range rows {
		subject := row.DeploymentName
		if subject == "" {
			subject = row.EndpointID
		}
		if subject == "" {
			continue
		}
		hints = append(hints, contextpassport.Hint{ID: row.ID, TenantID: row.TenantID, SubjectID: subject, PreferredBindingID: row.PreferredBindingID, PreferredTargetID: row.PreferredTargetID, ExpiresAt: row.ExpiresAt})
	}
	directory.Replace(hints)
	return nil
}

func runContextPassportRefresh(ctx context.Context, s *store.Store, directory *contextpassport.Directory, interval time.Duration, logger *slog.Logger) {
	if interval <= 0 {
		interval = 10 * time.Second
	}
	delay := interval
	failures := 0
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			refreshTimeout := interval / 2
			if refreshTimeout < time.Second {
				refreshTimeout = time.Second
			}
			if refreshTimeout > 5*time.Second {
				refreshTimeout = 5 * time.Second
			}
			refreshCtx, cancel := context.WithTimeout(ctx, refreshTimeout)
			err := refreshContextPassports(refreshCtx, s, directory)
			cancel()
			if err != nil && ctx.Err() == nil {
				failures++
				delay = contextPassportRefreshBackoff(interval, failures)
				if failures == 1 || delay < time.Minute || failures%10 == 0 {
					logger.Warn("Context Passport snapshot refresh deferred", "error", err, "next_retry", delay)
				}
			} else {
				if failures > 0 {
					logger.Info("Context Passport snapshot refresh recovered", "failures", failures)
				}
				failures = 0
				delay = interval
			}
			timer.Reset(delay)
		}
	}
}

func contextPassportRefreshBackoff(interval time.Duration, failures int) time.Duration {
	if interval <= 0 {
		interval = 10 * time.Second
	}
	if failures < 1 {
		return interval
	}
	delay := interval
	for attempt := 1; attempt < failures && delay < time.Minute; attempt++ {
		delay *= 2
	}
	if delay > time.Minute {
		return time.Minute
	}
	return delay
}
func runAutoscaler(ctx context.Context, controller autoscale.Controller, interval time.Duration, logger *slog.Logger) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := controller.Once(ctx); err != nil && ctx.Err() == nil {
			logger.Error("autoscaling reconciliation failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func runManagedDeploymentExpiry(ctx context.Context, s *store.Store, interval time.Duration, logger *slog.Logger, held heldDeploymentNotifier) {
	if interval <= 0 {
		interval = time.Minute
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		failed, failedErr := s.FailedUnactivatedManagedDeployments(ctx, 100)
		if failedErr != nil {
			if ctx.Err() == nil {
				logger.Error("failed managed deployment cleanup lookup failed", "error", failedErr)
			}
		} else {
			queueManagedDeploymentCleanup(ctx, s, failed, "managed-failed:", logger, held)
		}
		rows, err := s.ExpiredManagedDeployments(ctx, time.Now().UTC(), 100)
		if err != nil {
			if ctx.Err() == nil {
				logger.Error("managed deployment expiry lookup failed", "error", err)
			}
		} else {
			queueManagedDeploymentCleanup(ctx, s, rows, "managed-expiry:", logger, held)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func runManagedSandboxReconciliation(ctx context.Context, reconciler managedsandbox.Reconciler, interval time.Duration, logger *slog.Logger) {
	if interval <= 0 {
		interval = time.Minute
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := reconciler.Once(ctx); err != nil && ctx.Err() == nil {
			logger.Error("managed sandbox reconciliation failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// runModelAPIUsageReconciliation runs a pass every interval, and sooner when
// a hosted request records hold evidence, so a failed request's hold returns
// to the customer within seconds.
func runModelAPIUsageReconciliation(ctx context.Context, reconciler reconcile.ModelAPIUsageReconciler, interval time.Duration, wake <-chan struct{}, logger *slog.Logger) {
	if interval <= 0 || interval > time.Minute {
		interval = 30 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		passTimeout := interval
		if passTimeout > 20*time.Second {
			passTimeout = 20 * time.Second
		}
		passContext, cancel := context.WithTimeout(ctx, passTimeout)
		err := reconciler.Once(passContext)
		cancel()
		if err != nil && ctx.Err() == nil {
			logger.Error("hosted Model API usage reconciliation failed", "error", err)
		}
		// At most one pass every two seconds, however many requests fail.
		gap := time.NewTimer(2 * time.Second)
		select {
		case <-ctx.Done():
			gap.Stop()
			return
		case <-gap.C:
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-wake:
		}
	}
}

// managedCleanupStore is what the managed deployment cleanup reads and writes.
type managedCleanupStore interface {
	ResolveForTenant(ctx context.Context, tenant, name string) (domain.ResolvedDeployment, error)
	ActiveOperationForResource(ctx context.Context, tenant, resourceType, name string) (domain.Operation, error)
	SubmitDeploymentDeleteCancelling(ctx context.Context, tenant, name, deploymentID string, operation domain.Operation, cancelKinds []string) (store.DeploymentDeletion, error)
	Audit(ctx context.Context, event domain.AuditEvent) error
	AuditEventRecorded(ctx context.Context, tenant, action, resourceType, resourceName, outcome string) (bool, error)
}

// heldDeploymentNotifier raises the deployment_held notification
// (notification.Service). It is nil when no destination can be configured.
type heldDeploymentNotifier interface {
	RaiseDeploymentHeld(ctx context.Context, tenant, deploymentID, deployment, endpoint string) (int, error)
}

// heldForMigration is the audit action of a cleanup a migration holds back.
const heldForMigration = "deployment.cleanup_held"

// managedCleanupActor is who the cleanup records as acting.
const managedCleanupActor = "managed-budget-guard"

// queueManagedDeploymentCleanup deletes managed deployments whose prepaid
// reservation expired or whose deploy failed. Like the delete API, it first
// cancels a deploy that never finished when no worker holds it, so a
// deployment stuck between deploy attempts is cleaned up too. A deploy a
// worker is running, or any other unfinished operation, refuses the delete
// and changes nothing; the next pass tries again. A deployment an endpoint's
// migration can still roll back to is kept, and that is never silent: the
// first time for each deployment and endpoint it is logged, audited, and
// raised as the deployment_held notification.
func queueManagedDeploymentCleanup(ctx context.Context, s managedCleanupStore, rows []domain.ManagedSpendReservation, keyPrefix string, logger *slog.Logger, held heldDeploymentNotifier) {
	for _, reservation := range rows {
		resolved, resolveErr := s.ResolveForTenant(ctx, reservation.TenantID, reservation.ResourceName)
		if resolveErr != nil {
			logger.Error("managed deployment cleanup could not resolve deployment", "deployment", reservation.ResourceName, "error", resolveErr)
			continue
		}
		request, _ := json.Marshal(workflows.DeleteRequest{DeploymentID: resolved.Deployment.ID, Name: reservation.ResourceName, Actor: managedCleanupActor, TenantID: reservation.TenantID})
		kind := workflows.DeleteKind
		if resolved.Deployment.ComputeMode == "serverless" {
			kind = workflows.ServerlessDeleteKind
		}
		// A serverless deploy cancelled before its endpoint registered a
		// target still needs the serverless cleanup.
		if open, openErr := s.ActiveOperationForResource(ctx, reservation.TenantID, "deployment", reservation.ResourceName); openErr == nil && open.Kind == workflows.ServerlessConvergeKind {
			kind = workflows.ServerlessDeleteKind
		}
		deletion, submitErr := s.SubmitDeploymentDeleteCancelling(ctx, reservation.TenantID, reservation.ResourceName, resolved.Deployment.ID, domain.Operation{TenantID: reservation.TenantID, Kind: kind, IdempotencyKey: keyPrefix + reservation.ID, RequestJSON: string(request)}, workflows.DeleteCancelsKinds())
		var target *store.MigrationRollbackTargetError
		if errors.As(submitErr, &target) {
			reportHeldDeployment(ctx, s, reservation, resolved.Deployment.ID, target.Endpoint, logger, held)
			continue
		}
		if submitErr != nil {
			if !errors.Is(submitErr, domain.ErrConflict) {
				logger.Error("managed deployment cleanup could not be queued", "deployment", reservation.ResourceName, "error", submitErr)
			}
			continue
		}
		if cancelled := deletion.Cancelled; cancelled != nil {
			// Recorded as operation cancel and the delete API record it.
			if auditErr := s.Audit(context.WithoutCancel(ctx), domain.AuditEvent{TenantID: reservation.TenantID, Actor: managedCleanupActor, Action: "operation.cancel", ResourceType: "operation", ResourceName: cancelled.ID, Outcome: "accepted", Payload: `{"cancelled_by":"deployment.delete"}`}); auditErr != nil {
				logger.Error("managed deployment cleanup could not audit the cancelled deploy", "deployment", reservation.ResourceName, "operation", cancelled.ID, "error", auditErr)
			}
		}
	}
}

// reportHeldDeployment says that a managed deployment past its prepaid time
// keeps running for a migration: a log line and an audit event once for the
// deployment and endpoint, and the deployment_held notification.
func reportHeldDeployment(ctx context.Context, s managedCleanupStore, reservation domain.ManagedSpendReservation, deploymentID, endpoint string, logger *slog.Logger, held heldDeploymentNotifier) {
	// The notification is queued every pass: its event ID names the
	// deployment and the endpoint, so only the first pass queues anything,
	// and a pass that failed to queue it is retried.
	if held != nil {
		if _, notifyErr := held.RaiseDeploymentHeld(ctx, reservation.TenantID, deploymentID, reservation.ResourceName, endpoint); notifyErr != nil {
			logger.Error("managed deployment cleanup could not raise the held-deployment notification", "deployment", reservation.ResourceName, "error", notifyErr)
		}
	}
	outcome := "held_for_migration:" + endpoint
	recorded, err := s.AuditEventRecorded(ctx, reservation.TenantID, heldForMigration, "deployment", reservation.ResourceName, outcome)
	if err != nil {
		logger.Error("managed deployment cleanup could not read whether it was held before", "deployment", reservation.ResourceName, "error", err)
		return
	}
	if recorded {
		return
	}
	logger.Warn("managed deployment kept past its prepaid time: a migration can still roll back to it; finish or roll back the migration to release it", "deployment", reservation.ResourceName, "endpoint", endpoint)
	payload, _ := json.Marshal(map[string]string{"endpoint": endpoint, "reason": "prepaid time has ended; the deployment is the rollback target of the endpoint's migration", "release": "finish or roll back the migration"})
	if auditErr := s.Audit(context.WithoutCancel(ctx), domain.AuditEvent{TenantID: reservation.TenantID, Actor: managedCleanupActor, Action: heldForMigration, ResourceType: "deployment", ResourceName: reservation.ResourceName, Outcome: outcome, Payload: string(payload)}); auditErr != nil {
		logger.Error("managed deployment cleanup could not audit the held deployment", "deployment", reservation.ResourceName, "error", auditErr)
	}
}

func purgeRequests(ctx context.Context, s *store.Store, retention time.Duration, logger *slog.Logger) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		for {
			deleted, err := s.PurgeRequests(ctx, time.Now().Add(-retention), 10000)
			if err != nil {
				if ctx.Err() == nil {
					logger.Error("purge request records", "error", err)
				}
				break
			}
			if deleted < 10000 {
				break
			}
		}
		for {
			deleted, err := s.PurgeOperationalMeasurements(ctx, time.Now().Add(-retention), 10000)
			if err != nil {
				if ctx.Err() == nil {
					logger.Error("purge operational measurements", "error", err)
				}
				break
			}
			if deleted < 10000 {
				break
			}
		}
		for {
			deleted, err := s.PurgeTargetMeasurements(ctx, time.Now().Add(-retention), 10000)
			if err != nil {
				if ctx.Err() == nil {
					logger.Error("purge target measurements", "error", err)
				}
				break
			}
			if deleted < 10000 {
				break
			}
		}
		// Async jobs carry their own retention (expires_at); this pass runs
		// whether or not async inference is configured, so content stored
		// before the key was removed is still deleted.
		for {
			deleted, err := s.PurgeExpiredAsyncInferenceJobs(ctx, 100)
			if err != nil {
				if ctx.Err() == nil {
					logger.Error("purge expired async inference jobs", "error", err)
				}
				break
			}
			if deleted < 100 {
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// optimizationPriceEstimate converts one operator price row. Rows stay advisory
// (unknown authority and scope) unless config accepted an owned-cluster rate
// card, whose validity window is then the guaranteed rate window.
func optimizationPriceEstimate(row config.OptimizationPrice) pricing.Estimate {
	estimate := pricing.Estimate{Currency: row.Currency, Source: row.Source, Hourly: row.HourlyUSD, CostScope: pricing.CostScopeUnknown, Authority: pricing.PriceAuthorityUnknown, ObservedAt: row.ObservedAt, StaleAfter: row.ValidUntil.Sub(row.ObservedAt)}
	if row.CostScope != "" {
		estimate.CostScope = row.CostScope
	}
	if row.Authority == pricing.PriceAuthorityAccountContract && row.CostScope == pricing.CostScopeInstanceTotal {
		estimate.Authority = pricing.PriceAuthorityAccountContract
		estimate.GuaranteedUntil = row.ValidUntil
	}
	return estimate
}

// humanWindow writes a window the way people say it: 30d, 24h, 90m.
func humanWindow(window time.Duration) string {
	switch {
	case window >= 24*time.Hour && window%(24*time.Hour) == 0:
		return strconv.Itoa(int(window/(24*time.Hour))) + "d"
	case window >= time.Hour && window%time.Hour == 0:
		return strconv.Itoa(int(window/time.Hour)) + "h"
	case window >= time.Minute && window%time.Minute == 0:
		return strconv.Itoa(int(window/time.Minute)) + "m"
	default:
		return window.String()
	}
}

// agentDataPlaneValidity reads INFERCRANE_AGENT_DATA_PLANE_VALIDITY: how long an
// agent may serve on a data plane snapshot it could not refresh (default 15m,
// 1m to 24h). Unset keeps the default.
func agentDataPlaneValidity() (time.Duration, error) {
	raw := strings.TrimSpace(os.Getenv("INFERCRANE_AGENT_DATA_PLANE_VALIDITY"))
	if raw == "" {
		return 0, nil
	}
	value, err := time.ParseDuration(raw)
	if err != nil || value < time.Minute || value > agentprotocol.MaxDataPlaneValidity {
		return 0, errors.New("INFERCRANE_AGENT_DATA_PLANE_VALIDITY must be a duration from 1m to 24h")
	}
	return value, nil
}
