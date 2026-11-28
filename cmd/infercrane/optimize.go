package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/infercrane/infercrane/internal/acceleratorlab"
	"github.com/infercrane/infercrane/internal/config"
	"github.com/infercrane/infercrane/internal/curatedrecipe"
	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/integration"
	"github.com/infercrane/infercrane/internal/kernelplanner"
	"github.com/infercrane/infercrane/internal/optimizationevidence"
	"github.com/infercrane/infercrane/internal/optimizer"
	"github.com/infercrane/infercrane/internal/workloadprofile"
	"gopkg.in/yaml.v3"
)

func optimizeCommand(ctx context.Context, args []string) error {
	if len(args) > 0 && args[0] == "draft" {
		return optimizeDraftCommand(ctx, args[1:], os.Stdout)
	}
	if len(args) > 0 && args[0] == "kernel-plan" {
		return optimizeKernelPlanCommand(args[1:])
	}
	if len(args) > 0 && args[0] == "kernel-run" {
		return optimizeKernelRunCommand(ctx, args[1:])
	}
	if len(args) > 0 && args[0] == "workload-profile" {
		return optimizeWorkloadProfileCommand(args[1:])
	}
	if len(args) > 0 && args[0] == "band-verdict" {
		return optimizeBandVerdictCommand(args[1:])
	}
	if len(args) > 0 && args[0] == "bands" {
		return optimizeBandsCommand(ctx, args[1:])
	}
	if len(args) > 0 && args[0] == "evidence" {
		return optimizeEvidenceCommand(args[1:])
	}
	if len(args) > 0 && args[0] == "doctor" {
		return optimizeDoctorCommand(ctx, args[1:])
	}
	if len(args) > 0 && args[0] == "watch" {
		return optimizeWatchCommand(ctx, args[1:])
	}
	if len(args) > 0 && args[0] == "report" {
		return optimizeReportCommand(ctx, args[1:])
	}
	if len(args) > 0 && args[0] == "gate" {
		return optimizeGateCommand(ctx, args[1:])
	}
	if len(args) > 0 && args[0] == "compare" {
		return optimizeCompareCommand(ctx, args[1:])
	}
	if len(args) > 0 && args[0] == "upgrade" {
		return optimizeUpgradeCommand(ctx, args[1:])
	}
	if len(args) > 0 && (args[0] == "list" || args[0] == "inspect" || args[0] == "results" || args[0] == "approve" || args[0] == "activate" || args[0] == "cancel") {
		return optimizeCampaignCommand(ctx, args)
	}
	if len(args) < 2 || (args[0] != "propose" && args[0] != "create") {
		return errors.New("usage: infercrane optimize propose|create MODEL --provider CLOUD_OR_ADAPTER --gpu GPU [flags] | infercrane optimize compare CURRENT.yaml PROPOSED.yaml | infercrane optimize upgrade CURRENT.yaml --engine-version VERSION|--model OWNER/NAME@COMMIT | infercrane optimize workload-profile --file PROFILE.json | infercrane optimize band-verdict --file SCREEN.json | infercrane optimize bands RUN_ID RUN_ID | infercrane optimize kernel-plan --file PROFILE.json | infercrane optimize evidence evaluate|inspect-fastpath|golden|kernel-tuning --file FILE | infercrane optimize list|inspect|results|watch|report|gate|approve|activate|cancel | infercrane optimize doctor | infercrane optimize draft job|record|args|candidates")
	}
	action := args[0]
	model := args[1]
	fs := newFlagSet("optimize " + action)
	modelRevision := fs.String("model-revision", "", "immutable 40 to 64 character model commit; for a model outside the reviewed catalog, omit it to have the control plane check the model and pin its commit")
	provider := fs.String("provider", "", "provider cloud or exact adapter")
	region := fs.String("region", "", "exact provider region")
	gpu := fs.String("gpu", "", "exact accelerator identity")
	gpuCount := fs.Int("gpu-count", 1, "GPUs per baseline replica")
	runtimes := fs.String("runtimes", "", "optional comma-separated runtime allowlist")
	objective := fs.String("objective", "interactive", "interactive, latency, throughput, cost-efficiency, or useful-output")
	profile := fs.String("profile", "", "benchmark workload profile; defaults from objective. buffered (non-streaming) ranks interactive and latency on p95 request latency and rejects TTFT and TPOT limits")
	maxTTFT := fs.String("max-ttft-p95-ms", "", "required measured p95 TTFT")
	maxTPOT := fs.String("max-tpot-p95-ms", "", "required measured p95 TPOT")
	maxErrorRate := fs.String("max-error-rate", "", "maximum measured failed-request ratio")
	minGoodput := fs.String("min-goodput", "", "minimum measured requests per second satisfying the SLO")
	minOutputTPS := fs.String("min-output-tokens-second", "", "required measured output throughput")
	maxHourlyCost := fs.String("max-hourly-cost", "", "required sourced hourly cost")
	includeSimulated := fs.Bool("include-simulated", false, "include locally simulated compatibility setups")
	maxCandidates := fs.Int("max-candidates", 10, "maximum setups")
	targetConcurrency := fs.String("target-concurrency", "", "observed or expected concurrent requests; a run measures at this load, rounded up (1 to 512); defaults to the workload profile's")
	workloadFingerprint := fs.String("workload-fingerprint", "", "content-free observed workload fingerprint")
	sourceName := fs.String("source", "auto", "where setups come from: auto, catalog, or aiconfigurator")
	python := fs.String("aiconfigurator-python", "python3", "Python executable containing aiconfigurator 0.11.0")
	allowMetadataNetwork := fs.Bool("allow-model-metadata-network", false, "allow reading the model's public config from Hugging Face to plan setups, for estimates, and for --diagnosis-endpoint")
	// --search stays accepted for scripts; giving the model config turns it on.
	search := fs.String("search", "", "")
	modelConfig := fs.String("model-config", "", "local copy of the pinned config.json, to plan setups offline")
	writeDir := fs.String("write-dir", "", "write each setup's DeploymentSpec into a new or empty directory")
	idempotencyKey := fs.String("idempotency-key", "", "stable safe-retry key for run creation")
	targetDeployment := fs.String("target-deployment", "", "existing deployment to evolve; omit when qualifying a new endpoint")
	qualityCheck := fs.String("quality-check", "builtin", "who checks answer quality: builtin (InferCrane compares answers with your current setup) or customer_evidence (wait for your signed evaluation)")
	evalSet := fs.String("eval-set", "", "digest of an eval set that replaces the built-in prompts: one kept beside your agent (Helm executor.evalSets), or one uploaded with infercrane evaluation set upload")
	diagnosisEndpoint := fs.String("diagnosis-endpoint", "", "endpoint whose recorded bottleneck diagnosis chooses and orders the setups; the control plane reads it and plans")
	migrateFrom := fs.String("migrate-from", "", "ENDPOINT/BINDING of the closed API, or of the deployment you serve, that this run would replace; makes the run a migration Proof")
	dialect := fs.String("dialect", "openai-compatible", "how a closed-API baseline reads requests: openai or openai-compatible (with --migrate-from; a deployment you serve is read as a model server)")
	maxQualityDrop := fs.Float64("max-quality-drop", 5, "largest graded-quality drop against the baseline, in percent, a setup may show and still pass (with --migrate-from)")
	modelSecret := fs.String("model-secret", "", "saved secret ID with the Hugging Face token for a private or gated model; every setup's worker receives it from its provider")
	adapterFlag := fs.String("adapter", "", "serve a LoRA adapter on every setup: NAME=OWNER/REPO@COMMIT or NAME=s3://BUCKET/PREFIX@sha256:DIGEST")
	output := fs.String("output", "human", "human or json")
	if err := fs.Parse(args[2:]); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("usage: infercrane optimize " + action + " MODEL --provider CLOUD_OR_ADAPTER --gpu GPU [flags]")
	}
	if err := validateOutput(*output); err != nil {
		return err
	}
	request := optimizer.Request{ModelIdentity: model, ModelRevision: *modelRevision, Provider: *provider, Region: *region, GPU: *gpu, GPUCount: *gpuCount, Runtimes: splitList(*runtimes), Objective: *objective, WorkloadProfile: *profile, IncludeSimulated: *includeSimulated, WorkloadFingerprint: *workloadFingerprint, MaxCandidates: *maxCandidates, QualityCheck: *qualityCheck, QualityEvalSet: *evalSet, ModelSecretReferenceID: *modelSecret}
	if *migrateFrom != "" {
		endpoint, binding, found := strings.Cut(*migrateFrom, "/")
		if !found || endpoint == "" || binding == "" {
			return errors.New("--migrate-from must be ENDPOINT/BINDING, such as support-bot/primary")
		}
		request.Migration = &optimizer.MigrationBaseline{Endpoint: endpoint, Binding: binding, Dialect: *dialect, MaxQualityRegressionPercent: *maxQualityDrop}
	}
	var err error
	if *adapterFlag != "" {
		adapter, adapterErr := parseAdapterFlag(*adapterFlag)
		if adapterErr != nil {
			return adapterErr
		}
		request.ModelAdapters = []domain.ModelAdapter{adapter}
	}
	if request.MaxTTFTP95MS, err = optionalMilliseconds(*maxTTFT); err != nil {
		return fmt.Errorf("max TTFT p95: %w", err)
	}
	if request.MaxTPOTP95MS, err = optionalMilliseconds(*maxTPOT); err != nil {
		return fmt.Errorf("max TPOT p95: %w", err)
	}
	if request.MaxErrorRate, err = optionalNumber(*maxErrorRate); err != nil || request.MaxErrorRate != nil && *request.MaxErrorRate > 1 {
		return errors.New("maximum error rate must be a number between zero and one")
	}
	if request.MinGoodput, err = optionalNumber(*minGoodput); err != nil {
		return fmt.Errorf("minimum goodput: %w", err)
	}
	if request.MinOutputTokensSecond, err = optionalNumber(*minOutputTPS); err != nil {
		return fmt.Errorf("minimum output tokens per second: %w", err)
	}
	if request.MaxHourlyCost, err = optionalNumber(*maxHourlyCost); err != nil {
		return fmt.Errorf("maximum hourly cost: %w", err)
	}
	if request.TargetConcurrency, err = optionalPositiveNumber(*targetConcurrency); err != nil {
		return fmt.Errorf("target concurrency: %w", err)
	}
	registry, err := integration.V1Catalog()
	if err != nil {
		return fmt.Errorf("load integration inventory: %w", err)
	}
	catalog := optimizer.NewCatalogSource(curatedrecipe.All(), registry.Snapshot())
	diagnosed := strings.TrimSpace(*diagnosisEndpoint) != ""
	if !diagnosed {
		if err = pinUncatalogedModel(ctx, &request); err != nil {
			return err
		}
	}
	// An explicit estimator source plans from the estimator alone.
	searchConfig := *allowMetadataNetwork && strings.TrimSpace(*sourceName) != "aiconfigurator"
	if strings.TrimSpace(*modelConfig) != "" {
		searchConfig = *allowMetadataNetwork
	}
	if err = applyRecipeSearch(ctx, &request, catalog, *search, *modelConfig, searchConfig, diagnosed); err != nil {
		return err
	}
	var proposal optimizer.Proposal
	if diagnosed {
		proposal, err = diagnosedProposal(ctx, request, *diagnosisEndpoint, *sourceName)
	} else {
		proposal, err = optimizationProposal(ctx, request, catalog, *sourceName, *python, *allowMetadataNetwork)
	}
	if err != nil {
		return err
	}
	if *writeDir != "" {
		if err = writeCandidateSpecs(*writeDir, proposal.Candidates); err != nil {
			return err
		}
	}
	if action == "create" {
		cfg, loadErr := config.LoadClient()
		if loadErr != nil {
			return loadErr
		}
		if *idempotencyKey == "" {
			*idempotencyKey = "optimize-" + proposal.InputDigest[:24]
		}
		var response struct {
			Campaign optimizationCampaignView `json:"campaign"`
			Created  bool                     `json:"created"`
		}
		intent := "new_endpoint"
		if strings.TrimSpace(*targetDeployment) != "" {
			intent = "evolve_endpoint"
		}
		if err = controlJSON(ctx, cfg, http.MethodPost, "/api/v1/optimization/campaigns", *idempotencyKey, map[string]any{"proposal": proposal, "intent": intent, "target_deployment": strings.TrimSpace(*targetDeployment)}, &response); err != nil {
			return err
		}
		if *output == "json" {
			return printJSON(response)
		}
		fmt.Printf("Optimization run %s · %s\n", response.Campaign.ID, response.Campaign.State)
		fmt.Printf("Model       %s\nObjective   %s\nIntent      %s\nSetups      %d\nMutation    none\n", response.Campaign.ModelIdentity, response.Campaign.Objective, response.Campaign.Intent, len(response.Campaign.Candidates))
		if response.Campaign.TargetDeployment != "" {
			fmt.Printf("Target      %s\n", response.Campaign.TargetDeployment)
		}
		fmt.Println()
		fmt.Printf("Next: infercrane optimize approve %s --max-cost-usd AMOUNT --expires-in 1h\n", response.Campaign.ID)
		printResourceLink(cfg, "run", response.Campaign.ID)
		return nil
	}
	if *output == "json" {
		encoded, marshalErr := json.MarshalIndent(proposal, "", "  ")
		if marshalErr != nil {
			return marshalErr
		}
		fmt.Println(string(encoded))
		return nil
	}
	fmt.Printf("Optimization setups · %s · %s on %s\n", proposal.Input.ModelIdentity, proposal.Input.Objective, proposal.Input.Provider)
	fmt.Printf("Input evidence %s · mutation %s\n\n", shortID(proposal.InputDigest), proposal.Mutation)
	for _, warning := range proposal.Warnings {
		fmt.Fprintf(os.Stderr, "Warning: %s\n", warning)
	}
	if len(proposal.Candidates) == 0 {
		fmt.Printf("No safe setup was produced. Missing: %s\n", strings.Join(proposal.Missing, ", "))
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "RANK\tRUNTIME\tPROVIDER\tGPU\tCONFIG\tWORKLOAD\tEVIDENCE\tSTATUS")
	for _, candidate := range proposal.Candidates {
		fmt.Fprintf(w, "%d\t%s %s\t%s\t%s\t%s\t%s\t%s\t%s\n", candidate.Rank, candidate.Deployment.Runtime.Engine, candidate.Deployment.Runtime.Version, candidate.Deployment.Provider.Adapter, candidate.Deployment.Resources.GPU, candidate.ConfigurationProfile, candidate.BenchmarkProfile, candidate.EvidenceState, candidate.Status)
	}
	if err = w.Flush(); err != nil {
		return err
	}
	if proposal.StartingPoint != nil {
		fmt.Printf("\nStarting point: setup %s · %s\n", shortID(proposal.StartingPoint.CandidateID), proposal.StartingPoint.ClaimBoundary)
	}
	if err = printDiagnosisPlan(proposal); err != nil {
		return err
	}
	fmt.Println("These are setups to measure, not performance recommendations.")
	fmt.Printf("Next: deploy the starting point, observe representative traffic, run `infercrane benchmark NAME --profile %s`, profile material bottlenecks, compare with `infercrane lab`, then use Release Guard.\n", proposal.Input.WorkloadProfile)
	if *writeDir != "" {
		fmt.Printf("DeploymentSpecs: %s\n", *writeDir)
	}
	return nil
}

