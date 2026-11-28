// Package intentplan turns a small, human-oriented deployment request into a
// deterministic, side-effect-free starting configuration. It uses reviewed
// recipes, or, for an open Hugging Face model nobody reviewed, the automatic
// check the caller read beforehand, plus registered compatibility evidence. It
// never reads the network, interprets a price as capacity, or treats a
// configuration as a performance claim.
package intentplan

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/infercrane/infercrane/internal/curatedrecipe"
	"github.com/infercrane/infercrane/internal/integration"
	"github.com/infercrane/infercrane/internal/modelcheck"
	"github.com/infercrane/infercrane/internal/optimizationreport"
	"github.com/infercrane/infercrane/internal/pricing"
	"github.com/infercrane/infercrane/internal/provideridentity"
	"github.com/infercrane/infercrane/internal/runtimecontract"
	"github.com/infercrane/infercrane/internal/servingcontract"
	"github.com/infercrane/infercrane/internal/workflows"
)

const SchemaVersion = "infercrane.intent-plan/v1"

var ErrInvalidRequest = errors.New("invalid intent planning request")

type Request struct {
	Intent      string `json:"intent"`
	Model       string `json:"model,omitempty"`
	Provider    string `json:"provider,omitempty"`
	Region      string `json:"region,omitempty"`
	GPU         string `json:"gpu,omitempty"`
	Objective   string `json:"objective,omitempty"`
	ComputeMode string `json:"compute_mode,omitempty"`
	// ModelRevision pins an unreviewed Hugging Face model to a branch, tag,
	// or commit. Reviewed models always use their reviewed commit.
	ModelRevision string `json:"model_revision,omitempty"`
	// ModelSecretReferenceID names the tenant's saved Hugging Face token for
	// gated or private models. The token itself never enters the plan.
	ModelSecretReferenceID string `json:"model_secret_reference_id,omitempty"`
	// ContextTokens and Concurrency size the GPU for an unreviewed model.
	ContextTokens int `json:"context_tokens,omitempty"`
	Concurrency   int `json:"concurrency,omitempty"`
	// Workload, MonthlyBudgetUSD, and CurrentClosedModel ask for a starting
	// setup: a team that has never served a model says what its traffic
	// looks like, what it can spend, and which closed model it uses today.
	Workload           *Workload `json:"workload,omitempty"`
	MonthlyBudgetUSD   *float64  `json:"monthly_budget_usd,omitempty"`
	CurrentClosedModel string    `json:"current_closed_model,omitempty"`
}

// Review states for the planned model.
const (
	ReviewReviewed             = "reviewed"
	ReviewCheckedAutomatically = "checked_automatically"
	evidenceChecked            = "checked-automatically"
)

// UnreviewedModel is the automatic check of a Hugging Face model that is not
// in the reviewed catalog. The control API reads it before planning, so the
// planner never touches the network. Report is nil when the check could not
// run; Code and Reason then say why.
type UnreviewedModel struct {
	Repository string
	Report     *modelcheck.Report
	Code       string
	Reason     string
}

type Provider struct {
	ID, Label, State, Reason string
}

type Planner struct {
	Recipes       []curatedrecipe.Entry
	Compatibility []integration.RuntimeCompatibility
	Providers     []Provider
	Prices        map[pricing.Request]pricing.Estimate
	Now           func() time.Time
	Unreviewed    *UnreviewedModel
	// ManagedCompute is a control plane that sells managed compute. There, a
	// deploy on a provider the caller does not use with its own account runs
	// on InferCrane's compute, so its price is InferCrane's rate, which no
	// plan shows or ranks by. OwnCompute reports whether the caller deploys on
	// a provider with its own account (a workspace-owned provider or a
	// verified compute connection). It is called only on such a control plane
	// and only for a provider that has a current price for the plan's GPU, so
	// whether that price is shown depends on it; nil means none.
	ManagedCompute bool
	OwnCompute     func(provider string) bool
}

// withheld reports a provider whose price is InferCrane's rate.
func (p Planner) withheld(provider string) bool {
	return p.ManagedCompute && provider != "" && (p.OwnCompute == nil || !p.OwnCompute(provider))
}

type Interpretation struct {
	Action      string `json:"action"`
	Objective   string `json:"objective"`
	ComputeMode string `json:"compute_mode,omitempty"`
}

type Model struct {
	Review          string   `json:"review"`
	Name            string   `json:"name"`
	DisplayName     string   `json:"display_name"`
	Repository      string   `json:"repository"`
	Revision        string   `json:"revision"`
	Runtime         string   `json:"runtime"`
	Tasks           []string `json:"tasks"`
	Gated           bool     `json:"gated"`
	EvidenceClass   string   `json:"evidence_class"`
	EvidenceSummary string   `json:"evidence_summary"`
}

type Option struct {
	Value  string `json:"value"`
	Label  string `json:"label"`
	State  string `json:"state,omitempty"`
	Reason string `json:"reason,omitempty"`
}

type Choice struct {
	Field    string   `json:"field"`
	Label    string   `json:"label"`
	Value    any      `json:"value,omitempty"`
	Editable bool     `json:"editable"`
	Required bool     `json:"required"`
	Options  []Option `json:"options,omitempty"`
}

type MissingChoice struct {
	Field       string   `json:"field"`
	Prompt      string   `json:"prompt"`
	Reason      string   `json:"reason"`
	Options     []Option `json:"options,omitempty"`
	Remediation string   `json:"remediation"`
}

