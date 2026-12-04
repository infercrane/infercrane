package domain

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/infercrane/infercrane/internal/runtimecontract"
	"github.com/infercrane/infercrane/internal/servingcontract"
)

var ErrNotFound = errors.New("not found")
var ErrConflict = errors.New("conflict")

// ErrWorkspaceSuspended refuses a principal whose workspace an operator has
// suspended.
var ErrWorkspaceSuspended = errors.New("workspace suspended")

// ErrRateLimited refuses work that would exceed a configured rate.
var ErrRateLimited = errors.New("rate limited")

// ErrIdentityUnavailable means a sign-in could not be checked, for example
// because the store did not answer. It is not a refusal: the caller retries.
var ErrIdentityUnavailable = errors.New("identity check unavailable")

// WorkspaceSuspension is an operator's block on one workspace.
type WorkspaceSuspension struct {
	TenantID    string    `json:"workspace_id"`
	Reason      string    `json:"reason"`
	SuspendedBy string    `json:"suspended_by"`
	SuspendedAt time.Time `json:"suspended_at"`
}

// ErrResidency refuses a binding, route, or request that would let request
// content leave a customer-cloud endpoint. It is a conflict.
var ErrResidency = fmt.Errorf("%w: endpoint residency customer-cloud allows only servers an InferCrane agent owns", ErrConflict)
var ErrInsufficientCredits = errors.New("insufficient prepaid credits")

type Target struct {
	ID, Name, URL, Provider, Runtime, Health           string
	UpstreamModel, ProviderResourceID, ProviderDetails string
	// AgentID is set when the target is reached only through an InferCrane
	// agent. The control plane never dials such a target's URL.
	AgentID              string
	CreatedAt, UpdatedAt time.Time
}

// ProviderConnection is reusable, tenant-scoped configuration for an
// authenticated external inference API. It contains only references: secret
// values remain in the configured resolver and endpoint bindings retain their
// own immutable privacy and budget policy.
type ProviderConnection struct {
	ID, TenantID, Name, Adapter, TargetID, TargetName string
	SecretReferenceID, SecretReferenceName            string
	CreatedAt, UpdatedAt                              time.Time
}

// ComputeConnection is a tenant-owned, verified provider account used for
// provisioning compute. Credential bytes are write-only at the API boundary
// and remain encrypted at rest; only the secret-free fields are serialized.
type ComputeConnection struct {
	ID, TenantID, Name, Provider, Adapter, Status string
	CredentialCiphertext, CredentialNonce         []byte `json:"-"`
	CredentialKeyReference                        string `json:"-"`
	VerifiedAt                                    time.Time
	CreatedAt, UpdatedAt                          time.Time
}

type Deployment struct {
	ID, TenantID, Name, Model, Runtime, RoutingStrategy string
	ComputeMode, ComputeConnectionID                    string
	ActiveRevisionID, CandidateRevisionID               string
	DesiredState, ObservedState                         string
	MinReplicas, MaxReplicas                            int
	AutoscalingEnabled                                  bool
	CreatedAt, UpdatedAt                                time.Time
}

type DeploymentRevision struct {
	ID, DeploymentID, Status, SpecJSON, SourceRevisionID, Reason string
	Number                                                       int
	CreatedAt                                                    time.Time
	ActivatedAt, CompletedAt                                     *time.Time
}

type DeploymentRevisionSpec struct {
	Model                  string                   `json:"model"`
	ModelRevision          string                   `json:"model_revision,omitempty"`
	ModelSecretReferenceID string                   `json:"model_secret_reference_id,omitempty"`
	ModelAdapters          []ModelAdapter           `json:"model_adapters,omitempty"`
	Runtime                string                   `json:"runtime"`
	RuntimeVersion         string                   `json:"runtime_version,omitempty"`
	RuntimeArgs            []string                 `json:"runtime_args,omitempty"`
	RuntimeEnv             map[string]string        `json:"runtime_env,omitempty"`
	KernelConfigs          *KernelConfigSet         `json:"kernel_configs,omitempty"`
	RoutingStrategy        string                   `json:"routing_strategy"`
	MinReplicas            int                      `json:"min_replicas"`
	MaxReplicas            int                      `json:"max_replicas"`
	AutoscalingEnabled     bool                     `json:"autoscaling_enabled"`
	ComputeMode            string                   `json:"compute_mode,omitempty"`
	Cloud                  string                   `json:"cloud,omitempty"`
	ProviderAdapter        string                   `json:"provider_adapter,omitempty"`
	ComputeConnectionID    string                   `json:"compute_connection_id,omitempty"`
	GPU                    string                   `json:"gpu,omitempty"`
	GPUCount               int                      `json:"gpu_count,omitempty"`
	Region                 string                   `json:"region,omitempty"`
	Port                   int                      `json:"port,omitempty"`
	Workload               runtimecontract.Workload `json:"workload,omitzero"`
	Serving                servingcontract.Topology `json:"serving,omitzero"`
}

// ControlPlaneInstance is an ephemeral HA membership observation. PostgreSQL
// remains the source of truth; a missed heartbeat expires membership rather
// than granting ownership of any operation.
type ControlPlaneInstance struct {
	ID            string    `json:"id"`
	BinaryVersion string    `json:"binary_version"`
	ProtocolMin   int       `json:"protocol_min"`
	ProtocolMax   int       `json:"protocol_max"`
	StartedAt     time.Time `json:"started_at"`
	HeartbeatAt   time.Time `json:"heartbeat_at"`
	Draining      bool      `json:"draining"`
}

// ModelAdapter is a LoRA adapter served on a deployment's base model. The
// repository is a Hugging Face OWNER/NAME pinned to a 40-character commit, or
// an s3:// or gs:// location pinned to the sha256 digest of its imported
// manifest. Rank is the adapter's r from adapter_config.json, when known.
type ModelAdapter struct {
	Name       string `json:"name" yaml:"name"`
	Repository string `json:"repository" yaml:"repository"`
	Revision   string `json:"revision" yaml:"revision"`
	Rank       int    `json:"rank,omitempty" yaml:"rank,omitempty"`
}

// KernelConfigSet is the engine's own kernels tuned for one GPU and the
// shapes of one workload, delivered as data the engine reads at start: for
// vLLM, fused-MoE tile settings in the files its tuned-config folder holds.
// It carries no code. The engine reads a file only when its name matches the
// model's shape and the GPU, and keeps its own setting for every other shape,
// so a set that does not apply changes nothing. internal/kerneltuning
// validates it.
type KernelConfigSet struct {
	Operator       string `json:"operator" yaml:"operator"`
	Runtime        string `json:"runtime" yaml:"runtime"`
	RuntimeVersion string `json:"runtime_version" yaml:"runtime_version"`
	// Device is the GPU name as the engine writes it in a file name, such as
	// NVIDIA_H100_80GB_HBM3.
	Device string             `json:"device" yaml:"device"`
	Tuner  string             `json:"tuner" yaml:"tuner"`
	Digest string             `json:"digest" yaml:"digest"`
	Files  []KernelConfigFile `json:"files" yaml:"files"`
}

// KernelConfigFile is one file of a KernelConfigSet. Content holds the
// file's exact bytes as a string, so storage that rewrites JSON objects (a
// jsonb column) cannot change what the digest names.
type KernelConfigFile struct {
	Name    string `json:"name" yaml:"name"`
	Content string `json:"content" yaml:"content"`
	SHA256  string `json:"sha256" yaml:"sha256"`
}

// ModelImport is model weights or a LoRA adapter in a customer's own S3 or GCS
// bucket, registered by its file manifest. InferCrane never reads the bucket:
// workers download the listed files with their own identity and check each
// sha256. Checks record what the import verified and what stays unknown.
type ModelImport struct {
	ID             string           `json:"id"`
	TenantID       string           `json:"-"`
	Kind           string           `json:"kind"`
	Source         string           `json:"source"`
	URI            string           `json:"uri"`
	ManifestDigest string           `json:"manifest_digest"`
	Files          []ModelFile      `json:"files"`
	Checks         ModelImportCheck `json:"checks"`
	CreatedAt      time.Time        `json:"created_at"`
}

// ModelFile is one manifest entry.
type ModelFile struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// ModelImportCheck is the import's verdict on what it could verify from the
// manifest and the configuration bytes it was given. Unknown stays unknown:
// whether the bucket holds these exact bytes is checked by the worker.
type ModelImportCheck struct {
	Verified       []string `json:"verified"`
	Unknown        []string `json:"unknown"`
	Failed         []string `json:"failed"`
	TotalBytes     int64    `json:"total_bytes"`
	Architecture   string   `json:"architecture,omitempty"`
	ModelType      string   `json:"model_type,omitempty"`
	AdapterRank    int      `json:"adapter_rank,omitempty"`
	AdapterBase    string   `json:"adapter_base_model,omitempty"`
	ConfigDigest   string   `json:"config_digest,omitempty"`
	TokenizerFiles []string `json:"tokenizer_files,omitempty"`
}

type ModelArtifact struct {
	ID, TenantID, Source, Repository, RequestedRevision string
	ImmutableRevision, ModelIdentity, CacheState        string
	ApproximateSizeBytes                                *int64
	RuntimeCompatibilityJSON                            string
	ResolvedAt                                          time.Time
}