func optimizeWorkloadProfileCommand(args []string) error {
	fs := newFlagSet("optimize workload-profile")
	filePath := fs.String("file", "", "content-free public workload profile JSON")
	profileName := fs.String("profile", "", "optional exact derived benchmark profile")
	output := fs.String("output", "human", "human or json")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || strings.TrimSpace(*filePath) == "" {
		return errors.New("usage: infercrane optimize workload-profile --file PROFILE.json [--profile NAME] [--output human|json]")
	}
	if err := validateOutput(*output); err != nil {
		return err
	}
	body, err := os.ReadFile(*filePath)
	if err != nil {
		return fmt.Errorf("read workload profile: %w", err)
	}
	document, err := workloadprofile.Decode(body)
	if err != nil {
		return err
	}
	digest, err := workloadprofile.Digest(document)
	if err != nil {
		return err
	}
	profiles := document.Profiles
	if strings.TrimSpace(*profileName) != "" {
		profile, lookupErr := workloadprofile.Lookup(document, *profileName)
		if lookupErr != nil {
			return lookupErr
		}
		profiles = []workloadprofile.BenchmarkShape{profile}
	}
	type result struct {
		Digest              string                           `json:"digest"`
		Source              workloadprofile.Source           `json:"source"`
		Sampling            workloadprofile.Sampling         `json:"sampling"`
		Distributions       workloadprofile.Distributions    `json:"distributions"`
		Profiles            []workloadprofile.BenchmarkShape `json:"profiles"`
		EvidenceClass       string                           `json:"evidence_class"`
		MethodologyBoundary string                           `json:"methodology_boundary"`
	}
	view := result{Digest: digest, Source: document.Source, Sampling: document.Sampling, Distributions: document.Distributions, Profiles: profiles, EvidenceClass: document.EvidenceClass, MethodologyBoundary: document.MethodologyBoundary}
	if *output == "json" {
		return printJSON(view)
	}
	fmt.Printf("Workload profile · %s\n", document.Source.Name)
	fmt.Printf("Evidence    %s\n", document.EvidenceClass)
	fmt.Printf("Sample      %d content-free rows · %d/%d row groups · remote only\n", document.Sampling.RowsInspected, len(document.Sampling.RowGroups), document.Sampling.TotalRowGroups)
	fmt.Printf("Digest      %s\n\n", digest)
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "PROFILE\tOBJECTIVE\tINPUT\tOUTPUT\tCONCURRENCY\tREQUESTS\tCONTEXT CLIPPED")
	for _, profile := range profiles {
		fmt.Fprintf(w, "%s\t%s\t%d\t%d\t%d\t%d\t%t\n", profile.Name, profile.Objective, profile.InputTokens, profile.OutputTokens, profile.Concurrency, profile.Requests, profile.Clipped)
	}
	if err = w.Flush(); err != nil {
		return err
	}
	fmt.Println("\nReproduce against a deployment:")
	for _, profile := range profiles {
		fmt.Printf("  infercrane benchmark DEPLOYMENT --requests %d --concurrency %d --input-tokens %d --output-tokens %d --runs 3 --warmup-requests %d\n", profile.Requests, profile.Concurrency, profile.InputTokens, profile.OutputTokens, profile.Concurrency)
	}
	fmt.Printf("\nBoundary: %s\n", document.MethodologyBoundary)
	return nil
}