type Configuration struct {
	Model           string   `json:"model"`
	ModelRevision   string   `json:"model_revision"`
	Runtime         string   `json:"runtime"`
	RuntimeVersion  string   `json:"runtime_version,omitempty"`
	RuntimeArgs     []string `json:"runtime_args"`
	Profile         string   `json:"profile"`
	ComputeMode     string   `json:"compute_mode"`
	Provider        string   `json:"provider,omitempty"`
	ProviderAdapter string   `json:"provider_adapter,omitempty"`
	Region          string   `json:"region,omitempty"`
	GPU             string   `json:"gpu"`
	GPUCount        int      `json:"gpu_count"`
	MinReplicas     int      `json:"min_replicas"`
	MaxReplicas     int      `json:"max_replicas"`
	Routing         string   `json:"routing"`
	// RuntimeEnv is the engine environment the profile sets.
	RuntimeEnv map[string]string `json:"runtime_env,omitempty"`
}

type PriceEvidence struct {
	State                string     `json:"state"`
	Currency             string     `json:"currency,omitempty"`
	HourlyUSDPerReplica  *float64   `json:"hourly_usd_per_replica,omitempty"`
	CostScope            string     `json:"cost_scope,omitempty"`
	Authority            string     `json:"price_authority,omitempty"`
	Source               string     `json:"source,omitempty"`
	ObservedAt           *time.Time `json:"observed_at,omitempty"`
	ValidUntil           *time.Time `json:"valid_until,omitempty"`
	DeploymentComparable bool       `json:"deployment_comparable"`
	Reason               string     `json:"reason"`
}

type Evidence struct {
	Configuration string        `json:"configuration"`
	Performance   string        `json:"performance"`
	Capacity      string        `json:"capacity"`
	Price         PriceEvidence `json:"price"`
}

type Node struct {
	ID    string `json:"id"`
	Kind  string `json:"kind"`
	Label string `json:"label"`
	State string `json:"state"`
}

type Edge struct {
	From  string `json:"from"`
	To    string `json:"to"`
	Label string `json:"label"`
}

type Architecture struct {
	Nodes []Node `json:"nodes"`
	Edges []Edge `json:"edges"`
}

// DeploymentDraft contains only the public CloudRequest fields accepted by the
// deployment creation endpoint. It is validated through CloudRequest.Validate
// before it is returned, but validating a draft never mutates the draft itself.
type DeploymentDraft struct {
	Name                   string                    `json:"name"`
	EndpointName           string                    `json:"endpoint_name,omitempty"`
	Model                  string                    `json:"model"`
	ModelSecretReferenceID string                    `json:"model_secret_reference_id,omitempty"`
	Runtime                string                    `json:"runtime,omitempty"`
	Cloud                  string                    `json:"cloud"`
	ProviderAdapter        string                    `json:"provider_adapter,omitempty"`
	ComputeMode            string                    `json:"compute_mode,omitempty"`
	GPU                    string                    `json:"gpu"`
	GPUCount               int                       `json:"gpu_count,omitempty"`
	Region                 string                    `json:"region,omitempty"`
	RuntimeVersion         string                    `json:"runtime_version,omitempty"`
	ModelRevision          string                    `json:"model_revision,omitempty"`
	RuntimeArgs            []string                  `json:"runtime_args,omitempty"`
	RuntimeEnv             map[string]string         `json:"runtime_env,omitempty"`
	Port                   int                       `json:"port,omitempty"`
	MinReplicas            int                       `json:"min_replicas,omitempty"`
	MaxReplicas            int                       `json:"max_replicas,omitempty"`
	Workload               *runtimecontract.Workload `json:"workload,omitempty"`
	Serving                *servingcontract.Topology `json:"serving,omitempty"`
}

func (d DeploymentDraft) CloudRequest() workflows.CloudRequest {
	request := workflows.CloudRequest{
		Name: d.Name, EndpointName: d.EndpointName, Model: d.Model, ModelSecretReferenceID: d.ModelSecretReferenceID, Runtime: d.Runtime,
		Cloud: d.Cloud, ProviderAdapter: d.ProviderAdapter, ComputeMode: d.ComputeMode,
		GPU: d.GPU, GPUCount: d.GPUCount, Region: d.Region, RuntimeVersion: d.RuntimeVersion,
		ModelRevision: d.ModelRevision, RuntimeArgs: append([]string(nil), d.RuntimeArgs...), RuntimeEnv: maps.Clone(d.RuntimeEnv),
		Port: d.Port, MinReplicas: d.MinReplicas, MaxReplicas: d.MaxReplicas,
	}
	if d.Workload != nil {
		request.Workload = *d.Workload
		request.Workload.Command = append([]string(nil), d.Workload.Command...)
	}
	if d.Serving != nil {
		request.Serving = *d.Serving
	}
	return request
}

// Validate uses the same validation and defaulting path as POST /deployments on
// a copy so callers can inspect or revalidate a plan without changing it.
func (d DeploymentDraft) Validate() error {
	request := d.CloudRequest()
	return request.Validate()
}

type Envelope struct {
	Plan              Plan             `json:"plan"`
	DeploymentDraft   *DeploymentDraft `json:"deployment_draft,omitempty"`
	ProviderMutation  bool             `json:"provider_mutation"`
	CapacityReserved  bool             `json:"capacity_reserved"`
	PerformanceClaims bool             `json:"performance_claims"`
	SelectionBoundary string           `json:"selection_boundary"`
}

type Plan struct {
	SchemaVersion  string          `json:"schema_version"`
	Status         string          `json:"status"`
	Mutation       string          `json:"mutation"`
	Interpretation Interpretation  `json:"interpretation"`
	Model          *Model          `json:"model,omitempty"`
	Configuration  *Configuration  `json:"configuration,omitempty"`
	Choices        []Choice        `json:"choices"`
	Missing        []MissingChoice `json:"missing_choices"`
	Architecture   Architecture    `json:"architecture"`
	Evidence       Evidence        `json:"evidence"`
	Warnings       []string        `json:"warnings"`
	// ModelCheck is the automatic check of an unreviewed model: what was
	// read, from where, and what stayed unknown.
	ModelCheck *modelcheck.Report `json:"model_check,omitempty"`
	// Start is the starting-setup answer to a request that describes its
	// workload, budget, or current closed model.
	Start           *StartAnswer     `json:"start,omitempty"`
	DeploymentDraft *DeploymentDraft `json:"-"`
}