// OptimizedArtifact is immutable provenance for an externally built
// quantized checkpoint, speculative decoder, or TensorRT engine. InferCrane
// never executes builder code in the control-plane process.
type OptimizedArtifact struct {
	ID, TenantID, IdempotencyKey, InputDigest, BaseModelArtifactID string
	Kind, Format, Tool, ToolVersion, Algorithm, BuilderImageDigest string
	CalibrationDigest, LicenseSPDX, ConfigurationJSON              string
	HardwareConstraintsJSON, State, EvidenceState                  string
	OutputRepository, OutputImmutableRevision, OutputDigest        string
	BuildEvidenceJSON, QualityEvidenceID, FailureCode              string
	RequiresQualityReview                                          bool
	CreatedAt, UpdatedAt                                           time.Time
}

// SandboxReference records composition with an externally owned execution
// sandbox. InferCrane never stores commands, files, prompts, or outputs here.
type SandboxReference struct {
	ID, TenantID, Provider, ExternalID, ExternalRevision string
	EndpointName, PrincipalID, Status, MetadataJSON      string
	ExpiresAt, CreatedAt, UpdatedAt                      time.Time
}

// NativeSandbox is the InferCrane-owned customer identity for a private
// computer. Provider identifiers are backend references and must never be
// included in customer API projections.
type NativeSandbox struct {
	ID, TenantID, CreatedBy, DisplayName, Purpose    string
	SourceType, SourceReference, TemplateID          string
	ModelEndpoint, BrezelProjectID                   string
	BrezelWorkspaceID, BrezelSandboxID               string
	Status, FailureCode, IdempotencyKey, InputDigest string
	CreatedAt, UpdatedAt, LastActiveAt               time.Time
	BillingStateSince                                time.Time
	DeletedAt                                        *time.Time
}

// SandboxUsageEvent is an append-only, content-free operational ledger. It is
// intentionally unsuitable as an invoice until reconciliation and pricing
// rules are added separately.
type SandboxUsageEvent struct {
	EventID, TenantID, SandboxID, ProviderOperationID  string
	EventType, TemplateID, RuntimeClass                string
	OccurredAt                                         time.Time
	RunningMilliseconds, StandbyMilliseconds           int64
	CommandDurationMilliseconds                        int64
	CommandExitClass                                   string
	FileIngressBytes, FileEgressBytes, PreviewRequests int64
	MetadataVersion                                    int
}

type SandboxUsageSummary struct {
	ActiveComputers     int64 `json:"active_computers"`
	CommandsExecuted    int64 `json:"commands_executed"`
	PreviewRequests     int64 `json:"preview_requests"`
	RunningMilliseconds int64 `json:"running_milliseconds"`
	StandbyMilliseconds int64 `json:"standby_milliseconds"`
	FileIngressBytes    int64 `json:"file_ingress_bytes"`
	FileEgressBytes     int64 `json:"file_egress_bytes"`
}

// TrainingArtifactHandoff binds signed, content-free external training
// provenance to the immutable model artifact of one deployment revision.
type TrainingArtifactHandoff struct {
	ID, TenantID, DeploymentID, RevisionID, ModelArtifactID string
	Provider, ExternalRunID, Repository, ImmutableRevision  string
	ArtifactDigest, BaseModelIdentity, Method               string
	Framework, FrameworkVersion, DatasetFingerprint         string
	PayloadDigest, Signature, PublicKey, Algorithm, KeyID   string
	CreatedAt                                               time.Time
}

type ResolvedDeployment struct {
	Deployment    Deployment
	Targets       []Target
	EndpointNames []string
}

// LogicalModel is a stable product-level identity. It intentionally contains
// no provider or runtime fields.
type LogicalModel struct {
	ID, TenantID, Name, Description string
	CreatedAt, UpdatedAt            time.Time
}

// Environment scopes endpoint policy without encoding a cloud environment.
type Environment struct {
	ID, TenantID, Name, PolicyJSON string
	CreatedAt, UpdatedAt           time.Time
}

type Endpoint struct {
	ID, TenantID, LogicalModelID, EnvironmentID string
	Name, DesiredState, ObservedState           string
	ActiveServingPlanID, CandidateServingPlanID string
	// Residency is "any" or "customer-cloud". A customer-cloud endpoint is
	// served only by servers an InferCrane agent owns, so request content
	// never reaches the control plane.
	Residency            string
	CreatedAt, UpdatedAt time.Time
}

type BackendBinding struct {
	ID, TenantID, EndpointID, Name, Kind, OwnershipMode string
	DeploymentID, TargetID, ConfigJSON                  string
	CreatedAt, UpdatedAt                                time.Time
}

type ServingPlanBinding struct {
	BindingID string `json:"binding_id"`
	Priority  int    `json:"priority"`
	Weight    int    `json:"weight"`
}

// ServingPlan is immutable after creation. SpecDigest identifies the canonical
// routing policy and ordered binding set.
type ServingPlan struct {
	ID, TenantID, EndpointID, RoutingPolicy string
	SpecJSON, SpecDigest                    string
	Version                                 int
	Bindings                                []ServingPlanBinding
	// MigrationVerdictID makes the plan a migration plan: it routes between
	// a closed API's external binding and an owned deployment that a signed
	// PASS migration quality verdict found as good, in place of a same-model
	// check. It is part of the plan's canonical spec.
	MigrationVerdictID string
	CreatedAt          time.Time
}

type ResolvedEndpoint struct {
	Endpoint      Endpoint
	LogicalModel  LogicalModel
	Environment   Environment
	ActivePlan    ServingPlan
	CandidatePlan *ServingPlan
	Bindings      []BackendBinding
}

type EndpointReleaseGuardPolicy struct {
	EndpointID                     string  `json:"endpoint_id"`
	Enabled                        bool    `json:"enabled"`
	MinimumRequests                int     `json:"minimum_requests"`
	MaxTTFTRegressionPercent       float64 `json:"max_ttft_regression_percent"`
	MaxLatencyRegressionPercent    float64 `json:"max_latency_regression_percent"`
	MaxErrorRateIncrease           float64 `json:"max_error_rate_increase"`
	MaxOutputThroughputDropPercent float64 `json:"max_output_throughput_drop_percent"`
	RequireCompatibilityEvidence   bool    `json:"require_compatibility_evidence"`
}

type EndpointReleaseGuardEvaluation struct {
	ID, TenantID, EndpointID                    string
	ActiveServingPlanID, CandidateServingPlanID string
	Decision, ReasonCodesJSON, MetricsJSON      string
	PolicyJSON                                  string
	CreatedAt                                   time.Time
}

type Event struct {
	ID, DeploymentID, TargetID, Type, Summary, Payload string
	CreatedAt                                          time.Time
}

type ScalingPolicy struct {
	DeploymentID                         string
	Enabled                              bool
	MinReplicas, MaxReplicas             int
	QueueThreshold                       float64
	ScaleUpIntervals, ScaleDownIntervals int
	Cooldown                             time.Duration
	LowLoadThreshold                     float64
}

type ScalingDecision struct {
	ID, DeploymentID, Action, Reason, SignalsJSON string
	OldReplicas, NewReplicas                      int
	CreatedAt                                     time.Time
}

type RequestStats struct {
	RequestsPerSecond     float64  `json:"requests_per_second"`
	InputTokensPerSecond  float64  `json:"input_tokens_per_second"`
	OutputTokensPerSecond float64  `json:"output_tokens_per_second"`
	ErrorRate             float64  `json:"error_rate"`
	P50LatencyMS          *float64 `json:"p50_latency_ms"`
	P95LatencyMS          *float64 `json:"p95_latency_ms"`
	P50TTFTMS             *float64 `json:"p50_ttft_ms"`
	P95TTFTMS             *float64 `json:"p95_ttft_ms"`
}

// EndpointMonitoringSnapshot is the bounded, tenant-scoped read model used by
// operator surfaces. It deliberately contains normalized aggregates and
// persisted lifecycle evidence rather than raw runtime/provider metrics.
type EndpointMonitoringSnapshot struct {
	Endpoint      string                `json:"endpoint"`
	LogicalModel  string                `json:"logical_model"`
	Environment   string                `json:"environment"`
	WindowStart   time.Time             `json:"window_start"`
	WindowEnd     time.Time             `json:"window_end"`
	BucketSeconds int                   `json:"bucket_seconds"`
	Summary       MonitoringSummary     `json:"summary"`
	Series        []MonitoringBucket    `json:"series"`
	Breakdowns    []MonitoringBreakdown `json:"breakdowns"`
	Events        []MonitoringEvent     `json:"events"`
	Evidence      MonitoringEvidence    `json:"evidence"`
	Admission     *AdmissionMonitoring  `json:"admission,omitempty"`
}

// AdmissionMonitoring is a live, instance-local pressure signal. It must not
// be interpreted as global capacity in a multi-gateway deployment.
type AdmissionMonitoring struct {
	CapacityState string    `json:"capacity_state"`
	Scope         string    `json:"scope"`
	InstanceID    string    `json:"instance_id"`
	Active        int       `json:"active"`
	Waiting       int       `json:"waiting"`
	MaxConcurrent int       `json:"max_concurrent"`
	MaxQueueDepth int       `json:"max_queue_depth"`
	Rejected      uint64    `json:"rejected"`
	QueueTimeouts uint64    `json:"queue_timeouts"`
	ObservedAt    time.Time `json:"observed_at"`
}