func optimizeKernelPlanCommand(args []string) error {
	fs := newFlagSet("optimize kernel-plan")
	filePath := fs.String("file", "", "profile-backed kernel opportunity request JSON")
	requireMeasured := fs.Bool("require-measured", false, "reject fixture or simulated profiler evidence")
	output := fs.String("output", "human", "human or json")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || strings.TrimSpace(*filePath) == "" {
		return errors.New("usage: infercrane optimize kernel-plan --file PROFILE.json [--require-measured] [--output human|json]")
	}
	if err := validateOutput(*output); err != nil {
		return err
	}
	body, err := os.ReadFile(*filePath)
	if err != nil {
		return fmt.Errorf("read kernel opportunity profile: %w", err)
	}
	var request kernelplanner.Request
	if err = json.Unmarshal(body, &request); err != nil {
		return fmt.Errorf("decode kernel opportunity profile: %w", err)
	}
	if *requireMeasured {
		request.Policy.RequireMeasuredProfiler = true
	}
	plan, err := kernelplanner.Build(request)
	if err != nil {
		return err
	}
	if *output == "json" {
		return printJSON(plan)
	}
	fmt.Printf("Kernel opportunities · %s · %s on %s\n", request.Model.Repository, request.Workload.Phase, request.Hardware.Accelerator)
	fmt.Printf("Evidence %s · input %s\n\n", plan.EvidenceClass, shortID(strings.TrimPrefix(plan.InputDigest, "sha256:")))
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "RANK\tOPERATOR\tHOTSPOT\tSHARE\tAMDAHL CEILING\tTARGET\tKERNEL NEEDED\tSEARCH ORDER\tSTATUS")
	for _, candidate := range plan.Candidates {
		projectCounts := make(map[string]int, len(candidate.ExistingImplementations))
		for _, implementation := range candidate.ExistingImplementations {
			projectCounts[implementation.Project]++
		}
		sources := make([]string, 0, len(candidate.ExistingImplementations))
		for _, implementation := range candidate.ExistingImplementations {
			label := implementation.Project
			if projectCounts[label] > 1 {
				label += " (" + implementation.Backend + ")"
			}
			sources = append(sources, label)
		}
		fmt.Fprintf(w, "%d\t%s\t%s\t%.1f%%\t%.3fx\t%.3fx\t%.3fx\t%s\t%s\n", candidate.Rank, candidate.OperatorFamily, candidate.HotspotID, candidate.DeviceTimeFraction*100, candidate.MaxEndToEndSpeedup, candidate.TargetEndToEndSpeedup, candidate.RequiredKernelSpeedup, strings.Join(sources, " → "), candidate.Status)
	}
	if err = w.Flush(); err != nil {
		return err
	}
	for _, rejected := range plan.Rejected {
		fmt.Printf("Rejected %s · %s\n", rejected.HotspotID, rejected.Reason)
	}
	fmt.Println("\nThese are bounded experiments, not kernel performance claims. Target-GPU and end-to-end AIPerf evidence are still required.")
	return nil
}