// planTarget is one model and starting profile the shared planning steps
// complete with a provider, price, architecture, and deployment draft.
type planTarget struct {
	entry       curatedrecipe.Entry
	profile     curatedrecipe.ServingProfile
	gpu         string
	gpuCount    int
	review      string
	modelOption Option
	gpuOptions  []Option
	evidence    string
}

func (p Planner) Plan(request Request) (Plan, error) {
	request = normalizeRequest(request)
	if err := validateRequest(request); err != nil {
		return Plan{}, err
	}
	result := Plan{
		SchemaVersion:  SchemaVersion,
		Status:         "needs_input",
		Mutation:       "none",
		Interpretation: Interpretation{Action: inferAction(request.Intent), Objective: inferObjective(request), ComputeMode: inferComputeMode(request)},
		Choices:        make([]Choice, 0, 8),
		Missing:        make([]MissingChoice, 0, 4),
		Warnings:       []string{"Recommended configuration is a reviewed starting point, not a performance, capacity, or final-cost claim."},
		Evidence: Evidence{
			Configuration: "reviewed model recipe and registered runtime/provider compatibility",
			Performance:   "unmeasured",
			Capacity:      "unknown until a bounded provider probe or accepted launch",
			Price:         unavailablePrice("no exact current catalog observation selected"),
		},
	}
	if startRequested(request) {
		started, err := p.planStart(result, request)
		if err != nil || request.Model == "" || hasStartingSetup(request.Model) {
			return started, err
		}
		// A model with no starting setup falls back to its reviewed or
		// checked plan, held to the same workload (planModel sees
		// plan.start). A model with starting setups never falls back: when
		// none holds the workload, the plan is not ready.
		result.Start = started.Start
		return p.planModel(result, request)
	}
	return p.planModel(result, request)
}

// planModel plans a named model from its reviewed recipe, or from the
// automatic check of an unreviewed Hugging Face model.
func (p Planner) planModel(result Plan, request Request) (Plan, error) {
	recipes := append([]curatedrecipe.Entry(nil), p.Recipes...)
	if len(recipes) == 0 {
		recipes = curatedrecipe.All()
	}
	sort.Slice(recipes, func(i, j int) bool { return recipes[i].Name < recipes[j].Name })
	entry, matched, suggestions := resolveModel(recipes, request.Model, request.Intent)
	if !matched && p.Unreviewed != nil && request.Model != "" && strings.EqualFold(p.Unreviewed.Repository, UnreviewedRepository(request)) {
		plan, err := p.planUnreviewed(result, request, recipes)
		if err != nil || plan.Start == nil {
			return plan, err
		}
		return holdCheckedToWorkload(plan, result), nil
	}
	if !matched {
		result.Missing = append(result.Missing, MissingChoice{
			Field: "model", Prompt: "Which reviewed model do you want to deploy?",
			Reason:  "The request did not identify exactly one reviewed model; InferCrane will not silently substitute a model.",
			Options: suggestions, Remediation: "Choose one reviewed model or provide its exact catalog name or Hugging Face repository.",
		})
		result.Choices = append(result.Choices, Choice{Field: "model", Label: "Model", Editable: true, Required: true, Options: suggestions})
		result.Architecture = baseArchitecture(nil)
		return result, nil
	}
	result.Model = &Model{Review: ReviewReviewed, Name: entry.Name, DisplayName: entry.DisplayName, Repository: entry.Model, Revision: entry.Revision, Runtime: entry.Runtime, Tasks: append([]string(nil), entry.Tasks...), Gated: entry.Gated, EvidenceClass: entry.EvidenceClass, EvidenceSummary: entry.EvidenceSummary}

	profile, profileOK := chooseProfile(entry.Profiles, result.Interpretation.Objective, result.Interpretation.ComputeMode, request.GPU)
	if !profileOK {
		options := profileOptions(entry.Profiles)
		result.Missing = append(result.Missing, MissingChoice{Field: "compute_mode", Prompt: "Choose a reviewed compute profile.", Reason: "No reviewed profile matches the requested compute mode and GPU.", Options: options, Remediation: "Select one of the reviewed profiles or request qualification for the desired mode/GPU tuple."})
		result.Choices = append(result.Choices, Choice{Field: "profile", Label: "Configuration profile", Editable: true, Required: true, Options: options})
		result.Architecture = baseArchitecture(result.Model)
		return result, nil
	}

	gpu := request.GPU
	if gpu == "" {
		gpu = profile.GPUHint
	}
	if entry.Gated {
		result.Warnings = append(result.Warnings, "Model access is gated; verify license acceptance and provider-side artifact credentials before deployment.")
	}
	if result.Start != nil {
		served, err := holdReviewedToWorkload(&result, entry, &profile, gpu)
		if err != nil || !served {
			return result, err
		}
	}
	return p.complete(result, request, planTarget{entry: entry, profile: profile, gpu: gpu, gpuCount: max(1, profile.GPUCount), review: ReviewReviewed, modelOption: Option{Value: entry.Name, Label: entry.DisplayName, State: "reviewed"}, gpuOptions: gpuOptions(profile), evidence: "reviewed model recipe"})
}