type MonitoringSummary struct {
	Requests              int      `json:"requests"`
	Errors                int      `json:"errors"`
	Fallbacks             int      `json:"fallbacks"`
	Retried               int      `json:"retried"`
	Streaming             int      `json:"streaming"`
	TokenUsageSamples     int      `json:"token_usage_samples"`
	InputTokenSamples     int      `json:"input_token_samples"`
	OutputTokenSamples    int      `json:"output_token_samples"`
	InputTokens           int64    `json:"input_tokens"`
	OutputTokens          int64    `json:"output_tokens"`
	RequestsPerSecond     float64  `json:"requests_per_second"`
	InputTokensPerSecond  *float64 `json:"input_tokens_per_second"`
	OutputTokensPerSecond *float64 `json:"output_tokens_per_second"`
	ErrorRate             *float64 `json:"error_rate"`
	FallbackRate          *float64 `json:"fallback_rate"`
	RetryRate             *float64 `json:"retry_rate"`
	P50LatencyMS          *float64 `json:"p50_latency_ms"`
	P95LatencyMS          *float64 `json:"p95_latency_ms"`
	P50TTFTMS             *float64 `json:"p50_ttft_ms"`
	P95TTFTMS             *float64 `json:"p95_ttft_ms"`
	P95QueueMS            *float64 `json:"p95_queue_ms"`
	P95GenerationMS       *float64 `json:"p95_generation_ms"`
}

type MonitoringBucket struct {
	StartedAt             time.Time `json:"started_at"`
	Requests              int       `json:"requests"`
	Errors                int       `json:"errors"`
	Fallbacks             int       `json:"fallbacks"`
	Retried               int       `json:"retried"`
	Streaming             int       `json:"streaming"`
	TokenUsageSamples     int       `json:"token_usage_samples"`
	InputTokenSamples     int       `json:"input_token_samples"`
	OutputTokenSamples    int       `json:"output_token_samples"`
	InputTokens           int64     `json:"input_tokens"`
	OutputTokens          int64     `json:"output_tokens"`
	RequestsPerSecond     float64   `json:"requests_per_second"`
	InputTokensPerSecond  *float64  `json:"input_tokens_per_second"`
	OutputTokensPerSecond *float64  `json:"output_tokens_per_second"`
	ErrorRate             *float64  `json:"error_rate"`
	FallbackRate          *float64  `json:"fallback_rate"`
	P50LatencyMS          *float64  `json:"p50_latency_ms"`
	P95LatencyMS          *float64  `json:"p95_latency_ms"`
	P50TTFTMS             *float64  `json:"p50_ttft_ms"`
	P95TTFTMS             *float64  `json:"p95_ttft_ms"`
	P95QueueMS            *float64  `json:"p95_queue_ms"`
	P95GenerationMS       *float64  `json:"p95_generation_ms"`
}

type MonitoringBreakdown struct {
	Binding      string    `json:"binding"`
	Deployment   string    `json:"deployment"`
	Revision     string    `json:"revision"`
	Provider     string    `json:"provider"`
	Runtime      string    `json:"runtime"`
	Requests     int       `json:"requests"`
	Errors       int       `json:"errors"`
	Fallbacks    int       `json:"fallbacks"`
	ErrorRate    *float64  `json:"error_rate"`
	P95LatencyMS *float64  `json:"p95_latency_ms"`
	P95TTFTMS    *float64  `json:"p95_ttft_ms"`
	LastSeenAt   time.Time `json:"last_seen_at"`
}

type MonitoringEvent struct {
	Kind        string          `json:"kind"`
	Type        string          `json:"type"`
	Summary     string          `json:"summary"`
	DetailsJSON string          `json:"-"`
	Details     json.RawMessage `json:"details"`
	OccurredAt  time.Time       `json:"occurred_at"`
}

type MonitoringEvidence struct {
	Source                   string                `json:"source"`
	SemanticConventionSchema string                `json:"semantic_convention_schema"`
	SampleCount              int                   `json:"sample_count"`
	LatestRequestAt          *time.Time            `json:"latest_request_at"`
	Fresh                    bool                  `json:"fresh"`
	ContentRecorded          bool                  `json:"content_recorded"`
	Available                []string              `json:"available"`
	Unavailable              []string              `json:"unavailable"`
	Measurements             []MeasurementEvidence `json:"measurements"`
}

// MeasurementEvidence is a content-free, normalized measurement exposed to
// operators. Missing, stale, and unsupported evidence never carries a value.
type MeasurementEvidence struct {
	Name          string     `json:"name"`
	Value         *float64   `json:"value"`
	Unit          string     `json:"unit"`
	Availability  string     `json:"availability"`
	EvidenceClass string     `json:"evidence_class"`
	Source        string     `json:"source"`
	ObservedAt    *time.Time `json:"observed_at"`
	FreshUntil    *time.Time `json:"fresh_until"`
	SampleCount   int        `json:"sample_count"`
	Reason        string     `json:"reason,omitempty"`
}

// OperationalMeasurement is a content-free observation imported from a
// qualified runtime or infrastructure collector. ValidUntil is mandatory so a
// disconnected collector can never leave apparently-live evidence behind.
type OperationalMeasurement struct {
	ID            string    `json:"id"`
	TenantID      string    `json:"-"`
	DeploymentID  string    `json:"deployment_id"`
	Deployment    string    `json:"deployment"`
	RevisionID    string    `json:"revision_id"`
	ReplicaID     string    `json:"replica_id,omitempty"`
	Name          string    `json:"name"`
	Value         float64   `json:"value"`
	Unit          string    `json:"unit"`
	EvidenceClass string    `json:"evidence_class"`
	Source        string    `json:"source"`
	SampleCount   int       `json:"sample_count"`
	ObservedAt    time.Time `json:"observed_at"`
	ValidUntil    time.Time `json:"valid_until"`
	CreatedAt     time.Time `json:"created_at"`
}

// CostEvidence is an immutable, revision-bound measured cost observation
// imported from a tenant-authorized collector. Amount is the normalized rate
// denominated by BillingUnit and retains its source window; InferCrane never
// assumes or converts currency. Provider-reported authority is carried by the
// provider pricing path instead of this tenant-controlled import boundary.
type CostEvidence struct {
	ID            string    `json:"id"`
	TenantID      string    `json:"-"`
	DeploymentID  string    `json:"deployment_id"`
	Deployment    string    `json:"deployment"`
	RevisionID    string    `json:"revision_id"`
	Source        string    `json:"source"`
	Scope         string    `json:"scope"`
	Resource      string    `json:"resource"`
	Currency      string    `json:"currency"`
	BillingUnit   string    `json:"billing_unit"`
	EvidenceClass string    `json:"evidence_class"`
	Amount        float64   `json:"amount"`
	WindowStart   time.Time `json:"window_start"`
	WindowEnd     time.Time `json:"window_end"`
	ObservedAt    time.Time `json:"observed_at"`
	ValidUntil    time.Time `json:"valid_until"`
	CreatedAt     time.Time `json:"created_at"`
}

type ColdStartStats struct {
	ClassifiedRequests    int      `json:"classified_requests"`
	ColdStarts            int      `json:"cold_starts"`
	WarmRequests          int      `json:"warm_requests"`
	ColdTTFTP50MS         *float64 `json:"cold_ttft_p50_ms"`
	ColdTTFTP95MS         *float64 `json:"cold_ttft_p95_ms"`
	WarmTTFTP50MS         *float64 `json:"warm_ttft_p50_ms"`
	WarmTTFTP95MS         *float64 `json:"warm_ttft_p95_ms"`
	TimeToReadyP50MS      *float64 `json:"time_to_ready_p50_ms"`
	TimeToReadyP95MS      *float64 `json:"time_to_ready_p95_ms"`
	AvailableBoundaries   []string `json:"available_boundaries"`
	UnavailableBoundaries []string `json:"unavailable_boundaries"`
	BottleneckCode        string   `json:"bottleneck_code,omitempty"`
	Evidence              string   `json:"evidence"`
}

// BenchmarkResult is the persisted, reproducible summary of one AIPerf run.
// Raw prompts and generated content are intentionally not part of this schema.
type BenchmarkResult struct {
	ID, TenantID, DeploymentID, DeploymentName, RevisionID string
	// AgentID is set for a setup an InferCrane agent measured in the
	// customer's cluster. RevisionID then holds the setup's own identity
	// (agentsetup-... or agentserver-...), DeploymentID is empty, and
	// DeploymentName holds the endpoint's name.
	AgentID                                                 string
	ModelArtifactID, ModelIdentity, Runtime, RuntimeVersion string
	RuntimeConfigJSON, Provider, Region, GPU, ComputeMode   string
	GPUCount                                                *int
	Tool, ToolVersion, WorkloadJSON, ReproductionCommand    string
	RequestCount, Succeeded, Failed                         int
	DurationSeconds                                         float64
	RequestThroughput, OutputTokenThroughput                *float64
	TTFTP50MS, TTFTP95MS, TPOTP50MS, TPOTP95MS              *float64
	LatencyP50MS, LatencyP95MS, Goodput, GPUUtilization     *float64
	CostMetadataJSON                                        string
	CreatedAt                                               time.Time
}

// ModelRecipe is an immutable, content-addressed serving configuration captured
// from a real revision and benchmark. Payload and provenance are bounded JSON;
// the digest covers both canonical objects.
type ModelRecipe struct {
	ID, TenantID, Name, Version, Digest string
	PayloadJSON, ProvenanceJSON         string
	CreatedAt                           time.Time
}