func optimizeEvidenceCommand(args []string) error {
	if len(args) < 1 || (args[0] != "evaluate" && args[0] != "inspect-fastpath" && args[0] != "golden" && args[0] != "kernel-tuning") {
		return errors.New("usage: infercrane optimize evidence evaluate|inspect-fastpath|golden|kernel-tuning --file FILE [--fresh FILE] [--set FILE] [--evidence-dir DIR] [--output human|json]")
	}
	action := args[0]
	fs := newFlagSet("optimize evidence " + action)
	filePath := fs.String("file", "", "immutable optimization evidence JSON, a golden suite manifest for golden, or the first window of a kernel-tuning proof")
	freshPath := fs.String("fresh", "", "kernel-tuning only: the window measured on a fresh machine")
	setPath := fs.String("set", "", "kernel-tuning only: the tuned set (kernel-configs.json) the windows name")
	evidenceDir := fs.String("evidence-dir", "", "kernel-tuning only: write the results' evidence files (kernel-invocation-proof.json, and fresh-machine-confirmation.json with --fresh) to this directory")
	output := fs.String("output", "human", "human or json")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() != 0 || strings.TrimSpace(*filePath) == "" {
		return errors.New("optimize evidence " + action + " requires --file and no positional arguments")
	}
	if err := validateOutput(*output); err != nil {
		return err
	}
	if action == "kernel-tuning" {
		return optimizeKernelTuningEvidence(*filePath, *freshPath, *setPath, *evidenceDir, *output)
	}
	if *freshPath != "" || *setPath != "" || *evidenceDir != "" {
		return errors.New("--fresh, --set and --evidence-dir are only for optimize evidence kernel-tuning")
	}
	if action == "golden" {
		if body, readErr := os.ReadFile(*filePath); readErr == nil && optimizer.IsPlanningGoldenManifest(body) {
			return optimizePlanningGolden(*filePath, *output)
		}
		return optimizeEvidenceGolden(*filePath, *output)
	}
	body, err := os.ReadFile(*filePath)
	if err != nil {
		return fmt.Errorf("read optimization evidence: %w", err)
	}
	if action == "inspect-fastpath" {
		imported, decodeErr := optimizationevidence.DecodeFastPathManifest(body)
		if decodeErr != nil {
			return decodeErr
		}
		if *output == "json" {
			return printJSON(imported)
		}
		fmt.Printf("FastPath setup · %s\n", imported.CandidateID)
		fmt.Printf("Model       %s\nRuntime     %s\nGPU         %d× %s\nManifest    %s\nClaimed     %s / %s\nImported    %s\n\n", imported.ModelIdentity, imported.RuntimeIdentity, imported.GPUCount, imported.GPU, imported.ManifestDigest, imported.ClaimedStatus, imported.ClaimedEvidenceState, imported.ImportedEvidenceState)
		fmt.Println("Qualification remains blocked until InferCrane binds the exact revision and passing signed quality evidence.")
		return nil
	}
	campaign, err := optimizationevidence.Decode(body)
	if err != nil {
		return err
	}
	evaluation, err := optimizationevidence.Evaluate(campaign)
	if err != nil {
		return err
	}
	if *output == "json" {
		return printJSON(evaluation)
	}
	fmt.Printf("Optimization evidence · %s\n", evaluation.ModelIdentity)
	fmt.Printf("Workload    %s\nPolicy      %s@%d\nEvidence    %s\nWinner      %s\n", evaluation.WorkloadDigest, evaluation.SelectionPolicy.ID, evaluation.SelectionPolicy.Version, evaluation.InputDigest, emptyAs(evaluation.WinnerID, "none"))
	if decision := evaluation.BaselineDecision; decision != nil {
		fmt.Printf("Baseline    %s · %s · noise floor %.1f%%\nDecision    %s\n", decision.BaselineCandidateID, decision.Outcome, decision.NoiseFloor*100, decision.Reason)
	}
	fmt.Println()
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "CHOICE\tSETUP\tRUNTIME\tQUALIFIED\tSCORE\tPARETO\tREASON")
	for _, candidate := range evaluation.Candidates {
		choice := ""
		if candidate.Selected {
			choice = "SELECTED"
		}
		score := "-"
		if candidate.Score != nil {
			score = strconv.FormatFloat(*candidate.Score, 'f', 4, 64)
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%t\t%s\t%t\t%s\n", choice, candidate.CandidateID, candidate.RuntimeID, candidate.Qualified, score, candidate.Pareto, strings.Join(candidate.RejectionReasons, "; "))
	}
	return w.Flush()
}

// optimizePlanningGolden proposes every recorded diagnosis in a planning
// golden manifest and fails when any proposal's order, state, or skipped
// techniques differ from the reviewed expectation.
func optimizePlanningGolden(path, output string) error {
	registry, err := integration.V1Catalog()
	if err != nil {
		return fmt.Errorf("load integration inventory: %w", err)
	}
	report, err := optimizer.RunPlanningGolden(context.Background(), path, optimizer.NewCatalogSource(curatedrecipe.All(), registry.Snapshot()))
	if err != nil {
		return err
	}
	if output == "json" {
		if err = printJSON(report); err != nil {
			return err
		}
	} else {
		fmt.Printf("Planner golden suite · %s + %s\n", report.PlannerAlgorithm, report.RulesVersion)
		fmt.Printf("Plans       %d of %d as reviewed\n\n", report.Correct, report.Tasks)
		w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "RESULT\tTASK\tSTATE\tORDER")
		for _, result := range report.Results {
			status := "ok"
			if !result.Correct {
				status = "WRONG"
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", status, result.TaskID, result.State, strings.Join(result.Order, " > "))
		}
		if err = w.Flush(); err != nil {
			return err
		}
		for _, result := range report.Results {
			for _, problem := range result.Problems {
				fmt.Printf("%s: %s\n", result.TaskID, problem)
			}
		}
	}
	if !report.Passed {
		return fmt.Errorf("planner golden suite failed: %d of %d plans as reviewed", report.Correct, report.Tasks)
	}
	return nil
}