// complete chooses the provider, compatibility, and price for a selected
// model and profile, then validates the deployment draft once nothing is
// missing.
func (p Planner) complete(result Plan, request Request, target planTarget) (Plan, error) {
	entry, profile, gpu, gpuCount := target.entry, target.profile, target.gpu, target.gpuCount
	provider, providerOptions, providerReady := p.chooseProvider(request.Provider, request.Intent, request.Region, gpu, gpuCount, profile)
	if provider.ID == "" {
		result.Missing = append(result.Missing, MissingChoice{Field: "provider", Prompt: "Where should InferCrane deploy this model?", Reason: "No exact comparable quote, reviewed profile hint, or single ready compatible connection selected a provider.", Options: providerOptions, Remediation: "Choose a compatible provider and configure its compute connection before deployment."})
	} else if !providerReady {
		result.Missing = append(result.Missing, MissingChoice{Field: "provider_connection", Prompt: "Connect " + providerLabel(provider) + " before deployment.", Reason: provider.Reason, Options: providerOptions, Remediation: "Configure and verify the provider connection; catalog pricing alone does not authorize or prove a launch."})
	}

	region := request.Region
	if (provider.ID == "aws" || provider.ID == "gcp") && region == "" {
		result.Missing = append(result.Missing, MissingChoice{Field: "region", Prompt: "Which " + providerLabel(provider) + " region should be used?", Reason: "This provider requires an explicit region; price and capacity vary by region.", Remediation: "Choose a configured region, then request a capacity probe before launching."})
	}
	adapter, compatibilityState, compatibilityEvidence := chooseCompatibility(p.Compatibility, provider.ID, profile.Runtime, profile.ComputeMode, profile.ProviderAdapterHint)
	if provider.ID != "" && adapter == "" {
		result.Missing = append(result.Missing, MissingChoice{Field: "provider", Prompt: "Choose a compatible provider.", Reason: "No registered compatibility evidence matches this runtime, provider, and compute mode.", Options: providerOptions, Remediation: "Choose a listed compatible provider or qualify and register the missing tuple."})
	}

	configuration := Configuration{Model: entry.Model, ModelRevision: entry.Revision, Runtime: profile.Runtime, RuntimeVersion: profile.RuntimeVersion, RuntimeArgs: append([]string(nil), profile.RuntimeArgs...), RuntimeEnv: maps.Clone(profile.RuntimeEnv), Profile: profile.Name, ComputeMode: profile.ComputeMode, Provider: provider.ID, ProviderAdapter: adapter, Region: region, GPU: gpu, GPUCount: gpuCount, MinReplicas: profile.MinReplicas, MaxReplicas: profile.MaxReplicas, Routing: "round-robin"}
	result.Configuration = &configuration
	profiles := entry.Profiles
	if target.review == ReviewCheckedAutomatically {
		profiles = []curatedrecipe.ServingProfile{profile}
	}
	result.Choices = append(result.Choices,
		Choice{Field: "model", Label: "Model", Value: entry.Model, Editable: true, Required: true, Options: []Option{target.modelOption}},
		Choice{Field: "profile", Label: "Configuration profile", Value: profile.Name, Editable: true, Required: true, Options: profileOptions(profiles)},
		Choice{Field: "provider", Label: "Provider", Value: provider.ID, Editable: true, Required: true, Options: providerOptions},
		Choice{Field: "region", Label: "Region", Value: region, Editable: true, Required: provider.ID == "aws" || provider.ID == "gcp"},
		Choice{Field: "gpu", Label: "GPU", Value: gpu, Editable: true, Required: true, Options: target.gpuOptions},
		Choice{Field: "min_replicas", Label: "Minimum replicas", Value: configuration.MinReplicas, Editable: true, Required: true},
		Choice{Field: "max_replicas", Label: "Maximum replicas", Value: configuration.MaxReplicas, Editable: true, Required: true},
	)
	if compatibilityState != "" {
		result.Evidence.Configuration = target.evidence + "; runtime/provider compatibility=" + compatibilityState
		if compatibilityEvidence != "" {
			result.Evidence.Configuration += " (" + compatibilityEvidence + ")"
		}
	}
	result.Evidence.Price = p.priceEvidence(configuration)
	result.Architecture = architecture(configuration, result.Model, providerReady)
	result.Warnings = append(result.Warnings, profile.Limitations...)
	if len(result.Missing) == 0 {
		draft, err := validatedDeploymentDraft(entry.Name, configuration, profile.Workload, request.ModelSecretReferenceID)
		if err != nil {
			return Plan{}, fmt.Errorf("ready deployment draft is invalid: %w", err)
		}
		result.Status = "ready"
		result.DeploymentDraft = &draft
	}
	return result, nil
}

func NewEnvelope(plan Plan) Envelope {
	envelope := Envelope{
		Plan:              plan,
		ProviderMutation:  false,
		CapacityReserved:  false,
		PerformanceClaims: false,
		SelectionBoundary: "reviewed configuration only; probe capacity and review billable inputs before deployment",
	}
	if plan.Status == "ready" && plan.DeploymentDraft != nil {
		draft := *plan.DeploymentDraft
		draft.RuntimeArgs = append([]string(nil), draft.RuntimeArgs...)
		draft.RuntimeEnv = maps.Clone(draft.RuntimeEnv)
		if draft.Workload != nil {
			workload := *draft.Workload
			workload.Command = append([]string(nil), draft.Workload.Command...)
			draft.Workload = &workload
		}
		if draft.Serving != nil {
			serving := *draft.Serving
			draft.Serving = &serving
		}
		envelope.DeploymentDraft = &draft
	}
	return envelope
}