// LabEvaluation is an immutable comparison of persisted evidence. Results
// label every row measured, modeled, or heuristic. Current evaluation emits
// measured rows only and never synthesizes missing performance or cost.
type LabEvaluation struct {
	ID, TenantID, ModelIdentity, AlgorithmVersion string
	InputJSON, ResultsJSON, InputDigest           string
	CreatedAt                                     time.Time
}

type SLOPolicy struct {
	DeploymentID          string    `json:"deployment_id"`
	MaxTTFTP95MS          *float64  `json:"max_ttft_p95_ms,omitempty"`
	MaxLatencyP95MS       *float64  `json:"max_latency_p95_ms,omitempty"`
	MaxErrorRate          *float64  `json:"max_error_rate,omitempty"`
	MinOutputTokensSecond *float64  `json:"min_output_tokens_second,omitempty"`
	MaxHourlyCost         *float64  `json:"max_hourly_cost,omitempty"`
	CreatedAt             time.Time `json:"created_at"`
	UpdatedAt             time.Time `json:"updated_at"`
}

type InferenceRecommendation struct {
	ID, TenantID, DeploymentID, Status, AlgorithmVersion    string
	SelectedEvidenceID, Reason, MissingJSON, CandidatesJSON string
	InputSnapshotJSON, InputDigest                          string
	CreatedAt                                               time.Time
}

type CapacityEvidence struct {
	ID, TenantID, Provider, Runtime, ComputeMode, Region, GPU string
	GPUCount                                                  int
	State, Source, EvidenceJSON                               string
	ObservedAt, ExpiresAt, CreatedAt                          time.Time
}

// InferenceRecord contains request metadata and measurements only. Prompt and
// generated content are deliberately excluded.
type InferenceRecord struct {
	RequestID, TenantID, DeploymentID, RevisionID, TargetID string
	LogicalModelID, EnvironmentID, EndpointID               string
	ServingPlanID, BindingID                                string
	Provider, Runtime, ComputeMode, OperationName           string
	RequestModel, ResponseModel, ErrorType                  string
	SemanticConventionSchema                                string
	StartedAt                                               time.Time
	StatusCode                                              int
	LatencyMS                                               float64
	TTFTMS                                                  *float64
	InputTokens, OutputTokens                               *int
	// CachedInputTokens is the part of InputTokens the upstream reported as
	// served from its prompt cache; nil when it did not say.
	CachedInputTokens                                    *int
	ColdStart                                            *bool
	ProviderWorkersAtArrival                             *int
	ProviderCapacityObservedAt                           *time.Time
	Streaming                                            bool
	RetryCount                                           int
	QueueMS, GenerationMS                                *float64
	FallbackReason                                       string
	SessionIDHash, ParentSessionIDHash, SharedPrefixHash string
	ToolPauseMS                                          *float64
	// FallbackFromBindingID and FallbackFromRevisionID name the first route a
	// failed-over request left: the request counts as one request and one
	// error of that revision, besides being a request of the one that served it.
	FallbackFromBindingID, FallbackFromRevisionID string
}

type ReplayTrace struct {
	ID       string `json:"id"`
	TenantID string `json:"-"`
	// A trace is captured from one deployment's requests, or from one
	// endpoint's requests (BindingID narrows it to one binding), such as a
	// closed API adopted as an external binding. Exactly one scope is set.
	DeploymentID   string    `json:"deployment_id,omitempty"`
	DeploymentName string    `json:"deployment_name,omitempty"`
	EndpointID     string    `json:"endpoint_id,omitempty"`
	EndpointName   string    `json:"endpoint_name,omitempty"`
	BindingID      string    `json:"binding_id,omitempty"`
	RevisionID     string    `json:"revision_id,omitempty"`
	SchemaVersion  string    `json:"schema_version"`
	ShapeJSON      string    `json:"shape"`
	SummaryJSON    string    `json:"summary"`
	ShapeDigest    string    `json:"shape_digest"`
	RequestCount   int       `json:"request_count"`
	WindowStart    time.Time `json:"window_start"`
	WindowEnd      time.Time `json:"window_end"`
	CreatedAt      time.Time `json:"created_at"`
	// RequestLimitReached is true when the window held more requests than the
	// capture limit, so only the newest were kept and they span less than the
	// window. It is nil for a trace captured before this was recorded.
	RequestLimitReached *bool `json:"request_limit_reached"`
}

type ArtifactCacheObservation struct {
	ID, TenantID, ModelArtifactID, Provider, Region, Location string
	State, Source, EvidenceJSON                               string
	ObservedAt, ExpiresAt, CreatedAt                          time.Time
}

type ArtifactPrefetch struct {
	ID, TenantID, ModelArtifactID, Provider, Region, Location string
	Status, IdempotencyKey, ProviderOperationID, ErrorCode    string
	CreatedAt, UpdatedAt                                      time.Time
}

type CapacityOperation struct {
	ID, TenantID, Provider, Runtime, ComputeMode, Region, GPU string
	ModelIdentity, RuntimeVersion, RuntimeArgsDigest          string
	GPUCount                                                  int
	Operation, ResourceKey, Outcome, ErrorCode                string
	StageDurationsJSON                                        string
	StartedAt, CompletedAt, CreatedAt                         time.Time
	DurationSeconds                                           float64
}

type StartupStageSummary struct {
	Name              string   `json:"name"`
	SuccessfulSamples int      `json:"successful_samples"`
	P50Seconds        *float64 `json:"p50_seconds,omitempty"`
	P95Seconds        *float64 `json:"p95_seconds,omitempty"`
}

type CapacitySummary struct {
	Provider           string                `json:"provider"`
	Runtime            string                `json:"runtime"`
	RuntimeVersion     string                `json:"runtime_version,omitempty"`
	RuntimeArgsDigest  string                `json:"runtime_args_digest,omitempty"`
	ModelIdentity      string                `json:"model_identity,omitempty"`
	ComputeMode        string                `json:"compute_mode"`
	Region             string                `json:"region"`
	GPU                string                `json:"gpu"`
	GPUCount           int                   `json:"gpu_count"`
	Attempts           int                   `json:"attempts"`
	Succeeded          int                   `json:"succeeded"`
	Pending            int                   `json:"pending"`
	CapacityFailures   int                   `json:"capacity_failures"`
	RuntimeFailures    int                   `json:"runtime_failures"`
	ProviderFailures   int                   `json:"provider_failures"`
	SuccessRate        float64               `json:"success_rate"`
	DurationP50Seconds *float64              `json:"duration_p50_seconds,omitempty"`
	DurationP95Seconds *float64              `json:"duration_p95_seconds,omitempty"`
	StartupStages      []StartupStageSummary `json:"startup_stages,omitempty"`
	WindowStart        time.Time             `json:"window_start"`
	WindowEnd          time.Time             `json:"window_end"`
}

type FinOpsReport struct {
	ID, TenantID, DeploymentID, DeploymentName               string
	WindowStart, WindowEnd                                   time.Time
	Currency, Status, SummaryJSON, EvidenceJSON, InputDigest string
	KnownCost, EstimatedAvoidableCost                        *float64
	CreatedAt                                                time.Time
}

type AutopilotPlan struct {
	ID, TenantID, DeploymentID, DeploymentName, RecommendationID string
	Status, Objective, CandidateJSON, EvidenceJSON, InputDigest  string
	ApprovedBy                                                   string
	ApprovedAt                                                   *time.Time
	CreatedAt, UpdatedAt                                         time.Time
}

type ContextPassport struct {
	ID, TenantID, EndpointID, DeploymentID, DeploymentName, Status      string
	PreferredBindingID, PreferredTargetID, CacheHintsJSON, MetadataJSON string
	LastActivity, ExpiresAt, CreatedAt, UpdatedAt                       time.Time
}

type BurstGuardPolicy struct {
	ID, TenantID, DeploymentID, ExternalPolicyID                                             string
	Enabled                                                                                  bool
	QueueThreshold, BreachIntervals, RecoveryIntervals, CooldownSeconds, SignalMaxAgeSeconds int
	MaxIncrementalCostMicrousdHour                                                           int64
	CreatedAt, UpdatedAt                                                                     time.Time
}

type BurstGuardDecision struct {
	ID, TenantID, DeploymentID, PolicyID, Decision, Reason, EvidenceJSON string
	IncrementalCostMicrousdHour                                          int64
	CreatedAt                                                            time.Time
}

type AdoptedWorkload struct {
	ID, TenantID, EndpointID, BindingID, TargetID string
	OwnershipMode, Source, ImmutableIdentity      string
	CreatedAt, UpdatedAt                          time.Time
}

// HostedModelAPIRequest is what InferCrane records about one hosted Model API
// call: its billing reservation, found by the gateway's request ID. It holds
// no content and no supplier identity. Hosted calls have no request log row,
// so routing, status code, latency, and time to first token are not recorded.
type HostedModelAPIRequest struct {
	RequestID, Model, State          string
	InputTokens, OutputTokens        *int
	ChargedMicrousd                  *int64
	ReservedAt, UpdatedAt            time.Time
	TransmittedAt, ResponseStartedAt *time.Time
}

type RequestInspection struct {
	InferenceRecord
	LogicalModel, Environment, Endpoint, ServingPlan, Binding string `json:"-"`
	Deployment, Revision, Target                              string `json:"-"`
}