// optimizeEvidenceGolden runs the evaluator over a fixed set of recorded
// decisions and fails on any wrong decision or false win.
func optimizeEvidenceGolden(path, output string) error {
	report, err := optimizationevidence.RunGoldenSuite(path)
	if err != nil {
		return err
	}
	if output == "json" {
		if err = printJSON(report); err != nil {
			return err
		}
	} else if err = printGoldenReport(report); err != nil {
		return err
	}
	if !report.Passed {
		return fmt.Errorf("optimizer golden suite failed: %d of %d decisions correct, false wins: %d", report.CorrectDecisions, report.Tasks, report.FalseWins)
	}
	return nil
}

func printGoldenReport(report optimizationevidence.GoldenReport) error {
	percent := func(value *float64) string {
		if value == nil {
			return "unknown"
		}
		return fmt.Sprintf("%+.1f%%", *value*100)
	}
	hours := func(value *float64) string {
		if value == nil {
			return "unknown"
		}
		return strconv.FormatFloat(*value, 'f', 4, 64)
	}
	winRate := "unknown"
	if report.WinRate != nil {
		winRate = fmt.Sprintf("%.0f%%", *report.WinRate*100)
	}
	fmt.Printf("Optimizer golden suite · %s + %s\n", report.EvaluatorAlgorithm, report.BaselineAlgorithm)
	fmt.Printf("Decisions   %d of %d correct\n", report.CorrectDecisions, report.Tasks)
	fmt.Printf("Win rate    %s (%d of %d expected promotions)\n", winRate, report.CorrectPromotions, report.ExpectedPromotions)
	fmt.Printf("False wins  %d\n", report.FalseWins)
	fmt.Printf("Median gain %s over the baseline on the declared objective (%d promotions; %d with unknown gain)\n", percent(report.MedianGainOverBaseline), report.PromotionsWithKnownGain, report.PromotionsWithUnknownGain)
	fmt.Printf("GPU-hours   %s measured per answer (%d answers with unknown GPU time)\n\n", hours(report.GPUHoursPerAnswer), report.AnswersWithUnknownGPUTime)
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "RESULT\tTASK\tEXPECTED\tDECIDED\tGAIN\tGPU-HOURS")
	for _, result := range report.Results {
		status := "ok"
		switch {
		case result.FalseWin:
			status = "FALSE WIN"
		case !result.Correct:
			status = "WRONG"
		}
		expected := strings.TrimSpace(result.ExpectedDecision + " " + result.ExpectedCandidateID)
		decided := result.Decision
		if result.Decision == optimizationevidence.DecisionPromote {
			decided += " " + result.CandidateID
		}
		gain := "-"
		if result.Decision == optimizationevidence.DecisionPromote {
			gain = percent(result.RelativeGain)
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", status, result.TaskID, expected, decided, gain, hours(result.MeasuredGPUHours))
	}
	if err := w.Flush(); err != nil {
		return err
	}
	fmt.Println("\nGolden tasks replay recorded evidence. They measure the evaluator's decisions, not new performance.")
	return nil
}

type optimizationCampaignView struct {
	ID                 string     `json:"id"`
	ModelIdentity      string     `json:"model_identity"`
	Objective          string     `json:"objective"`
	Source             string     `json:"source"`
	Intent             string     `json:"intent"`
	TargetDeployment   string     `json:"target_deployment"`
	State              string     `json:"state"`
	ApprovedMaxCostUSD *float64   `json:"approved_max_cost_usd"`
	ApprovalExpiresAt  *time.Time `json:"approval_expires_at"`
	// Warnings is nil when the response omits the field, which the control API
	// does when the stored proposal cannot be read. A pointer keeps that
	// unknown state distinct from an empty list in --output json.
	Warnings   *[]string                       `json:"warnings,omitempty"`
	Candidates []optimizationCampaignSetupView `json:"candidates"`
	Progress   json.RawMessage                 `json:"progress,omitempty"`
	Spend      json.RawMessage                 `json:"spend,omitempty"`
}

// optimizationCampaignSetupView is one setup of a campaign as the control API
// returns it.
type optimizationCampaignSetupView struct {
	ID                  string `json:"id"`
	ProposalCandidateID string `json:"proposal_candidate_id"`
	State               string `json:"state"`
	EvidenceState       string `json:"evidence_state"`
	TargetEndpoint      string `json:"target_endpoint"`
	DeploymentName      string `json:"deployment_name"`
	RevisionID          string `json:"revision_id"`
	BenchmarkID         string `json:"benchmark_id"`
	QualityEvidenceID   string `json:"quality_evidence_id"`
	FailureCode         string `json:"failure_code"`
	Rank                int    `json:"rank"`
	// Quality is the control API's answer-check view, passed through
	// unchanged in --output json.
	Quality *watchQualityDetail `json:"quality,omitempty"`
	// Label, Control, StateEnteredAt, and Measurement are passed through
	// unchanged in --output json; older control planes omit them.
	Label          string          `json:"label,omitempty"`
	Control        *bool           `json:"control,omitempty"`
	StateEnteredAt json.RawMessage `json:"state_entered_at,omitempty"`
	Measurement    json.RawMessage `json:"measurement,omitempty"`
}

// watchQualityDetail keeps every field of the answer-check view so JSON output
// does not drop what the control API reported.
type watchQualityDetail struct {
	watchQuality
	Check               string   `json:"check,omitempty"`
	Suite               string   `json:"suite,omitempty"`
	SuiteVersion        string   `json:"suite_version,omitempty"`
	EvalSet             string   `json:"eval_set,omitempty"`
	PromptCount         int      `json:"prompt_count,omitempty"`
	Score               *float64 `json:"score,omitempty"`
	RegressionPercent   *float64 `json:"regression_percent,omitempty"`
	WatchLimitPercent   *float64 `json:"watch_limit_percent,omitempty"`
	BlockLimitPercent   *float64 `json:"block_limit_percent,omitempty"`
	ReferenceRevisionID string   `json:"reference_revision_id,omitempty"`
	EvidenceID          string   `json:"evidence_id,omitempty"`
}