func validatedDeploymentDraft(name string, configuration Configuration, workload runtimecontract.Workload, modelSecretReferenceID string) (DeploymentDraft, error) {
	request := workflows.CloudRequest{
		Name: name, EndpointName: name, Model: configuration.Model, ModelSecretReferenceID: modelSecretReferenceID,
		Runtime: configuration.Runtime, Cloud: configuration.Provider,
		ProviderAdapter: configuration.ProviderAdapter, ComputeMode: configuration.ComputeMode,
		GPU: configuration.GPU, GPUCount: configuration.GPUCount, Region: configuration.Region,
		RuntimeVersion: configuration.RuntimeVersion, ModelRevision: configuration.ModelRevision,
		RuntimeArgs: append([]string(nil), configuration.RuntimeArgs...), RuntimeEnv: maps.Clone(configuration.RuntimeEnv), Workload: workload,
		MinReplicas: configuration.MinReplicas, MaxReplicas: configuration.MaxReplicas,
	}
	if err := request.Validate(); err != nil {
		return DeploymentDraft{}, err
	}
	draft := DeploymentDraft{
		Name: request.Name, EndpointName: request.EndpointName, Model: request.Model, ModelSecretReferenceID: request.ModelSecretReferenceID,
		Runtime: request.Runtime, Cloud: request.Cloud, ProviderAdapter: request.ProviderAdapter,
		ComputeMode: request.ComputeMode, GPU: request.GPU, GPUCount: request.GPUCount,
		Region: request.Region, RuntimeVersion: request.RuntimeVersion,
		ModelRevision: request.ModelRevision, RuntimeArgs: append([]string(nil), request.RuntimeArgs...), RuntimeEnv: maps.Clone(request.RuntimeEnv),
		Port: request.Port, MinReplicas: request.MinReplicas, MaxReplicas: request.MaxReplicas,
	}
	if !request.Workload.Empty() {
		workload := request.Workload
		workload.Command = append([]string(nil), request.Workload.Command...)
		draft.Workload = &workload
	}
	if !request.Serving.Empty() {
		serving := request.Serving
		draft.Serving = &serving
	}
	return draft, nil
}

func normalizeRequest(request Request) Request {
	request.Intent = strings.TrimSpace(request.Intent)
	request.Model = strings.TrimSpace(request.Model)
	request.Provider = canonicalProvider(request.Provider)
	request.Region = strings.TrimSpace(request.Region)
	request.GPU = strings.TrimSpace(request.GPU)
	request.Objective = strings.ToLower(strings.TrimSpace(request.Objective))
	request.ComputeMode = strings.ToLower(strings.TrimSpace(request.ComputeMode))
	request.ModelRevision = strings.TrimSpace(request.ModelRevision)
	request.ModelSecretReferenceID = strings.TrimSpace(request.ModelSecretReferenceID)
	request.CurrentClosedModel = strings.TrimSpace(request.CurrentClosedModel)
	if request.Workload != nil {
		workload := *request.Workload
		workload.Kind = strings.ToLower(strings.TrimSpace(workload.Kind))
		if workload.LatencyTarget != nil {
			target := *workload.LatencyTarget
			workload.LatencyTarget = &target
		}
		request.Workload = &workload
	}
	if request.MonthlyBudgetUSD != nil {
		budget := *request.MonthlyBudgetUSD
		request.MonthlyBudgetUSD = &budget
	}
	return request
}

func validateRequest(request Request) error {
	if request.Intent == "" && request.Model == "" && !startRequested(request) {
		return errors.Join(ErrInvalidRequest, errors.New("intent, model, or workload is required"))
	}
	if err := validateStart(request); err != nil {
		return err
	}
	if len(request.Intent) > 2048 || len(request.Model) > 256 || len(request.Provider) > 64 || len(request.Region) > 128 || len(request.GPU) > 128 || len(request.Objective) > 64 || len(request.ComputeMode) > 64 {
		return errors.Join(ErrInvalidRequest, errors.New("intent planning fields exceed their bounded size"))
	}
	if request.Objective != "" && request.Objective != "interactive" && request.Objective != "latency" && request.Objective != "throughput" && request.Objective != "cost-efficiency" {
		return errors.Join(ErrInvalidRequest, errors.New("objective must be interactive, latency, throughput, or cost-efficiency"))
	}
	if request.ComputeMode != "" && request.ComputeMode != "elastic" && request.ComputeMode != "serverless" {
		return errors.Join(ErrInvalidRequest, errors.New("compute_mode must be elastic or serverless"))
	}
	if len(request.ModelRevision) > 128 || len(request.ModelSecretReferenceID) > 255 {
		return errors.Join(ErrInvalidRequest, errors.New("model_revision or model_secret_reference_id exceeds its bounded size"))
	}
	if request.ModelRevision != "" && !modelcheck.ValidRevision(request.ModelRevision) {
		return errors.Join(ErrInvalidRequest, errors.New("model_revision must be a branch, tag, or commit name"))
	}
	if request.ContextTokens != 0 && (request.ContextTokens < modelcheck.MinContextTokens || request.ContextTokens > modelcheck.MaxContextTokens) {
		return errors.Join(ErrInvalidRequest, fmt.Errorf("context_tokens must be between %d and %d", modelcheck.MinContextTokens, modelcheck.MaxContextTokens))
	}
	if request.Concurrency < 0 || request.Concurrency > modelcheck.MaxConcurrency {
		return errors.Join(ErrInvalidRequest, fmt.Errorf("concurrency must be between 1 and %d", modelcheck.MaxConcurrency))
	}
	return nil
}

func inferAction(intent string) string {
	words := normalizedWords(intent)
	if hasWord(words, "optimize") || hasWord(words, "optimise") || hasWord(words, "tune") {
		return "optimize"
	}
	return "deploy"
}

func inferObjective(request Request) string {
	if request.Objective != "" {
		return request.Objective
	}
	if request.Workload != nil && request.Workload.Kind == WorkloadBatch {
		return "throughput"
	}
	words := normalizedWords(request.Intent)
	switch {
	case hasWord(words, "throughput") || hasWord(words, "batch"):
		return "throughput"
	case hasWord(words, "cheap") || hasWord(words, "cheapest") || hasWord(words, "cost") || hasWord(words, "budget"):
		return "cost-efficiency"
	case hasWord(words, "latency") || hasWord(words, "fast") || hasWord(words, "interactive"):
		return "latency"
	default:
		return "interactive"
	}
}