type DiagnosticFinding struct {
	ID             string    `json:"id"`
	TenantID       string    `json:"tenant_id"`
	EndpointID     string    `json:"endpoint_id"`
	Code           string    `json:"code"`
	Severity       string    `json:"severity"`
	Confidence     string    `json:"confidence"`
	Summary        string    `json:"summary"`
	EvidenceJSON   string    `json:"evidence_json"`
	EvidenceDigest string    `json:"evidence_digest"`
	ObservedAt     time.Time `json:"observed_at"`
	CreatedAt      time.Time `json:"created_at"`
}

type AlertPolicy struct {
	ID, TenantID, EndpointID, Name, WebhookURL, SecretReferenceID string
	MinimumSeverity                                               string
	Enabled                                                       bool
	MaxAttempts                                                   int
	CreatedAt, UpdatedAt                                          time.Time
}

type AlertDelivery struct {
	ID, TenantID, PolicyID, FindingID, Status, ErrorCode, BodyDigest string
	Attempts, ResponseStatus                                         int
	CreatedAt, UpdatedAt, DeliveredAt                                time.Time
}

type AdmissionPolicy struct {
	EndpointID, TenantID                          string
	MaxConcurrency, MaxQueueDepth, QueueTimeoutMS int
	RequestTimeoutMS                              int
	MaxRequestBytes, MaxOutputTokens, RetryBudget int
	AllowedPrioritiesJSON                         string
	Enabled                                       bool
	CreatedAt, UpdatedAt                          time.Time
}

type AsyncInferenceJob struct {
	ID, TenantID, EndpointID, RequestID, Protocol, Status string
	IdempotencyKey, EncryptionKeyReference                string
	PayloadDigest                                         string
	WebhookURL, WebhookSecretReferenceID                  string
	WebhookStatus, WebhookErrorCode                       string
	LeaseOwner, LeaseToken, ErrorCode, ErrorMessage       string
	PayloadCiphertext, PayloadNonce, ResultCiphertext     []byte
	ResultNonce                                           []byte
	Priority, Attempt, WebhookAttempts                    int
	ExecutionDeadline, ExpiresAt, CreatedAt, UpdatedAt    time.Time
	StartedAt, CompletedAt, LeaseExpiresAt                *time.Time
}

type ReleaseGuardPolicy struct {
	DeploymentID                   string   `json:"deployment_id"`
	Enabled                        bool     `json:"enabled"`
	MinimumRequests                int      `json:"minimum_requests"`
	MaxTTFTRegressionPercent       float64  `json:"max_ttft_regression_percent"`
	MaxLatencyRegressionPercent    float64  `json:"max_latency_regression_percent"`
	MaxErrorRateIncrease           float64  `json:"max_error_rate_increase"`
	MaxOutputThroughputDropPercent float64  `json:"max_output_throughput_drop_percent"`
	RequireCompatibilityEvidence   bool     `json:"require_compatibility_evidence"`
	RequireSyntheticEvidence       bool     `json:"require_synthetic_evidence"`
	MaxCostRegressionPercent       *float64 `json:"max_cost_regression_percent,omitempty"`
	AutoRollbackEnabled            bool     `json:"auto_rollback_enabled"`
	AutoRollbackWindowSeconds      int      `json:"auto_rollback_window_seconds"`
	ValidationMaxRequests          int      `json:"validation_max_requests"`
	ValidationMaxConcurrency       int      `json:"validation_max_concurrency"`
	RequireQualityEvidence         bool     `json:"require_quality_evidence"`
	MinimumQualityScore            *float64 `json:"minimum_quality_score,omitempty"`
	MaxQualityRegressionPercent    *float64 `json:"max_quality_regression_percent,omitempty"`
	QualityComparisonMode          string   `json:"quality_comparison_mode"`
	QualityBootstrapAlpha          float64  `json:"quality_bootstrap_alpha"`
	QualityBootstrapMinSamples     int      `json:"quality_bootstrap_min_samples"`
	QualityBootstrapSeed           int64    `json:"quality_bootstrap_seed"`
	// QualityWatchRegressionPercent opens a watch band below
	// MaxQualityRegressionPercent. An eval whose drop versus the reference
	// revision is above this value but within the maximum is WATCH: the
	// candidate stays promotable and Release Guard records a follow-up.
	QualityWatchRegressionPercent *float64 `json:"quality_watch_regression_percent,omitempty"`
}

type RevisionMetrics struct {
	EvidenceSource string   `json:"evidence_source,omitempty"`
	EvidenceID     string   `json:"evidence_id,omitempty"`
	Requests       int      `json:"requests"`
	ReadyReplicas  int      `json:"ready_replicas"`
	ErrorRate      float64  `json:"error_rate"`
	P95TTFTMS      *float64 `json:"p95_ttft_ms"`
	P95LatencyMS   *float64 `json:"p95_latency_ms"`
	// OutputTokensPerSecond is, for request telemetry, the median successful
	// request's output tokens per second of request time, so revisions that
	// serve different shares of traffic compare on speed, not demand.
	OutputTokensPerSecond *float64 `json:"output_tokens_per_second"`
	SourcedHourlyCost     *float64 `json:"sourced_hourly_cost,omitempty"`
	// SourcedHourlyCostOrigin is where that price came from (pricewithheld
	// origins), so a reader that may not see InferCrane's rate is served only
	// the tenant's own.
	SourcedHourlyCostOrigin string    `json:"sourced_hourly_cost_origin,omitempty"`
	Compatible              *bool     `json:"compatible,omitempty"`
	CompatibilityEvidence   string    `json:"compatibility_evidence,omitempty"`
	SyntheticValidation     bool      `json:"synthetic_validation"`
	QualityScore            *float64  `json:"quality_score,omitempty"`
	QualityPassed           *bool     `json:"quality_passed,omitempty"`
	QualityComparable       *bool     `json:"quality_comparable,omitempty"`
	QualityEvidenceID       string    `json:"quality_evidence_id,omitempty"`
	QualitySuite            string    `json:"quality_suite,omitempty"`
	QualitySampleCount      int       `json:"quality_sample_count,omitempty"`
	QualityPairingDigest    string    `json:"quality_pairing_digest,omitempty"`
	QualityScores           []float64 `json:"quality_scores,omitempty"`
}

// QualityEvalEvidence pairs the newest signed candidate evidence for one
// evaluation (suite and evaluator) with the reference revision's newest
// evidence from the same suite and evaluator versions. Reference is nil when
// no comparable reference evidence exists; that eval then stays unknown.
type QualityEvalEvidence struct {
	Suite            string
	SuiteVersion     string
	Evaluator        string
	EvaluatorVersion string
	Candidate        QualityEvalSide
	Reference        *QualityEvalSide
}

// QualityEvalSide is one revision's aggregate result for an eval. Scores is
// the optional paired distribution used by bootstrap comparison.
type QualityEvalSide struct {
	EvidenceID    string
	Score         float64
	Passed        bool
	SampleCount   int
	PairingDigest string
	Scores        []float64
}

// QualityEvidence is signed, revision-bound output from a semantic evaluator.
// It contains aggregate evidence only, never prompt or response bodies.
// Source is QualityEvidenceSourceCustomer for evidence a customer signed and
// attached, and QualityEvidenceSourceInferCrane for InferCrane's built-in
// answer check, which also records the revision it compared against.
type QualityEvidence struct {
	ID, TenantID, DeploymentID, RevisionID string
	// AgentID is set for evidence an InferCrane agent's answers produced;
	// RevisionID then holds the setup's identity and DeploymentID is empty.
	AgentID                                                    string
	Suite, SuiteVersion, Evaluator, EvaluatorVersion           string
	ArtifactDigest, PayloadDigest, Signature, PublicKey, KeyID string
	Algorithm                                                  string
	Source, ReferenceRevisionID                                string
	Score                                                      float64
	Passed                                                     bool
	SampleCount                                                int
	DistributionJSON                                           string
	EvaluatedAt, CreatedAt                                     time.Time
}

const (
	QualityEvidenceSourceCustomer   = "customer"
	QualityEvidenceSourceInferCrane = "infercrane"
)

// QualityEvalSet is a customer's prompt set for the built-in answer check,
// stored as the exact uploaded bytes and addressed by their SHA-256 digest.
type QualityEvalSet struct {
	ID, TenantID, Digest, Name, Version, Body, CreatedBy string
	PromptCount                                          int
	CreatedAt                                            time.Time
}

// MigrationBaseline is what a migration on an endpoint is measured against:
// a closed API behind an external binding (Target), or an open model the
// customer already serves behind a deployment binding (Deployment, and the
// active revision's Spec).
type MigrationBaseline struct {
	Endpoint   ResolvedEndpoint
	Binding    BackendBinding
	Target     Target
	Deployment Deployment
	Spec       DeploymentRevisionSpec
}

// Dataset is a registered evaluation or training set: its manifest
// (internal/dataset), never its text.
type Dataset struct {
	ID, TenantID, ContentDigest, Name, Kind string
	Records                                 int
	Manifest                                json.RawMessage
	ManifestDigest, CreatedBy               string
	ExpiresAt                               *time.Time
	CreatedAt                               time.Time
	// StoredByInferCrane is true when an eval set with the same digest was
	// uploaded, so its text is in InferCrane's database too.
	StoredByInferCrane bool
}

type EnvironmentPromotion struct {
	ID, TenantID, SourceEndpointID, SourcePlanID             string
	DestinationEndpointID, DestinationPlanID, IdempotencyKey string
	CreatedAt                                                time.Time
}