func optimizeCampaignCommand(ctx context.Context, args []string) error {
	action := args[0]
	flagArgs := args[1:]
	id := ""
	if action != "list" {
		if len(args) < 2 || strings.HasPrefix(args[1], "-") {
			return errors.New("usage: infercrane optimize " + action + " RUN [flags]")
		}
		id = args[1]
		flagArgs = args[2:]
	}
	fs := newFlagSet("optimize " + action)
	limit := fs.Int("limit", 20, "maximum runs")
	maxCost := fs.Float64("max-cost-usd", 0, "hard maximum run spend")
	expiresIn := fs.Duration("expires-in", time.Hour, "approval expiry, from 1m through 24h")
	candidateID := fs.String("candidate", "", "ID of the qualified setup that optimize activate rolls out")
	output := fs.String("output", "human", "human or json")
	yes := fs.Bool("yes", false, "approve without the confirmation prompt")
	if err := fs.Parse(flagArgs); err != nil {
		return err
	}
	if err := validateOutput(*output); err != nil {
		return err
	}
	cfg, err := config.LoadClient()
	if err != nil {
		return err
	}
	if action == "list" {
		if fs.NArg() != 0 {
			return errors.New("usage: infercrane optimize list [--limit N]")
		}
		var raw json.RawMessage
		if err = controlJSON(ctx, cfg, http.MethodGet, "/api/v1/optimization/campaigns?limit="+strconv.Itoa(*limit), "", nil, &raw); err != nil {
			return err
		}
		var response struct {
			Data []optimizationCampaignView `json:"data"`
		}
		if err = decodeRaw(raw, &response); err != nil {
			return err
		}
		if *output == "json" {
			return printJSON(response)
		}
		if t := outputTheme(*output); t.styled {
			var times struct {
				Data []campaignTimes `json:"data"`
			}
			_ = json.Unmarshal(raw, &times)
			fmt.Print(renderCampaignList(t, response.Data, times.Data, time.Now()))
			return nil
		}
		for _, campaign := range response.Data {
			fmt.Printf("%-36s  %-18s  %-14s  %s\n", campaign.ID, campaign.State, campaign.Objective, campaign.ModelIdentity)
		}
		if len(response.Data) == 0 {
			fmt.Println("No optimization runs.")
		}
		return nil
	}
	if fs.NArg() != 0 {
		return errors.New("usage: infercrane optimize " + action + " RUN [flags]")
	}
	if action == "results" && *output == "human" {
		// results is the decided-run summary: the same view as watch, once.
		snapshot := loadWatchSnapshot(ctx, cfg, id)
		if snapshot.err != nil {
			return snapshot.err
		}
		// Styled only for a person at a terminal, plain for pipes and scripts.
		t := outputTheme(*output)
		fmt.Print(renderOptimizeWatch(snapshot, newUIStyles(t.background != "light"), max(t.width, 100), t.styled))
		if !watchDecided(snapshot.campaign) {
			fmt.Println("\nStill running. Follow it live: infercrane optimize watch " + id)
		}
		printResourceLink(cfg, "run", id)
		return nil
	}
	path := "/api/v1/optimization/campaigns/" + url.PathEscape(id)
	var response struct {
		Campaign         optimizationCampaignView `json:"campaign"`
		Operation        *domain.Operation        `json:"operation,omitempty"`
		Activation       *domain.Operation        `json:"activation_operation,omitempty"`
		CleanupOperation *domain.Operation        `json:"cleanup_operation,omitempty"`
	}
	var raw json.RawMessage
	switch action {
	case "inspect", "results":
		err = controlJSON(ctx, cfg, http.MethodGet, path, "", nil, &raw)
	case "approve":
		if *maxCost <= 0 || *expiresIn < time.Minute || *expiresIn > 24*time.Hour {
			return errors.New("approve requires --max-cost-usd greater than zero and --expires-in between 1m and 24h")
		}
		if !*yes && promptAllowed(*output) {
			if err = confirmApproval(ctx, cfg, outputTheme(*output), id, *maxCost, *expiresIn, time.Now()); err != nil {
				return err
			}
		}
		err = controlJSON(ctx, cfg, http.MethodPost, path+"/approve", "", map[string]any{"max_cost_usd": *maxCost, "expires_in_seconds": int(expiresIn.Seconds())}, &raw)
	case "activate":
		if strings.TrimSpace(*candidateID) == "" {
			return errors.New("activate requires --candidate SETUP_ID: the setup to roll out")
		}
		err = controlJSON(ctx, cfg, http.MethodPost, path+"/activate", "", map[string]any{"candidate_id": strings.TrimSpace(*candidateID)}, &raw)
	case "cancel":
		err = controlJSON(ctx, cfg, http.MethodPost, path+"/cancel", "", map[string]any{}, &raw)
	default:
		return errors.New("unknown optimization run action")
	}
	if err != nil {
		return err
	}
	if err = decodeRaw(raw, &response); err != nil {
		return err
	}
	if *output == "json" {
		return printJSON(response)
	}
	view := response.Campaign
	if t := outputTheme(*output); t.styled {
		var setups struct {
			Campaign struct {
				Candidates []approvalSetup `json:"candidates"`
			} `json:"campaign"`
		}
		_ = json.Unmarshal(raw, &setups)
		described := map[string]string{}
		for _, setup := range setups.Campaign.Candidates {
			described[setup.ID] = setup.describe()
		}
		fmt.Print(renderCampaign(t, view, described, response.Operation, response.Activation, response.CleanupOperation, time.Now()))
		printResourceLink(cfg, "run", view.ID)
		return nil
	}
	fmt.Printf("Optimization run %s · %s\n", view.ID, view.State)
	fmt.Printf("Model      %s\nObjective  %s\nIntent     %s\nSource     %s\n", view.ModelIdentity, view.Objective, view.Intent, view.Source)
	if view.TargetDeployment != "" {
		fmt.Printf("Target     %s\n", view.TargetDeployment)
	}
	if view.ApprovedMaxCostUSD != nil {
		fmt.Printf("Cost cap   $%.2f\n", *view.ApprovedMaxCostUSD)
	}
	if response.Operation != nil {
		fmt.Printf("Execution  %s · %s\n", response.Operation.ID, response.Operation.Status)
	}
	if response.Activation != nil {
		fmt.Printf("Rollout    %s · %s\n", response.Activation.ID, response.Activation.Status)
	}
	if response.CleanupOperation != nil {
		fmt.Printf("Cleanup    %s · %s\n", response.CleanupOperation.ID, response.CleanupOperation.Status)
	}
	if view.Warnings != nil && len(*view.Warnings) > 0 {
		fmt.Println("\nProposal warnings")
		for _, warning := range *view.Warnings {
			fmt.Printf("  - %s\n", warning)
		}
	}
	if len(view.Candidates) > 0 {
		fmt.Println("\nSETUPS")
		for _, candidate := range view.Candidates {
			name := candidate.Label
			if name == "" {
				name = fmt.Sprintf("Setup %d", candidate.Rank)
			}
			if candidate.Control != nil && *candidate.Control {
				name += " (current setup)"
			}
			fmt.Printf("  %d  %s\n", candidate.Rank, name)
			fmt.Printf("     %-16s  %-11s  %s", candidate.State, candidate.EvidenceState, candidate.ID)
			if candidate.TargetEndpoint != "" {
				fmt.Printf(" · endpoint %s", candidate.TargetEndpoint)
			}
			if candidate.FailureCode != "" {
				fmt.Printf(" · %s", candidate.FailureCode)
			}
			fmt.Println()
			if quality := candidate.Quality; quality != nil && quality.State != "pending" && quality.State != "not_run" {
				fmt.Printf("     answers: %s\n", quality.Reason)
				if quality.Command != "" {
					fmt.Printf("     run: %s\n", quality.Command)
				}
			}
		}
	}
	printResourceLink(cfg, "run", view.ID)
	return nil
}