func inferComputeMode(request Request) string {
	if request.ComputeMode != "" {
		return request.ComputeMode
	}
	words := normalizedWords(request.Intent)
	if hasWord(words, "serverless") {
		return "serverless"
	}
	return "elastic"
}

func resolveModel(recipes []curatedrecipe.Entry, explicit, intent string) (curatedrecipe.Entry, bool, []Option) {
	query := explicit
	if query == "" {
		query = intent
	}
	normalizedQuery := normalizeIdentity(query)
	type match struct {
		entry curatedrecipe.Entry
		score int
	}
	matches := make([]match, 0, 2)
	for _, entry := range recipes {
		score := 0
		for weight, identity := range map[int]string{4: entry.Model, 3: entry.Name, 2: entry.DisplayName} {
			identity = normalizeIdentity(identity)
			if explicit != "" && normalizedQuery == identity {
				score = max(score, weight+10)
			} else if explicit == "" && identity != "" && strings.Contains(normalizedQuery, identity) {
				score = max(score, weight)
			}
		}
		if score > 0 {
			matches = append(matches, match{entry: entry, score: score})
		}
	}
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].score != matches[j].score {
			return matches[i].score > matches[j].score
		}
		return matches[i].entry.Name < matches[j].entry.Name
	})
	if len(matches) == 1 || len(matches) > 1 && matches[0].score > matches[1].score {
		return matches[0].entry, true, nil
	}
	return curatedrecipe.Entry{}, false, modelSuggestions(recipes, query)
}

func modelSuggestions(recipes []curatedrecipe.Entry, query string) []Option {
	words := normalizedWords(query)
	type scored struct {
		entry curatedrecipe.Entry
		score int
	}
	items := make([]scored, 0, len(recipes))
	for _, entry := range recipes {
		haystack := normalizedWords(entry.Name + " " + entry.DisplayName + " " + entry.Publisher + " " + entry.Model + " " + strings.Join(entry.Tasks, " "))
		score := 0
		for word := range words {
			if len(word) >= 3 && hasWord(haystack, word) {
				score++
			}
		}
		items = append(items, scored{entry: entry, score: score})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].score != items[j].score {
			return items[i].score > items[j].score
		}
		return items[i].entry.Name < items[j].entry.Name
	})
	options := make([]Option, 0, min(8, len(items)))
	for _, item := range items {
		if len(options) == 8 {
			break
		}
		options = append(options, Option{Value: item.entry.Name, Label: item.entry.DisplayName, State: "reviewed"})
	}
	return options
}

func chooseProfile(profiles []curatedrecipe.ServingProfile, objective, mode, gpu string) (curatedrecipe.ServingProfile, bool) {
	items := append([]curatedrecipe.ServingProfile(nil), profiles...)
	sort.Slice(items, func(i, j int) bool {
		a, b := profileRank(items[i], objective), profileRank(items[j], objective)
		if a != b {
			return a < b
		}
		return items[i].Name < items[j].Name
	})
	for _, profile := range items {
		if profile.ComputeMode != mode || gpu != "" && !profileAcceptsGPU(profile, gpu) {
			continue
		}
		return profile, true
	}
	return curatedrecipe.ServingProfile{}, false
}

func profileRank(profile curatedrecipe.ServingProfile, objective string) int {
	preferred := "balanced"
	if objective == "latency" || objective == "interactive" {
		preferred = "interactive"
	} else if objective == "throughput" || objective == "cost-efficiency" {
		preferred = "throughput"
	}
	if strings.Contains(profile.Name, preferred) {
		return 0
	}
	if strings.Contains(profile.Name, "balanced") || strings.Contains(profile.Name, "elastic") {
		return 1
	}
	return 2
}

func profileAcceptsGPU(profile curatedrecipe.ServingProfile, gpu string) bool {
	if len(profile.CompatibleGPUs) == 0 {
		return strings.EqualFold(profile.GPUHint, gpu)
	}
	for _, candidate := range profile.CompatibleGPUs {
		if strings.EqualFold(candidate, gpu) {
			return true
		}
	}
	return false
}

func (p Planner) chooseProvider(explicit, intent, region, gpu string, gpuCount int, profile curatedrecipe.ServingProfile) (Provider, []Option, bool) {
	requested := explicit
	if requested == "" {
		requested = providerFromIntent(intent)
	}
	providers := append([]Provider(nil), p.Providers...)
	sort.Slice(providers, func(i, j int) bool { return providers[i].ID < providers[j].ID })
	compatibleClouds := map[string]bool{}
	for _, row := range p.Compatibility {
		if row.Runtime == profile.Runtime && string(row.Mode) == profile.ComputeMode && row.State != integration.QualificationDeferred && (profile.ProviderAdapterHint == "" || row.Adapter == profile.ProviderAdapterHint) {
			compatibleClouds[row.Cloud] = true
		}
	}
	options := make([]Option, 0, len(providers))
	var selected Provider
	readyCompatible := make([]Provider, 0, len(providers))
	for _, provider := range providers {
		if !compatibleClouds[provider.ID] {
			continue
		}
		state := provider.State
		if state == "" {
			state = "connection-required"
		}
		options = append(options, Option{Value: provider.ID, Label: providerLabel(provider), State: state, Reason: provider.Reason})
		if requested == provider.ID {
			selected = provider
		}
		if provider.State == "ready" {
			readyCompatible = append(readyCompatible, provider)
		}
	}
	if selected.ID != "" {
		return selected, options, selected.State == "ready"
	}
	if requested != "" {
		return Provider{}, options, false
	}
	if provider, ok := p.cheapestComparableProvider(providers, compatibleClouds, region, gpu, gpuCount); ok {
		return provider, options, provider.State == "ready"
	}
	if provider, ok := p.providerAtInferCranesRate(providers, compatibleClouds, region, gpu, gpuCount, profile.CloudHint); ok {
		return provider, options, provider.State == "ready"
	}
	if profile.CloudHint != "" {
		for _, provider := range readyCompatible {
			if provider.ID == profile.CloudHint {
				return provider, options, true
			}
		}
	}
	if len(readyCompatible) == 1 {
		return readyCompatible[0], options, true
	}
	return Provider{}, options, false
}