// AgentReleaseGuardEvaluation is Release Guard's decision on a setup an
// InferCrane agent measured, before any rollout: the setup's runs against
// the endpoint's own server's runs in the same windows. Setups are named by
// their agent identities (agentsetup-, agentserver-).
type AgentReleaseGuardEvaluation struct {
	ID, TenantID, AgentID, CampaignID, CandidateID string
	ActiveSetupID, CandidateSetupID, BenchmarkID   string
	Decision                                       string
	ReasonCodesJSON, MetricsJSON, PolicyJSON       string
	CreatedAt                                      time.Time
}

type ReleaseGuardEvaluation struct {
	ID                  string    `json:"id"`
	DeploymentID        string    `json:"deployment_id"`
	ActiveRevisionID    string    `json:"active_revision_id"`
	CandidateRevisionID string    `json:"candidate_revision_id"`
	Decision            string    `json:"decision"`
	ReasonCodesJSON     string    `json:"-"`
	MetricsJSON         string    `json:"-"`
	PolicyJSON          string    `json:"-"`
	CreatedAt           time.Time `json:"created_at"`
}

// InferencePassport is an immutable, signed statement assembled exclusively
// from persisted release evidence. The payload never contains credentials or
// prompt/output content.
type InferencePassport struct {
	ID, TenantID, DeploymentID, RevisionID string
	PayloadJSON, PayloadDigest             string
	Signature, PublicKey, Algorithm, KeyID string
	CreatedAt                              time.Time
}

type ReleaseGuardMonitor struct {
	ID, TenantID, DeploymentID, PromotedRevisionID, RollbackRevisionID string
	Status, EvaluationID, Reason, PolicyJSON                           string
	Deadline, CreatedAt, UpdatedAt                                     time.Time
}

// Rollout event types, as deployment_events records them.
const (
	RolloutEventPromoted       = "revision_promoted"
	RolloutEventRejected       = "revision_rejected"
	RolloutEventRolledBack     = "revision_rolled_back"
	RolloutEventAutoRolledBack = "revision_auto_rolled_back"
)

// CampaignActivity is the latest moment, inside a time window, at which one
// of an optimization run's setups entered a state.
type CampaignActivity struct {
	CampaignID string
	At         time.Time
}

// RolloutEvent is one recorded rollout decision on a deployment. RevisionID
// is the revision the decision is about: the one promoted, the one rejected,
// or the one a rollback took out of service. RestoredRevisionID is the
// revision a rollback put back; Reason is the recorded reason of a rejection
// or a rollback.
type RolloutEvent struct {
	ID, DeploymentID, DeploymentName, Type string
	RevisionID, RestoredRevisionID, Reason string
	CreatedAt                              time.Time
}

// RevisionRollout is everything recorded about one deployment revision's
// rollout: the revision row, the latest Release Guard evaluation that judged
// it as a candidate, the monitor that watched it after promotion, and the
// rollback that took it out of service. Each pointer is nil when no such row
// exists.
type RevisionRollout struct {
	DeploymentName string
	// DeploymentDeleted is true once the deployment was asked to be deleted;
	// its revision rows keep the state they had.
	DeploymentDeleted bool
	Revision          DeploymentRevision
	Evaluation        *ReleaseGuardEvaluation
	Monitor           *ReleaseGuardMonitor
	Undone            *RolloutEvent
	// PromoteErrorCode is the error code of the operation that rolled the
	// revision out, when Release Guard's watch rejected the revision and
	// that operation failed. A failed automatic rollback is recorded there.
	PromoteErrorCode string
}

type RouterGeneration struct {
	ID, DeploymentID, OwnerID, Strategy, WorkerSetHash, InternalEndpoint, Status string
	Generation                                                                   int
	CreatedAt                                                                    time.Time
}

// ErrMigrationBaselineNotRouted: a migration's canary was refused because
// its open-model baseline is not yet routed and ready on the endpoint. It is
// transient; the canary can be taken once the baseline serves.
var ErrMigrationBaselineNotRouted = errors.New("the migration's baseline is not routed and ready on the endpoint yet")

// ErrDatasetNoUpload: a registration was to be deleted with its uploaded
// copy, and the set has none. Nothing is deleted.
var ErrDatasetNoUpload = errors.New("the set has no copy uploaded to InferCrane")

// DatasetReferences counts what still names a set whose uploaded copy was
// deleted: runs awaiting approval, runs in progress (approved, running, or
// ranked with checks still to come), and Stay optimized policies. Each waits
// until the set is uploaded again.
type DatasetReferences struct {
	RunsAwaitingApproval  int `json:"runs_awaiting_approval"`
	RunsInProgress        int `json:"runs_in_progress"`
	StayOptimizedPolicies int `json:"stay_optimized_policies"`
}

// ErrMigrationVerdictSuperseded: a migration step cited a PASS verdict that a
// newer verdict for the same campaign, setup and revision (an UNKNOWN or a
// BLOCK from later evidence) replaced. The newest verdict decides, so the
// step is refused for good; a new Proof can pass again.
var ErrMigrationVerdictSuperseded = errors.New("a newer migration verdict for this setup's revision is not PASS")

// ErrMigrationPlanChanged: a migration step was prepared against a plan the
// endpoint no longer serves, either the one the caller said it saw
// (expected_plan_id) or the one the step read, because another step landed
// first. Nothing changed; the caller reads the endpoint and decides again.
var ErrMigrationPlanChanged = errors.New("the endpoint's serving plan changed")

// ErrMigrationAbandonWouldCommit: abandon was asked from primary while the
// baseline cannot serve, so it could only leave the new model alone, which is
// finish. Nothing changed.
var ErrMigrationAbandonWouldCommit = errors.New("the migration is on primary and its baseline cannot serve, so abandon would commit to the new model")

// A migration campaign's baseline kind, recorded when the campaign is
// created: a closed API behind an external binding, or an open model the
// endpoint already serves through a deployment binding.
const (
	MigrationBaselineClosedAPI  = "closed_api"
	MigrationBaselineDeployment = "deployment"
)

type Replica struct {
	ID, TenantID, DeploymentID, RevisionID, ExternalKey, LifecycleState string
	Provider, ProviderRequestID, ProviderResourceID                     string
	Endpoint, Health, ProviderDetails                                   string
	Ordinal                                                             int
	LastObservedAt                                                      *time.Time
	CreatedAt, UpdatedAt                                                time.Time
}

type Operation struct {
	ID                string     `json:"id"`
	TenantID          string     `json:"tenant_id,omitempty"`
	Kind              string     `json:"kind"`
	ResourceType      string     `json:"resource_type,omitempty"`
	ResourceName      string     `json:"resource_name,omitempty"`
	IdempotencyKey    string     `json:"idempotency_key,omitempty"`
	Status            string     `json:"status"`
	Message           string     `json:"message,omitempty"`
	CurrentStep       string     `json:"current_step,omitempty"`
	CurrentStepStatus string     `json:"current_step_status,omitempty"`
	RequestJSON       string     `json:"request_json,omitempty"`
	ResultJSON        string     `json:"result_json,omitempty"`
	ErrorCode         string     `json:"error_code,omitempty"`
	Progress          int        `json:"progress"`
	Attempt           int        `json:"attempt"`
	MaxAttempts       int        `json:"max_attempts"`
	Retryable         bool       `json:"retryable"`
	CancelRequested   bool       `json:"cancel_requested"`
	LeaseOwner        string     `json:"lease_owner,omitempty"`
	LeaseGeneration   int64      `json:"lease_generation,omitempty"`
	CreatedAt         time.Time  `json:"created_at,omitempty"`
	UpdatedAt         time.Time  `json:"updated_at,omitempty"`
	CompletedAt       *time.Time `json:"completed_at,omitempty"`
	LeaseExpiresAt    *time.Time `json:"lease_expires_at,omitempty"`
	NextAttemptAt     *time.Time `json:"next_attempt_at,omitempty"`
}

type OperationStep struct {
	OperationID, Name, Status, CheckpointJSON, ErrorCode string
	Attempt                                              int
	StartedAt, UpdatedAt                                 time.Time
	CompletedAt                                          *time.Time
}

type OperationEvent struct {
	OperationID, Level, Type, Message, Payload string
	Sequence                                   int64
	CreatedAt                                  time.Time
}

// OptimizationCampaign persists the proof lifecycle around a bounded set of
// candidates. ProposalJSON is immutable; measured results are stored on
// CandidateRun so modeled and actual evidence cannot overwrite one another.
type OptimizationCampaign struct {
	ID, TenantID, IdempotencyKey, InputDigest, ModelIdentity, Objective string
	Source, Intent, TargetDeployment, State, ProposalJSON               string
	ApprovedBy, FailureCode                                             string
	// TargetEndpoint and AgentID name the endpoint an evolve_endpoint run
	// improves when an InferCrane agent serves it; the agent measures every
	// setup in the customer's cluster. TargetDeployment is then empty.
	TargetEndpoint, AgentID string
	// OriginJSON is continualoptimizer.Origin for a run a Stay optimized
	// check proposed; empty for a run a person created.
	OriginJSON string
	// MigrationBaselineKind is MigrationBaselineClosedAPI or
	// MigrationBaselineDeployment for a migration campaign, recorded when it
	// was created; empty for any other campaign, and for a migration campaign
	// created before it was recorded (its baseline kind is then unknown).
	MigrationBaselineKind         string
	MaxCandidates                 int
	ApprovedMaxCostUSD            *float64
	ApprovalExpiresAt, ApprovedAt *time.Time
	CancelRequested               bool
	CreatedAt, UpdatedAt          time.Time
	Candidates                    []OptimizationCandidateRun `json:"candidates,omitempty"`
}