// diagnosedProposal asks the control plane to plan from the endpoint's
// recorded diagnosis. The server reads the diagnosis (readiness, engine
// metrics, GPU profile) and its own provider inventory, so the order matches
// what the dashboard proposes for the same request.
func diagnosedProposal(ctx context.Context, request optimizer.Request, endpoint, sourceName string) (optimizer.Proposal, error) {
	if strings.EqualFold(strings.TrimSpace(sourceName), "aiconfigurator") {
		return optimizer.Proposal{}, errors.New("--diagnosis-endpoint cannot be combined with --source aiconfigurator; the estimator does not read a diagnosis")
	}
	cfg, err := config.LoadClient()
	if err != nil {
		return optimizer.Proposal{}, err
	}
	body := struct {
		optimizer.Request
		DiagnosisEndpoint string `json:"diagnosis_endpoint"`
	}{request, strings.TrimSpace(endpoint)}
	var response struct {
		Proposal optimizer.Proposal `json:"proposal"`
	}
	if err = controlJSON(ctx, cfg, http.MethodPost, "/api/v1/optimization/proposals", "", body, &response); err != nil {
		return optimizer.Proposal{}, err
	}
	if len(response.Proposal.Candidates) > 0 {
		if err = optimizer.ValidateProposal(response.Proposal); err != nil {
			return optimizer.Proposal{}, fmt.Errorf("control plane returned an invalid proposal: %w", err)
		}
	}
	return response.Proposal, nil
}

// printDiagnosisPlan explains a diagnosis-ordered proposal: what the
// diagnosis found, why each setup is there, and why a chosen change was not.
func printDiagnosisPlan(proposal optimizer.Proposal) error {
	plan := proposal.Diagnosis
	if plan == nil {
		return nil
	}
	fmt.Printf("\nDiagnosis · %s · %s\n%s\n", plan.Endpoint, plan.RulesVersion, plan.Summary)
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "RANK\tWHY\tEXPECTED\tREASON")
	for _, candidate := range proposal.Candidates {
		if candidate.Reason != nil {
			fmt.Fprintf(w, "%d\t%s\t%s\t%s\n", candidate.Rank, candidate.Reason.Label, candidate.Reason.ExpectedBenefit, candidate.Reason.Summary)
		}
	}
	if err := w.Flush(); err != nil {
		return err
	}
	for _, technique := range plan.Techniques {
		if technique.Skipped != "" {
			fmt.Printf("Not added: %s · %s\n", technique.Label, technique.Skipped)
		}
	}
	for _, needed := range plan.NeededEvidence {
		fmt.Printf("Collect: %s\n", needed)
	}
	if room := plan.CacheRoom; room != nil {
		fmt.Printf("Cache room per server, at %s requests at once:\n", strconv.FormatFloat(room.Load, 'f', -1, 64))
		for _, entry := range room.DraftLengths {
			fits := "fits"
			if !entry.Fits {
				fits = "does not fit"
			}
			fmt.Printf("  %d draft tokens: room for %.0f (%s), %s\n", entry.Drafts, entry.Room, strings.ReplaceAll(entry.Basis, "_", " "), fits)
		}
		for _, entry := range room.Precision {
			fits := "fits"
			if !entry.Fits {
				fits = "does not fit"
			}
			fmt.Printf("  %s: room for at most %.0f (%.0f blocks), %s\n", entry.Technique, entry.Room, entry.Blocks, fits)
		}
	}
	fmt.Println("Expected benefit orders what to measure first; it is not a measured result.")
	return nil
}

// decodeRaw decodes a response kept raw so styled views can read fields the
// JSON view omits. An empty body leaves out unchanged, as controlJSON does.
func decodeRaw(raw json.RawMessage, out any) error {
	if len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("decode control-plane response: %w", err)
	}
	return nil
}

func optimizationProposal(ctx context.Context, request optimizer.Request, catalog optimizer.CatalogSource, sourceName, python string, allowNetwork bool) (optimizer.Proposal, error) {
	sourceName = strings.ToLower(strings.TrimSpace(sourceName))
	if sourceName != "auto" && sourceName != "catalog" && sourceName != "aiconfigurator" {
		return optimizer.Proposal{}, errors.New("source must be auto, catalog, or aiconfigurator")
	}
	if request.Search != "" && sourceName == "aiconfigurator" {
		return optimizer.Proposal{}, errors.New("planning setups from the model's config (--model-config or --allow-model-metadata-network) cannot be combined with --source aiconfigurator; use --source auto or catalog")
	}
	if sourceName == "catalog" || request.Search != "" {
		return catalog.Propose(ctx, request)
	}
	estimator := optimizer.AIConfiguratorSource{Catalog: catalog, Runner: optimizer.PythonEstimatorRunner{Python: python, AllowNetwork: allowNetwork}}
	proposal, err := estimator.Propose(ctx, request)
	if err == nil || sourceName == "aiconfigurator" {
		return proposal, err
	}
	if !errors.Is(err, optimizer.ErrEstimatorUnavailable) {
		return optimizer.Proposal{}, err
	}
	proposal, catalogErr := catalog.Propose(ctx, request)
	if catalogErr != nil {
		return optimizer.Proposal{}, catalogErr
	}
	proposal.Warnings = append(proposal.Warnings, "AIConfigurator was unavailable; generated conservative catalog candidates instead (run `infercrane optimize doctor` for setup guidance)")
	return proposal, nil
}