// cheapestComparableProvider ranks price only after configuration compatibility
// has been established. Connection readiness deliberately does not participate:
// an unconnected provider may be the recommendation, but cannot make the plan
// ready or authorize a launch. Only shown prices compete: a price at
// InferCrane's rate is not shown, so it decides nothing either.
func (p Planner) cheapestComparableProvider(providers []Provider, compatibleClouds map[string]bool, region, gpu string, gpuCount int) (Provider, bool) {
	var selected Provider
	var selectedPrice pricing.Estimate
	found := false
	for _, provider := range providers {
		if !compatibleClouds[provider.ID] {
			continue
		}
		estimate, ok := p.selectPrice(provider.ID, region, gpu, gpuCount, true)
		if !ok || p.withheld(provider.ID) {
			continue
		}
		if !found || estimate.Hourly < selectedPrice.Hourly || estimate.Hourly == selectedPrice.Hourly && provider.ID < selected.ID {
			selected, selectedPrice, found = provider, estimate, true
		}
	}
	return selected, found
}

// providerAtInferCranesRate chooses, when no shown price chose a provider,
// among compatible providers whose current price is InferCrane's rate, in a
// fixed order that no price enters: the profile's cloud hint, then a ready
// provider before one that needs a connection, then provider ID. The plan
// stays as ready as it was when these prices were shown, and the choice is
// the same whatever the prices are.
func (p Planner) providerAtInferCranesRate(providers []Provider, compatibleClouds map[string]bool, region, gpu string, gpuCount int, hint string) (Provider, bool) {
	candidates := []Provider{}
	for _, provider := range providers {
		if !compatibleClouds[provider.ID] {
			continue
		}
		if _, ok := p.selectPrice(provider.ID, region, gpu, gpuCount, true); ok && p.withheld(provider.ID) {
			candidates = append(candidates, provider)
		}
	}
	if len(candidates) == 0 {
		return Provider{}, false
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		if (a.ID == hint) != (b.ID == hint) {
			return a.ID == hint
		}
		if (a.State == "ready") != (b.State == "ready") {
			return a.State == "ready"
		}
		return a.ID < b.ID
	})
	return candidates[0], true
}

func chooseCompatibility(rows []integration.RuntimeCompatibility, cloud, runtime, mode, hint string) (string, string, string) {
	items := append([]integration.RuntimeCompatibility(nil), rows...)
	sort.Slice(items, func(i, j int) bool {
		if qualificationRank(items[i].State) != qualificationRank(items[j].State) {
			return qualificationRank(items[i].State) < qualificationRank(items[j].State)
		}
		return items[i].Adapter < items[j].Adapter
	})
	for _, row := range items {
		if row.Cloud != cloud || row.Runtime != runtime || string(row.Mode) != mode || row.State == integration.QualificationDeferred {
			continue
		}
		if hint != "" && row.Adapter != hint {
			continue
		}
		return row.Adapter, string(row.State), row.Evidence
	}
	return "", "", ""
}

func qualificationRank(state integration.QualificationState) int {
	switch state {
	case integration.QualificationReal:
		return 0
	case integration.QualificationLocal:
		return 1
	case integration.QualificationSimulated:
		return 2
	default:
		return 3
	}
}

// PriceNotShown is a price evidence state: the price is InferCrane's rate.
const PriceNotShown = "not_shown"

func (p Planner) priceEvidence(configuration Configuration) PriceEvidence {
	selected, found := p.selectPrice(configuration.Provider, configuration.Region, configuration.GPU, configuration.GPUCount, true)
	if !found {
		selected, found = p.selectPrice(configuration.Provider, configuration.Region, configuration.GPU, configuration.GPUCount, false)
	}
	if !found {
		return unavailablePrice("no exact current price observation for one replica of this provider/region/GPU tuple")
	}
	if p.withheld(configuration.Provider) {
		return PriceEvidence{State: PriceNotShown, DeploymentComparable: false, Reason: optimizationreport.PriceWithheldText}
	}
	hourly, observed, valid := selected.Hourly, selected.ObservedAt.UTC(), selected.ObservedAt.Add(selected.StaleAfter).UTC()
	reason := "current sourced catalog observation; stock, quota, discounts, and final invoice remain separate"
	if !selected.DeploymentComparable() {
		reason = "current billing component or non-authoritative observation; it must not rank against a complete deployment total"
	}
	return PriceEvidence{State: "current", Currency: selected.Currency, HourlyUSDPerReplica: &hourly, CostScope: string(selected.CostScope), Authority: string(selected.Authority), Source: selected.Source, ObservedAt: &observed, ValidUntil: &valid, DeploymentComparable: selected.DeploymentComparable(), Reason: reason}
}