// OptimizationCampaignTransition records one change of a campaign's aggregate
// state. It survives candidate cleanup, which rewrites the aggregate state.
type OptimizationCampaignTransition struct {
	ID, TenantID, CampaignID, From, To string
	CreatedAt                          time.Time
}

// NotificationSubscription is a workspace destination for campaign events.
// The URL and signing secret are sealed; only URLHint is safe to return.
type NotificationSubscription struct {
	ID, TenantID, Name, Destination, URLHint string
	URLCiphertext, URLNonce                  []byte `json:"-"`
	SecretCiphertext, SecretNonce            []byte `json:"-"`
	KeyReference                             string `json:"-"`
	Events                                   []string
	Enabled                                  bool
	CreatedBy                                string
	CreatedAt, UpdatedAt                     time.Time
	LastDelivery                             *NotificationDelivery
}

// NotificationDelivery is one event sent, or waiting to be sent, to one
// subscription. Body holds the exact bytes that are signed on every attempt.
type NotificationDelivery struct {
	ID, TenantID, SubscriptionID, EventID, EventType, CampaignID string
	Body, BodyDigest, Status, ErrorCode                          string
	Attempts, MaxAttempts, ResponseStatus                        int
	OccurredAt, NextAttemptAt, CreatedAt, UpdatedAt              time.Time
	DeliveredAt                                                  *time.Time
}

type OptimizationCandidateRun struct {
	ID, TenantID, CampaignID, ProposalCandidateID, State, EvidenceState string
	DeploymentSpecJSON, PredictedEvidenceJSON, ActualEvidenceJSON       string
	DeploymentName, RevisionID, BenchmarkID, QualityEvidenceID          string
	LabEvaluationID, ReleaseGuardEvaluationID, FailureCode              string
	OptimizedArtifactID                                                 string
	Rank                                                                int
	CreatedAt, UpdatedAt                                                time.Time
	// StateEnteredAtJSON maps each state to the first time the candidate
	// entered it. MeasurementProgressJSON holds the live interleaved
	// measurement runs. CostQuoteJSON is the sourced hourly quote that
	// authorized the candidate's provider mutation. All three are display
	// evidence written by the campaign worker; no decision reads them.
	StateEnteredAtJSON, MeasurementProgressJSON, CostQuoteJSON string
	// MeasurementCheckpointJSON holds a measuring candidate's completed
	// paired turns and any interruption being recovered; the worker resumes
	// from it. MachineReplacementsJSON lists this setup's lost machines that
	// were replaced. Both are decision evidence written by the worker.
	MeasurementCheckpointJSON, MachineReplacementsJSON string
}

// ReplicaSpan is when one replica existed. DeletedAt is nil while the replica
// still exists, including while it is failing or being deleted.
type ReplicaSpan struct {
	ReplicaID string
	CreatedAt time.Time
	DeletedAt *time.Time
}

// ContinualOptimizationPolicyRecord and ContinualOptimizationDecisionRecord
// are durable envelopes. Their JSON payloads use the versioned contracts in
// internal/continualoptimizer so policy and decision history remain auditable
// as the algorithm evolves.
type ContinualOptimizationPolicyRecord struct {
	TenantID, DeploymentID, DeploymentName, PolicyJSON string
	Generation                                         int64
	CreatedAt, UpdatedAt                               time.Time
}

type ContinualOptimizationState struct {
	TenantID, DeploymentID, DeploymentName string
	BaselineJSON, BaselineDigest           string
	LatestDecisionID                       string
	LastExperimentAt                       *time.Time
	// NextCheckAt and LastCheckAt schedule Stay optimized checks; ObservedJSON
	// is continualoptimizer.Observed from the last check.
	NextCheckAt, LastCheckAt     *time.Time
	LastCheckError, ObservedJSON string
	Generation                   int64
	CreatedAt, UpdatedAt         time.Time
}

// StayOptimizedCheck is one endpoint check a control-plane instance holds the
// lease for.
type StayOptimizedCheck struct {
	TenantID, DeploymentID, DeploymentName string
	ObservedJSON, LeaseOwner               string
	LeaseExpiresAt                         time.Time
}

// EndpointCustomKernel is a custom kernel qualified for, or serving on, one
// deployment, pinned to the engine release it was qualified on.
type EndpointCustomKernel struct {
	ID, TenantID, DeploymentID              string
	Operator, Family, Engine, EngineVersion string
	ImageDigest, State, StateReason         string
	SourceCampaignID                        string
	CreatedAt, UpdatedAt                    time.Time
}

type ContinualOptimizationDecisionRecord struct {
	ID, TenantID, DeploymentID, DeploymentName  string
	InputDigest, WorkloadSource, WorkloadDigest string
	Action, DecisionJSON                        string
	PromotionEligible                           bool
	CreatedAt                                   time.Time
}

type Orphan struct {
	TargetID, Name, Provider, ProviderResourceID string
	CreatedAt                                    time.Time
}

type AuditEvent struct {
	ID, TenantID, Actor, Action, ResourceType, ResourceName string
	Outcome, RequestID, Payload                             string
	CreatedAt                                               time.Time
}

// AuditCursor is a position in a tenant's audit log, which pages newest
// first: a page holds the events older than the cursor. Events can share a
// timestamp, so the position is the last event read, (CreatedAt, ID); with an
// empty ID a page holds only events older than CreatedAt. The zero cursor
// starts at the newest event.
type AuditCursor struct {
	CreatedAt time.Time
	ID        string
}

type Principal struct {
	ID, TenantID, Name, Role, Kind string
	Scopes                         []string
	EndpointNames                  []string
	Disabled                       bool
	CreatedAt                      time.Time
	ExpiresAt                      *time.Time
}
type CredentialRecord struct {
	Hash      string
	Principal Principal
}

type ExternalIdentity struct {
	Provider               string `json:"provider"`
	ExternalUserID         string `json:"external_user_id"`
	ExternalOrganizationID string `json:"external_organization_id"`
}

type ConsoleIdentityProvisioning struct {
	ExternalIdentity
	DisplayName string   `json:"display_name"`
	Role        string   `json:"role"`
	Scopes      []string `json:"scopes,omitempty"`
	Access      bool     `json:"access"`
}

type ConsoleIdentity struct {
	UserID      string   `json:"user_id"`
	TenantID    string   `json:"tenant_id"`
	DisplayName string   `json:"display_name"`
	Role        string   `json:"role"`
	Scopes      []string `json:"scopes"`
	Access      bool     `json:"access"`
}