var (
	modelConfigBaseURL   = "https://huggingface.co"
	publicModelRepoID    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._-]*$`)
	immutableModelCommit = regexp.MustCompile(`^[a-f0-9]{40,64}$`)
)

const maxFetchedModelConfigBytes = 4 << 20

// applyRecipeSearch records what the pinned model config declares, for
// --search setups and for a plan from an endpoint's diagnosis: a diagnosis
// rule can choose a change, such as speculation with the model's own
// prediction head, that applies only when the config declares the feature.
// The network is used only when the operator explicitly allowed metadata
// lookup.
func applyRecipeSearch(ctx context.Context, request *optimizer.Request, catalog optimizer.CatalogSource, search, configPath string, allowNetwork, diagnosed bool) error {
	request.Search = strings.ToLower(strings.TrimSpace(search))
	if request.Search == "" {
		// Giving the model's config is how a customer asks for the best
		// setup; the search itself is not an option they need to name.
		hasConfig := strings.TrimSpace(configPath) != "" || allowNetwork
		if !hasConfig {
			return nil
		}
		if !diagnosed {
			request.Search = optimizer.SearchSetups
		}
	}
	var raw []byte
	var err error
	switch {
	case strings.TrimSpace(configPath) != "":
		if raw, err = os.ReadFile(configPath); err != nil {
			return fmt.Errorf("read model config: %w", err)
		}
	case allowNetwork:
		model, revision, resolved := catalog.ResolveModel(request.ModelIdentity, strings.ToLower(strings.TrimSpace(request.ModelRevision)))
		if !resolved {
			return nil
		}
		if raw, err = fetchPublicModelConfig(ctx, model, revision); err != nil {
			return err
		}
	default:
		return nil
	}
	evidence, err := optimizer.InspectModelConfig(raw)
	if err != nil {
		return err
	}
	request.ModelConfigDigest, request.ModelFeatures = evidence.Digest, evidence.Features
	return nil
}

func fetchPublicModelConfig(ctx context.Context, model, revision string) ([]byte, error) {
	if !publicModelRepoID.MatchString(model) || !immutableModelCommit.MatchString(revision) {
		return nil, errors.New("model metadata lookup requires an owner/name repository and an immutable commit")
	}
	owner, name, _ := strings.Cut(model, "/")
	address := modelConfigBaseURL + "/" + url.PathEscape(owner) + "/" + url.PathEscape(name) + "/raw/" + revision + "/config.json"
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, fmt.Errorf("create model config request: %w", err)
	}
	request.Header.Set("User-Agent", "infercrane-cli")
	client := http.Client{Timeout: 30 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("fetch model config: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch model config: unexpected status %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxFetchedModelConfigBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read model config: %w", err)
	}
	if len(body) > maxFetchedModelConfigBytes {
		return nil, errors.New("model config exceeds the size limit")
	}
	return body, nil
}

// optimizeKernelRunCommand queues one profile-gated Accelerator Lab run. The
// request carries its own spend cap and expiry, and the run never promotes.
func optimizeKernelRunCommand(ctx context.Context, args []string) error {
	fs := newFlagSet("optimize kernel-run")
	file := fs.String("file", "", "Accelerator Lab request JSON")
	output := fs.String("output", "human", "human or json")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*file) == "" || fs.NArg() != 0 {
		return errors.New("usage: infercrane optimize kernel-run --file REQUEST.json")
	}
	if err := validateOutput(*output); err != nil {
		return err
	}
	body, err := os.ReadFile(*file)
	if err != nil {
		return fmt.Errorf("read kernel run request: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	var request acceleratorlab.Request
	if err = decoder.Decode(&request); err != nil {
		return fmt.Errorf("decode kernel run request: %w", err)
	}
	cfg, err := config.LoadClient()
	if err != nil {
		return err
	}
	var response struct {
		Operation struct {
			ID string `json:"id"`
		} `json:"operation"`
		InputDigest string `json:"input_digest"`
	}
	sum := sha256.Sum256(body)
	if err = controlJSON(ctx, cfg, http.MethodPost, "/api/v1/optimization/accelerator-lab/runs", "kernel-run-"+hex.EncodeToString(sum[:12]), request, &response); err != nil {
		return err
	}
	if *output == "json" {
		return printJSON(response)
	}
	fmt.Printf("Kernel run queued · operation %s\nInput evidence %s\n", response.Operation.ID, shortID(response.InputDigest))
	fmt.Printf("Next: infercrane operation watch %s\n", response.Operation.ID)
	return nil
}

func optimizeDoctorCommand(ctx context.Context, args []string) error {
	fs := newFlagSet("optimize doctor")
	python := fs.String("aiconfigurator-python", "python3", "Python executable containing aiconfigurator 0.11.0")
	output := fs.String("output", "human", "human or json")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("usage: infercrane optimize doctor [--aiconfigurator-python PATH]")
	}
	if err := validateOutput(*output); err != nil {
		return err
	}
	version, err := (optimizer.PythonEstimatorRunner{Python: *python}).Probe(ctx)
	available := err == nil
	result := map[string]any{"source": "aiconfigurator", "available": available, "required_version": optimizer.AIConfiguratorVersion, "python": *python, "migration_boundary": "optimizer.Source", "qualification_authority": "InferCrane measured evidence"}
	if err != nil {
		result["reason"] = err.Error()
		result["install"] = *python + " -m pip install aiconfigurator==" + optimizer.AIConfiguratorVersion + " plotext==" + optimizer.AIConfiguratorPlotextVersion
	} else {
		result["version"] = version
	}
	if *output == "json" {
		return printJSON(result)
	}
	if available {
		fmt.Printf("AIConfigurator  ready · %s · %s\n", version, *python)
		fmt.Println("Boundary        modeled source of setups; AIPerf, quality, cost, and Release Guard still qualify")
		return nil
	}
	fmt.Printf("AIConfigurator  unavailable · %s\n", err)
	fmt.Printf("Install         %s -m pip install aiconfigurator==%s plotext==%s\n", *python, optimizer.AIConfiguratorVersion, optimizer.AIConfiguratorPlotextVersion)
	fmt.Println("Fallback        `infercrane optimize propose` continues with reviewed catalog setups")
	return nil
}

func splitList(value string) []string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return strings.Split(value, ",")
}

func optionalMilliseconds(value string) (*float64, error) {
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}
	parsed, err := parseMilliseconds(value)
	if err != nil {
		return nil, err
	}
	return &parsed, nil
}

func optionalNumber(value string) (*float64, error) {
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}
	parsed, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) || parsed < 0 {
		return nil, errors.New("must be a finite nonnegative number")
	}
	return &parsed, nil
}

func optionalPositiveNumber(value string) (*float64, error) {
	result, err := optionalNumber(value)
	if err != nil || result == nil {
		return result, err
	}
	if *result == 0 {
		return nil, errors.New("must be greater than zero")
	}
	return result, nil
}

func writeCandidateSpecs(directory string, candidates []optimizer.Candidate) error {
	info, err := os.Stat(directory)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect setup directory: %w", err)
	}
	if err == nil && !info.IsDir() {
		return errors.New("setup output path exists and is not a directory")
	}
	if err = os.MkdirAll(directory, 0o755); err != nil {
		return fmt.Errorf("create setup directory: %w", err)
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return fmt.Errorf("read setup directory: %w", err)
	}
	if len(entries) != 0 {
		return errors.New("setup output directory must be empty to prevent overwriting prior evidence")
	}
	for _, candidate := range candidates {
		encoded, marshalErr := yaml.Marshal(candidate.Deployment)
		if marshalErr != nil {
			return fmt.Errorf("encode setup %s: %w", candidate.ID, marshalErr)
		}
		path := filepath.Join(directory, fmt.Sprintf("%02d-%s.yaml", candidate.Rank, candidate.Deployment.Name))
		if writeErr := os.WriteFile(path, encoded, 0o644); writeErr != nil {
			return fmt.Errorf("write setup %s: %w", candidate.ID, writeErr)
		}
	}
	return nil
}