func (p Planner) selectPrice(provider, region, gpu string, gpuCount int, comparableOnly bool) (pricing.Estimate, bool) {
	now := time.Now().UTC()
	if p.Now != nil {
		now = p.Now().UTC()
	}
	var selected pricing.Estimate
	selectedKey := ""
	found := false
	for request, estimate := range p.Prices {
		if request.Cloud != provider || request.GPUCount != gpuCount || request.Replicas != 1 || !provideridentity.MatchesGPU(provider, request.GPU, gpu) || estimate.Stale(now) || estimate.Hourly < 0 || math.IsNaN(estimate.Hourly) || math.IsInf(estimate.Hourly, 0) {
			continue
		}
		if region != "" && !strings.EqualFold(request.Region, region) {
			continue
		}
		if region == "" && request.Region != "global" {
			continue
		}
		if comparableOnly && (!estimate.DeploymentComparable() || !strings.EqualFold(estimate.Currency, "USD")) {
			continue
		}
		candidateKey := request.Region + "\x00" + request.GPU + "\x00" + estimate.Source
		if !found || estimate.Hourly < selected.Hourly || estimate.Hourly == selected.Hourly && (estimate.ObservedAt.After(selected.ObservedAt) || estimate.ObservedAt.Equal(selected.ObservedAt) && candidateKey < selectedKey) {
			selected, selectedKey, found = estimate, candidateKey, true
		}
	}
	return selected, found
}

func unavailablePrice(reason string) PriceEvidence {
	return PriceEvidence{State: "unavailable", DeploymentComparable: false, Reason: reason}
}

func baseArchitecture(model *Model) Architecture {
	nodes := []Node{{ID: "application", Kind: "client", Label: "Your application", State: "planned"}, {ID: "endpoint", Kind: "gateway", Label: "Stable OpenAI-compatible endpoint", State: "planned"}}
	edges := []Edge{{From: "application", To: "endpoint", Label: "inference request"}}
	if model != nil {
		nodes = append(nodes, Node{ID: "model", Kind: "artifact", Label: model.Repository + "@" + model.Revision, State: reviewState(model)})
	}
	return Architecture{Nodes: nodes, Edges: edges}
}

func reviewState(model *Model) string {
	if model != nil && model.Review == ReviewCheckedAutomatically {
		return "checked"
	}
	return "reviewed"
}

func architecture(configuration Configuration, model *Model, providerReady bool) Architecture {
	result := baseArchitecture(model)
	providerState := "connection-required"
	if providerReady {
		providerState = "configured"
	}
	providerLabel := configuration.Provider
	if providerLabel == "" {
		providerLabel = "Choose provider"
	}
	result.Nodes = append(result.Nodes,
		Node{ID: "runtime", Kind: "runtime", Label: configuration.Runtime + " / " + configuration.Profile, State: reviewState(model)},
		Node{ID: "compute", Kind: "compute", Label: providerLabel + " / " + configuration.GPU, State: providerState},
	)
	result.Edges = append(result.Edges,
		Edge{From: "endpoint", To: "runtime", Label: configuration.Routing},
		Edge{From: "compute", To: "runtime", Label: "hosts"},
		Edge{From: "runtime", To: "model", Label: "loads immutable artifact"},
	)
	return result
}

func profileOptions(profiles []curatedrecipe.ServingProfile) []Option {
	items := append([]curatedrecipe.ServingProfile(nil), profiles...)
	sort.Slice(items, func(i, j int) bool { return items[i].Name < items[j].Name })
	options := make([]Option, 0, min(8, len(items)))
	for _, profile := range items {
		if len(options) == 8 {
			break
		}
		options = append(options, Option{Value: profile.Name, Label: profile.DisplayName, State: profile.EvidenceClass, Reason: profile.Description})
	}
	return options
}

func gpuOptions(profile curatedrecipe.ServingProfile) []Option {
	values := append([]string(nil), profile.CompatibleGPUs...)
	if len(values) == 0 && profile.GPUHint != "" {
		values = []string{profile.GPUHint}
	}
	sort.Strings(values)
	options := make([]Option, 0, len(values))
	for _, value := range values {
		options = append(options, Option{Value: value, Label: value, State: "configuration-reviewed"})
	}
	return options
}

func canonicalProvider(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	switch value {
	case "amazon", "amazon web services", "aws-ec2":
		return "aws"
	case "google", "google cloud", "gcp-compute":
		return "gcp"
	case "runpod pods", "runpod-pods":
		return "runpod"
	case "k8s":
		return "kubernetes"
	default:
		return value
	}
}

func providerFromIntent(intent string) string {
	words := normalizedWords(intent)
	candidates := make([]string, 0, 2)
	for _, candidate := range []string{"aws", "gcp", "runpod", "kubernetes"} {
		if hasWord(words, candidate) {
			candidates = append(candidates, candidate)
		}
	}
	if hasWord(words, "google") && hasWord(words, "cloud") {
		candidates = append(candidates, "gcp")
	}
	sort.Strings(candidates)
	candidates = unique(candidates)
	if len(candidates) == 1 {
		return candidates[0]
	}
	return ""
}

func providerLabel(provider Provider) string {
	if provider.Label != "" {
		return provider.Label
	}
	if provider.ID == "" {
		return "provider"
	}
	return provider.ID
}

func normalizeIdentity(value string) string {
	var out strings.Builder
	for _, char := range strings.ToLower(value) {
		if unicode.IsLetter(char) || unicode.IsDigit(char) {
			out.WriteRune(char)
		}
	}
	return out.String()
}

func normalizedWords(value string) map[string]bool {
	words := map[string]bool{}
	for _, word := range strings.FieldsFunc(strings.ToLower(value), func(char rune) bool { return !unicode.IsLetter(char) && !unicode.IsDigit(char) }) {
		if word != "" {
			words[word] = true
		}
	}
	return words
}

func hasWord(words map[string]bool, value string) bool { return words[value] }

func unique(values []string) []string {
	if len(values) == 0 {
		return values
	}
	out := values[:1]
	for _, value := range values[1:] {
		if value != out[len(out)-1] {
			out = append(out, value)
		}
	}
	return out
}