// SecretReference names where a workspace secret lives. For the sealed
// resolver the value is stored only as ciphertext, which is never serialized.
type SecretReference struct {
	ID        string    `json:"id"`
	TenantID  string    `json:"tenant_id"`
	Name      string    `json:"name"`
	Resolver  string    `json:"resolver"`
	Reference string    `json:"reference"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	// Sealed and KeyReference hold a sealed value. They never leave the
	// control plane.
	Sealed       SealedCredential `json:"-"`
	KeyReference string           `json:"-"`
}

type ExternalTargetPolicy struct {
	ID                     string    `json:"id"`
	TenantID               string    `json:"tenant_id"`
	DeploymentID           string    `json:"deployment_id"`
	TargetID               string    `json:"target_id"`
	Adapter                string    `json:"adapter"`
	SecretReferenceID      string    `json:"secret_reference_id"`
	Enabled                bool      `json:"enabled"`
	PrivacyAcknowledged    bool      `json:"privacy_acknowledged"`
	RequestLimit           int64     `json:"request_limit"`
	RequestsReserved       int64     `json:"requests_reserved"`
	CostLimitMicrousd      int64     `json:"cost_limit_microusd"`
	MaxRequestCostMicrousd int64     `json:"max_request_cost_microusd"`
	CostReservedMicrousd   int64     `json:"cost_reserved_microusd"`
	OverflowMode           string    `json:"overflow_mode"`
	QueueThreshold         *float64  `json:"queue_threshold,omitempty"`
	BreachIntervals        int       `json:"breach_intervals"`
	RecoveryIntervals      int       `json:"recovery_intervals"`
	CooldownSeconds        int       `json:"cooldown_seconds"`
	SignalMaxAgeSeconds    int       `json:"signal_max_age_seconds"`
	CreatedAt              time.Time `json:"created_at"`
	UpdatedAt              time.Time `json:"updated_at"`
}

// ManagedExternalBindingConfig is the immutable, secret-free policy attached
// to a stable endpoint binding backed by an authenticated external model API.
// Secret values remain behind SecretReferenceID and are resolved only by the
// control plane. Hard budgets are durably reserved before the gateway can send
// a request.
type ManagedExternalBindingConfig struct {
	Adapter                        string `json:"adapter"`
	SecretReferenceID              string `json:"secret_reference_id"`
	Enabled                        bool   `json:"enabled"`
	PrivacyAcknowledged            bool   `json:"privacy_acknowledged"`
	RequestLimit                   int64  `json:"request_limit"`
	CostLimitMicrousd              int64  `json:"cost_limit_microusd"`
	MaxRequestCostMicrousd         int64  `json:"max_request_cost_microusd"`
	BillingMode                    string `json:"billing_mode,omitempty"`
	InputMicrousdPerMTok           int64  `json:"input_microusd_per_mtok,omitempty"`
	OutputMicrousdPerMTok          int64  `json:"output_microusd_per_mtok,omitempty"`
	CostBasisInputMicrousdPerMTok  int64  `json:"cost_basis_input_microusd_per_mtok,omitempty"`
	CostBasisOutputMicrousdPerMTok int64  `json:"cost_basis_output_microusd_per_mtok,omitempty"`
	MinimumGrossMarginBPS          int    `json:"minimum_gross_margin_bps,omitempty"`
	CostBasisProvenance            string `json:"cost_basis_provenance,omitempty"`
	RateCardValidUntil             string `json:"rate_card_valid_until,omitempty"`
}

type ManagedExternalBindingPolicy struct {
	ID, TenantID, BindingID, TargetID           string
	Adapter, SecretReferenceID                  string
	Enabled, PrivacyAcknowledged                bool
	RequestLimit, RequestsReserved              int64
	CostLimitMicrousd, MaxRequestCostMicrousd   int64
	CostReservedMicrousd                        int64
	BillingMode                                 string
	InputMicrousdPerMTok, OutputMicrousdPerMTok int64
	CreatedAt, UpdatedAt                        time.Time
}

type ExternalBudgetLease struct {
	PolicyID               string `json:"policy_id"`
	Requests               int64  `json:"requests"`
	ReservedCostMicrousd   int64  `json:"reserved_cost_microusd"`
	MaxRequestCostMicrousd int64  `json:"max_request_cost_microusd"`
}

// ManagedWallet is the prepaid customer balance used by InferCrane-operated
// services. BYOC and adopted endpoints never consume this wallet.
type ManagedWallet struct {
	TenantID          string    `json:"tenant_id"`
	Currency          string    `json:"currency"`
	BalanceMicrousd   int64     `json:"balance_microusd"`
	ReservedMicrousd  int64     `json:"reserved_microusd"`
	DebtMicrousd      int64     `json:"debt_microusd"`
	AvailableMicrousd int64     `json:"available_microusd"`
	UpdatedAt         time.Time `json:"updated_at"`
}

// ManagedSpendReservation is the durable authorization boundary for a
// billable, asynchronous InferCrane operation. The hold is not a charge. It is
// released or settled only after the corresponding provider lifecycle reaches
// a durable terminal state.
type ManagedSpendReservation struct {
	ID                      string     `json:"id"`
	TenantID                string     `json:"tenant_id"`
	ResourceType            string     `json:"resource_type"`
	ResourceName            string     `json:"resource_name"`
	Provider                string     `json:"provider"`
	State                   string     `json:"state"`
	Currency                string     `json:"currency"`
	SupplierHourlyMicrousd  int64      `json:"supplier_hourly_microusd"`
	RetailHourlyMicrousd    int64      `json:"retail_hourly_microusd"`
	ReservedMicrousd        int64      `json:"reserved_microusd"`
	ActualMicrousd          int64      `json:"actual_microusd"`
	GrossMarginBPS          int        `json:"gross_margin_bps"`
	RuntimeLimitSeconds     int        `json:"runtime_limit_seconds"`
	CleanupAllowanceSeconds int        `json:"cleanup_allowance_seconds"`
	PricingJSON             string     `json:"-"`
	Resolution              string     `json:"resolution"`
	ExpiresAt               time.Time  `json:"expires_at"`
	ActivatedAt             *time.Time `json:"activated_at,omitempty"`
	CreatedAt               time.Time  `json:"created_at"`
	UpdatedAt               time.Time  `json:"updated_at"`
}

type ManagedUsageAuthorization struct {
	ReservationID    string `json:"reservation_id,omitempty"`
	Required         bool   `json:"required"`
	ReservedMicrousd int64  `json:"reserved_microusd,omitempty"`
}

type ManagedUsageSettlement struct {
	StatusCode   int  `json:"status_code"`
	InputTokens  *int `json:"input_tokens,omitempty"`
	OutputTokens *int `json:"output_tokens,omitempty"`
}

type ManagedUsageReservation struct {
	ID               string    `json:"id"`
	TenantID         string    `json:"tenant_id"`
	BindingID        string    `json:"binding_id"`
	Supplier         string    `json:"supplier"`
	Model            string    `json:"model"`
	ReservedMicrousd int64     `json:"reserved_microusd"`
	ActualMicrousd   int64     `json:"actual_microusd"`
	InputTokens      *int      `json:"input_tokens,omitempty"`
	OutputTokens     *int      `json:"output_tokens,omitempty"`
	State            string    `json:"state"`
	Resolution       string    `json:"resolution"`
	CreatedAt        time.Time `json:"created_at"`
	UpdatedAt        time.Time `json:"updated_at"`
}

type ManagedWalletLedgerEntry struct {
	ID                 string    `json:"id"`
	TenantID           string    `json:"tenant_id"`
	ReservationID      string    `json:"reservation_id,omitempty"`
	SpendReservationID string    `json:"spend_reservation_id,omitempty"`
	Kind               string    `json:"kind"`
	Currency           string    `json:"currency"`
	Description        string    `json:"description"`
	AmountMicrousd     int64     `json:"amount_microusd"`
	CreatedAt          time.Time `json:"created_at"`
}

// ManagedCheckoutSession is a short-lived redirect to a hosted payment page.
// Creating a session never changes the wallet; only a verified payment event
// may create spending authority.
type ManagedCheckoutSession struct {
	FundingIntentID string    `json:"funding_intent_id"`
	Provider        string    `json:"provider"`
	ProviderID      string    `json:"provider_id"`
	URL             string    `json:"url"`
	AmountMicrousd  int64     `json:"amount_microusd"`
	Currency        string    `json:"currency"`
	ExpiresAt       time.Time `json:"expires_at"`
}

// ManagedFundingIntent is the durable, tenant-scoped authority for creating a
// single hosted Checkout session. The idempotency key is stored only inside
// the control plane; callers receive the non-secret intent ID instead.
type ManagedFundingIntent struct {
	ID                string    `json:"id"`
	TenantID          string    `json:"tenant_id"`
	Provider          string    `json:"provider"`
	IdempotencyKey    string    `json:"-"`
	AmountMicrousd    int64     `json:"amount_microusd"`
	Currency          string    `json:"currency"`
	Status            string    `json:"status"`
	CheckoutSessionID string    `json:"checkout_session_id,omitempty"`
	CheckoutURL       string    `json:"checkout_url,omitempty"`
	CheckoutExpiresAt time.Time `json:"checkout_expires_at,omitempty"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
}

// ManagedPaymentEvent is the normalized result of a provider-signed webhook.
// Apply remains false for unsupported or unpaid events so they can be recorded
// without granting balance.
type ManagedPaymentEvent struct {
	Provider         string `json:"provider"`
	EventID          string `json:"event_id"`
	EventType        string `json:"event_type"`
	PayloadDigest    string `json:"payload_digest"`
	TenantID         string `json:"tenant_id,omitempty"`
	FundingIntentID  string `json:"funding_intent_id,omitempty"`
	SessionID        string `json:"session_id,omitempty"`
	PaymentIntentID  string `json:"payment_intent_id,omitempty"`
	AmountMicrousd   int64  `json:"amount_microusd,omitempty"`
	RefundedMicrousd int64  `json:"refunded_microusd,omitempty"`
	Currency         string `json:"currency,omitempty"`
	Operation        string `json:"operation,omitempty"`
	Apply            bool   `json:"apply"`
	IgnoreReason     string `json:"ignore_reason,omitempty"`
	MetadataJSON     string `json:"metadata,omitempty"`
}

type ManagedPaymentResult struct {
	Provider      string                    `json:"provider"`
	EventID       string                    `json:"event_id"`
	Status        string                    `json:"status"`
	CreditApplied bool                      `json:"credit_applied"`
	RefundApplied bool                      `json:"refund_applied"`
	Wallet        *ManagedWallet            `json:"wallet,omitempty"`
	LedgerEntry   *ManagedWalletLedgerEntry `json:"ledger_entry,omitempty"`
}

var RoutingStrategies = map[string]string{
	"round-robin":     "round_robin",
	"consistent-hash": "consistent_hash",
	"power-of-two":    "power_of_two",
	"cache-aware":     "cache_aware",
}

// BindingQualityEvidence is signed quality evidence for the closed API behind
// an endpoint's external binding: the baseline a migration candidate is
// compared with. PayloadJSON is the signed payload; it holds scores and
// digests only, never prompts or answers.
type BindingQualityEvidence struct {
	ID, TenantID, EndpointID, BindingID, Source      string
	Suite, SuiteVersion, Evaluator, EvaluatorVersion string
	Score                                            float64
	SampleCount                                      int
	PairingDigest                                    string
	PayloadJSON, PayloadDigest, Signature, PublicKey string
	Algorithm, KeyID                                 string
	EvaluatedAt, CreatedAt                           time.Time
}

// MigrationQualityVerdict is a stored, signed verdict that a candidate
// revision answers a graded suite within MarginPercent of the closed API
// behind BindingID. Verdict is PASS, WATCH, BLOCK, or UNKNOWN.
type MigrationQualityVerdict struct {
	ID, TenantID, CampaignID, CandidateRunID         string
	EndpointID, BindingID, DeploymentID, RevisionID  string
	Verdict, Code                                    string
	MarginPercent                                    float64
	PayloadJSON, PayloadDigest, Signature, PublicKey string
	Algorithm, KeyID                                 string
	EvaluatedAt, CreatedAt                           time.Time
}
