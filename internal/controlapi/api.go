// Package controlapi exposes stable, authenticated control-plane HTTP contracts.
package controlapi

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/infercrane/infercrane/internal/acceleratorlab"
	"github.com/infercrane/infercrane/internal/admission"
	"github.com/infercrane/infercrane/internal/artifactcache"
	"github.com/infercrane/infercrane/internal/asyncinference"
	"github.com/infercrane/infercrane/internal/authz"
	"github.com/infercrane/infercrane/internal/benchmark"
	"github.com/infercrane/infercrane/internal/burstguard"
	"github.com/infercrane/infercrane/internal/clilogin"
	"github.com/infercrane/infercrane/internal/computeconnection"
	"github.com/infercrane/infercrane/internal/contextpassport"
	"github.com/infercrane/infercrane/internal/continualoptimizer"
	"github.com/infercrane/infercrane/internal/curatedrecipe"
	"github.com/infercrane/infercrane/internal/decision"
	"github.com/infercrane/infercrane/internal/doctor"
	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/external"
	"github.com/infercrane/infercrane/internal/finops"
	"github.com/infercrane/infercrane/internal/gpuprofile"
	"github.com/infercrane/infercrane/internal/huggingfacesearch"
	"github.com/infercrane/infercrane/internal/integration"
	"github.com/infercrane/infercrane/internal/intentplan"
	"github.com/infercrane/infercrane/internal/kernelplanner"
	"github.com/infercrane/infercrane/internal/lab"
	"github.com/infercrane/infercrane/internal/managedbilling"
	"github.com/infercrane/infercrane/internal/modelapicatalog"
	"github.com/infercrane/infercrane/internal/modelapiproduct"
	"github.com/infercrane/infercrane/internal/modelcheck"
	"github.com/infercrane/infercrane/internal/optimizationcampaign"
	"github.com/infercrane/infercrane/internal/optimizationreadiness"
	"github.com/infercrane/infercrane/internal/optimizationreport"
	"github.com/infercrane/infercrane/internal/optimizedartifact"
	"github.com/infercrane/infercrane/internal/optimizer"
	"github.com/infercrane/infercrane/internal/passport"
	"github.com/infercrane/infercrane/internal/performanceprofile"
	"github.com/infercrane/infercrane/internal/pricewithheld"
	"github.com/infercrane/infercrane/internal/pricing"
	"github.com/infercrane/infercrane/internal/proofreport"
	"github.com/infercrane/infercrane/internal/provideridentity"
	"github.com/infercrane/infercrane/internal/provision"
	"github.com/infercrane/infercrane/internal/qualitycheck"
	"github.com/infercrane/infercrane/internal/qualityevidence"
	"github.com/infercrane/infercrane/internal/recipe"
	"github.com/infercrane/infercrane/internal/releaseguard"
	"github.com/infercrane/infercrane/internal/resultprior"
	"github.com/infercrane/infercrane/internal/resultstore"
	"github.com/infercrane/infercrane/internal/sandboxprovider"
	"github.com/infercrane/infercrane/internal/secrets"
	"github.com/infercrane/infercrane/internal/store"
	"github.com/infercrane/infercrane/internal/support"
	"github.com/infercrane/infercrane/internal/trainingartifact"
	"github.com/infercrane/infercrane/internal/upstreamcredential"
	"github.com/infercrane/infercrane/internal/workercredential"
	"github.com/infercrane/infercrane/internal/workflows"
	"github.com/infercrane/infercrane/internal/workloadprofile"
)

type Store interface {
	Operation(context.Context, string) (domain.Operation, error)
	ActiveOperationForResource(context.Context, string, string, string) (domain.Operation, error)
	RequestOperationCancel(context.Context, string) error
	EnqueueOperation(context.Context, domain.Operation) (domain.Operation, bool, error)
	SubmitCloudDeployment(context.Context, domain.Deployment, domain.Operation) (domain.Deployment, domain.Operation, bool, error)
	SubmitDeploymentDeleteCancelling(context.Context, string, string, string, domain.Operation, []string) (store.DeploymentDeletion, error)
	ResolveForTenant(context.Context, string, string) (domain.ResolvedDeployment, error)
	EventsForTenant(context.Context, string, string) ([]domain.Event, error)
	RequestStats(context.Context, string, time.Duration) (domain.RequestStats, error)
	ColdStartStats(context.Context, string, time.Duration) (domain.ColdStartStats, error)
	ReplicasForDeployment(context.Context, string, string) ([]domain.Replica, error)
	Revisions(context.Context, string, string) ([]domain.DeploymentRevision, error)
	OperationEvents(context.Context, string, int) ([]domain.OperationEvent, error)
	ScalingDecisionsForTenant(context.Context, string, string, int) ([]domain.ScalingDecision, error)
	ModelArtifactForRevision(context.Context, string, string) (domain.ModelArtifact, error)
	ReleaseGuardEvaluations(context.Context, string, string, int) ([]domain.ReleaseGuardEvaluation, error)
	ReleaseGuardPolicy(context.Context, string, string) (domain.ReleaseGuardPolicy, error)
	SetReleaseGuardPolicy(context.Context, string, string, domain.ReleaseGuardPolicy) (domain.ReleaseGuardPolicy, error)
	AddTargetForTenant(context.Context, string, domain.Target) (domain.Target, error)
	TargetsForTenant(context.Context, string) ([]domain.Target, error)
	TargetForTenantByName(context.Context, string, string) (domain.Target, error)
	DeploymentsForTenant(context.Context, string) ([]domain.Deployment, error)
	OrphanedTargetsForTenant(context.Context, string) ([]domain.Orphan, error)
	Audit(context.Context, domain.AuditEvent) error
	AuditEventsForTenant(context.Context, string, domain.AuditCursor, int) ([]domain.AuditEvent, error)
	SetTenantQuota(context.Context, string, int, int, int) error
	CreatePrincipalScoped(context.Context, string, string, authz.Role, []authz.Action) (domain.Principal, string, error)
	RotatePrincipalForTenant(context.Context, string, string) (string, error)
	RevokePrincipalForTenant(context.Context, string, string) error
	CreateTenant(context.Context, string, string) error
	CreateSecretReference(context.Context, string, string, string, string) (domain.SecretReference, error)
	CreateSealedSecretReference(context.Context, string, string, domain.SealedCredential, string) (domain.SecretReference, error)
	SecretReferencesForTenant(context.Context, string) ([]domain.SecretReference, error)
	DeleteSecretReferenceForTenant(context.Context, string, string) error
	SetExternalTargetPolicyForTenant(context.Context, domain.ExternalTargetPolicy) (domain.ExternalTargetPolicy, error)
	ExternalTargetPolicyForDeployment(context.Context, string, string) (domain.ExternalTargetPolicy, error)
	SetRouteForTenant(context.Context, string, string, string) error
	RecordBenchmark(context.Context, domain.BenchmarkResult) (domain.BenchmarkResult, error)
	BenchmarksForDeployment(context.Context, string, string, int) ([]domain.BenchmarkResult, error)
}

type decisionStore interface {
	SetSLOPolicy(context.Context, string, string, domain.SLOPolicy) (domain.SLOPolicy, error)
	SLOPolicy(context.Context, string, string) (domain.SLOPolicy, error)
	DeleteSLOPolicy(context.Context, string, string) error
	RecordInferenceRecommendation(context.Context, domain.InferenceRecommendation) (domain.InferenceRecommendation, error)
	InferenceRecommendations(context.Context, string, string, int) ([]domain.InferenceRecommendation, error)
	LatestCapacityEvidence(context.Context, string, string, string, string, string, string, int) (domain.CapacityEvidence, error)
}
type passportStore interface {
	InferencePassportPayload(context.Context, string, string, string) (passport.Payload, error)
	RecordInferencePassport(context.Context, domain.InferencePassport) (domain.InferencePassport, error)
	InferencePassports(context.Context, string, string, int) ([]domain.InferencePassport, error)
}
type endpointStore interface {
	CreateEnvironment(context.Context, string, domain.Environment) (domain.Environment, error)
	EnvironmentsForTenant(context.Context, string) ([]domain.Environment, error)
	EnvironmentForTenant(context.Context, string, string) (domain.Environment, error)
	CreateLogicalModel(context.Context, string, domain.LogicalModel) (domain.LogicalModel, error)
	LogicalModelsForTenant(context.Context, string) ([]domain.LogicalModel, error)
	LogicalModelForTenant(context.Context, string, string) (domain.LogicalModel, error)
	CreateEndpoint(context.Context, string, domain.Endpoint) (domain.Endpoint, error)
	EndpointsForTenant(context.Context, string) ([]domain.Endpoint, error)
	ResolveEndpointForTenant(context.Context, string, string) (domain.ResolvedEndpoint, error)
	CreateBackendBinding(context.Context, string, domain.BackendBinding) (domain.BackendBinding, error)
	CreateServingPlan(context.Context, string, domain.ServingPlan) (domain.ServingPlan, error)
	SetEndpointPlan(context.Context, string, string, string, string) error
	DeleteEndpointForTenant(context.Context, string, string) error
	EndpointReleaseGuardPolicy(context.Context, string, string) (domain.EndpointReleaseGuardPolicy, error)
	SetEndpointReleaseGuardPolicy(context.Context, string, string, domain.EndpointReleaseGuardPolicy) (domain.EndpointReleaseGuardPolicy, error)
	EvaluateEndpointReleaseGuard(context.Context, string, string, time.Duration) (domain.EndpointReleaseGuardEvaluation, error)
	EndpointReleaseGuardEvaluations(context.Context, string, string, int) ([]domain.EndpointReleaseGuardEvaluation, error)
	EndpointReleaseGuardAccepted(context.Context, string, string, string) (bool, error)
}
type adoptionStore interface {
	AdoptEndpoint(context.Context, string, string, string, string, string, string, string, string) (domain.ResolvedEndpoint, domain.AdoptedWorkload, error)
	AdoptEndpointWithCredential(context.Context, string, string, string, string, string, string, string, string, *domain.SealedCredential) (domain.ResolvedEndpoint, domain.AdoptedWorkload, error)
	PromoteAdoptionOwnership(context.Context, string, string, string) (domain.AdoptedWorkload, error)
}
type targetHealthStore interface {
	SetTargetHealth(context.Context, string, string) error
}
type diagnosticStore interface {
	RequestInspectionForTenant(context.Context, string, string) (domain.RequestInspection, error)
	DiagnoseEndpoint(context.Context, string, string, time.Duration) ([]domain.DiagnosticFinding, error)
}
type monitoringStore interface {
	EndpointMonitoring(context.Context, string, string, time.Duration, time.Duration) (domain.EndpointMonitoringSnapshot, error)
}
type hostedModelAPIUsageStore interface {
	HostedModelAPIUsage(context.Context, string, string, time.Duration, time.Duration) (domain.HostedModelAPIUsageSnapshot, error)
}
type operationalMeasurementStore interface {
	RecordOperationalMeasurements(context.Context, string, string, []domain.OperationalMeasurement) ([]domain.OperationalMeasurement, error)
}
type trafficObservationStore interface {
	RecordRequest(context.Context, domain.InferenceRecord) error
}
type benchmarkOperationalEvidenceStore interface {
	BenchmarkOperationalMeasurement(context.Context, string, string, string, string, time.Time, time.Time) (domain.MeasurementEvidence, error)
}
type costEvidenceStore interface {
	RecordCostEvidence(context.Context, string, string, []domain.CostEvidence) ([]domain.CostEvidence, error)
	CostEvidenceForDeployment(context.Context, string, string, time.Time, time.Time, int) ([]domain.CostEvidence, error)
}
type providerConnectionStore interface {
	CreateProviderConnection(context.Context, string, domain.ProviderConnection) (domain.ProviderConnection, error)
	ProviderConnectionForTenant(context.Context, string, string) (domain.ProviderConnection, error)
	ProviderConnectionsForTenant(context.Context, string) ([]domain.ProviderConnection, error)
	DeleteProviderConnectionForTenant(context.Context, string, string) error
}
type managedBillingStore interface {
	ManagedWallet(context.Context, string) (domain.ManagedWallet, error)
	ManagedWalletLedger(context.Context, string, int) ([]domain.ManagedWalletLedgerEntry, error)
	ManagedUsageReservations(context.Context, string, string, int) ([]domain.ManagedUsageReservation, error)
	CreditManagedWallet(context.Context, string, string, string, int64) (domain.ManagedWallet, error)
	SettleManagedUsage(context.Context, string, string, domain.ManagedUsageSettlement) (domain.ManagedUsageReservation, error)
	ReleaseManagedUsage(context.Context, string, string, string) error
	ProcessManagedPaymentEvent(context.Context, domain.ManagedPaymentEvent) (domain.ManagedPaymentResult, error)
	PrepareManagedFundingIntent(context.Context, string, domain.ManagedFundingIntent, time.Duration) (domain.ManagedFundingIntent, string, error)
	CompleteManagedFundingIntent(context.Context, string, string, string, domain.ManagedCheckoutSession) (domain.ManagedFundingIntent, error)
	ReleaseManagedFundingIntentLease(context.Context, string, string, string) error
}
type managedCloudDeploymentStore interface {
	SubmitManagedCloudDeployment(context.Context, domain.Deployment, domain.Operation, domain.ManagedSpendReservation) (domain.Deployment, domain.Operation, domain.ManagedSpendReservation, bool, error)
}
type intelligenceStore interface {
	CaptureReplayTrace(context.Context, string, string, time.Duration, int) (domain.ReplayTrace, error)
	ReplayTrace(context.Context, string, string) (domain.ReplayTrace, error)
	ReplayTraces(context.Context, string, string, int) ([]domain.ReplayTrace, error)
	RecordArtifactCacheObservation(context.Context, string, domain.ArtifactCacheObservation) (domain.ArtifactCacheObservation, error)
	RequestArtifactPrefetch(context.Context, string, domain.ArtifactPrefetch) (domain.ArtifactPrefetch, bool, error)
	CapacityIntelligence(context.Context, string, time.Duration) ([]domain.CapacitySummary, error)
}
type artifactPrefetchExecutionStore interface {
	ModelArtifactForTenantByID(context.Context, string, string) (domain.ModelArtifact, error)
	UpdateArtifactPrefetch(context.Context, string, string, string, string, string) (domain.ArtifactPrefetch, error)
}
type optimizationStore interface {
	RecordFinOpsReport(context.Context, domain.FinOpsReport) (domain.FinOpsReport, error)
	FinOpsReports(context.Context, string, string, int) ([]domain.FinOpsReport, error)
	CreateAutopilotPlan(context.Context, domain.AutopilotPlan) (domain.AutopilotPlan, bool, error)
	AutopilotPlan(context.Context, string, string, string, string) (domain.AutopilotPlan, error)
	ApproveAutopilotPlan(context.Context, string, string, string) (domain.AutopilotPlan, error)
}
type optimizationCampaignStore interface {
	CreateOptimizationCampaign(context.Context, domain.OptimizationCampaign, []domain.OptimizationCandidateRun) (domain.OptimizationCampaign, bool, error)
	OptimizationCampaign(context.Context, string, string) (domain.OptimizationCampaign, error)
	OptimizationCampaigns(context.Context, string, int) ([]domain.OptimizationCampaign, error)
	ApproveOptimizationCampaign(context.Context, string, string, string, float64, time.Time) (domain.OptimizationCampaign, error)
	CancelOptimizationCampaign(context.Context, string, string) (domain.OptimizationCampaign, error)
}
type continualOptimizationStore interface {
	SetContinualOptimizationPolicy(context.Context, string, string, continualoptimizer.Policy) (domain.ContinualOptimizationPolicyRecord, error)
	ContinualOptimizationPolicy(context.Context, string, string) (domain.ContinualOptimizationPolicyRecord, error)
	ContinualOptimizationState(context.Context, string, string) (domain.ContinualOptimizationState, error)
	RecordContinualOptimizationDecision(context.Context, string, string, continualoptimizer.Workload, continualoptimizer.Decision) (domain.ContinualOptimizationDecisionRecord, bool, error)
	ContinualOptimizationDecisions(context.Context, string, string, int) ([]domain.ContinualOptimizationDecisionRecord, error)
}
type optimizedArtifactStore interface {
	CreateOptimizedArtifact(context.Context, string, string, optimizedartifact.Plan) (domain.OptimizedArtifact, bool, error)
	OptimizedArtifact(context.Context, string, string) (domain.OptimizedArtifact, bool, error)
	OptimizedArtifacts(context.Context, string, int) ([]domain.OptimizedArtifact, error)
	BeginOptimizedArtifactBuild(context.Context, string, string) (domain.OptimizedArtifact, error)
	AttestOptimizedArtifact(context.Context, string, string, string, optimizedartifact.Attestation) (domain.OptimizedArtifact, error)
	QualifyOptimizedArtifact(context.Context, string, string, string, string) (domain.OptimizedArtifact, error)
}
type contextBurstStore interface {
	CreateContextPassport(context.Context, string, string, domain.ContextPassport) (domain.ContextPassport, error)
	ContextPassport(context.Context, string, string) (domain.ContextPassport, error)
	SetBurstGuardPolicy(context.Context, string, string, domain.BurstGuardPolicy) (domain.BurstGuardPolicy, error)
	RecordBurstGuardDecision(context.Context, domain.BurstGuardDecision) (domain.BurstGuardDecision, error)
}
type alertStore interface {
	CreateAlertPolicy(context.Context, string, string, domain.AlertPolicy) (domain.AlertPolicy, error)
	AlertPoliciesForEndpoint(context.Context, string, string) ([]domain.AlertPolicy, error)
}
type admissionStore interface {
	AdmissionPolicy(context.Context, string, string) (domain.AdmissionPolicy, error)
	SetAdmissionPolicy(context.Context, string, string, domain.AdmissionPolicy) (domain.AdmissionPolicy, error)
}
type asyncInferenceService interface {
	Submit(context.Context, asyncinference.SubmitRequest) (domain.AsyncInferenceJob, bool, error)
	Result(context.Context, string, string) (domain.AsyncInferenceJob, []byte, error)
	Cancel(context.Context, string, string) error
}
type controlPlaneMembershipStore interface {
	ControlPlaneInstances(context.Context, time.Duration) ([]domain.ControlPlaneInstance, error)
}
type recipeLabStore interface {
	CreateModelRecipe(context.Context, string, domain.ModelRecipe) (domain.ModelRecipe, error)
	ModelRecipe(context.Context, string, string, string) (domain.ModelRecipe, error)
	ModelRecipes(context.Context, string, string, int) ([]domain.ModelRecipe, error)
	BenchmarksForModel(context.Context, string, string, int) ([]domain.BenchmarkResult, error)
	RecordLabEvaluation(context.Context, string, domain.LabEvaluation) (domain.LabEvaluation, error)
}
type qualityEvidenceStore interface {
	RecordQualityEvidence(context.Context, string, string, domain.QualityEvidence) (domain.QualityEvidence, bool, error)
	QualityEvidenceForDeployment(context.Context, string, string, int) ([]domain.QualityEvidence, error)
	QualityVerdicts(context.Context, string, string) (string, *releaseguard.QualityReport, error)
}
type consoleIdentityStore interface {
	ProvisionConsoleIdentity(context.Context, string, domain.ConsoleIdentityProvisioning) (domain.ConsoleIdentity, error)
}
type consoleIdentityListStore interface {
	ConsoleIdentitiesForTenant(context.Context, string) ([]domain.ConsoleIdentity, error)
}
type operationListStore interface {
	OperationsForTenant(context.Context, string, time.Time, int) ([]domain.Operation, error)
}
type operationStepStore interface {
	OperationSteps(context.Context, string, int) ([]domain.OperationStep, error)
}
type principalListStore interface {
	PrincipalsForTenant(context.Context, string) ([]domain.Principal, error)
}
type artifactCacheStateStore interface {
	ArtifactCacheState(context.Context, string, string) ([]domain.ArtifactCacheObservation, []domain.ArtifactPrefetch, error)
}
type environmentPromotionStore interface {
	StageEnvironmentPromotion(context.Context, string, string, string, string) (domain.EnvironmentPromotion, bool, error)
}
type externalWorkloadStore interface {
	CreateSandboxReference(context.Context, string, domain.SandboxReference, time.Duration) (domain.SandboxReference, string, error)
	SandboxReferences(context.Context, string) ([]domain.SandboxReference, error)
	RevokeSandboxReference(context.Context, string, string) error
	RotateSandboxCredential(context.Context, string, string) (string, error)
	AttachTrainingArtifactHandoff(context.Context, string, string, domain.TrainingArtifactHandoff, domain.ModelArtifact) (domain.TrainingArtifactHandoff, domain.ModelArtifact, error)
	TrainingArtifactHandoffs(context.Context, string, string) ([]domain.TrainingArtifactHandoff, error)
}

// modelAPIProductStore is deliberately separate from Store. The durable
// customer product boundary is optional while older installations migrate,
// and adding it here avoids forcing every control API test double to implement
// catalog persistence.
type modelAPIProductStore interface {
	PublicModelAPIProducts(context.Context, time.Time) ([]modelapiproduct.PublicProjection, error)
	PublicModelAPIProduct(context.Context, string, time.Time) (modelapiproduct.PublicProjection, error)
	ModelAPIProductAccess(context.Context, string, string, time.Time) (store.ModelAPIProductAccess, error)
}

// modelAPIActivationStore is the private mutation boundary behind customer
// self-service activation. Public product projections intentionally omit the
// operator and serving-plan identities required to construct an entitlement.
type modelAPIActivationStore interface {
	ModelAPIOperatorPublication(context.Context, string, string) (modelapiproduct.OperatorPublication, error)
	ModelAPIProductEntitlement(context.Context, string, string) (modelapiproduct.ProductEntitlement, error)
	SaveModelAPIProductEntitlement(context.Context, string, modelapiproduct.ProductEntitlement) (modelapiproduct.ProductEntitlement, error)
}

type API struct {
	Store         Store
	APIKey        string
	Authenticator interface {
		AuthenticatePrincipal(context.Context, string) (domain.Principal, error)
	}
	BenchmarkRunner interface {
		Run(context.Context, benchmark.Config) (benchmark.Result, error)
	}
	Diagnostics              func(context.Context, bool, bool, bool, bool, bool, string) doctor.Report
	Backends                 map[string]BackendMetadata
	Integrations             integration.Snapshot
	GatewayURL, AIPerfBinary string
	PassportPrivateKey       ed25519.PrivateKey
	EndpointRefresh          func(context.Context) error
	CredentialRefresh        func(context.Context) error
	// SuspensionRefresh reloads the in-memory suspended-workspace snapshot
	// after an operator suspends or lifts a workspace.
	SuspensionRefresh func(context.Context) error
	DiscoveryClient   *http.Client
	// HuggingFaceSearch answers live searches of the public Hugging Face
	// models API. Nil disables the search route with a typed 503.
	HuggingFaceSearch *huggingfacesearch.Searcher
	// ModelCheck reads Hugging Face model metadata for models outside the
	// reviewed catalog. Nil means the operator left Hugging Face metadata
	// access off; planning then says so instead of checking.
	ModelCheck *modelcheck.Resolver
	// Secrets resolves tenant-owned credential references only at the final
	// network boundary. Resolved values must never enter API responses.
	Secrets        secrets.Resolver
	AlertDeliverer interface {
		Deliver(context.Context, domain.AlertPolicy, domain.DiagnosticFinding) (domain.AlertDelivery, error)
	}
	AsyncInference        asyncInferenceService
	ArtifactCacheAdapters map[string]artifactcache.Adapter
	ContextPassports      interface{ Put(contextpassport.Hint) }
	ProductVersion        string
	GatewayInstanceID     string
	OptimizationCosts     optimizationcampaign.CostAuthority
	// Inference serves a chat completion for an authenticated principal on
	// the gateway's own path; nil disables POST /playground/chat/completions.
	Inference PlaygroundInference
	// CandidatePrompts sends bounded single prompts to a decided campaign
	// candidate; nil disables the candidate chat route.
	CandidatePrompts      *CandidatePrompts
	AcceleratorLabEnabled bool
	AcceleratorLabCatalog acceleratorlab.CapabilityCatalog
	AdmissionState        interface {
		State(string) (admission.State, bool)
	}
	BillingCheckout interface {
		CreateCheckoutSession(context.Context, string, string, int64) (domain.ManagedCheckoutSession, error)
		ParseWebhook([]byte, string) (domain.ManagedPaymentEvent, error)
	}
	ModelAPICatalog  modelapicatalog.Catalog
	ModelAPIProducts modelAPIProductStore
	SandboxProvider  sandboxprovider.Provider
	SandboxBilling   managedbilling.SandboxPolicy
	// SandboxProjectID is a server-only backend reference persisted for
	// reconciliation. It is never included in customer responses.
	SandboxProjectID string
	SandboxPreviews  *SandboxPreviewBroker
	// SandboxDefaultTemplate and SandboxModelConnectors are server-side
	// allowlists. Connector revisions bind a customer endpoint to a Brezel
	// credential broker without sending credential bytes to the guest.
	SandboxDefaultTemplate string
	SandboxModelConnectors map[string]string
	// ModelAPIOperatorTenantID is the platform-owned workspace allowed to
	// publish shared supplier routes. Ordinary tenant administrators never
	// inherit this authority merely by holding an admin role.
	ModelAPIOperatorTenantID string
	ComputeProviders         []ComputeProvider
	GPUPrices                []GPUPriceObservation
	GPUPriceCatalog          interface {
		Snapshot() map[pricing.Request]pricing.Estimate
	}
	LaunchProbers map[string]provision.LaunchProber
	// CredentialLaunchProbers build read-only provider probes from a
	// tenant-owned credential resolved only for the duration of the request.
	// The credential is never persisted in capacity evidence.
	CredentialLaunchProbers map[string]func(string) provision.LaunchProber
	// DefaultProviderAdapters contains only credential-gated, dynamically
	// registered provider adapters. It lets the simple API omit an advanced
	// adapter field without widening the static provider qualification matrix.
	DefaultProviderAdapters map[string]string
	// ManagedDeployments is the server-owned commercial policy for prepaid
	// InferCrane Cloud. Browser input can select the mode, never the margin or
	// provider account.
	ManagedDeployments managedbilling.DeploymentPolicy
	// OperatorComputeTenants grants named workspaces, or every workspace with
	// "*", use of the operator's own BYOC providers without a tenant compute
	// connection. Empty keeps that process-wide inventory bootstrap-only, which
	// is what a hosted multi-customer control plane needs.
	OperatorComputeTenants []string
	// ResultReports caches the outcome and cost the metrics route reads from
	// optimization run reports. Nil leaves those series absent.
	ResultReports *ResultReports
	// SealedSecrets seals a workspace's own secret values with the tenant
	// credential key. Without that key, sealed secrets are unavailable.
	SealedSecrets      secrets.Sealed
	ComputeConnections interface {
		Create(context.Context, string, computeconnection.CreateRequest) (domain.ComputeConnection, error)
		Get(context.Context, string, string) (domain.ComputeConnection, error)
		Resolve(context.Context, string, string, string) (domain.ComputeConnection, string, error)
		List(context.Context, string) ([]domain.ComputeConnection, error)
		Delete(context.Context, string, string) error
	}
	// AWSConnections connects a workspace's AWS account by IAM role. Nil, or
	// without AWSConnectionPrincipalARN and AWSConnectionTemplateURL, leaves
	// AWS setup reported as unavailable.
	AWSConnections            AWSConnectionService
	AWSConnectionPrincipalARN string
	AWSConnectionTemplateURL  string
	// Notifications manages workspace destinations for optimization run
	// events. Nil when sealed destination storage is not configured.
	Notifications notificationService
	// ConsoleURL is the dashboard origin advertised to `infercrane login` and
	// returned with an approved CLI sign-in. Empty means not advertised.
	ConsoleURL string
	// CLISessionUsage records when keys issued by `infercrane login` were
	// last used on this API. Nil disables the record.
	CLISessionUsage *CLISessionUsage
	// Now overrides the clock in tests: CLI sign-in expiry, dataset
	// registration, and the moment a change report is read.
	Now func() time.Time
	// Agents manages InferCrane agents and serves the outbound-only agent
	// protocol. Nil disables both.
	Agents agentService
	// UpstreamCredentials seals a write-only bearer credential for a server
	// adopted with discovery. Nil when no tenant credential key is configured.
	UpstreamCredentials interface {
		Seal(string, string, string) (domain.SealedCredential, error)
	}
}

// ComputeProvider is the customer-facing execution readiness for one cloud.
// It is intentionally separate from adapter registration and price discovery:
// registered code and a catalog price do not prove that this control plane can
// create a billable resource.
type ComputeProvider struct {
	ID           string   `json:"id"`
	Label        string   `json:"label"`
	Mode         string   `json:"mode"`
	State        string   `json:"state"`
	Reason       string   `json:"reason,omitempty"`
	BillingModes []string `json:"billing_modes"`
	// WorkspaceOwned is computed per caller. It is true only when the calling
	// workspace may deploy and optimize on this provider with provider-account
	// billing and no tenant compute connection.
	WorkspaceOwned bool `json:"workspace_owned"`
}

// GPUPriceObservation is sourced price evidence, not an availability claim.
type GPUPriceObservation struct {
	Provider             string     `json:"provider"`
	Region               string     `json:"region"`
	GPU                  string     `json:"gpu"`
	GPUCount             int        `json:"gpu_count"`
	Replicas             int        `json:"replicas"`
	Currency             string     `json:"currency"`
	HourlyUSD            float64    `json:"hourly_usd"`
	CostScope            string     `json:"cost_scope"`
	PriceAuthority       string     `json:"price_authority"`
	Source               string     `json:"source"`
	ObservedAt           time.Time  `json:"observed_at"`
	ValidUntil           time.Time  `json:"valid_until"`
	PriceGuaranteedUntil *time.Time `json:"price_guaranteed_until,omitempty"`
}

type BackendMetadata struct {
	APIKey     string
	APIKeyEnv  string
	Serverless bool
	// WorkerMaster derives the credential of a worker that was started with
	// its own tenant-and-deployment-scoped one. APIKey is then sent only to
	// workers on operator compute that share the operator's credential.
	WorkerMaster string
}

// workerCredential returns what a direct request to one of this backend's
// workers presents, or "" when nothing may be sent to it.
func (b BackendMetadata) workerCredential(deployment domain.Deployment, replica domain.Replica) string {
	return workercredential.Source{Master: b.WorkerMaster, Shared: b.APIKey}.Credential(deployment.TenantID, deployment.ID, deployment.ComputeConnectionID, replica.ProviderDetails)
}

type identityKey struct{}

func (a API) decisions() (decisionStore, bool) {
	store, ok := a.Store.(decisionStore)
	return store, ok
}

func (a API) passportsStore() (passportStore, bool) {
	store, ok := a.Store.(passportStore)
	return store, ok
}

func (a API) endpointResources() (endpointStore, bool) {
	store, ok := a.Store.(endpointStore)
	return store, ok
}

func (a API) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/public/catalog/gpu-prices", a.gpuPrices)
	mux.HandleFunc("GET /api/v1/operations/{id}", a.auth(authz.Read, a.operation))
	mux.HandleFunc("GET /api/v1/operations", a.auth(authz.Read, a.operations))
	mux.HandleFunc("GET /api/v1/doctor", a.auth(authz.Read, a.diagnostics))
	mux.HandleFunc("GET /api/v1/whoami", a.auth(authz.Read, a.whoami))
	mux.HandleFunc("POST /api/v1/cli/logins", a.startCLILogin)
	mux.HandleFunc("POST /api/v1/cli/logins/token", a.exchangeCLILogin)
	mux.HandleFunc("GET /api/v1/cli/logins/{code}", a.auth(authz.Read, a.cliLogin))
	mux.HandleFunc("POST /api/v1/cli/logins/{code}/approve", a.auth(authz.Read, a.approveCLILogin))
	mux.HandleFunc("POST /api/v1/cli/logins/{code}/deny", a.auth(authz.Read, a.denyCLILogin))
	mux.HandleFunc("GET /api/v1/cli/sessions", a.auth(authz.Read, a.cliSessions))
	mux.HandleFunc("DELETE /api/v1/cli/sessions/current", a.auth(authz.Read, a.revokeCurrentCLISession))
	mux.HandleFunc("DELETE /api/v1/cli/sessions/{id}", a.auth(authz.Read, a.revokeCLISession))
	mux.HandleFunc("GET /api/v1/console/session", a.auth(authz.Read, a.consoleSession))
	mux.HandleFunc("PUT /api/v1/console/access", a.auth(authz.ManageTenant, a.configureConsoleAccess))
	mux.HandleFunc("GET /api/v1/console/access", a.auth(authz.ManageTenant, a.consoleAccess))
	mux.HandleFunc("GET /api/v1/integrations", a.auth(authz.Read, a.integrations))
	mux.HandleFunc("GET /api/v1/catalog/models", a.auth(authz.Read, a.catalogModels))
	mux.HandleFunc("GET /api/v1/catalog/models/{name}", a.auth(authz.Read, a.catalogModel))
	mux.HandleFunc("GET /api/v1/catalog/hugging-face/models", a.auth(authz.Read, a.huggingFaceCatalogModels))
	mux.HandleFunc("GET /api/v1/catalog/hugging-face/search", a.auth(authz.Read, a.huggingFaceSearch))
	mux.HandleFunc("GET /api/v1/catalog/hugging-face/check", a.auth(authz.Read, a.checkHuggingFaceModel))
	mux.HandleFunc("GET /api/v1/catalog/hugging-face/adapter-check", a.auth(authz.Read, a.checkHuggingFaceAdapter))
	mux.HandleFunc("GET /api/v1/model-imports", a.auth(authz.Read, a.modelImports))
	mux.HandleFunc("POST /api/v1/model-imports", a.auth(authz.Deploy, a.createModelImport))
	mux.HandleFunc("POST /api/v1/planning/intents", a.auth(authz.Read, a.planIntent))
	mux.HandleFunc("GET /api/v1/model-api-catalog", a.auth(authz.Read, a.modelAPIModels))
	mux.HandleFunc("GET /api/v1/model-api-catalog/{id}", a.auth(authz.Read, a.modelAPIModel))
	mux.HandleFunc("POST /api/v1/model-api-catalog/{id}/activate", a.auth(authz.Deploy, a.activateModelAPIProduct))
	mux.HandleFunc("GET /api/v1/model-api-usage", a.auth(authz.Read, a.hostedModelAPIUsage))
	mux.HandleFunc("POST /api/v1/admin/model-api/products", a.auth(authz.ManageModelAPI, a.publishModelAPIProduct))
	mux.HandleFunc("POST /api/v1/admin/model-api/rates", a.auth(authz.ManageModelAPI, a.publishModelAPIRetailRate))
	mux.HandleFunc("POST /api/v1/admin/model-api/offers", a.auth(authz.ManageModelAPI, a.publishModelAPISupplierOffer))
	mux.HandleFunc("POST /api/v1/admin/model-api/qualifications", a.auth(authz.ManageModelAPI, a.publishModelAPISupplyQualification))
	mux.HandleFunc("POST /api/v1/admin/model-api/target-bindings", a.auth(authz.ManageModelAPI, a.publishModelAPITargetBinding))
	mux.HandleFunc("POST /api/v1/admin/model-api/plans", a.auth(authz.ManageModelAPI, a.compileModelAPISupplyPlan))
	mux.HandleFunc("POST /api/v1/admin/model-api/publications", a.auth(authz.ManageModelAPI, a.publishModelAPIOperatorRoute))
	mux.HandleFunc("POST /api/v1/admin/model-api/entitlements", a.auth(authz.ManageModelAPI, a.publishModelAPIEntitlement))
	mux.HandleFunc("GET /api/v1/admin/model-api/usage-reservations", a.auth(authz.ManageModelAPI, a.listModelAPIUsageHolds))
	mux.HandleFunc("POST /api/v1/admin/model-api/usage-reservations/{id}/resolution", a.auth(authz.ManageModelAPI, a.resolveModelAPIUsageHold))
	mux.HandleFunc("POST /api/v1/admin/model-api/usage-reservations/{id}/evidence", a.auth(authz.ManageModelAPI, a.recordModelAPIUsageReconciliationEvidence))
	mux.HandleFunc("POST /api/v1/admin/marketplace/receipts", a.auth(authz.ManageModelAPI, a.recordMarketplaceReceipt))
	mux.HandleFunc("POST /api/v1/admin/marketplace/billing/requests", a.auth(authz.ManageModelAPI, a.marketplaceBillingRequests))
	mux.HandleFunc("GET /api/v1/compute/providers", a.auth(authz.Read, a.computeProviders))
	mux.HandleFunc("GET /api/v1/compute/connections", a.auth(authz.Read, a.computeConnections))
	mux.HandleFunc("POST /api/v1/compute/connections", a.auth(authz.ManageSecrets, a.createComputeConnection))
	mux.HandleFunc("GET /api/v1/compute/connections/aws-setup", a.auth(authz.ManageSecrets, a.awsConnectionSetup))
	mux.HandleFunc("POST /api/v1/compute/connections/{id}/verify", a.auth(authz.ManageSecrets, a.verifyComputeConnection))
	mux.HandleFunc("DELETE /api/v1/compute/connections/{id}", a.auth(authz.ManageSecrets, a.deleteComputeConnection))
	mux.HandleFunc("GET /api/v1/catalog/gpu-prices", a.auth(authz.Read, a.gpuPrices))
	mux.HandleFunc("GET /api/v1/catalog/accelerators", a.auth(authz.Read, a.accelerators))
	mux.HandleFunc("POST /api/v1/capacity/probes", a.auth(authz.Read, a.probeCapacity))
	mux.HandleFunc("POST /api/v1/managed-deployment-quotes", a.auth(authz.Read, a.managedDeploymentQuote))
	mux.HandleFunc("GET /api/v1/system/instances", a.auth(authz.Read, a.controlPlaneInstances))
	mux.HandleFunc("POST /api/v1/deployments/{name}/recipes", a.auth(authz.Deploy, a.captureRecipe))
	mux.HandleFunc("GET /api/v1/recipes", a.auth(authz.Read, a.recipes))
	mux.HandleFunc("GET /api/v1/recipes/{name}/{version}", a.auth(authz.Read, a.getRecipe))
	mux.HandleFunc("POST /api/v1/lab/evaluations", a.auth(authz.Deploy, a.evaluateLab))
	mux.HandleFunc("POST /api/v1/deployments/{name}/replays", a.auth(authz.Deploy, a.captureReplay))
	mux.HandleFunc("GET /api/v1/deployments/{name}/replays", a.auth(authz.Read, a.replays))
	mux.HandleFunc("GET /api/v1/replays/{id}", a.auth(authz.Read, a.getReplay))
	mux.HandleFunc("GET /api/v1/capacity/intelligence", a.auth(authz.Read, a.capacityIntelligence))
	mux.HandleFunc("POST /api/v1/artifacts/{id}/cache-observations", a.auth(authz.Deploy, a.recordCacheObservation))
	mux.HandleFunc("POST /api/v1/artifacts/{id}/prefetches", a.auth(authz.Deploy, a.requestPrefetch))
	mux.HandleFunc("GET /api/v1/artifacts/{id}/cache", a.auth(authz.Read, a.artifactCacheState))
	mux.HandleFunc("GET /api/v1/sandboxes/capabilities", a.auth(authz.Read, a.sandboxCapabilities))
	mux.HandleFunc("GET /api/v1/sandboxes", a.auth(authz.Read, a.sandboxes))
	mux.HandleFunc("POST /api/v1/sandboxes", a.auth(authz.Deploy, a.createSandbox))
	mux.HandleFunc("GET /api/v1/sandboxes/{id}", a.auth(authz.Read, a.sandbox))
	mux.HandleFunc("POST /api/v1/sandboxes/{id}/commands", a.auth(authz.Deploy, a.runSandboxCommand))
	mux.HandleFunc("PUT /api/v1/sandboxes/{id}/files", a.auth(authz.Deploy, a.writeSandboxFile))
	mux.HandleFunc("GET /api/v1/sandboxes/{id}/files", a.auth(authz.Read, a.readSandboxFile))
	mux.HandleFunc("POST /api/v1/sandboxes/{id}/ports/{port}/leases", a.auth(authz.Deploy, a.createSandboxPortLease))
	mux.HandleFunc("GET /api/v1/sandboxes/{id}/events", a.auth(authz.Read, a.sandboxEvents))
	mux.HandleFunc("GET /api/v1/sandboxes/{id}/receipt", a.auth(authz.Read, a.sandboxReceipt))
	mux.HandleFunc("GET /api/v1/sandboxes/usage", a.auth(authz.Read, a.sandboxUsage))
	mux.HandleFunc("GET /api/v1/sandbox-previews/{sandbox}/{token}/{path...}", a.auth(authz.Read, a.proxySandboxPreview))
	mux.HandleFunc("HEAD /api/v1/sandbox-previews/{sandbox}/{token}/{path...}", a.auth(authz.Read, a.proxySandboxPreview))
	mux.HandleFunc("POST /api/v1/sandboxes/{id}/pause", a.auth(authz.Deploy, a.pauseSandbox))
	mux.HandleFunc("POST /api/v1/sandboxes/{id}/resume", a.auth(authz.Deploy, a.resumeSandbox))
	mux.HandleFunc("DELETE /api/v1/sandboxes/{id}", a.auth(authz.Delete, a.deleteSandbox))
	mux.HandleFunc("POST /api/v1/sandboxes/references", a.auth(authz.ManageTenant, a.createSandboxReference))
	mux.HandleFunc("GET /api/v1/sandboxes/references", a.auth(authz.Read, a.sandboxReferences))
	mux.HandleFunc("POST /api/v1/sandboxes/references/{id}/credential/rotate", a.auth(authz.ManageTenant, a.rotateSandboxCredential))
	mux.HandleFunc("DELETE /api/v1/sandboxes/references/{id}", a.auth(authz.ManageTenant, a.revokeSandboxReference))
	mux.HandleFunc("POST /api/v1/deployments/{name}/training-artifacts", a.auth(authz.Deploy, a.attachTrainingArtifact))
	mux.HandleFunc("GET /api/v1/deployments/{name}/training-artifacts", a.auth(authz.Read, a.trainingArtifacts))
	mux.HandleFunc("POST /api/v1/deployments/{name}/finops/reports", a.auth(authz.Deploy, a.createFinOpsReport))
	mux.HandleFunc("GET /api/v1/deployments/{name}/finops/reports", a.auth(authz.Read, a.finOpsReports))
	mux.HandleFunc("POST /api/v1/deployments/{name}/autopilot/plans", a.auth(authz.Deploy, a.createAutopilotPlan))
	mux.HandleFunc("GET /api/v1/autopilot/plans/{id}", a.auth(authz.Read, a.getAutopilotPlan))
	mux.HandleFunc("POST /api/v1/autopilot/plans/{id}/approve", a.auth(authz.Deploy, a.approveAutopilotPlan))
	mux.HandleFunc("GET /api/v1/workload-profiles", a.auth(authz.Read, a.workloadProfiles))
	mux.HandleFunc("GET /api/v1/workload-profiles/{name}", a.auth(authz.Read, a.workloadProfile))
	mux.HandleFunc("POST /api/v1/optimization/proposals", a.auth(authz.Read, a.proposeOptimization))
	mux.HandleFunc("POST /api/v1/optimization/kernel-opportunities", a.auth(authz.Read, a.kernelOpportunities))
	mux.HandleFunc("GET /api/v1/optimization/accelerator-lab/capabilities", a.auth(authz.Read, a.acceleratorLabCapabilities))
	mux.HandleFunc("POST /api/v1/optimization/accelerator-lab/runs", a.auth(authz.Deploy, a.runAcceleratorLab))
	mux.HandleFunc("GET /api/v1/optimization/accelerator-lab/runs", a.auth(authz.Read, a.acceleratorLabRuns))
	mux.HandleFunc("GET /api/v1/optimization/campaigns", a.auth(authz.Read, a.optimizationCampaigns))
	mux.HandleFunc("POST /api/v1/optimization/campaigns", a.auth(authz.Deploy, a.createOptimizationCampaign))
	mux.HandleFunc("GET /api/v1/optimization/campaigns/{id}", a.auth(authz.Read, a.optimizationCampaign))
	mux.HandleFunc("GET /api/v1/optimization/campaigns/{id}/report", a.auth(authz.Read, a.optimizationCampaignReport))
	mux.HandleFunc("GET /api/v1/optimization/band-study", a.auth(authz.Read, a.optimizationBandStudy))
	mux.HandleFunc("GET /api/v1/optimization/proof-report", a.auth(authz.Read, a.optimizationProofReport))
	mux.HandleFunc("GET /api/v1/changes", a.auth(authz.Read, a.changes))
	mux.HandleFunc("GET /api/v1/optimization/results", a.auth(authz.Read, a.listResultRecords))
	mux.HandleFunc("POST /api/v1/optimization/results", a.auth(authz.Deploy, a.importResultRecords))
	mux.HandleFunc("POST /api/v1/optimization/results/rank", a.auth(authz.Read, a.rankResultSetups))
	mux.HandleFunc("GET /api/v1/optimization/results/{id}", a.auth(authz.Read, a.resultRecord))
	mux.HandleFunc("POST /api/v1/optimization/campaigns/{id}/approve", a.auth(authz.Deploy, a.approveOptimizationCampaign))
	mux.HandleFunc("POST /api/v1/optimization/campaigns/{id}/activate", a.auth(authz.Deploy, a.activateOptimizationCampaign))
	mux.HandleFunc("POST /api/v1/optimization/campaigns/{id}/cancel", a.auth(authz.Deploy, a.cancelOptimizationCampaign))
	mux.HandleFunc("POST /api/v1/optimization/campaigns/{id}/candidates/{candidate_id}/chat/completions", a.auth(authz.Read, a.optimizationCandidateChat))
	mux.HandleFunc("POST /api/v1/playground/chat/completions", a.auth(authz.Read, a.playgroundChat))
	mux.HandleFunc("GET /api/v1/notifications/subscriptions", a.auth(authz.Read, a.notificationSubscriptions))
	mux.HandleFunc("POST /api/v1/notifications/subscriptions", a.auth(authz.ManageSecrets, a.createNotificationSubscription))
	mux.HandleFunc("PATCH /api/v1/notifications/subscriptions/{id}", a.auth(authz.ManageSecrets, a.updateNotificationSubscription))
	mux.HandleFunc("DELETE /api/v1/notifications/subscriptions/{id}", a.auth(authz.ManageSecrets, a.deleteNotificationSubscription))
	mux.HandleFunc("POST /api/v1/notifications/subscriptions/{id}/test", a.auth(authz.ManageSecrets, a.testNotificationSubscription))
	mux.HandleFunc("GET /api/v1/deployments/{name}/continual-optimization/policy", a.auth(authz.Read, a.continualOptimizationPolicy))
	mux.HandleFunc("PUT /api/v1/deployments/{name}/continual-optimization/policy", a.auth(authz.Deploy, a.setContinualOptimizationPolicy))
	mux.HandleFunc("POST /api/v1/deployments/{name}/continual-optimization/evaluate", a.auth(authz.Deploy, a.evaluateContinualOptimization))
	mux.HandleFunc("GET /api/v1/deployments/{name}/continual-optimization/decisions", a.auth(authz.Read, a.continualOptimizationDecisions))
	mux.HandleFunc("GET /api/v1/deployments/{name}/continual-optimization/suggestions", a.auth(authz.Read, a.continualOptimizationSuggestions))
	mux.HandleFunc("GET /api/v1/optimized-artifacts", a.auth(authz.Read, a.optimizedArtifacts))
	mux.HandleFunc("POST /api/v1/optimized-artifacts", a.auth(authz.Deploy, a.createOptimizedArtifact))
	mux.HandleFunc("GET /api/v1/optimized-artifacts/{id}", a.auth(authz.Read, a.getOptimizedArtifact))
	mux.HandleFunc("POST /api/v1/optimized-artifacts/{id}/build", a.auth(authz.Deploy, a.beginOptimizedArtifactBuild))
	mux.HandleFunc("POST /api/v1/optimized-artifacts/{id}/attest", a.auth(authz.Deploy, a.attestOptimizedArtifact))
	mux.HandleFunc("POST /api/v1/optimized-artifacts/{id}/qualify", a.auth(authz.Deploy, a.qualifyOptimizedArtifact))
	mux.HandleFunc("POST /api/v1/context-passports", a.auth(authz.Deploy, a.createContextPassport))
	mux.HandleFunc("GET /api/v1/context-passports/{id}", a.auth(authz.Read, a.getContextPassport))
	mux.HandleFunc("POST /api/v1/deployments/{name}/burst-guard/evaluate", a.auth(authz.Deploy, a.evaluateBurstGuard))
	mux.HandleFunc("GET /api/v1/environments", a.auth(authz.Read, a.environments))
	mux.HandleFunc("POST /api/v1/environments", a.auth(authz.Deploy, a.createEnvironment))
	mux.HandleFunc("POST /api/v1/environment-promotions", a.auth(authz.Deploy, a.stageEnvironmentPromotion))
	mux.HandleFunc("GET /api/v1/logical-models", a.auth(authz.Read, a.logicalModels))
	mux.HandleFunc("POST /api/v1/logical-models", a.auth(authz.Deploy, a.createLogicalModel))
	mux.HandleFunc("GET /api/v1/endpoints", a.auth(authz.Read, a.endpoints))
	mux.HandleFunc("POST /api/v1/endpoints", a.auth(authz.Deploy, a.createEndpoint))
	mux.HandleFunc("POST /api/v1/agents", a.auth(authz.Deploy, a.createAgent))
	mux.HandleFunc("GET /api/v1/agents", a.auth(authz.Read, a.listAgents))
	mux.HandleFunc("GET /api/v1/agents/{id}", a.auth(authz.Read, a.getAgent))
	mux.HandleFunc("DELETE /api/v1/agents/{id}", a.auth(authz.Deploy, a.revokeAgent))
	mux.HandleFunc("POST /api/v1/agent/sync", a.agentAuth(a.agentSync))
	mux.HandleFunc("POST /api/v1/agent/servers", a.agentAuth(a.agentRegisterServer))
	mux.HandleFunc("GET /api/v1/agent/data-plane", a.agentAuth(a.agentDataPlane))
	mux.HandleFunc("POST /api/v1/agent/quota-leases", a.agentAuth(a.agentQuotaLease))
	mux.HandleFunc("GET /api/v1/agent/commands", a.agentAuth(a.agentCommands))
	mux.HandleFunc("POST /api/v1/agent/commands/{id}", a.agentAuth(a.agentCommandUpdate))
	mux.HandleFunc("POST /api/v1/agents/{id}/candidate-runs", a.auth(authz.Deploy, a.createCandidateRun))
	mux.HandleFunc("GET /api/v1/agents/{id}/candidate-runs", a.auth(authz.Read, a.listCandidateRuns))
	mux.HandleFunc("GET /api/v1/agents/{id}/candidate-runs/{run}", a.auth(authz.Read, a.getCandidateRun))
	mux.HandleFunc("DELETE /api/v1/agents/{id}/candidate-runs/{run}", a.auth(authz.Deploy, a.cancelCandidateRun))
	mux.HandleFunc("PUT /api/v1/endpoints/{name}/residency", a.auth(authz.Deploy, a.setEndpointResidency))
	mux.HandleFunc("POST /api/v1/adoptions/endpoints", a.auth(authz.Deploy, a.adoptEndpoint))
	mux.HandleFunc("PUT /api/v1/adoptions/endpoints/{name}/ownership", a.auth(authz.Deploy, a.promoteAdoptionOwnership))
	mux.HandleFunc("GET /api/v1/requests/{id}", a.auth(authz.Read, a.requestInspection))
	mux.HandleFunc("POST /api/v1/endpoints/{name}/doctor", a.auth(authz.Deploy, a.diagnoseEndpoint))
	mux.HandleFunc("GET /api/v1/endpoints/{name}/alerts", a.auth(authz.Read, a.alertPolicies))
	mux.HandleFunc("POST /api/v1/endpoints/{name}/alerts", a.auth(authz.Deploy, a.createAlertPolicy))
	mux.HandleFunc("POST /api/v1/endpoints/{name}/alerts/evaluate", a.auth(authz.Deploy, a.evaluateAlerts))
	mux.HandleFunc("GET /api/v1/endpoints/{name}/admission", a.auth(authz.Read, a.admissionPolicy))
	mux.HandleFunc("PUT /api/v1/endpoints/{name}/admission", a.auth(authz.Deploy, a.setAdmissionPolicy))
	mux.HandleFunc("POST /api/v1/endpoints/{name}/async", a.auth(authz.Deploy, a.submitAsyncInference))
	mux.HandleFunc("GET /api/v1/async/jobs/{id}", a.auth(authz.Read, a.asyncInferenceJob))
	mux.HandleFunc("DELETE /api/v1/async/jobs/{id}", a.auth(authz.Deploy, a.cancelAsyncInferenceJob))
	mux.HandleFunc("GET /api/v1/endpoints/{name}", a.auth(authz.Read, a.endpoint))
	mux.HandleFunc("GET /api/v1/endpoints/{name}/monitoring", a.auth(authz.Read, a.endpointMonitoring))
	mux.HandleFunc("GET /api/v1/endpoints/{name}/optimization-readiness", a.auth(authz.Read, a.endpointOptimizationReadiness))
	mux.HandleFunc("GET /api/v1/endpoints/{name}/gpu-profile", a.auth(authz.Read, a.endpointGPUProfile))
	mux.HandleFunc("GET /api/v1/metrics", a.auth(authz.Read, a.resultMetrics))
	mux.HandleFunc("GET /api/v1/endpoints/{name}/gpu-profiles", a.auth(authz.Read, a.endpointGPUProfiles))
	mux.HandleFunc("GET /api/v1/endpoints/{name}/gpu-profiles/compare", a.auth(authz.Read, a.compareEndpointGPUProfiles))
	mux.HandleFunc("GET /api/v1/endpoints/{name}/gpu-profiles/{id}", a.auth(authz.Read, a.endpointGPUProfileByID))
	mux.HandleFunc("DELETE /api/v1/endpoints/{name}", a.auth(authz.Delete, a.deleteEndpoint))
	mux.HandleFunc("POST /api/v1/endpoints/{name}/bindings", a.auth(authz.Deploy, a.createEndpointBinding))
	mux.HandleFunc("POST /api/v1/endpoints/{name}/plans", a.auth(authz.Deploy, a.createEndpointPlan))
	mux.HandleFunc("PUT /api/v1/endpoints/{name}/plans/{plan}/active", a.auth(authz.Deploy, a.activateEndpointPlan))
	mux.HandleFunc("PUT /api/v1/endpoints/{name}/plans/{plan}/candidate", a.auth(authz.Deploy, a.stageEndpointPlan))
	mux.HandleFunc("GET /api/v1/endpoints/{name}/release-guard/policy", a.auth(authz.Read, a.endpointGuardPolicy))
	mux.HandleFunc("PUT /api/v1/endpoints/{name}/release-guard/policy", a.auth(authz.Deploy, a.setEndpointGuardPolicy))
	mux.HandleFunc("POST /api/v1/endpoints/{name}/release-guard/evaluate", a.auth(authz.Deploy, a.evaluateEndpointGuard))
	mux.HandleFunc("POST /api/v1/endpoints/{name}/replays", a.auth(authz.Deploy, a.captureEndpointReplay))
	mux.HandleFunc("GET /api/v1/endpoints/{name}/replays", a.auth(authz.Read, a.endpointReplays))
	mux.HandleFunc("POST /api/v1/endpoints/{name}/traffic-observations", a.auth(authz.Deploy, a.importEndpointTrafficObservations))
	mux.HandleFunc("PUT /api/v1/endpoints/{name}/bindings/{binding}/rate-card", a.auth(authz.Deploy, a.setBindingRateCard))
	mux.HandleFunc("GET /api/v1/endpoints/{name}/bindings/{binding}/rate-card", a.auth(authz.Read, a.bindingRateCard))
	mux.HandleFunc("POST /api/v1/endpoints/{name}/bindings/{binding}/quality-evidence", a.auth(authz.Deploy, a.recordBindingQualityEvidence))
	mux.HandleFunc("GET /api/v1/endpoints/{name}/bindings/{binding}/quality-evidence", a.auth(authz.Read, a.bindingQualityEvidence))
	mux.HandleFunc("POST /api/v1/endpoints/{name}/migration", a.auth(authz.Deploy, a.stageEndpointMigration))
	mux.HandleFunc("GET /api/v1/optimization/campaigns/{id}/migration-verdicts", a.auth(authz.Read, a.campaignMigrationVerdicts))
	mux.HandleFunc("GET /api/v1/endpoints/{name}/release-guard/evaluations", a.auth(authz.Read, a.endpointGuardEvaluations))
	mux.HandleFunc("GET /api/v1/operations/{id}/events", a.auth(authz.Read, a.operationEvents))
	mux.HandleFunc("POST /api/v1/operations/{id}/cancel", a.auth(authz.Deploy, a.cancel))
	mux.HandleFunc("POST /api/v1/deployments/apply", a.auth(authz.Deploy, a.applyDeployment))
	mux.HandleFunc("POST /api/v1/deployments", a.auth(authz.Deploy, a.createCloudDeployment))
	mux.HandleFunc("DELETE /api/v1/deployments/{name}", a.auth(authz.Delete, a.deleteDeployment))
	mux.HandleFunc("GET /api/v1/deployments", a.auth(authz.Read, a.deployments))
	mux.HandleFunc("GET /api/v1/deployments/{name}", a.auth(authz.Read, a.deployment))
	mux.HandleFunc("POST /api/v1/deployments/{name}/measurements", a.auth(authz.Deploy, a.recordOperationalMeasurements))
	mux.HandleFunc("POST /api/v1/deployments/{name}/gpu-profiles", a.auth(authz.Deploy, a.recordGPUProfile))
	mux.HandleFunc("POST /api/v1/deployments/{name}/traffic-observations", a.auth(authz.Deploy, a.importTrafficObservations))
	mux.HandleFunc("POST /api/v1/deployments/{name}/cost-evidence", a.auth(authz.Deploy, a.recordCostEvidence))
	mux.HandleFunc("GET /api/v1/deployments/{name}/events", a.auth(authz.Read, a.deploymentEvents))
	mux.HandleFunc("POST /api/v1/deployments/{name}/benchmarks", a.auth(authz.Deploy, a.runBenchmark))
	mux.HandleFunc("GET /api/v1/deployments/{name}/benchmarks", a.auth(authz.Read, a.benchmarks))
	mux.HandleFunc("POST /api/v1/deployments/{name}/passports", a.auth(authz.Deploy, a.createPassport))
	mux.HandleFunc("GET /api/v1/deployments/{name}/passports", a.auth(authz.Read, a.passports))
	mux.HandleFunc("GET /api/v1/deployments/{name}/slo-policy", a.auth(authz.Read, a.sloPolicy))
	mux.HandleFunc("PUT /api/v1/deployments/{name}/slo-policy", a.auth(authz.Deploy, a.setSLOPolicy))
	mux.HandleFunc("DELETE /api/v1/deployments/{name}/slo-policy", a.auth(authz.Deploy, a.deleteSLOPolicy))
	mux.HandleFunc("POST /api/v1/deployments/{name}/recommendations", a.auth(authz.Deploy, a.recommendDeployment))
	mux.HandleFunc("GET /api/v1/deployments/{name}/recommendations", a.auth(authz.Read, a.recommendations))
	mux.HandleFunc("GET /api/v1/deployments/{name}/revisions", a.auth(authz.Read, a.revisions))
	mux.HandleFunc("POST /api/v1/deployments/{name}/quality-evidence", a.auth(authz.Deploy, a.recordQualityEvidence))
	mux.HandleFunc("POST /api/v1/quality/eval-sets", a.auth(authz.Deploy, a.uploadQualityEvalSet))
	mux.HandleFunc("POST /api/v1/datasets", a.auth(authz.Deploy, a.registerDataset))
	mux.HandleFunc("GET /api/v1/datasets", a.auth(authz.Read, a.datasets))
	mux.HandleFunc("GET /api/v1/datasets/{digest}", a.auth(authz.Read, a.dataset))
	mux.HandleFunc("DELETE /api/v1/datasets/{digest}", a.auth(authz.Deploy, a.deleteDataset))
	mux.HandleFunc("GET /api/v1/quality/eval-sets/{digest}", a.auth(authz.Read, a.qualityEvalSet))
	mux.HandleFunc("DELETE /api/v1/quality/eval-sets/{digest}", a.auth(authz.Deploy, a.deleteQualityEvalSet))
	mux.HandleFunc("GET /api/v1/deployments/{name}/quality-evidence", a.auth(authz.Read, a.qualityEvidence))
	mux.HandleFunc("POST /api/v1/deployments/{name}/rollouts", a.auth(authz.Deploy, a.createRollout))
	mux.HandleFunc("POST /api/v1/deployments/{name}/rollouts/guard/evaluate", a.auth(authz.Deploy, a.evaluateReleaseGuard))
	mux.HandleFunc("GET /api/v1/deployments/{name}/release-guard/policy", a.auth(authz.Read, a.releaseGuardPolicy))
	mux.HandleFunc("PUT /api/v1/deployments/{name}/release-guard/policy", a.auth(authz.Deploy, a.setReleaseGuardPolicy))
	mux.HandleFunc("POST /api/v1/deployments/{name}/rollouts/{revision}/promote", a.auth(authz.Deploy, a.promoteRollout))
	mux.HandleFunc("POST /api/v1/deployments/{name}/rollouts/{revision}/provision", a.auth(authz.Deploy, a.provisionRollout))
	mux.HandleFunc("POST /api/v1/deployments/{name}/rollouts/{revision}/reject", a.auth(authz.Deploy, a.rejectRollout))
	mux.HandleFunc("POST /api/v1/deployments/{name}/rollback", a.auth(authz.Deploy, a.rollbackDeployment))
	mux.HandleFunc("GET /api/v1/deployments/{name}/scaling-decisions", a.auth(authz.Read, a.scalingDecisions))
	mux.HandleFunc("PUT /api/v1/deployments/{name}/route", a.auth(authz.Deploy, a.setRoute))
	mux.HandleFunc("GET /api/v1/targets", a.auth(authz.Read, a.targets))
	mux.HandleFunc("POST /api/v1/targets", a.auth(authz.Deploy, a.addTarget))
	mux.HandleFunc("GET /api/v1/provider-connections", a.auth(authz.ManageExternal, a.providerConnections))
	mux.HandleFunc("POST /api/v1/provider-connections", a.auth(authz.ManageExternal, a.createProviderConnection))
	mux.HandleFunc("DELETE /api/v1/provider-connections/{name}", a.auth(authz.ManageExternal, a.deleteProviderConnection))
	mux.HandleFunc("GET /api/v1/billing/wallet", a.auth(authz.Read, a.managedWallet))
	mux.HandleFunc("GET /api/v1/billing/ledger", a.auth(authz.Read, a.managedWalletLedger))
	mux.HandleFunc("POST /api/v1/billing/checkout-sessions", a.auth(authz.Read, a.createManagedCheckoutSession))
	mux.HandleFunc("POST /api/v1/billing/webhooks/stripe", a.managedStripeWebhook)
	mux.HandleFunc("GET /api/v1/admin/workspaces/suspensions", a.auth(authz.ManageTenant, a.listWorkspaceSuspensions))
	mux.HandleFunc("POST /api/v1/admin/workspaces/{id}/suspension", a.auth(authz.ManageTenant, a.suspendWorkspace))
	mux.HandleFunc("DELETE /api/v1/admin/workspaces/{id}/suspension", a.auth(authz.ManageTenant, a.liftWorkspaceSuspension))
	mux.HandleFunc("POST /api/v1/admin/billing/credits", a.auth(authz.ManageTenant, a.creditManagedWallet))
	mux.HandleFunc("GET /api/v1/admin/billing/reservations", a.auth(authz.ManageTenant, a.managedUsageReservations))
	mux.HandleFunc("POST /api/v1/admin/billing/reservations/{id}/settlement", a.auth(authz.ManageTenant, a.settleManagedUsage))
	mux.HandleFunc("POST /api/v1/admin/billing/reservations/{id}/release", a.auth(authz.ManageTenant, a.releaseManagedUsage))
	mux.HandleFunc("GET /api/v1/orphans", a.auth(authz.Read, a.orphans))
	mux.HandleFunc("GET /api/v1/audit-events", a.auth(authz.ManageTenant, a.auditEvents))
	mux.HandleFunc("PUT /api/v1/tenant/quota", a.auth(authz.ManageTenant, a.setQuota))
	mux.HandleFunc("POST /api/v1/tenants", a.auth(authz.ManageTenant, a.createTenant))
	mux.HandleFunc("POST /api/v1/principals", a.auth(authz.ManageTenant, a.createPrincipal))
	mux.HandleFunc("GET /api/v1/principals", a.auth(authz.ManageTenant, a.principals))
	mux.HandleFunc("POST /api/v1/principals/{id}/rotate", a.auth(authz.ManageTenant, a.rotatePrincipal))
	mux.HandleFunc("DELETE /api/v1/principals/{id}", a.auth(authz.ManageTenant, a.revokePrincipal))
	mux.HandleFunc("GET /api/v1/secrets", a.auth(authz.ManageSecrets, a.secretReferences))
	mux.HandleFunc("POST /api/v1/secrets", a.auth(authz.ManageSecrets, a.createSecretReference))
	mux.HandleFunc("DELETE /api/v1/secrets/{id}", a.auth(authz.ManageSecrets, a.deleteSecretReference))
	mux.HandleFunc("GET /api/v1/deployments/{name}/external-policy", a.auth(authz.Read, a.externalTargetPolicy))
	mux.HandleFunc("PUT /api/v1/deployments/{name}/external-policy", a.auth(authz.ManageExternal, a.setExternalTargetPolicy))
	return mux
}

func (a API) recordQualityEvidence(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(qualityEvidenceStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "quality evidence storage is not configured")
		return
	}
	var envelope passport.Envelope
	if !decodeMutationBody(w, r, &envelope) {
		return
	}
	payload, err := qualityevidence.Decode(envelope)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "invalid_quality_evidence", err.Error())
		return
	}
	if payload.Deployment != r.PathValue("name") {
		writeError(w, http.StatusUnprocessableEntity, "revision_mismatch", "quality evidence deployment does not match the request path")
		return
	}
	if reservedEvaluator(payload.Evaluator) {
		writeError(w, http.StatusUnprocessableEntity, "reserved_quality_evaluator", "the evaluator names "+qualitycheck.Evaluator+", "+qualitycheck.GradedEvaluator+" and "+qualitycheck.TaskEvaluator+" are reserved for InferCrane's own checks")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	item, err := qualityevidence.Record(payload, envelope)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "invalid_quality_evidence", err.Error())
		return
	}
	// Evidence from this endpoint is always the customer's, whatever it claims.
	item.Source, item.ReferenceRevisionID = domain.QualityEvidenceSourceCustomer, ""
	item, created, err := store.RecordQualityEvidence(r.Context(), actor.TenantID, payload.Deployment, item)
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "deployment or revision was not found")
		return
	}
	if errors.Is(err, domain.ErrConflict) {
		writeError(w, http.StatusConflict, "idempotency_conflict", err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "quality evidence could not be persisted")
		return
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "quality_evidence.attach", ResourceType: "deployment_revision", ResourceName: payload.RevisionID, Outcome: "succeeded"})
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, map[string]any{"evidence": qualityEvidenceResponse(item), "created": created, "content_recorded": false, "decision_authority": "persisted_release_guard_policy"})
}

func (a API) qualityEvidence(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(qualityEvidenceStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "quality evidence storage is not configured")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	items, err := store.QualityEvidenceForDeployment(r.Context(), actor.TenantID, r.PathValue("name"), 100)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "quality evidence could not be listed")
		return
	}
	data := make([]map[string]any, 0, len(items))
	for _, item := range items {
		data = append(data, qualityEvidenceResponse(item))
	}
	a.withGradedRowVerdicts(r.Context(), actor.TenantID, items, data)
	verdicts, err := qualityVerdictsResponse(r.Context(), store, actor.TenantID, r.PathValue("name"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "quality verdicts could not be computed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data, "verdicts": verdicts, "content_recorded": false})
}

// qualityVerdictView is the per-eval and per-model verdict table for the
// current candidate. The stored Release Guard evaluation stays the decision of
// record; this view applies the same persisted policy to the same evidence.
type qualityVerdictView struct {
	State             string `json:"state"`
	DecisionAuthority string `json:"decision_authority"`
	*releaseguard.QualityReport
}

func qualityVerdictsResponse(ctx context.Context, store qualityEvidenceStore, tenant, name string) (qualityVerdictView, error) {
	view := qualityVerdictView{DecisionAuthority: "persisted_release_guard_policy"}
	state, report, err := store.QualityVerdicts(ctx, tenant, name)
	if errors.Is(err, domain.ErrNotFound) {
		// No running deployment or policy to compare against: say so instead
		// of reporting a verdict.
		view.State = "unavailable"
		return view, nil
	}
	if err != nil {
		return view, err
	}
	view.State, view.QualityReport = state, report
	return view, nil
}

// gradedRowVerdictStore reads the migration verdicts behind graded rows.
type gradedRowVerdictStore interface {
	MigrationVerdictsNamingEvidence(context.Context, string, []string) ([]domain.MigrationQualityVerdict, error)
	MigrationVerdictsForSetup(ctx context.Context, tenant, campaign, run, revision string) ([]domain.MigrationQualityVerdict, error)
}

// withGradedRowVerdicts adds, to each graded check row, the migration run it
// belongs to and the verdict that decides that run's setup at the row's
// revision. The row's own verdict is the signed one whose payload names the
// row's payload digest, the same revision and the campaign recorded with it:
// campaign_id is that signed campaign; candidate_run_id is recorded with the
// verdict and not signed. The deciding verdict is read by the shared rule
// (optimizationcampaign.ReadMigrationVerdict) from every verdict of that
// setup at that revision, since a later one can supersede the verdict
// recorded with the row. Every graded row says whether its verdicts were
// read (migration_verdict_read): false when a lookup failed, which is
// logged, so it never reads as a row without a verdict.
func (a API) withGradedRowVerdicts(ctx context.Context, tenant string, items []domain.QualityEvidence, data []map[string]any) {
	store, ok := a.Store.(gradedRowVerdictStore)
	if !ok {
		return
	}
	var digests []string
	for _, item := range items {
		if item.Evaluator == qualitycheck.GradedEvaluator && item.PayloadDigest != "" {
			digests = append(digests, item.PayloadDigest)
		}
	}
	if len(digests) == 0 {
		return
	}
	named, err := store.MigrationVerdictsNamingEvidence(ctx, tenant, digests)
	if err != nil {
		slog.Default().Warn("the migration verdicts behind graded rows could not be read", "tenant", tenant, "error", err)
		for index, item := range items {
			if item.Evaluator == qualitycheck.GradedEvaluator {
				data[index]["migration_verdict_read"] = false
			}
		}
		return
	}
	type signedVerdict struct {
		row     domain.MigrationQualityVerdict
		payload qualityevidence.MigrationVerdict
	}
	byDigest := map[string]signedVerdict{}
	for _, verdict := range named {
		payload, decodeErr := qualityevidence.DecodeMigrationVerdict(passport.Envelope{PayloadJSON: verdict.PayloadJSON, Digest: verdict.PayloadDigest, Signature: verdict.Signature, PublicKey: verdict.PublicKey, Algorithm: verdict.Algorithm, KeyID: verdict.KeyID})
		if decodeErr != nil || payload.CampaignID != verdict.CampaignID || payload.CandidateRevisionID != verdict.RevisionID {
			// Not what it was signed as: it names no row.
			continue
		}
		// Rows come newest first: the newest verdict naming a row is its own.
		if _, seen := byDigest[payload.CandidateEvidenceDigest]; !seen {
			byDigest[payload.CandidateEvidenceDigest] = signedVerdict{verdict, payload}
		}
	}
	type setup struct{ campaign, run, revision string }
	readings := map[setup]*optimizationcampaign.MigrationVerdictReading{}
	for index, item := range items {
		if item.Evaluator != qualitycheck.GradedEvaluator {
			continue
		}
		own, found := byDigest[item.PayloadDigest]
		if !found || own.payload.CandidateRevisionID != item.RevisionID {
			data[index]["migration_verdict_read"] = true
			continue
		}
		data[index]["campaign_id"], data[index]["candidate_run_id"] = own.payload.CampaignID, own.row.CandidateRunID
		key := setup{own.payload.CampaignID, own.row.CandidateRunID, item.RevisionID}
		reading, loaded := readings[key]
		if !loaded {
			rows, readErr := store.MigrationVerdictsForSetup(ctx, tenant, key.campaign, key.run, key.revision)
			if readErr != nil {
				slog.Default().Warn("a graded row's migration verdicts could not be read", "tenant", tenant, "campaign", key.campaign, "error", readErr)
			} else {
				value := optimizationcampaign.ReadMigrationVerdict(domain.OptimizationCandidateRun{ID: key.run, TenantID: tenant, CampaignID: key.campaign, RevisionID: key.revision}, optimizationcampaign.MigrationVerdicts{Rows: rows, Read: true})
				reading = &value
			}
			readings[key] = reading
		}
		data[index]["migration_verdict_read"] = reading != nil
		if reading != nil && reading.Known {
			data[index]["migration_verdict_id"], data[index]["migration_verdict"] = reading.Row.ID, reading.Verdict
		}
	}
}

func qualityEvidenceResponse(item domain.QualityEvidence) map[string]any {
	distribution := json.RawMessage(item.DistributionJSON)
	if !json.Valid(distribution) {
		distribution = json.RawMessage(`{}`)
	}
	return map[string]any{"id": item.ID, "deployment_id": item.DeploymentID, "revision_id": item.RevisionID, "suite": item.Suite, "suite_version": item.SuiteVersion, "evaluator": item.Evaluator, "evaluator_version": item.EvaluatorVersion, "score": item.Score, "passed": item.Passed, "sample_count": item.SampleCount, "distribution": distribution, "artifact_digest": item.ArtifactDigest, "payload_digest": item.PayloadDigest, "algorithm": item.Algorithm, "key_id": item.KeyID, "evaluated_at": item.EvaluatedAt, "created_at": item.CreatedAt, "source": qualityEvidenceSource(item), "reference_revision_id": item.ReferenceRevisionID}
}

func qualityEvidenceSource(item domain.QualityEvidence) string {
	if item.Source == "" {
		return domain.QualityEvidenceSourceCustomer
	}
	return item.Source
}

func (a API) integrations(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"data": a.Integrations})
}

func (a API) catalogModels(w http.ResponseWriter, r *http.Request) {
	for key := range r.URL.Query() {
		if key != "query" {
			writeError(w, http.StatusBadRequest, "invalid_query", "only the query filter is supported")
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"data":               curatedrecipe.Search(r.URL.Query().Get("query")),
		"evidence_policy":    "configuration metadata is reviewed; performance, price, and provider qualification require measured tenant evidence",
		"performance_claims": false,
	})
}

func (a API) catalogModel(w http.ResponseWriter, r *http.Request) {
	entry, found := curatedrecipe.Get(r.PathValue("name"))
	if !found {
		writeError(w, http.StatusNotFound, "not_found", "catalog model was not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"model":              entry,
		"performance_claims": false,
	})
}

// planIntent compiles only a side-effect-free starting configuration. Provider
// capacity remains a separate explicit probe and deployment remains a separate
// authenticated, idempotent mutation.
func (a API) planIntent(w http.ResponseWriter, r *http.Request) {
	var request intentplan.Request
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "request body must be one strict JSON object no larger than 16 KiB")
		return
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid_request", "request body must contain exactly one JSON object")
		return
	}
	providers := make([]intentplan.Provider, 0, len(a.ComputeProviders))
	for _, provider := range a.ComputeProviders {
		providers = append(providers, intentplan.Provider{ID: provider.ID, Label: provider.Label, State: provider.State, Reason: provider.Reason})
	}
	var prices map[pricing.Request]pricing.Estimate
	if a.GPUPriceCatalog != nil {
		prices = a.GPUPriceCatalog.Snapshot()
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	unreviewed, failure := a.unreviewedForPlan(r.Context(), actor.TenantID, request)
	if failure != nil {
		status := failure.Status
		if status == http.StatusBadRequest {
			status = http.StatusUnprocessableEntity
		}
		writeError(w, status, failure.Code, failure.Message)
		return
	}
	plan, err := (intentplan.Planner{Recipes: curatedrecipe.All(), Compatibility: a.Integrations.Compatibility, Providers: providers, Prices: prices, Unreviewed: unreviewed, ManagedCompute: a.ManagedDeployments.Enabled, OwnCompute: a.ownCompute(r.Context(), actor)}).Plan(request)
	if errors.Is(err, intentplan.ErrInvalidRequest) {
		writeError(w, http.StatusUnprocessableEntity, "invalid_intent", err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "intent plan could not be compiled")
		return
	}
	writeJSON(w, http.StatusOK, intentplan.NewEnvelope(plan))
}

// ownCompute reports whether the caller deploys on a provider with its own
// account: a provider its workspace owns, or one of its verified compute
// connections. The planner calls it only on a control plane that sells
// managed compute, and only for a provider with a current price for the
// plan's GPU, in an ordinary plan or a Start plan, because whether that price
// is shown depends on it. Then, unless the workspace owns the provider, a
// planning request reads compute connections from PostgreSQL, once at most;
// without such a price it does not read them. When that read fails, no
// connection counts as the caller's own, so the price is not shown: a plan
// never states InferCrane's rate by mistake.
func (a API) ownCompute(ctx context.Context, actor domain.Principal) func(string) bool {
	var (
		once        sync.Once
		connections map[string]bool
	)
	return func(provider string) bool {
		for _, candidate := range a.ComputeProviders {
			if candidate.ID == provider && a.providerWorkspaceOwned(actor, candidate) {
				return true
			}
		}
		once.Do(func() {
			connections = map[string]bool{}
			if a.ComputeConnections == nil {
				return
			}
			items, err := a.ComputeConnections.List(ctx, actor.TenantID)
			if err != nil {
				return
			}
			for _, item := range items {
				if item.Status == "verified" {
					connections[item.Provider] = true
				}
			}
		})
		return connections[provider]
	}
}

func (a API) modelAPIModels(w http.ResponseWriter, r *http.Request) {
	allowed := map[string]bool{"query": true, "task": true, "capability": true, "publisher": true, "access": true, "offset": true, "limit": true}
	for key := range r.URL.Query() {
		if !allowed[key] {
			writeError(w, http.StatusBadRequest, "invalid_query", "unsupported Model API catalog filter")
			return
		}
	}
	offset, limit := 0, 24
	var err error
	if value := r.URL.Query().Get("offset"); value != "" {
		offset, err = strconv.Atoi(value)
		if err != nil || offset < 0 {
			writeError(w, http.StatusBadRequest, "invalid_query", "offset must be a non-negative integer")
			return
		}
	}
	if value := r.URL.Query().Get("limit"); value != "" {
		limit, err = strconv.Atoi(value)
		if err != nil || limit < 1 || limit > 100 {
			writeError(w, http.StatusBadRequest, "invalid_query", "limit must be between 1 and 100")
			return
		}
	}
	if a.ModelAPIProducts != nil {
		a.durableModelAPIModels(w, r, offset, limit)
		return
	}
	catalog := a.ModelAPICatalog
	if len(catalog.Models) == 0 {
		catalog = modelapicatalog.Default()
	}
	page := catalog.List(modelapicatalog.Filter{Query: r.URL.Query().Get("query"), Task: r.URL.Query().Get("task"), Capability: r.URL.Query().Get("capability"), Publisher: r.URL.Query().Get("publisher"), Access: r.URL.Query().Get("access"), Offset: offset, Limit: limit})
	data := make([]map[string]any, 0, len(page.Models))
	for _, model := range page.Models {
		data = append(data, modelAPIModelResponse(model))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"data": data, "total": page.Total, "next_offset": page.NextOffset,
		"catalog_policy": "catalog identity is not a managed availability, price, performance, or production qualification claim",
	})
}

func (a API) modelAPIModel(w http.ResponseWriter, r *http.Request) {
	if a.ModelAPIProducts != nil {
		a.durableModelAPIModel(w, r)
		return
	}
	catalog := a.ModelAPICatalog
	if len(catalog.Models) == 0 {
		catalog = modelapicatalog.Default()
	}
	model, ok := catalog.Find(r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", "Model API catalog entry was not found")
		return
	}
	// The compatibility catalog is discovery-only. It cannot grant routing
	// authority without a durable, tenant-scoped entitlement.
	writeJSON(w, http.StatusOK, map[string]any{
		"model":          modelAPIModelResponse(model),
		"access":         map[string]any{"authorized": false},
		"catalog_source": "compatibility_fallback",
	})
}

func modelAPIModelResponse(model modelapicatalog.Model) map[string]any {
	offers := make([]map[string]any, 0, 1)
	now := time.Now().UTC()
	if offer, ok := modelapicatalog.PreferredOfferAt(model.Offers, now); ok {
		access := offer.Access
		if access == "connect-provider" {
			// Supplier procurement stays inside InferCrane. Model API customers
			// request an InferCrane product and never connect its supplier.
			access = "request-access"
		}
		pricingCurrent := modelapicatalog.PricingCurrentAt(offer.Pricing, now)
		availability := offer.Availability
		if offer.Pricing != nil && !pricingCurrent {
			access = "request-access"
			availability = "unknown"
		}
		service := map[string]any{
			"id": "infercrane-standard", "protocol": offer.Protocol, "access": access,
			"availability": availability, "capabilities": offer.Capabilities,
		}
		if pricingCurrent {
			service["pricing"] = map[string]any{
				"currency":                          offer.Pricing.Currency,
				"input_microusd_per_million":        offer.Pricing.InputMicrousdPerMillion,
				"cached_input_microusd_per_million": offer.Pricing.CachedInputMicrousdPerMillion,
				"output_microusd_per_million":       offer.Pricing.OutputMicrousdPerMillion,
				"provenance":                        "InferCrane rate card",
				"observed_at":                       offer.Pricing.ObservedAt,
				"valid_until":                       offer.Pricing.ValidUntil,
			}
		}
		offers = append(offers, service)
	}
	return map[string]any{
		"id": model.ID, "display_name": model.DisplayName, "publisher": model.Publisher,
		"publisher_slug": model.PublisherSlug, "repository": model.Repository, "family": model.Family,
		"parameters": model.Parameters, "description": model.Description, "tasks": model.Tasks,
		"capabilities": model.Capabilities, "input_modalities": model.InputModalities,
		"output_modalities": model.OutputModalities, "license": model.License,
		"context_window_tokens": model.ContextWindowTokens, "access": model.Access,
		"qualification": customerQualification(model.Qualification), "qualification_note": customerQualificationNote(model.Qualification),
		"offers": offers,
	}
}

func customerQualification(qualification string) string {
	if qualification == "supplier-reported" {
		return "reported"
	}
	return qualification
}

func customerQualificationNote(qualification string) string {
	switch qualification {
	case "measured":
		return "Measured evidence is attached to the InferCrane service tuple."
	case "configuration-reviewed":
		return "The service configuration was reviewed; workload performance still requires measured evidence."
	case "supplier-reported":
		return "Service availability is sourced but has not been independently measured by InferCrane."
	default:
		return "Model identity is cataloged; managed availability, rate, performance, and production qualification are not attached."
	}
}

// optimizationProposalBody is the proposal request plus the endpoint whose
// recorded diagnosis orders the candidates. The diagnosis itself is read by
// the server; a client cannot supply one.
type optimizationProposalBody struct {
	optimizer.Request
	DiagnosisEndpoint string `json:"diagnosis_endpoint,omitempty"`
	// DeclaredSetup is what an agent endpoint's server runs, declared by its
	// operator; the agent cannot read an engine's flags. Only with
	// diagnosis_endpoint naming an endpoint one InferCrane agent serves.
	DeclaredSetup *optimizer.DeclaredSetup `json:"declared_setup,omitempty"`
}

func (a API) proposeOptimization(w http.ResponseWriter, r *http.Request) {
	var body optimizationProposalBody
	if !decodeMutationBody(w, r, &body) {
		return
	}
	request := body.Request
	if strings.TrimSpace(request.ProviderAdapter) != "" {
		writeError(w, http.StatusBadRequest, "invalid_optimization_request", "provider_adapter is derived from the selected tenant compute connection")
		return
	}
	if request.Diagnosis != nil || request.StartingSetup != nil {
		writeError(w, http.StatusBadRequest, "invalid_optimization_request", "diagnosis and starting_setup are read by the server; name the endpoint in diagnosis_endpoint instead")
		return
	}
	if endpoint := strings.TrimSpace(body.DiagnosisEndpoint); endpoint != "" {
		if len(endpoint) > 255 || strings.ContainsAny(endpoint, "/?#") {
			writeError(w, http.StatusBadRequest, "invalid_optimization_request", "diagnosis_endpoint must be an endpoint name of at most 255 characters")
			return
		}
		actor := r.Context().Value(identityKey{}).(domain.Principal)
		diagnosis, err := a.endpointDiagnosis(r.Context(), actor.TenantID, endpoint)
		switch {
		case errors.Is(err, errDiagnosisUnsupported):
			writeError(w, http.StatusNotImplemented, "capability_unavailable", "endpoint diagnosis is not supported by this store")
			return
		case errors.Is(err, domain.ErrNotFound):
			writeError(w, http.StatusUnprocessableEntity, "diagnosis_endpoint_not_found", "diagnosis_endpoint was not found in the active workspace")
			return
		case err != nil:
			writeError(w, http.StatusInternalServerError, "internal", "endpoint diagnosis could not be read")
			return
		}
		request.Diagnosis = diagnosis
		// The plan starts from what the endpoint runs: the active revision of
		// the one deployment it routes to. Without one, the plan starts from
		// its own setup, as before.
		if setups, ok := a.Store.(endpointSetupStore); ok {
			name, revision, spec, setupErr := setups.EndpointActiveSetup(r.Context(), actor.TenantID, endpoint)
			switch {
			case setupErr == nil:
				request.StartingSetup = &optimizer.StartingSetup{Deployment: name, Revision: revision, Engine: spec.Runtime, Version: spec.RuntimeVersion,
					Args: spec.RuntimeArgs, Env: spec.RuntimeEnv, GPU: spec.GPU, GPUCount: spec.GPUCount}
			case errors.Is(setupErr, domain.ErrNotFound):
			default:
				writeError(w, http.StatusInternalServerError, "internal", "the endpoint's active setup could not be read")
				return
			}
		}
		if body.DeclaredSetup != nil {
			declared, refused := a.declaredAgentSetup(r.Context(), actor.TenantID, endpoint, *body.DeclaredSetup, request.StartingSetup != nil)
			if refused != "" {
				writeError(w, http.StatusUnprocessableEntity, "invalid_declared_setup", refused)
				return
			}
			request.StartingSetup = &declared
		}
	} else if body.DeclaredSetup != nil {
		writeError(w, http.StatusBadRequest, "invalid_optimization_request", "declared_setup describes the server of the endpoint named in diagnosis_endpoint")
		return
	}
	request.ComputeConnectionID = strings.TrimSpace(request.ComputeConnectionID)
	if request.ComputeConnectionID != "" {
		if a.ComputeConnections == nil {
			writeError(w, http.StatusConflict, "compute_connection_required", "optimization proposals require configured compute connection storage")
			return
		}
		actor := r.Context().Value(identityKey{}).(domain.Principal)
		connection, connectionErr := a.ComputeConnections.Get(r.Context(), actor.TenantID, request.ComputeConnectionID)
		if errors.Is(connectionErr, domain.ErrNotFound) {
			writeError(w, http.StatusUnprocessableEntity, "compute_connection_not_found", "compute connection was not found in the active tenant")
			return
		}
		if connectionErr != nil {
			writeError(w, http.StatusInternalServerError, "internal", "compute connection could not be validated")
			return
		}
		if connection.Status != "verified" || connection.Provider != strings.ToLower(strings.TrimSpace(request.Provider)) || strings.TrimSpace(connection.Adapter) == "" {
			writeError(w, http.StatusUnprocessableEntity, "compute_connection_mismatch", "compute connection is not verified for the selected provider")
			return
		}
		if refuseUnopenedConnectionLaunch(w, connection) {
			return
		}
		request.ProviderAdapter = connection.Adapter
	}
	// The credential reference checks a gated model outside the reviewed
	// catalog and reaches every candidate's worker; the token never enters
	// the proposal.
	request.ModelSecretReferenceID = strings.TrimSpace(request.ModelSecretReferenceID)
	if request.ModelSecretReferenceID != "" {
		if _, failure := a.workspaceSecretReference(r.Context(), r.Context().Value(identityKey{}).(domain.Principal).TenantID, request.ModelSecretReferenceID); failure != nil {
			writeError(w, failure.Status, failure.Code, failure.Message)
			return
		}
	}
	if failure := a.validateModelImports(r.Context(), r.Context().Value(identityKey{}).(domain.Principal).TenantID, request.ModelIdentity, request.ModelRevision, request.ModelAdapters); failure != nil {
		writeError(w, failure.Status, failure.Code, failure.Message)
		return
	}
	if failure := a.checkUncatalogedProposal(r.Context(), r.Context().Value(identityKey{}).(domain.Principal).TenantID, &request, request.ModelSecretReferenceID); failure != nil {
		writeError(w, failure.Status, failure.Code, failure.Message)
		return
	}
	if !writeEvalSetRefusal(w, a.checkEvalSet(r.Context(), r.Context().Value(identityKey{}).(domain.Principal).TenantID, &request.QualityEvalSet, request.Migration != nil)) {
		return
	}
	// The results store's prior orders the diagnosis's choices from the
	// caller's measured cells and other organizations' shared numbers.
	if results, ok := a.Store.(resultstore.Store); ok {
		ctx, tenant := r.Context(), r.Context().Value(identityKey{}).(domain.Principal).TenantID
		request.Prior = func(query resultprior.Query) (resultprior.Ranking, error) {
			return resultprior.StorePrior{Store: results, UseShared: true}.Rank(ctx, tenant, query)
		}
	}
	source := optimizer.NewCatalogSource(curatedrecipe.All(), a.Integrations)
	request = a.withModelTokenizers(r.Context(), request, func(request optimizer.Request) (optimizer.Proposal, error) {
		return source.Propose(r.Context(), request)
	})
	proposal, err := source.Propose(r.Context(), request)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "invalid_optimization_request", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"proposal":             proposal,
		"provider_mutation":    false,
		"performance_claims":   false,
		"qualification_needed": []string{"benchmark", "quality", "cost", "release_guard"},
	})
}

func (a API) workloadProfiles(w http.ResponseWriter, _ *http.Request) {
	document, err := workloadprofile.PublicChutesPrior()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "invalid_embedded_workload_profile", "the embedded public workload profile failed integrity validation")
		return
	}
	data := make([]map[string]any, 0, len(document.Profiles))
	for _, profile := range document.Profiles {
		data = append(data, publicWorkloadProfileView(document, profile))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"data":           data,
		"default":        "public-interactive",
		"source":         publicWorkloadSourceView(document),
		"content_stored": false,
		"upgrade": map[string]any{
			"next_source":  "customer_observed",
			"action":       "capture a representative content-free replay",
			"required_for": []string{"qualification", "promotion"},
		},
	})
}

func (a API) workloadProfile(w http.ResponseWriter, r *http.Request) {
	document, err := workloadprofile.PublicChutesPrior()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "invalid_embedded_workload_profile", "the embedded public workload profile failed integrity validation")
		return
	}
	profile, err := workloadprofile.Lookup(document, r.PathValue("name"))
	if err != nil || !performanceprofile.IsPublicPrior(profile.Name) {
		writeError(w, http.StatusNotFound, "workload_profile_not_found", "public workload profile was not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"profile":        publicWorkloadProfileView(document, profile),
		"source":         publicWorkloadSourceView(document),
		"content_stored": false,
	})
}

func publicWorkloadProfileView(document workloadprofile.Document, profile workloadprofile.BenchmarkShape) map[string]any {
	return map[string]any{
		"id":          profile.Name,
		"description": profile.Description,
		"objective":   profile.Objective,
		"source_kind": optimizer.WorkloadSourcePublicPrior,
		"workload": map[string]any{
			"input_tokens": profile.InputTokens, "output_tokens": profile.OutputTokens,
			"concurrency": profile.Concurrency, "streaming": profile.Streaming,
		},
		"benchmark_request": map[string]any{
			"profile": profile.Name, "profile_version": performanceprofile.Version,
			"requests": profile.Requests, "concurrency": profile.Concurrency,
			"input_tokens": profile.InputTokens, "output_tokens": profile.OutputTokens,
			"streaming": profile.Streaming,
		},
		"optimization_binding": map[string]any{
			"workload_profile": profile.Name, "workload_source": optimizer.WorkloadSourcePublicPrior,
			"workload_fingerprint": document.Digest,
		},
		"evidence_class":     document.EvidenceClass,
		"promotion_eligible": false,
		"replacement":        optimizer.WorkloadSourceCustomerObserved,
	}
}

func publicWorkloadSourceView(document workloadprofile.Document) map[string]any {
	return map[string]any{
		"name": document.Source.Name, "url": document.Source.URL, "license": document.Source.License,
		"citation": document.Source.Citation, "trace_rows": document.Source.TraceRows,
		"rows_inspected": document.Sampling.RowsInspected, "digest": document.Digest,
		"remote_only": document.Sampling.RemoteOnly, "methodology_boundary": document.MethodologyBoundary,
	}
}

func (a API) continualOptimizationPolicy(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(continualOptimizationStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "continual optimization storage is not configured")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	row, err := store.ContinualOptimizationPolicy(r.Context(), actor.TenantID, r.PathValue("name"))
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "continual optimization policy was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "continual optimization policy could not be loaded")
		return
	}
	writeJSON(w, http.StatusOK, continualOptimizationPolicyResponse(row))
}

func (a API) setContinualOptimizationPolicy(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(continualOptimizationStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "continual optimization storage is not configured")
		return
	}
	var policy continualoptimizer.Policy
	if !decodeMutationBody(w, r, &policy) {
		return
	}
	if err := continualoptimizer.ValidatePolicy(policy); err != nil {
		writeError(w, http.StatusUnprocessableEntity, "invalid_continual_optimization_policy", err.Error())
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	row, err := store.SetContinualOptimizationPolicy(r.Context(), actor.TenantID, r.PathValue("name"), policy)
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "deployment was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "continual optimization policy could not be persisted")
		return
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "continual_optimization.policy", ResourceType: "deployment", ResourceName: r.PathValue("name"), Outcome: "succeeded"})
	writeJSON(w, http.StatusOK, continualOptimizationPolicyResponse(row))
}

func (a API) continualOptimizationDecisions(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(continualOptimizationStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "continual optimization storage is not configured")
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	rows, err := store.ContinualOptimizationDecisions(r.Context(), actor.TenantID, r.PathValue("name"), limit)
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "deployment was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "continual optimization decisions could not be listed")
		return
	}
	data := make([]json.RawMessage, 0, len(rows))
	for _, row := range rows {
		if json.Valid([]byte(row.DecisionJSON)) {
			data = append(data, json.RawMessage(row.DecisionJSON))
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data})
}

func continualOptimizationPolicyResponse(row domain.ContinualOptimizationPolicyRecord) map[string]any {
	// Decoding returns only settings the loop reads. Policies stored before
	// canary judgment moved wholly to Release Guard keep canary fields that the
	// strict policy update would refuse, so they are not echoed back.
	var policy any = json.RawMessage(`{}`)
	var decoded continualoptimizer.Policy
	if json.Unmarshal([]byte(row.PolicyJSON), &decoded) == nil {
		policy = decoded
	}
	return map[string]any{"deployment": row.DeploymentName, "generation": row.Generation, "policy": policy, "created_at": row.CreatedAt, "updated_at": row.UpdatedAt}
}

func (a API) kernelOpportunities(w http.ResponseWriter, r *http.Request) {
	var request kernelplanner.Request
	if !decodeMutationBody(w, r, &request) {
		return
	}
	plan, err := kernelplanner.Build(request)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "invalid_kernel_opportunity_request", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"plan":               plan,
		"provider_mutation":  false,
		"code_execution":     false,
		"performance_claims": false,
		"next":               "pin a source revision, build in an isolated sandbox, and qualify on the exact target GPU",
	})
}

func (a API) createOptimizationCampaign(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(optimizationCampaignStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "optimization run storage is not configured")
		return
	}
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" || len(key) > 128 {
		writeError(w, http.StatusBadRequest, "invalid_idempotency_key", "Idempotency-Key is required and must not exceed 128 characters")
		return
	}
	var request struct {
		Proposal         optimizer.Proposal `json:"proposal"`
		Intent           string             `json:"intent"`
		TargetDeployment string             `json:"target_deployment,omitempty"`
		// TargetEndpoint names an endpoint an InferCrane agent serves: the
		// agent measures every setup in the customer's cluster.
		TargetEndpoint string `json:"target_endpoint,omitempty"`
	}
	if !decodeMutationBody(w, r, &request) {
		return
	}
	if err := optimizer.ValidateProposal(request.Proposal); err != nil {
		writeError(w, http.StatusUnprocessableEntity, "invalid_optimization_proposal", err.Error())
		return
	}
	if err := validateCandidateEngineArgs(request.Proposal.Candidates); err != nil {
		writeError(w, http.StatusUnprocessableEntity, "invalid_optimization_proposal", err.Error())
		return
	}
	// A run that cannot measure its own limits would spend its whole
	// measurement time before rejecting every setup.
	if err := optimizer.ValidateMeasurable(request.Proposal.Input); err != nil {
		writeError(w, http.StatusUnprocessableEntity, "invalid_optimization_proposal", err.Error())
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	// The input digest covers the normalised input, so the eval set is
	// stored as it is looked up: trimmed and in lower case.
	request.Proposal.Input.QualityEvalSet = strings.ToLower(strings.TrimSpace(request.Proposal.Input.QualityEvalSet))
	// The run is built once, as it is stored (campaignRecord): the create
	// stores it and a retry is compared with it by the store's rule.
	proposalJSON, marshalErr := json.Marshal(request.Proposal)
	candidates, invalid := campaignCandidateRuns(request.Proposal)
	record := func(agentID, baselineKind string) domain.OptimizationCampaign {
		return campaignRecord(actor.TenantID, key, request.Proposal, proposalJSON, request.Intent, request.TargetDeployment, request.TargetEndpoint, agentID, baselineKind)
	}
	// answeredRetry answers a retried create of a run that already exists,
	// with that run, before anything that can change since is read again:
	// the Data registry, the eval set's upload, the migration's baseline,
	// the compute connection. A key reused for another request is a
	// conflict, as the store decides it.
	answeredRetry := func(agentID string) bool {
		if marshalErr != nil || invalid != "" {
			return false
		}
		existing, found, retryErr := a.retriedCampaign(r.Context(), record(agentID, ""), len(candidates))
		switch {
		case errors.Is(retryErr, domain.ErrConflict):
			writeError(w, http.StatusConflict, "idempotency_conflict", "idempotency key belongs to a different optimization proposal")
		case retryErr != nil:
			writeError(w, http.StatusInternalServerError, "internal", "optimization run could not be read")
		case found:
			_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "optimization_campaign.create", ResourceType: "optimization_campaign", ResourceName: existing.ID, Outcome: "succeeded"})
			w.Header().Set("Location", "/api/v1/optimization/campaigns/"+existing.ID)
			writeJSON(w, http.StatusOK, map[string]any{"campaign": optimizationCampaignResponse(a.servedCampaign(existing), a.campaignQualityInputs(r.Context(), actor.TenantID, existing)[existing.ID]), "created": false, "provider_mutation": false})
		default:
			return false
		}
		return true
	}
	// A run on an agent's endpoint is compared once its agent is read, below.
	if strings.TrimSpace(request.TargetEndpoint) == "" && answeredRetry("") {
		return
	}
	if request.Proposal.Input.ComputeConnectionID != "" && actor.ID != "bootstrap" {
		if a.ComputeConnections == nil {
			writeError(w, http.StatusConflict, "compute_connection_required", "optimization run storage cannot validate the selected compute connection")
			return
		}
		connection, connectionErr := a.ComputeConnections.Get(r.Context(), actor.TenantID, request.Proposal.Input.ComputeConnectionID)
		if errors.Is(connectionErr, domain.ErrNotFound) {
			writeError(w, http.StatusUnprocessableEntity, "compute_connection_not_found", "compute connection was not found in the active tenant")
			return
		}
		if connectionErr != nil {
			writeError(w, http.StatusInternalServerError, "internal", "compute connection could not be validated")
			return
		}
		if connection.Status != "verified" || connection.Provider != request.Proposal.Input.Provider || connection.Adapter != request.Proposal.Input.ProviderAdapter {
			writeError(w, http.StatusUnprocessableEntity, "compute_connection_mismatch", "optimization proposal is not bound to the active tenant compute connection")
			return
		}
		if refuseUnopenedConnectionLaunch(w, connection) {
			return
		}
	}
	if request.Intent == "" {
		request.Intent = optimizationcampaign.IntentNewEndpoint
	}
	if request.Intent != optimizationcampaign.IntentNewEndpoint && request.Intent != optimizationcampaign.IntentEvolveEndpoint {
		writeError(w, http.StatusUnprocessableEntity, "invalid_optimization_intent", "intent must be new_endpoint or evolve_endpoint")
		return
	}
	request.TargetDeployment, request.TargetEndpoint = strings.TrimSpace(request.TargetDeployment), strings.TrimSpace(request.TargetEndpoint)
	targets := boolCount(request.TargetDeployment != "") + boolCount(request.TargetEndpoint != "")
	if request.Intent == optimizationcampaign.IntentNewEndpoint && targets != 0 || request.Intent == optimizationcampaign.IntentEvolveEndpoint && targets != 1 {
		writeError(w, http.StatusUnprocessableEntity, "invalid_optimization_intent", "new_endpoint cannot name a target; evolve_endpoint requires target_deployment, or target_endpoint for an endpoint an agent serves")
		return
	}
	// The control plane deploys every setup of a run but an agent's, which
	// the agent starts in its own cluster.
	if request.TargetEndpoint == "" {
		if refused := a.proposalPrerequisiteRefusal(request.Proposal); refused != "" {
			writeError(w, http.StatusUnprocessableEntity, "prerequisite_not_configured", refused)
			return
		}
	}
	agentID := ""
	if request.TargetEndpoint != "" {
		var refused string
		if agentID, refused = a.agentRunTarget(r.Context(), actor.TenantID, request.TargetEndpoint, request.Proposal); refused != "" {
			writeError(w, http.StatusUnprocessableEntity, "invalid_agent_run", refused)
			return
		}
		if answeredRetry(agentID) {
			return
		}
	}
	// A declared live setup the proposal carries itself (an upgrade Proof on
	// an agent's endpoint) is checked here, as the proposal API checks one
	// it records. A diagnosed plan's was checked when it was planned.
	if setup := request.Proposal.Input.StartingSetup; setup != nil && setup.Endpoint != "" && (request.TargetEndpoint != "" || request.Proposal.Input.Diagnosis == nil) {
		if refused := proposalDeclaredSetup(request.Proposal, request.TargetEndpoint); refused != "" {
			writeError(w, http.StatusUnprocessableEntity, "invalid_declared_setup", refused)
			return
		}
	}
	// A registered eval set must still be kept, be for evaluation, and, for
	// a migration or a model change, hold graded answers (checkEvalSet).
	upgradesModel := request.Proposal.Upgrade != nil && request.Proposal.Upgrade.Kind == optimizer.UpgradeModel
	if !writeEvalSetRefusal(w, a.checkEvalSet(r.Context(), actor.TenantID, &request.Proposal.Input.QualityEvalSet, request.Proposal.Input.Migration != nil || upgradesModel)) {
		return
	}
	// A model change is judged on a task set. An agent keeps its eval sets
	// beside it, so its answers say which kind it used; the control plane
	// reads an uploaded one now.
	if upgrade := request.Proposal.Upgrade; upgrade != nil && upgrade.Kind == optimizer.UpgradeModel && request.TargetEndpoint == "" {
		if !a.validModelChangeTaskSet(w, r, actor.TenantID, request.Proposal.Input.QualityEvalSet) {
			return
		}
	}
	// A migration records its baseline's kind as it was checked here.
	migrationBaselineKind := ""
	if migration := request.Proposal.Input.Migration; migration != nil {
		if request.Intent != optimizationcampaign.IntentNewEndpoint {
			writeError(w, http.StatusUnprocessableEntity, "invalid_optimization_intent", "a migration Proof measures new owned setups; it cannot evolve a deployment")
			return
		}
		kind, valid := a.validMigrationCampaign(w, r, actor.TenantID, request.Proposal.Input)
		if !valid {
			return
		}
		migrationBaselineKind = kind
	}
	if marshalErr != nil || len(proposalJSON) > 1<<20 {
		writeError(w, http.StatusRequestEntityTooLarge, "proposal_too_large", "optimization proposal exceeds the one MiB storage boundary")
		return
	}
	if invalid != "" {
		writeError(w, http.StatusUnprocessableEntity, "invalid_optimization_proposal", invalid)
		return
	}
	campaign, created, err := store.CreateOptimizationCampaign(r.Context(), record(agentID, migrationBaselineKind), candidates)
	if errors.Is(err, domain.ErrConflict) {
		writeError(w, http.StatusConflict, "idempotency_conflict", "idempotency key belongs to a different optimization proposal")
		return
	}
	if errors.Is(err, optimizationcampaign.ErrTargetModelMismatch) {
		writeError(w, http.StatusUnprocessableEntity, "optimization_target_model_mismatch", err.Error())
		return
	}
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusUnprocessableEntity, "optimization_target_not_found", "the deployment or agent this run improves was not found in the active workspace")
		return
	}
	if err != nil {
		// The store's own error names no secret; it is what an operator needs.
		slog.Default().Error("optimization run could not be persisted", "tenant", actor.TenantID, "intent", request.Intent, "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "optimization run could not be persisted")
		return
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "optimization_campaign.create", ResourceType: "optimization_campaign", ResourceName: campaign.ID, Outcome: "succeeded"})
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	w.Header().Set("Location", "/api/v1/optimization/campaigns/"+campaign.ID)
	writeJSON(w, status, map[string]any{"campaign": optimizationCampaignResponse(a.servedCampaign(campaign), a.campaignQualityInputs(r.Context(), actor.TenantID, campaign)[campaign.ID]), "created": created, "provider_mutation": false})
}

// campaignCandidateRuns turns a validated proposal's setups into run rows. A
// non-empty message says which part could not be encoded.
func campaignCandidateRuns(proposal optimizer.Proposal) ([]domain.OptimizationCandidateRun, string) {
	candidates := make([]domain.OptimizationCandidateRun, 0, len(proposal.Candidates))
	for _, candidate := range proposal.Candidates {
		deployment, marshalErr := json.Marshal(candidate.Deployment)
		if marshalErr != nil {
			return nil, "setup deployment could not be encoded"
		}
		predictedFields := map[string]any{}
		if candidate.ModeledEvidence != nil {
			modeled, modeledErr := json.Marshal(candidate.ModeledEvidence)
			if modeledErr != nil || json.Unmarshal(modeled, &predictedFields) != nil {
				return nil, "modeled evidence could not be encoded"
			}
		}
		if candidate.ArtifactSeed != nil {
			predictedFields["candidate_kind"] = "publisher_optimized_checkpoint"
			predictedFields["technique"] = strings.ReplaceAll(candidate.ArtifactSeed.Tool, "-", "_") + "_quantization"
			predictedFields["artifact_seed"] = candidate.ArtifactSeed
			predictedFields["artifact_evidence_boundary"] = "publisher provenance only; performance and quality remain unmeasured"
		}
		predicted, marshalErr := json.Marshal(predictedFields)
		if marshalErr != nil {
			return nil, "setup planning evidence could not be encoded"
		}
		candidates = append(candidates, domain.OptimizationCandidateRun{ProposalCandidateID: candidate.ID, Rank: candidate.Rank, EvidenceState: string(candidate.EvidenceState), DeploymentSpecJSON: string(deployment), PredictedEvidenceJSON: string(predicted), ActualEvidenceJSON: `{}`})
	}
	return candidates, ""
}

func (a API) optimizationCampaign(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(optimizationCampaignStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "optimization run storage is not configured")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	campaign, err := store.OptimizationCampaign(r.Context(), actor.TenantID, r.PathValue("id"))
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "optimization run was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "optimization run could not be loaded")
		return
	}
	response := optimizationCampaignResponse(a.servedCampaign(campaign), a.campaignQualityInputs(r.Context(), actor.TenantID, campaign)[campaign.ID])
	response["spend"] = a.campaignSpend(r.Context(), actor.TenantID, campaign)
	writeJSON(w, http.StatusOK, map[string]any{"campaign": response})
}

// campaignSpendStore finds the replicas that served a campaign's candidates.
type campaignSpendStore interface {
	OptimizationReplicaSpans(context.Context, string, string, string, time.Time) ([]domain.ReplicaSpan, error)
}

// campaignSpend estimates one run's spend so far from each candidate's bound
// quote and replica lifetimes. A failed lookup leaves the spend unknown.
func (a API) campaignSpend(ctx context.Context, tenant string, campaign domain.OptimizationCampaign) optimizationcampaign.RunSpend {
	store, ok := a.Store.(campaignSpendStore)
	usage := make(map[string]optimizationcampaign.ReplicaUsage, len(campaign.Candidates))
	for _, candidate := range campaign.Candidates {
		deploymentName, revisionID, attributable := optimizationcampaign.CapacityTarget(campaign, candidate)
		if !ok || !attributable {
			usage[candidate.ID] = optimizationcampaign.ReplicaUsage{}
			continue
		}
		if deploymentName == "" && revisionID == "" {
			usage[candidate.ID] = optimizationcampaign.ReplicaUsage{Known: true}
			continue
		}
		spans, err := store.OptimizationReplicaSpans(ctx, tenant, deploymentName, revisionID, candidate.CreatedAt)
		usage[candidate.ID] = optimizationcampaign.ReplicaUsage{Spans: spans, Known: err == nil}
	}
	return optimizationcampaign.EstimateSpend(campaign, usage, time.Now())
}

// optimizationCampaignReport serves the customer outcome of one campaign: the
// baseline against the winning setup on cost, speed, and quality. It only
// reads tenant-scoped persisted evidence; missing inputs stay unknown. A
// finished run's report is signed with the passport signing key; without the
// key, or before the run finishes, the signature is null and the response
// says why.
// reportOptions are the facts every campaign report this control plane serves
// reads: on InferCrane Cloud, which sells managed compute, a report never
// states InferCrane's rate (optimizationreport.Evidence.ManagedCompute).
func (a API) reportOptions() optimizationreport.Options {
	return optimizationreport.Options{ManagedCompute: a.ManagedDeployments.Enabled}
}

func (a API) optimizationCampaignReport(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(optimizationreport.Store)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "optimization run reports are not configured")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	report, err := optimizationreport.Load(r.Context(), store, actor.TenantID, r.PathValue("id"), a.reportOptions())
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "optimization run was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "optimization run report could not be assembled")
		return
	}
	document, err := optimizationreport.Sign(report, a.PassportPrivateKey)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "report_signing_failed", "optimization run report could not be signed")
		return
	}
	writeJSON(w, http.StatusOK, document)
}

// optimizationBandStudy reads the caller's finished campaigns, one per load,
// as a verdict per load band. Every campaign is read inside the caller's
// workspace; one that is not there is not found.
func (a API) optimizationBandStudy(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(optimizationreport.Store)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "optimization run reports are not configured")
		return
	}
	var ids []string
	for _, id := range strings.Split(r.URL.Query().Get("campaigns"), ",") {
		if id = strings.TrimSpace(id); id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	study, err := optimizationreport.LoadBandStudy(r.Context(), store, actor.TenantID, ids, a.reportOptions())
	switch {
	case errors.Is(err, domain.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "an optimization run of the study was not found")
	case errors.Is(err, optimizationreport.ErrStudyMismatch):
		writeError(w, http.StatusUnprocessableEntity, "band_study_mismatch", err.Error())
	case err != nil:
		writeError(w, http.StatusInternalServerError, "internal", "the band study could not be assembled")
	default:
		writeJSON(w, http.StatusOK, study)
	}
}

// optimizationProofReport serves the Proof Report of the caller's finished
// runs: before and after per workload and load, signed by content digest
// once every run has finished. Every run is read inside the caller's
// workspace; one that is not there is not found. format=markdown and
// format=html return the same report rendered for print, as an attachment.
func (a API) optimizationProofReport(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(optimizationreport.Store)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "optimization run reports are not configured")
		return
	}
	query := r.URL.Query()
	format := query.Get("format")
	if format == "" {
		format = "json"
	}
	if format != "json" && format != "markdown" && format != "html" {
		writeError(w, http.StatusBadRequest, "invalid_request", "format must be json, markdown, or html")
		return
	}
	request := proofreport.Request{Title: query.Get("title"), PreparedFor: query.Get("prepared_for"), CampaignIDs: strings.Split(query.Get("campaigns"), ",")}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	report, err := proofreport.Load(r.Context(), store, actor.TenantID, request, a.reportOptions())
	switch {
	case errors.Is(err, proofreport.ErrInvalidRequest):
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	case errors.Is(err, domain.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "an optimization run of the report was not found")
		return
	case errors.Is(err, optimizationreport.ErrVerdictsUnread):
		writeError(w, http.StatusServiceUnavailable, "migration_verdicts_unreadable", "a run's migration verdicts could not be read, so the proof report is not assembled; try again")
		return
	case err != nil:
		writeError(w, http.StatusInternalServerError, "internal", "the proof report could not be assembled")
		return
	}
	document, err := proofreport.Sign(report, a.PassportPrivateKey)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "report_signing_failed", "the proof report could not be signed")
		return
	}
	var body []byte
	switch format {
	case "json":
		writeJSON(w, http.StatusOK, document)
		return
	case "markdown":
		body = proofreport.Markdown(document)
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="proof-report.md"`)
	default:
		if body, err = proofreport.HTML(document); err != nil {
			writeError(w, http.StatusInternalServerError, "internal", "the proof report could not be rendered")
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="proof-report.html"`)
		// The page is self-contained: nothing may load, run, or frame it.
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; sandbox")
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func (a API) acceleratorLabCapabilities(w http.ResponseWriter, _ *http.Request) {
	catalog := a.AcceleratorLabCatalog
	if catalog.Version == "" {
		catalog = acceleratorlab.DefaultCapabilityCatalog()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"version":      catalog.Version,
		"configured":   a.AcceleratorLabEnabled,
		"capabilities": catalog.Capabilities,
		"boundary":     "registered adapters are not performance or capacity claims; every run requires exact-target evidence",
	})
}

func (a API) runAcceleratorLab(w http.ResponseWriter, r *http.Request) {
	if !a.AcceleratorLabEnabled {
		writeError(w, http.StatusServiceUnavailable, "accelerator_lab_unavailable", "Accelerator Lab is not configured on this control plane")
		return
	}
	var request acceleratorlab.Request
	if !decodeMutationBody(w, r, &request) {
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	request.TenantID = actor.TenantID
	now := time.Now().UTC()
	if !request.Policy.AuthorizedUntil.After(now) || request.Policy.AuthorizedUntil.After(now.Add(24*time.Hour)) {
		writeError(w, http.StatusUnprocessableEntity, "accelerator_lab_authority_invalid", "authorized_until must be in the future and within 24 hours")
		return
	}
	validated, digest, err := acceleratorlab.ValidateRequest(request)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "accelerator_lab_request_invalid", err.Error())
		return
	}
	catalog := a.AcceleratorLabCatalog
	if catalog.Version == "" {
		writeError(w, http.StatusServiceUnavailable, "accelerator_lab_unavailable", "Accelerator Lab worker capabilities are unavailable")
		return
	}
	if err = catalog.ValidateRequest(validated); err != nil {
		writeError(w, http.StatusUnprocessableEntity, "accelerator_lab_capability_unavailable", err.Error())
		return
	}
	encoded, _ := json.Marshal(validated)
	operation, _, err := a.Store.EnqueueOperation(r.Context(), domain.Operation{
		TenantID: actor.TenantID, Kind: acceleratorlab.ExecuteKind, ResourceType: acceleratorLabResourceType, ResourceName: validated.CampaignID,
		IdempotencyKey: "accelerator-lab:" + digest, RequestJSON: string(encoded), MaxAttempts: 20,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "accelerator_lab_enqueue_failed", "accelerator qualification could not be queued")
		return
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "accelerator_lab.run", ResourceType: acceleratorLabResourceType, ResourceName: validated.CampaignID, Outcome: "queued"})
	writeJSON(w, http.StatusAccepted, map[string]any{"operation": operationResponse(operation), "input_digest": digest, "provider_mutation": false, "automatic_promotion": false})
}

func (a API) optimizationCampaigns(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(optimizationCampaignStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "optimization run storage is not configured")
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	campaigns, err := store.OptimizationCampaigns(r.Context(), actor.TenantID, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "optimization runs could not be listed")
		return
	}
	data := make([]map[string]any, 0, len(campaigns))
	quality := a.campaignQualityInputs(r.Context(), actor.TenantID, campaigns...)
	for _, campaign := range campaigns {
		data = append(data, optimizationCampaignResponse(a.servedCampaign(campaign), quality[campaign.ID]))
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data})
}

func (a API) approveOptimizationCampaign(w http.ResponseWriter, r *http.Request) {
	if a.OptimizationCosts == nil {
		writeError(w, http.StatusServiceUnavailable, "optimization_execution_unavailable", "optimization execution requires the AIPerf worker; planning remains available")
		return
	}
	store, ok := a.Store.(optimizationCampaignStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "optimization run storage is not configured")
		return
	}
	var request struct {
		MaxCostUSD       float64 `json:"max_cost_usd"`
		ExpiresInSeconds int     `json:"expires_in_seconds"`
	}
	if !decodeMutationBody(w, r, &request) {
		return
	}
	if request.ExpiresInSeconds < 60 || request.ExpiresInSeconds > 86400 {
		writeError(w, http.StatusUnprocessableEntity, "invalid_approval", "expires_in_seconds must be between 60 and 86400")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	expiresAt := time.Now().UTC().Add(time.Duration(request.ExpiresInSeconds) * time.Second).Truncate(time.Second)
	approved, failure := a.approveCampaign(r.Context(), store, actor, r.PathValue("id"), request.MaxCostUSD, expiresAt)
	if failure != nil {
		writeError(w, failure.status, failure.code, failure.message)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"campaign": optimizationCampaignResponse(a.servedCampaign(approved.campaign), a.campaignQualityInputs(r.Context(), actor.TenantID, approved.campaign)[approved.campaign.ID]), "execution": "queued", "operation": operationResponse(approved.operation), "provider_mutation": false, "machine_replacements_covered": approved.replacementsCovered})
}

type campaignApproval struct {
	campaign            domain.OptimizationCampaign
	operation           domain.Operation
	replacementsCovered int
}

type campaignFailure struct {
	status        int
	code, message string
}

// approveCampaign authorizes a run's spend cap against each setup's current
// price, records the approval, and queues execution. A person's approval and
// Stay optimized's opt-in auto-run both go through it.
func (a API) approveCampaign(ctx context.Context, store optimizationCampaignStore, actor domain.Principal, id string, maxCostUSD float64, expiresAt time.Time) (campaignApproval, *campaignFailure) {
	pending, err := store.OptimizationCampaign(ctx, actor.TenantID, id)
	if errors.Is(err, domain.ErrNotFound) {
		return campaignApproval{}, &campaignFailure{http.StatusNotFound, "not_found", "optimization run was not found"}
	}
	if err != nil {
		return campaignApproval{}, &campaignFailure{http.StatusInternalServerError, "internal", "optimization run could not be loaded for cost authorization"}
	}
	if len(pending.Candidates) == 0 {
		return campaignApproval{}, &campaignFailure{http.StatusConflict, "campaign_state_conflict", "optimization run has no bounded setups"}
	}
	perCandidateBudget := maxCostUSD / float64(len(pending.Candidates))
	// Each setup's share must cover its machines until the approval ends.
	// Whatever is left pays for replacing machines lost mid-run; the response
	// says how many lost machines per setup the cap covers.
	replacementsCovered := optimizationcampaign.MaxMachineReplacements
	for _, candidate := range pending.Candidates {
		if optimizationcampaign.AgentRun(pending) {
			// An agent measures each setup on the customer's own GPUs;
			// InferCrane buys no machine, so there is no price to source.
			// The approval still bounds how long the run may measure.
			break
		}
		var draft optimizer.DeploymentDraft
		if json.Unmarshal([]byte(candidate.DeploymentSpecJSON), &draft) != nil {
			return campaignApproval{}, &campaignFailure{http.StatusUnprocessableEntity, "optimization_candidate_invalid", "a setup's deployment specification is invalid"}
		}
		if computeErr := a.validateOptimizationCompute(ctx, actor, draft); computeErr != nil {
			return campaignApproval{}, &campaignFailure{http.StatusConflict, "compute_connection_required", computeErr.Error()}
		}
		covered, costErr := optimizationcampaign.AuthorizeCostCoverage(ctx, a.OptimizationCosts, actor.TenantID, draft, optimizationcampaign.Budget{MaxCostUSD: perCandidateBudget, ExpiresAt: expiresAt}, time.Now().UTC())
		if costErr != nil {
			return campaignApproval{}, &campaignFailure{http.StatusUnprocessableEntity, "optimization_cost_authority_rejected", costErr.Error()}
		}
		replacementsCovered = min(replacementsCovered, covered)
	}
	campaign, err := store.ApproveOptimizationCampaign(ctx, actor.TenantID, id, actor.Name, maxCostUSD, expiresAt)
	if errors.Is(err, domain.ErrNotFound) {
		return campaignApproval{}, &campaignFailure{http.StatusNotFound, "not_found", "optimization run was not found"}
	}
	if errors.Is(err, domain.ErrConflict) {
		return campaignApproval{}, &campaignFailure{http.StatusConflict, "campaign_state_conflict", "optimization run cannot be approved from its current state"}
	}
	if err != nil {
		return campaignApproval{}, &campaignFailure{http.StatusUnprocessableEntity, "invalid_approval", err.Error()}
	}
	candidateIDs := make([]string, 0, len(campaign.Candidates))
	for _, candidate := range campaign.Candidates {
		candidateIDs = append(candidateIDs, candidate.ID)
	}
	executionRequest, _ := json.Marshal(optimizationcampaign.ExecuteRequest{TenantID: actor.TenantID, CampaignID: campaign.ID, Candidates: candidateIDs})
	operation, _, err := a.Store.EnqueueOperation(ctx, domain.Operation{TenantID: actor.TenantID, Kind: optimizationcampaign.ExecuteKind, ResourceType: "optimization_campaign", ResourceName: campaign.ID, IdempotencyKey: "optimization-execute:" + campaign.ID, RequestJSON: string(executionRequest), MaxAttempts: 2000})
	if err != nil {
		return campaignApproval{}, &campaignFailure{http.StatusInternalServerError, "optimization_execution_enqueue_failed", "run was approved but durable execution could not be queued; retry the same approval"}
	}
	_ = a.Store.Audit(context.WithoutCancel(ctx), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "optimization_campaign.approve", ResourceType: "optimization_campaign", ResourceName: campaign.ID, Outcome: "succeeded"})
	return campaignApproval{campaign: campaign, operation: operation, replacementsCovered: replacementsCovered}, nil
}

func (a API) cancelOptimizationCampaign(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(optimizationCampaignStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "optimization run storage is not configured")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	campaign, err := store.CancelOptimizationCampaign(r.Context(), actor.TenantID, r.PathValue("id"))
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "optimization run was not found")
		return
	}
	if errors.Is(err, domain.ErrConflict) {
		writeError(w, http.StatusConflict, "campaign_state_conflict", "rolled-out, observed, or cleaned runs cannot be cancelled")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "optimization run could not be cancelled")
		return
	}
	candidateIDs := make([]string, 0, len(campaign.Candidates))
	for _, candidate := range campaign.Candidates {
		candidateIDs = append(candidateIDs, candidate.ID)
	}
	cleanupRequest, _ := json.Marshal(optimizationcampaign.ExecuteRequest{TenantID: actor.TenantID, CampaignID: campaign.ID, Candidates: candidateIDs})
	cleanup, _, err := a.Store.EnqueueOperation(r.Context(), domain.Operation{TenantID: actor.TenantID, Kind: optimizationcampaign.CleanupKind, ResourceType: "optimization_campaign", ResourceName: campaign.ID, IdempotencyKey: "optimization-cleanup:" + campaign.ID, RequestJSON: string(cleanupRequest), MaxAttempts: 1000})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "optimization_cleanup_enqueue_failed", "run cancellation was persisted but durable cleanup could not be queued; retry cancellation")
		return
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "optimization_campaign.cancel", ResourceType: "optimization_campaign", ResourceName: campaign.ID, Outcome: "succeeded"})
	writeJSON(w, http.StatusAccepted, map[string]any{"campaign": optimizationCampaignResponse(a.servedCampaign(campaign), a.campaignQualityInputs(r.Context(), actor.TenantID, campaign)[campaign.ID]), "cleanup_operation": operationResponse(cleanup)})
}

func (a API) activateOptimizationCampaign(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(optimizationCampaignStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "optimization run storage is not configured")
		return
	}
	var request struct {
		CandidateID string `json:"candidate_id"`
	}
	if !decodeMutationBody(w, r, &request) {
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	campaign, err := store.OptimizationCampaign(r.Context(), actor.TenantID, r.PathValue("id"))
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "optimization run was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "optimization run could not be loaded")
		return
	}
	var selected domain.OptimizationCandidateRun
	for _, candidate := range campaign.Candidates {
		if candidate.ID == request.CandidateID {
			selected = candidate
			break
		}
	}
	expected := optimizationcampaign.CandidateQualified
	if campaign.Intent == optimizationcampaign.IntentEvolveEndpoint {
		expected = optimizationcampaign.CandidateGuardPassed
	}
	if selected.ID == "" {
		writeError(w, http.StatusNotFound, "candidate_not_found", "setup was not found in this run")
		return
	}
	if selected.State != expected && selected.State != optimizationcampaign.CandidatePromoted && selected.State != optimizationcampaign.CandidateObserved {
		writeError(w, http.StatusConflict, "candidate_not_qualified", "setup must reach the run's measured proof boundary before activation")
		return
	}
	if selected.State == optimizationcampaign.CandidatePromoted || selected.State == optimizationcampaign.CandidateObserved {
		writeJSON(w, http.StatusOK, map[string]any{"campaign": optimizationCampaignResponse(a.servedCampaign(campaign), a.campaignQualityInputs(r.Context(), actor.TenantID, campaign)[campaign.ID]), "activation": "already_completed", "automatic_promotion": false})
		return
	}
	if campaign.ApprovalExpiresAt == nil || !campaign.ApprovalExpiresAt.After(time.Now().UTC()) {
		writeError(w, http.StatusConflict, "optimization_approval_expired", "run approval expired; setup cannot be activated")
		return
	}
	payload, _ := json.Marshal(optimizationcampaign.ActivateRequest{TenantID: actor.TenantID, CampaignID: campaign.ID, CandidateID: selected.ID, Actor: actor.Name})
	operation, _, err := a.Store.EnqueueOperation(r.Context(), domain.Operation{TenantID: actor.TenantID, Kind: optimizationcampaign.ActivateKind, ResourceType: "optimization_campaign", ResourceName: campaign.ID, IdempotencyKey: "optimization-activate:" + campaign.ID + ":" + selected.ID, RequestJSON: string(payload), MaxAttempts: 240})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "optimization_activation_enqueue_failed", "qualified setup activation could not be queued; retry the same request")
		return
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "optimization_campaign.activate", ResourceType: "optimization_campaign", ResourceName: campaign.ID, Outcome: "succeeded"})
	writeJSON(w, http.StatusAccepted, map[string]any{"campaign": optimizationCampaignResponse(a.servedCampaign(campaign), a.campaignQualityInputs(r.Context(), actor.TenantID, campaign)[campaign.ID]), "activation_operation": operationResponse(operation), "automatic_promotion": false})
}

func optimizationCampaignResponse(campaign domain.OptimizationCampaign, quality campaignQualityInputs) map[string]any {
	recorded, recordedOK := readCampaignProposal(campaign.ProposalJSON)
	candidates := make([]map[string]any, 0, len(campaign.Candidates))
	labels := optimizationcampaign.CandidateLabels(campaign)
	control, hasControl := optimizationcampaign.CampaignControl(campaign)
	for _, candidate := range campaign.Candidates {
		targetEndpoint := campaign.TargetDeployment
		if campaign.Intent == optimizationcampaign.IntentNewEndpoint {
			var draft optimizer.DeploymentDraft
			if json.Unmarshal([]byte(candidate.DeploymentSpecJSON), &draft) == nil {
				targetEndpoint = draft.Name
			}
		}
		view := map[string]any{"id": candidate.ID, "proposal_candidate_id": candidate.ProposalCandidateID, "rank": candidate.Rank, "state": candidate.State, "evidence_state": candidate.EvidenceState, "target_endpoint": targetEndpoint, "deployment_spec": json.RawMessage(candidate.DeploymentSpecJSON), "predicted_evidence": json.RawMessage(candidate.PredictedEvidenceJSON), "actual_evidence": json.RawMessage(candidate.ActualEvidenceJSON), "deployment_name": candidate.DeploymentName, "revision_id": candidate.RevisionID, "benchmark_id": candidate.BenchmarkID, "quality_evidence_id": candidate.QualityEvidenceID, "lab_evaluation_id": candidate.LabEvaluationID, "release_guard_evaluation_id": candidate.ReleaseGuardEvaluationID, "optimized_artifact_id": candidate.OptimizedArtifactID, "failure_code": candidate.FailureCode, "quality": candidateQuality(campaign, candidate, quality), "created_at": candidate.CreatedAt, "updated_at": candidate.UpdatedAt, "label": labels[candidate.ID], "control": hasControl && control.ID == candidate.ID, "state_entered_at": optimizationcampaign.DecodeStateEnteredAt(candidate.StateEnteredAtJSON), "measurement": candidateMeasurement(candidate), "machine_replacements": optimizationcampaign.MachineReplacementsUsed(optimizationcampaign.DecodeMachineReplacements(candidate.MachineReplacementsJSON))}
		if reason := recorded.Reasons[candidate.ProposalCandidateID]; reason != nil {
			view["reason"] = reason
		}
		var row *domain.QualityEvidence
		if evidence, found := quality.evidence[candidate.QualityEvidenceID]; found {
			row = &evidence
		}
		if made := optimizationreport.CandidateTechnique(campaign, candidate, row, quality.migrationReading(candidate)); made != nil {
			view["technique"] = made
		}
		candidates = append(candidates, view)
	}
	proofBoundary := "modeled evidence cannot qualify; measured benchmark, quality, and cost evidence are required before human activation"
	if campaign.Intent == optimizationcampaign.IntentEvolveEndpoint {
		proofBoundary = "modeled evidence cannot qualify; measured benchmark, quality, cost, and Release Guard evidence are required before human promotion"
	}
	response := map[string]any{"progress": optimizationcampaign.Progress(campaign, time.Now()), "id": campaign.ID, "input_digest": campaign.InputDigest, "model_identity": campaign.ModelIdentity, "objective": campaign.Objective, "source": campaign.Source, "intent": campaign.Intent, "target_deployment": campaign.TargetDeployment, "target_endpoint": nullableText(campaign.TargetEndpoint), "agent_id": nullableText(campaign.AgentID), "state": campaign.State, "max_candidates": campaign.MaxCandidates, "approved_max_cost_usd": campaign.ApprovedMaxCostUSD, "approval_expires_at": campaign.ApprovalExpiresAt, "approved_by": campaign.ApprovedBy, "approved_at": campaign.ApprovedAt, "cancel_requested": campaign.CancelRequested, "failure_code": campaign.FailureCode, "created_at": campaign.CreatedAt, "updated_at": campaign.UpdatedAt, "candidates": candidates, "proof_boundary": proofBoundary}
	if origin, proposed := continualoptimizer.DecodeOrigin(campaign.OriginJSON); proposed {
		response["origin"] = origin
	}
	if recordedOK {
		response["warnings"] = recorded.Warnings
		if recorded.Workload != nil {
			response["workload"] = recorded.Workload
		}
		if recorded.Diagnosis != nil {
			response["diagnosis"] = recorded.Diagnosis
		}
		if recorded.Migration != nil {
			response["migration"] = campaignMigrationView{MigrationBaseline: *recorded.Migration, BaselineKind: campaignBaselineKind(campaign)}
		}
	}
	return response
}

// campaignMigrationView is a migration campaign's baseline as its proposal
// recorded it, with the kind the campaign recorded when it was created.
type campaignMigrationView struct {
	optimizer.MigrationBaseline
	BaselineKind string `json:"baseline_kind"`
}

// migrationBaselineUnknown is the baseline kind of a migration campaign
// created before the kind was recorded. It is not read from the binding the
// campaign names, which may have changed since.
const migrationBaselineUnknown = "unknown"

func campaignBaselineKind(campaign domain.OptimizationCampaign) string {
	if campaign.MigrationBaselineKind == "" {
		return migrationBaselineUnknown
	}
	return campaign.MigrationBaselineKind
}

// campaignDiagnosisView is the diagnosis plan recorded on a campaign's
// immutable proposal, with the monitoring window it was read from. It says
// why each setup was chosen, not how it performed.
type campaignDiagnosisView struct {
	optimizer.DiagnosisPlan
	WindowStart time.Time `json:"window_start"`
	WindowEnd   time.Time `json:"window_end"`
}

// candidateMeasurement is a candidate's live interleaved measurement with its
// turn counter, or nil before the candidate started measuring.
func candidateMeasurement(candidate domain.OptimizationCandidateRun) map[string]any {
	progress, ok := optimizationcampaign.DecodeMeasurementProgress(candidate.MeasurementProgressJSON)
	if !ok {
		return nil
	}
	var current any
	if run, running := progress.Current(); running {
		current = run
	}
	return map[string]any{"method": progress.Method, "started_at": progress.StartedAt, "updated_at": progress.UpdatedAt, "turns_planned": progress.TurnsPlanned, "warmups_planned": progress.WarmupsPlanned, "turns_done": progress.TurnsDone(), "current": current, "runs": progress.Runs}
}

// campaignWorkloadView is the load a campaign's immutable proposal bound it
// to: the customer's recorded Replay (customer_observed, with its shape
// digest as fingerprint), the public prior, or a reviewed synthetic profile.
// It states what the campaign was asked to replay, not what was measured.
type campaignWorkloadView struct {
	Source      string `json:"source"`
	Fingerprint string `json:"fingerprint"`
	Profile     string `json:"profile"`
}

type campaignProposalView struct {
	Warnings  []string
	Workload  *campaignWorkloadView
	Diagnosis *campaignDiagnosisView
	// Migration names the baseline a migration campaign would replace.
	Migration *optimizer.MigrationBaseline
	// Reasons maps a proposal candidate ID to why it was proposed.
	Reasons map[string]*optimizer.CandidateReason
}

// readCampaignProposal reads the warnings and bound workload recorded on a
// campaign's immutable proposal. It reports false when the stored proposal
// cannot be decoded, so the response omits both rather than claiming there
// were no warnings or no workload. Workload stays nil when the proposal
// recorded no workload source.
func readCampaignProposal(proposalJSON string) (campaignProposalView, bool) {
	var proposal struct {
		Warnings []string `json:"warnings"`
		Input    struct {
			WorkloadProfile     string                       `json:"workload_profile"`
			WorkloadSource      string                       `json:"workload_source"`
			WorkloadFingerprint string                       `json:"workload_fingerprint"`
			Diagnosis           *optimizer.Diagnosis         `json:"diagnosis"`
			Migration           *optimizer.MigrationBaseline `json:"migration"`
		} `json:"input"`
		Diagnosis  *optimizer.DiagnosisPlan `json:"diagnosis"`
		Candidates []struct {
			ID     string                     `json:"id"`
			Reason *optimizer.CandidateReason `json:"reason"`
		} `json:"candidates"`
	}
	if json.Unmarshal([]byte(proposalJSON), &proposal) != nil {
		return campaignProposalView{}, false
	}
	view := campaignProposalView{Warnings: proposal.Warnings, Reasons: map[string]*optimizer.CandidateReason{}, Migration: proposal.Input.Migration}
	for _, candidate := range proposal.Candidates {
		if candidate.Reason != nil {
			view.Reasons[candidate.ID] = candidate.Reason
		}
	}
	if proposal.Diagnosis != nil && proposal.Input.Diagnosis != nil {
		view.Diagnosis = &campaignDiagnosisView{DiagnosisPlan: *proposal.Diagnosis, WindowStart: proposal.Input.Diagnosis.WindowStart, WindowEnd: proposal.Input.Diagnosis.WindowEnd}
	}
	if view.Warnings == nil {
		view.Warnings = []string{}
	}
	if source := proposal.Input.WorkloadSource; source != "" {
		view.Workload = &campaignWorkloadView{Source: source, Fingerprint: proposal.Input.WorkloadFingerprint, Profile: proposal.Input.WorkloadProfile}
	}
	return view, true
}

func (a API) createOptimizedArtifact(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(optimizedArtifactStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "optimized artifact storage is not configured")
		return
	}
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" || len(key) > 128 {
		writeError(w, http.StatusBadRequest, "invalid_idempotency_key", "Idempotency-Key is required and must not exceed 128 characters")
		return
	}
	var plan optimizedartifact.Plan
	if !decodeMutationBody(w, r, &plan) {
		return
	}
	if err := optimizedartifact.ValidatePlan(plan); err != nil {
		writeError(w, http.StatusUnprocessableEntity, "invalid_optimized_artifact_plan", err.Error())
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	artifact, created, err := store.CreateOptimizedArtifact(r.Context(), actor.TenantID, key, plan)
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "base_artifact_not_found", "base model artifact was not found")
		return
	}
	if errors.Is(err, domain.ErrConflict) {
		writeError(w, http.StatusConflict, "idempotency_conflict", "idempotency key belongs to another optimized artifact plan")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "optimized artifact plan could not be persisted")
		return
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "optimized_artifact.plan", ResourceType: "optimized_artifact", ResourceName: artifact.ID, Outcome: "succeeded"})
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	w.Header().Set("Location", "/api/v1/optimized-artifacts/"+artifact.ID)
	writeJSON(w, status, map[string]any{"artifact": optimizedArtifactResponse(artifact), "created": created, "builder_execution": "external_not_started"})
}

func (a API) optimizedArtifacts(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(optimizedArtifactStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "optimized artifact storage is not configured")
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	rows, err := store.OptimizedArtifacts(r.Context(), actor.TenantID, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "optimized artifacts could not be listed")
		return
	}
	data := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		data = append(data, optimizedArtifactResponse(row))
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data})
}

func (a API) getOptimizedArtifact(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(optimizedArtifactStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "optimized artifact storage is not configured")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	row, _, err := store.OptimizedArtifact(r.Context(), actor.TenantID, r.PathValue("id"))
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "optimized artifact was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "optimized artifact could not be loaded")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"artifact": optimizedArtifactResponse(row)})
}

func (a API) beginOptimizedArtifactBuild(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(optimizedArtifactStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "optimized artifact storage is not configured")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	row, err := store.BeginOptimizedArtifactBuild(r.Context(), actor.TenantID, r.PathValue("id"))
	writeOptimizedArtifactMutation(w, row, err)
}

func (a API) attestOptimizedArtifact(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(optimizedArtifactStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "optimized artifact storage is not configured")
		return
	}
	var request struct {
		State       string                        `json:"state"`
		Attestation optimizedartifact.Attestation `json:"attestation"`
	}
	if !decodeMutationBody(w, r, &request) {
		return
	}
	if err := optimizedartifact.ValidateAttestation(request.State, request.Attestation); err != nil {
		writeError(w, http.StatusUnprocessableEntity, "invalid_build_attestation", err.Error())
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	row, err := store.AttestOptimizedArtifact(r.Context(), actor.TenantID, r.PathValue("id"), request.State, request.Attestation)
	writeOptimizedArtifactMutation(w, row, err)
}

func (a API) qualifyOptimizedArtifact(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(optimizedArtifactStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "optimized artifact storage is not configured")
		return
	}
	var request struct {
		QualityEvidenceID string `json:"quality_evidence_id"`
		CandidateRunID    string `json:"candidate_run_id"`
	}
	if !decodeMutationBody(w, r, &request) {
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	row, err := store.QualifyOptimizedArtifact(r.Context(), actor.TenantID, r.PathValue("id"), request.CandidateRunID, request.QualityEvidenceID)
	writeOptimizedArtifactMutation(w, row, err)
}

func writeOptimizedArtifactMutation(w http.ResponseWriter, row domain.OptimizedArtifact, err error) {
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "optimized artifact or evidence was not found")
		return
	}
	if errors.Is(err, domain.ErrConflict) {
		writeError(w, http.StatusConflict, "optimized_artifact_state_conflict", "optimized artifact cannot transition from its current state or evidence is not passing")
		return
	}
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "invalid_optimized_artifact_transition", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"artifact": optimizedArtifactResponse(row)})
}

func optimizedArtifactResponse(row domain.OptimizedArtifact) map[string]any {
	return map[string]any{"id": row.ID, "input_digest": row.InputDigest, "base_model_artifact_id": row.BaseModelArtifactID, "kind": row.Kind, "format": row.Format, "tool": row.Tool, "tool_version": row.ToolVersion, "algorithm": row.Algorithm, "builder_image_digest": row.BuilderImageDigest, "calibration_digest": row.CalibrationDigest, "license_spdx": row.LicenseSPDX, "configuration": json.RawMessage(row.ConfigurationJSON), "hardware_constraints": json.RawMessage(row.HardwareConstraintsJSON), "requires_quality_review": row.RequiresQualityReview, "state": row.State, "evidence_state": row.EvidenceState, "output_repository": row.OutputRepository, "output_immutable_revision": row.OutputImmutableRevision, "output_digest": row.OutputDigest, "build_evidence": json.RawMessage(row.BuildEvidenceJSON), "quality_evidence_id": row.QualityEvidenceID, "failure_code": row.FailureCode, "created_at": row.CreatedAt, "updated_at": row.UpdatedAt, "execution_boundary": "builder runs outside the InferCrane control-plane process"}
}

func (a API) environments(w http.ResponseWriter, r *http.Request) {
	store, ok := a.endpointResources()
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "endpoint resources are not supported by this store")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	items, err := store.EnvironmentsForTenant(r.Context(), actor.TenantID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "environments could not be listed")
		return
	}
	data := make([]map[string]any, 0, len(items))
	for _, item := range items {
		data = append(data, environmentResponse(item))
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data})
}

func (a API) createEnvironment(w http.ResponseWriter, r *http.Request) {
	store, ok := a.endpointResources()
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "endpoint resources are not supported by this store")
		return
	}
	var request struct {
		Name   string          `json:"name"`
		Policy json.RawMessage `json:"policy"`
	}
	if !decodeMutationBody(w, r, &request) {
		return
	}
	if len(request.Policy) == 0 {
		request.Policy = json.RawMessage(`{}`)
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	item, err := store.CreateEnvironment(r.Context(), actor.TenantID, domain.Environment{Name: request.Name, PolicyJSON: string(request.Policy)})
	if writeEndpointMutationError(w, err) {
		return
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "environment.create", ResourceType: "environment", ResourceName: item.Name, Outcome: "succeeded"})
	writeJSON(w, http.StatusCreated, map[string]any{"environment": environmentResponse(item)})
}

func (a API) stageEnvironmentPromotion(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(environmentPromotionStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "environment promotion is not configured")
		return
	}
	var request struct {
		SourceEndpoint      string `json:"source_endpoint"`
		DestinationEndpoint string `json:"destination_endpoint"`
		IdempotencyKey      string `json:"idempotency_key"`
	}
	if !decodeMutationBody(w, r, &request) {
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	promotion, created, err := store.StageEnvironmentPromotion(r.Context(), actor.TenantID, request.SourceEndpoint, request.DestinationEndpoint, request.IdempotencyKey)
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", err.Error())
		return
	}
	if errors.Is(err, domain.ErrConflict) {
		writeError(w, http.StatusConflict, "promotion_conflict", err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "validation_failed", err.Error())
		return
	}
	refresh := a.refreshEndpoints(r.Context())
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "environment_promotion.stage", ResourceType: "endpoint", ResourceName: request.DestinationEndpoint, Outcome: "succeeded"})
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, map[string]any{"promotion": map[string]any{"id": promotion.ID, "source_endpoint_id": promotion.SourceEndpointID, "source_plan_id": promotion.SourcePlanID, "destination_endpoint_id": promotion.DestinationEndpointID, "destination_plan_id": promotion.DestinationPlanID, "idempotency_key": promotion.IdempotencyKey, "created_at": promotion.CreatedAt}, "created": created, "state": "candidate_staged", "activation": "requires_destination_release_guard_pass", "route_refresh": refresh})
}

func (a API) logicalModels(w http.ResponseWriter, r *http.Request) {
	store, ok := a.endpointResources()
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "endpoint resources are not supported by this store")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	items, err := store.LogicalModelsForTenant(r.Context(), actor.TenantID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "logical models could not be listed")
		return
	}
	data := make([]map[string]any, 0, len(items))
	for _, item := range items {
		data = append(data, logicalModelResponse(item))
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data})
}

func (a API) createLogicalModel(w http.ResponseWriter, r *http.Request) {
	store, ok := a.endpointResources()
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "endpoint resources are not supported by this store")
		return
	}
	var request struct {
		Name, Description string
	}
	if !decodeMutationBody(w, r, &request) {
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	item, err := store.CreateLogicalModel(r.Context(), actor.TenantID, domain.LogicalModel{Name: request.Name, Description: request.Description})
	if writeEndpointMutationError(w, err) {
		return
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "logical_model.create", ResourceType: "logical_model", ResourceName: item.Name, Outcome: "succeeded"})
	writeJSON(w, http.StatusCreated, map[string]any{"logical_model": logicalModelResponse(item)})
}

func (a API) endpoints(w http.ResponseWriter, r *http.Request) {
	store, ok := a.endpointResources()
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "endpoint resources are not supported by this store")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	list := store.EndpointsForTenant
	// Optimization candidates are measured directly against their replicas;
	// the endpoint each new deployment gets is not one the customer created.
	if listed, ok := a.Store.(interface {
		CustomerEndpointsForTenant(context.Context, string) ([]domain.Endpoint, error)
	}); ok {
		list = listed.CustomerEndpointsForTenant
	}
	items, err := list(r.Context(), actor.TenantID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "endpoints could not be listed")
		return
	}
	data := make([]map[string]any, 0, len(items))
	for _, item := range items {
		data = append(data, endpointResponse(item))
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data})
}

func (a API) createEndpoint(w http.ResponseWriter, r *http.Request) {
	store, ok := a.endpointResources()
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "endpoint resources are not supported by this store")
		return
	}
	var request struct {
		Name         string `json:"name"`
		LogicalModel string `json:"logical_model"`
		Environment  string `json:"environment"`
	}
	if !decodeMutationBody(w, r, &request) {
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	model, err := store.LogicalModelForTenant(r.Context(), actor.TenantID, request.LogicalModel)
	if err != nil {
		writeEndpointMutationError(w, err)
		return
	}
	environment, err := store.EnvironmentForTenant(r.Context(), actor.TenantID, request.Environment)
	if err != nil {
		writeEndpointMutationError(w, err)
		return
	}
	item, err := store.CreateEndpoint(r.Context(), actor.TenantID, domain.Endpoint{Name: request.Name, LogicalModelID: model.ID, EnvironmentID: environment.ID})
	if writeEndpointMutationError(w, err) {
		return
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "endpoint.create", ResourceType: "endpoint", ResourceName: item.Name, Outcome: "succeeded"})
	writeJSON(w, http.StatusCreated, map[string]any{"endpoint": endpointResponse(item)})
}

func (a API) adoptEndpoint(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(adoptionStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "endpoint adoption is not supported by this store")
		return
	}
	var request struct {
		Name               string `json:"name"`
		LogicalModel       string `json:"logical_model"`
		UpstreamModel      string `json:"upstream_model"`
		URL                string `json:"url"`
		Source             string `json:"source"`
		OwnershipMode      string `json:"ownership_mode"`
		Runtime            string `json:"runtime"`
		Discover           bool   `json:"discover,omitempty"`
		Connector          string `json:"connector,omitempty"`
		ProviderConnection string `json:"provider_connection,omitempty"`
		UpstreamCredential string `json:"upstream_credential,omitempty"`
	}
	if !decodeMutationBody(w, r, &request) {
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	var discoveryCredential string
	var sealedCredential *domain.SealedCredential
	if request.UpstreamCredential != "" {
		if request.ProviderConnection != "" {
			writeError(w, http.StatusUnprocessableEntity, "validation_failed", "upstream_credential cannot be combined with provider_connection")
			return
		}
		if a.UpstreamCredentials == nil {
			writeError(w, http.StatusNotImplemented, "upstream_credential_unavailable", "this control plane cannot store server credentials; run `infercrane agent run --server URL --token-env VAR` on the server's machine instead, so the credential never leaves it")
			return
		}
		if err := upstreamcredential.Validate(request.UpstreamCredential); err != nil {
			writeError(w, http.StatusUnprocessableEntity, "validation_failed", err.Error())
			return
		}
		if !request.Discover {
			writeError(w, http.StatusUnprocessableEntity, "validation_failed", "upstream_credential requires endpoint discovery")
			return
		}
		sealed, sealErr := a.UpstreamCredentials.Seal(actor.TenantID, request.Name, request.UpstreamCredential)
		if sealErr != nil {
			writeError(w, http.StatusInternalServerError, "internal", "the server credential could not be stored")
			return
		}
		sealedCredential = &sealed
		discoveryCredential = request.UpstreamCredential
	}
	if request.ProviderConnection != "" {
		if !request.Discover {
			writeError(w, http.StatusUnprocessableEntity, "validation_failed", "provider_connection requires endpoint discovery")
			return
		}
		connections, supported := a.Store.(providerConnectionStore)
		if !supported || a.Secrets == nil {
			writeError(w, http.StatusNotImplemented, "authenticated_discovery_unavailable", "authenticated endpoint discovery is not configured")
			return
		}
		connection, lookupErr := connections.ProviderConnectionForTenant(r.Context(), actor.TenantID, request.ProviderConnection)
		if lookupErr != nil {
			writeEndpointMutationError(w, lookupErr)
			return
		}
		target, targetErr := a.Store.TargetForTenantByName(r.Context(), actor.TenantID, connection.TargetName)
		if targetErr != nil {
			writeEndpointMutationError(w, targetErr)
			return
		}
		if request.URL != "" && strings.TrimRight(request.URL, "/") != strings.TrimRight(target.URL, "/") {
			writeError(w, http.StatusUnprocessableEntity, "validation_failed", "endpoint URL conflicts with the selected provider connection")
			return
		}
		var reference domain.SecretReference
		references, secretErr := a.Store.SecretReferencesForTenant(r.Context(), actor.TenantID)
		if secretErr != nil {
			writeError(w, http.StatusInternalServerError, "internal", "credential reference could not be loaded")
			return
		}
		for _, candidate := range references {
			if candidate.ID == connection.SecretReferenceID {
				reference = candidate
				break
			}
		}
		if reference.ID == "" {
			writeError(w, http.StatusUnprocessableEntity, "secret_reference_not_found", "provider connection credential reference was not found")
			return
		}
		discoveryCredential, secretErr = a.Secrets.Resolve(r.Context(), reference)
		if secretErr != nil {
			writeError(w, http.StatusUnprocessableEntity, "credential_unavailable", "provider connection credential is unavailable to the control plane")
			return
		}
		request.URL = target.URL
		if request.UpstreamModel == "" {
			request.UpstreamModel = target.UpstreamModel
		}
	}
	if request.URL == "" {
		writeError(w, http.StatusUnprocessableEntity, "validation_failed", "url or provider_connection is required")
		return
	}
	discovery := endpointDiscovery{Runtime: request.Runtime, Model: request.UpstreamModel, Health: "not-checked", Connector: request.Connector}
	if request.Discover {
		var discoveryErr error
		discovery, discoveryErr = discoverEndpointAuthenticated(r.Context(), a.DiscoveryClient, request.URL, request.UpstreamModel, request.Connector, discoveryCredential)
		if discoveryErr != nil {
			writeError(w, http.StatusUnprocessableEntity, "endpoint_discovery_failed", discoveryErr.Error())
			return
		}
		request.UpstreamModel = discovery.Model
		request.Runtime = discovery.Runtime
		request.Source = "openai-compatible"
		if discovery.Runtime == "vllm" {
			request.Source = "vllm"
		}
	}
	var resolved domain.ResolvedEndpoint
	var adoption domain.AdoptedWorkload
	var err error
	if sealedCredential != nil {
		resolved, adoption, err = store.AdoptEndpointWithCredential(r.Context(), actor.TenantID, request.Name, request.LogicalModel, request.UpstreamModel, request.URL, request.Source, request.OwnershipMode, request.Runtime, sealedCredential)
	} else {
		resolved, adoption, err = store.AdoptEndpoint(r.Context(), actor.TenantID, request.Name, request.LogicalModel, request.UpstreamModel, request.URL, request.Source, request.OwnershipMode, request.Runtime)
	}
	if writeEndpointMutationError(w, err) {
		return
	}
	// Successful discovery is fresh, concrete reachability evidence for the
	// exact target and model selected above. Publish that observation before a
	// traffic-managed route refresh so a newly adopted endpoint is usable in
	// the same operation instead of waiting for the periodic health loop. The
	// reconciler remains authoritative and will demote the target on a later
	// failed probe.
	if request.Discover && discovery.Health == "reachable" {
		if healthStore, ok := a.Store.(targetHealthStore); ok {
			_ = healthStore.SetTargetHealth(r.Context(), adoption.TargetID, "healthy")
		}
	}
	refresh := a.refreshEndpoints(r.Context())
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "endpoint.adopt", ResourceType: "endpoint", ResourceName: request.Name, Outcome: "succeeded"})
	writeJSON(w, http.StatusCreated, map[string]any{"endpoint": resolvedEndpointResponse(resolved), "adoption": map[string]any{"id": adoption.ID, "target_id": adoption.TargetID, "binding_id": adoption.BindingID, "ownership_mode": adoption.OwnershipMode, "source": adoption.Source, "immutable_identity": adoption.ImmutableIdentity}, "discovery": discovery, "route_refresh": refresh})
}

func (a API) requestInspection(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(diagnosticStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "request inspection is not supported by this store")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	item, err := store.RequestInspectionForTenant(r.Context(), actor.TenantID, r.PathValue("id"))
	if errors.Is(err, domain.ErrNotFound) {
		a.hostedRequestInspection(w, r, actor.TenantID)
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "request evidence could not be read")
		return
	}
	writeJSON(w, http.StatusOK, requestInspectionResponse(item))
}

func (a API) promoteAdoptionOwnership(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(adoptionStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "endpoint adoption is not supported by this store")
		return
	}
	var request struct {
		OwnershipMode string `json:"ownership_mode"`
	}
	if !decodeMutationBody(w, r, &request) {
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	item, err := store.PromoteAdoptionOwnership(r.Context(), actor.TenantID, r.PathValue("name"), request.OwnershipMode)
	if writeEndpointMutationError(w, err) {
		return
	}
	refresh := a.refreshEndpoints(r.Context())
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "endpoint_adoption.promote", ResourceType: "endpoint", ResourceName: r.PathValue("name"), Outcome: "succeeded"})
	writeJSON(w, http.StatusOK, map[string]any{"adoption": adoptedWorkloadResponse(item), "route_refresh": refresh})
}

func adoptedWorkloadResponse(item domain.AdoptedWorkload) map[string]any {
	return map[string]any{"id": item.ID, "endpoint_id": item.EndpointID, "binding_id": item.BindingID, "target_id": item.TargetID, "ownership_mode": item.OwnershipMode, "source": item.Source, "immutable_identity": item.ImmutableIdentity, "created_at": item.CreatedAt, "updated_at": item.UpdatedAt}
}

func (a API) diagnoseEndpoint(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(diagnosticStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "endpoint diagnostics are not supported by this store")
		return
	}
	windowSeconds, err := strconv.Atoi(defaultValue(r.URL.Query().Get("window_seconds"), "3600"))
	if err != nil || windowSeconds < 1 || windowSeconds > 30*24*60*60 {
		writeError(w, http.StatusBadRequest, "invalid_request", "window_seconds must be between 1 and 2592000")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	items, err := store.DiagnoseEndpoint(r.Context(), actor.TenantID, r.PathValue("name"), time.Duration(windowSeconds)*time.Second)
	if writeEndpointMutationError(w, err) {
		return
	}
	data := make([]map[string]any, 0, len(items))
	for _, item := range items {
		data = append(data, diagnosticFindingResponse(item))
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "endpoint.doctor", ResourceType: "endpoint", ResourceName: r.PathValue("name"), Outcome: "succeeded"})
	writeJSON(w, http.StatusOK, map[string]any{"data": data, "deterministic": true})
}

type hostedRequestStore interface {
	HostedModelAPIRequestForTenant(context.Context, string, string) (domain.HostedModelAPIRequest, error)
}

// hostedRequestInspection answers request inspection for a hosted Model API
// call. Hosted calls have no request log row; their billing record is what
// InferCrane keeps, and the response says what that record does not hold.
func (a API) hostedRequestInspection(w http.ResponseWriter, r *http.Request, tenant string) {
	hosted, ok := a.Store.(hostedRequestStore)
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", "request was not found")
		return
	}
	item, err := hosted.HostedModelAPIRequestForTenant(r.Context(), tenant, r.PathValue("id"))
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "request was not found in the request log or among hosted Model API calls")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "request evidence could not be read")
		return
	}
	writeJSON(w, http.StatusOK, hostedRequestInspectionResponse(item))
}

func hostedRequestInspectionResponse(item domain.HostedModelAPIRequest) map[string]any {
	return map[string]any{
		"request_id": item.RequestID, "kind": "hosted_model_api", "model": item.Model, "billing_state": item.State,
		"reserved_at": item.ReservedAt, "sent_at": item.TransmittedAt, "response_started_at": item.ResponseStartedAt, "updated_at": item.UpdatedAt,
		"input_tokens": item.InputTokens, "output_tokens": item.OutputTokens, "charged_microusd": item.ChargedMicrousd,
		"request_log":      "not_recorded",
		"not_recorded":     []string{"status_code", "latency", "ttft", "routing", "supplier"},
		"note":             "Hosted Model API calls are recorded by their billing record only. Status code, latency, time to first token, and routing are not recorded for them.",
		"content_recorded": false,
	}
}

func requestInspectionResponse(item domain.RequestInspection) map[string]any {
	return map[string]any{"request_id": item.RequestID, "logical_model": item.LogicalModel, "endpoint": item.Endpoint, "environment": item.Environment, "serving_plan": item.ServingPlan, "binding": item.Binding, "deployment": item.Deployment, "revision": item.Revision, "target": item.Target, "provider": item.Provider, "runtime": item.Runtime, "compute_mode": item.ComputeMode, "operation": item.OperationName, "request_model": item.RequestModel, "response_model": item.ResponseModel, "started_at": item.StartedAt, "status_code": item.StatusCode, "latency_ms": item.LatencyMS, "ttft_ms": item.TTFTMS, "queue_ms": item.QueueMS, "generation_ms": item.GenerationMS, "input_tokens": item.InputTokens, "output_tokens": item.OutputTokens, "streaming": item.Streaming, "retry_count": item.RetryCount, "fallback_reason": item.FallbackReason, "error_type": item.ErrorType, "content_recorded": false}
}

func diagnosticFindingResponse(item domain.DiagnosticFinding) map[string]any {
	var evidence any
	_ = json.Unmarshal([]byte(item.EvidenceJSON), &evidence)
	return map[string]any{"id": item.ID, "endpoint_id": item.EndpointID, "code": item.Code, "severity": item.Severity, "confidence": item.Confidence, "summary": item.Summary, "evidence": evidence, "evidence_digest": item.EvidenceDigest, "observed_at": item.ObservedAt, "created_at": item.CreatedAt}
}

func (a API) alertPolicies(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(alertStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "alerts are not supported by this store")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	items, err := store.AlertPoliciesForEndpoint(r.Context(), actor.TenantID, r.PathValue("name"))
	if writeEndpointMutationError(w, err) {
		return
	}
	data := make([]map[string]any, 0, len(items))
	for _, item := range items {
		data = append(data, alertPolicyResponse(item))
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data})
}

func (a API) createAlertPolicy(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(alertStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "alerts are not supported by this store")
		return
	}
	var request struct {
		Name              string `json:"name"`
		WebhookURL        string `json:"webhook_url"`
		SecretReferenceID string `json:"secret_reference_id"`
		MinimumSeverity   string `json:"minimum_severity"`
		Enabled           *bool  `json:"enabled"`
		MaxAttempts       int    `json:"max_attempts"`
	}
	if !decodeMutationBody(w, r, &request) {
		return
	}
	enabled := true
	if request.Enabled != nil {
		enabled = *request.Enabled
	}
	if request.MinimumSeverity == "" {
		request.MinimumSeverity = "warning"
	}
	if request.MaxAttempts == 0 {
		request.MaxAttempts = 3
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	item, err := store.CreateAlertPolicy(r.Context(), actor.TenantID, r.PathValue("name"), domain.AlertPolicy{Name: request.Name, WebhookURL: request.WebhookURL, SecretReferenceID: request.SecretReferenceID, MinimumSeverity: request.MinimumSeverity, Enabled: enabled, MaxAttempts: request.MaxAttempts})
	if writeEndpointMutationError(w, err) {
		return
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "alert_policy.create", ResourceType: "endpoint", ResourceName: r.PathValue("name"), Outcome: "succeeded"})
	writeJSON(w, http.StatusCreated, map[string]any{"policy": alertPolicyResponse(item)})
}

func alertPolicyResponse(item domain.AlertPolicy) map[string]any {
	return map[string]any{"id": item.ID, "tenant_id": item.TenantID, "endpoint_id": item.EndpointID, "name": item.Name, "webhook_url": item.WebhookURL, "secret_reference_id": item.SecretReferenceID, "minimum_severity": item.MinimumSeverity, "enabled": item.Enabled, "max_attempts": item.MaxAttempts, "created_at": item.CreatedAt, "updated_at": item.UpdatedAt}
}

func (a API) evaluateAlerts(w http.ResponseWriter, r *http.Request) {
	store, storeOK := a.Store.(alertStore)
	diagnostics, diagnosticsOK := a.Store.(diagnosticStore)
	if !storeOK || !diagnosticsOK || a.AlertDeliverer == nil {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "alert delivery is not configured")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	findings, err := diagnostics.DiagnoseEndpoint(r.Context(), actor.TenantID, r.PathValue("name"), time.Hour)
	if writeEndpointMutationError(w, err) {
		return
	}
	policies, err := store.AlertPoliciesForEndpoint(r.Context(), actor.TenantID, r.PathValue("name"))
	if writeEndpointMutationError(w, err) {
		return
	}
	deliveries := make([]map[string]any, 0)
	for _, policy := range policies {
		for _, finding := range findings {
			delivery, deliveryErr := a.AlertDeliverer.Deliver(r.Context(), policy, finding)
			if delivery.ID != "" {
				deliveries = append(deliveries, alertDeliveryResponse(delivery))
			}
			if deliveryErr != nil {
				writeJSON(w, http.StatusBadGateway, map[string]any{"error": map[string]any{"code": "alert_delivery_failed", "message": deliveryErr.Error()}, "deliveries": deliveries})
				return
			}
		}
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "alerts.evaluate", ResourceType: "endpoint", ResourceName: r.PathValue("name"), Outcome: "succeeded"})
	writeJSON(w, http.StatusOK, map[string]any{"findings": len(findings), "deliveries": deliveries})
}

func alertDeliveryResponse(item domain.AlertDelivery) map[string]any {
	return map[string]any{"id": item.ID, "policy_id": item.PolicyID, "finding_id": item.FindingID, "status": item.Status, "error_code": item.ErrorCode, "attempts": item.Attempts, "response_status": item.ResponseStatus, "body_digest": item.BodyDigest, "created_at": item.CreatedAt, "updated_at": item.UpdatedAt, "delivered_at": item.DeliveredAt}
}

func (a API) admissionPolicy(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(admissionStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "admission policies are not supported by this store")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	policy, err := store.AdmissionPolicy(r.Context(), actor.TenantID, r.PathValue("name"))
	if writeEndpointMutationError(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"policy": admissionPolicyResponse(policy)})
}

func (a API) setAdmissionPolicy(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(admissionStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "admission policies are not supported by this store")
		return
	}
	var request struct {
		MaxConcurrency    int      `json:"max_concurrency"`
		MaxQueueDepth     int      `json:"max_queue_depth"`
		QueueTimeoutMS    int      `json:"queue_timeout_ms"`
		RequestTimeoutMS  int      `json:"request_timeout_ms"`
		MaxRequestBytes   int      `json:"max_request_bytes"`
		MaxOutputTokens   int      `json:"max_output_tokens"`
		AllowedPriorities []string `json:"allowed_priorities"`
		RetryBudget       int      `json:"retry_budget"`
		Enabled           *bool    `json:"enabled"`
	}
	if !decodeMutationBody(w, r, &request) {
		return
	}
	enabled := true
	if request.Enabled != nil {
		enabled = *request.Enabled
	}
	priorities, _ := json.Marshal(request.AllowedPriorities)
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	policy, err := store.SetAdmissionPolicy(r.Context(), actor.TenantID, r.PathValue("name"), domain.AdmissionPolicy{MaxConcurrency: request.MaxConcurrency, MaxQueueDepth: request.MaxQueueDepth, QueueTimeoutMS: request.QueueTimeoutMS, RequestTimeoutMS: request.RequestTimeoutMS, MaxRequestBytes: request.MaxRequestBytes, MaxOutputTokens: request.MaxOutputTokens, AllowedPrioritiesJSON: string(priorities), RetryBudget: request.RetryBudget, Enabled: enabled})
	if writeEndpointMutationError(w, err) {
		return
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "endpoint_admission.set", ResourceType: "endpoint", ResourceName: r.PathValue("name"), Outcome: "succeeded"})
	writeJSON(w, http.StatusOK, map[string]any{"policy": admissionPolicyResponse(policy), "effective_within_seconds": 1})
}

func (a API) submitAsyncInference(w http.ResponseWriter, r *http.Request) {
	if isNilAsyncInferenceService(a.AsyncInference) {
		writeError(w, http.StatusServiceUnavailable, "capability_unavailable", "async inference requires INFERCRANE_ASYNC_ENCRYPTION_KEY")
		return
	}
	var request struct {
		Protocol                 string          `json:"protocol"`
		Input                    json.RawMessage `json:"input"`
		IdempotencyKey           string          `json:"idempotency_key"`
		Priority                 int             `json:"priority"`
		ExecutionDeadlineSeconds int             `json:"execution_deadline_seconds"`
		RetentionSeconds         int             `json:"retention_seconds"`
		WebhookURL               string          `json:"webhook_url"`
		WebhookSecretReferenceID string          `json:"webhook_secret_reference_id"`
		StoreEncryptedContent    bool            `json:"store_encrypted_content"`
	}
	if !decodeMutationBody(w, r, &request) {
		return
	}
	if !request.StoreEncryptedContent {
		writeError(w, http.StatusBadRequest, "content_consent_required", "async inference requires explicit store_encrypted_content=true because request and result content are durably encrypted")
		return
	}
	if request.IdempotencyKey == "" || len(request.Input) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "idempotency_key and input are required")
		return
	}
	if request.Protocol == "" {
		request.Protocol = "chat"
	}
	if _, supported := map[string]struct{}{"chat": {}, "responses": {}, "embeddings": {}, "completions": {}, "batch": {}}[request.Protocol]; !supported {
		writeError(w, http.StatusBadRequest, "invalid_request", "protocol must be chat, responses, embeddings, completions, or batch")
		return
	}
	var input struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(request.Input, &input); err != nil || input.Model == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "async input must be a protocol-native JSON object with model set to the endpoint name")
		return
	}
	if input.Model != r.PathValue("name") {
		writeError(w, http.StatusBadRequest, "invalid_request", "async input model must match the endpoint name in the request path")
		return
	}
	if request.ExecutionDeadlineSeconds == 0 {
		request.ExecutionDeadlineSeconds = 900
	}
	if request.RetentionSeconds == 0 {
		request.RetentionSeconds = 86400
	}
	if request.ExecutionDeadlineSeconds < 1 || request.ExecutionDeadlineSeconds > 86400 || request.RetentionSeconds <= request.ExecutionDeadlineSeconds || request.RetentionSeconds > 604800 {
		writeError(w, http.StatusBadRequest, "invalid_request", "deadline must be 1..86400 seconds and retention must be greater than deadline and at most 604800 seconds")
		return
	}
	if (request.WebhookURL == "") != (request.WebhookSecretReferenceID == "") {
		writeError(w, http.StatusBadRequest, "invalid_request", "webhook_url and webhook_secret_reference_id must be configured together")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	if a.refuseCustomerCloudContent(w, r, actor.TenantID, r.PathValue("name")) {
		return
	}
	now := time.Now().UTC()
	job, created, err := a.AsyncInference.Submit(r.Context(), asyncinference.SubmitRequest{Tenant: actor.TenantID, Endpoint: r.PathValue("name"), Protocol: request.Protocol, IdempotencyKey: request.IdempotencyKey, Payload: request.Input, Priority: request.Priority, ExecutionDeadline: now.Add(time.Duration(request.ExecutionDeadlineSeconds) * time.Second), ExpiresAt: now.Add(time.Duration(request.RetentionSeconds) * time.Second), WebhookURL: request.WebhookURL, WebhookSecretReferenceID: request.WebhookSecretReferenceID})
	if writeEndpointMutationError(w, err) {
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusAccepted
	}
	writeJSON(w, status, map[string]any{"job": asyncJobResponse(job), "created": created})
}

func (a API) asyncInferenceJob(w http.ResponseWriter, r *http.Request) {
	if isNilAsyncInferenceService(a.AsyncInference) {
		writeError(w, http.StatusServiceUnavailable, "capability_unavailable", "async inference is not configured")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	job, result, err := a.AsyncInference.Result(r.Context(), actor.TenantID, r.PathValue("id"))
	if writeEndpointMutationError(w, err) {
		return
	}
	response := map[string]any{"job": asyncJobResponse(job), "content_recorded": true, "content_encrypted_at_rest": true}
	if job.Status == "succeeded" {
		var decoded any
		if json.Unmarshal(result, &decoded) == nil {
			response["result"] = decoded
		}
	}
	writeJSON(w, http.StatusOK, response)
}

func (a API) cancelAsyncInferenceJob(w http.ResponseWriter, r *http.Request) {
	if isNilAsyncInferenceService(a.AsyncInference) {
		writeError(w, http.StatusServiceUnavailable, "capability_unavailable", "async inference is not configured")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	if writeEndpointMutationError(w, a.AsyncInference.Cancel(r.Context(), actor.TenantID, r.PathValue("id"))) {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func isNilAsyncInferenceService(service asyncInferenceService) bool {
	if service == nil {
		return true
	}
	value := reflect.ValueOf(service)
	return value.Kind() == reflect.Pointer && value.IsNil()
}

func asyncJobResponse(job domain.AsyncInferenceJob) map[string]any {
	return map[string]any{"id": job.ID, "request_id": job.RequestID, "endpoint_id": job.EndpointID, "protocol": job.Protocol, "status": job.Status, "priority": job.Priority, "attempt": job.Attempt, "execution_deadline": job.ExecutionDeadline, "expires_at": job.ExpiresAt, "error_code": job.ErrorCode, "error_message": job.ErrorMessage, "webhook_status": job.WebhookStatus, "webhook_attempts": job.WebhookAttempts, "webhook_error_code": job.WebhookErrorCode, "created_at": job.CreatedAt, "started_at": job.StartedAt, "completed_at": job.CompletedAt, "content_recorded": true, "content_encrypted_at_rest": true}
}

func admissionPolicyResponse(policy domain.AdmissionPolicy) map[string]any {
	var priorities any
	_ = json.Unmarshal([]byte(policy.AllowedPrioritiesJSON), &priorities)
	return map[string]any{"endpoint_id": policy.EndpointID, "max_concurrency": policy.MaxConcurrency, "max_queue_depth": policy.MaxQueueDepth, "queue_timeout_ms": policy.QueueTimeoutMS, "request_timeout_ms": policy.RequestTimeoutMS, "max_request_bytes": policy.MaxRequestBytes, "max_output_tokens": policy.MaxOutputTokens, "allowed_priorities": priorities, "retry_budget": policy.RetryBudget, "enabled": policy.Enabled, "created_at": policy.CreatedAt, "updated_at": policy.UpdatedAt}
}

func (a API) endpoint(w http.ResponseWriter, r *http.Request) {
	store, ok := a.endpointResources()
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "endpoint resources are not supported by this store")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	resolved, err := store.ResolveEndpointForTenant(r.Context(), actor.TenantID, r.PathValue("name"))
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "endpoint was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "endpoint could not be resolved")
		return
	}
	response := resolvedEndpointResponse(resolved)
	a.withActivePlanPass(r.Context(), actor.TenantID, resolved.ActivePlan, response)
	writeJSON(w, http.StatusOK, response)
}

// activePlanPassStore reads whether the PASS a serving plan cites still holds.
type activePlanPassStore interface {
	MigrationPassSupersededBy(ctx context.Context, tenant, verdictID string) (*domain.MigrationQualityVerdict, error)
}

// withActivePlanPass adds, when the endpoint's active plan cites a migration
// PASS (a canary or primary step), whether that PASS still holds, by the rule
// the switch applies (optimizationcampaign.SupersedingVerdict).
// active_plan_pass_superseded_by names the verdict that superseded it, and is
// absent while it holds. active_plan_pass_read is on every plan that cites a
// PASS: false when the verdicts could not be read, which is logged, so "not
// known" never reads as "holds". The read changes nothing: traffic stays where
// it is, and the switch refuses every further step that rests on a superseded
// PASS. A plan that cites no verdict (no migration, rollback, or finish) gets
// neither field.
func (a API) withActivePlanPass(ctx context.Context, tenant string, plan domain.ServingPlan, response map[string]any) {
	if plan.MigrationVerdictID == "" {
		return
	}
	store, ok := a.Store.(activePlanPassStore)
	if !ok {
		response["active_plan_pass_read"] = false
		return
	}
	by, err := store.MigrationPassSupersededBy(ctx, tenant, plan.MigrationVerdictID)
	if err != nil {
		slog.Default().Warn("the PASS an endpoint's active plan cites could not be read", "tenant", tenant, "plan", plan.ID, "verdict", plan.MigrationVerdictID, "error", err)
		response["active_plan_pass_read"] = false
		return
	}
	response["active_plan_pass_read"] = true
	if by != nil {
		response["active_plan_pass_superseded_by"] = map[string]any{"verdict_id": by.ID, "verdict": by.Verdict, "code": by.Code}
	}
}

func (a API) endpointMonitoring(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(monitoringStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "endpoint monitoring is not supported by this store")
		return
	}
	allowed := map[string]bool{"window_seconds": true, "bucket_seconds": true}
	for key, values := range r.URL.Query() {
		if !allowed[key] || len(values) != 1 {
			writeError(w, http.StatusBadRequest, "invalid_request", "monitoring accepts one window_seconds and one bucket_seconds value")
			return
		}
	}
	windowSeconds := 3600
	if raw := r.URL.Query().Get("window_seconds"); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", "window_seconds must be an integer")
			return
		}
		windowSeconds = value
	}
	bucketSeconds := defaultMonitoringBucket(windowSeconds)
	if raw := r.URL.Query().Get("bucket_seconds"); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", "bucket_seconds must be an integer")
			return
		}
		bucketSeconds = value
	}
	if windowSeconds < 60 || windowSeconds > 30*24*60*60 || bucketSeconds < 60 || bucketSeconds > 24*60*60 || bucketSeconds > windowSeconds || (windowSeconds+bucketSeconds-1)/bucketSeconds+1 > 500 {
		writeError(w, http.StatusUnprocessableEntity, "validation_failed", "monitoring requires a 1 minute..30 day window, a 1 minute..24 hour bucket, and at most 500 buckets")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	snapshot, err := store.EndpointMonitoring(r.Context(), actor.TenantID, r.PathValue("name"), time.Duration(windowSeconds)*time.Second, time.Duration(bucketSeconds)*time.Second)
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "endpoint was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "endpoint monitoring evidence could not be read")
		return
	}
	if a.AdmissionState != nil {
		if state, found := a.AdmissionState.State(actor.TenantID + "\x00" + snapshot.Endpoint); found {
			snapshot.Admission = &domain.AdmissionMonitoring{CapacityState: state.CapacityState, Scope: state.Scope, InstanceID: a.GatewayInstanceID, Active: state.Active, Waiting: state.Waiting, MaxConcurrent: state.MaxConcurrent, MaxQueueDepth: state.MaxQueueDepth, Rejected: state.Rejected, QueueTimeouts: state.QueueTimeouts, ObservedAt: time.Now().UTC()}
		}
	}
	writeJSON(w, http.StatusOK, snapshot)
}

func (a API) endpointOptimizationReadiness(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(monitoringStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "endpoint monitoring is not supported by this store")
		return
	}
	for key, values := range r.URL.Query() {
		if key != "window_seconds" || len(values) != 1 {
			writeError(w, http.StatusBadRequest, "invalid_request", "optimization readiness accepts one window_seconds value")
			return
		}
	}
	windowSeconds := 3600
	if raw := r.URL.Query().Get("window_seconds"); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", "window_seconds must be an integer")
			return
		}
		windowSeconds = value
	}
	if windowSeconds < 60 || windowSeconds > 30*24*60*60 {
		writeError(w, http.StatusUnprocessableEntity, "validation_failed", "optimization readiness requires a 1 minute..30 day window")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	assessment, snapshot, err := a.readinessAssessment(r.Context(), store, actor.TenantID, r.PathValue("name"), windowSeconds)
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "endpoint was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "optimization readiness evidence could not be read")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"assessment": assessment,
		"window":     map[string]any{"start": snapshot.WindowStart, "end": snapshot.WindowEnd, "sample_count": snapshot.Evidence.SampleCount},
	})
}

// readinessAssessment diagnoses one endpoint's monitoring window, including
// this gateway instance's live admission state.
func (a API) readinessAssessment(ctx context.Context, store monitoringStore, tenant, endpoint string, windowSeconds int) (optimizationreadiness.Assessment, domain.EndpointMonitoringSnapshot, error) {
	bucketSeconds := defaultMonitoringBucket(windowSeconds)
	snapshot, err := store.EndpointMonitoring(ctx, tenant, endpoint, time.Duration(windowSeconds)*time.Second, time.Duration(bucketSeconds)*time.Second)
	if err != nil {
		return optimizationreadiness.Assessment{}, domain.EndpointMonitoringSnapshot{}, err
	}
	if a.AdmissionState != nil {
		if state, found := a.AdmissionState.State(tenant + "\x00" + snapshot.Endpoint); found {
			snapshot.Admission = &domain.AdmissionMonitoring{CapacityState: state.CapacityState, Scope: state.Scope, InstanceID: a.GatewayInstanceID, Active: state.Active, Waiting: state.Waiting, MaxConcurrent: state.MaxConcurrent, MaxQueueDepth: state.MaxQueueDepth, Rejected: state.Rejected, QueueTimeouts: state.QueueTimeouts, ObservedAt: time.Now().UTC()}
		}
	}
	return optimizationreadiness.Assess(snapshot, optimizationreadiness.DefaultPolicy()), snapshot, nil
}

var errDiagnosisUnsupported = errors.New("endpoint diagnosis is not supported by this store")

// endpointSetupStore reads what an endpoint runs now, for a plan that starts
// from it.
type endpointSetupStore interface {
	EndpointActiveSetup(context.Context, string, string) (string, int, domain.DeploymentRevisionSpec, error)
}

// diagnosisWindowSeconds is the monitoring window a proposal diagnoses, the
// same default the readiness endpoint uses.
const diagnosisWindowSeconds = 3600

// endpointDiagnosis reads the evidence a proposal plans from: the endpoint's
// readiness assessment (gateway stages, engine metrics, GPU profiling fields)
// and, when one was recorded recently for the active revision, a summary of
// its GPU profile. A missing profile stays absent; it is never inferred.
func (a API) endpointDiagnosis(ctx context.Context, tenant, endpoint string) (*optimizer.Diagnosis, error) {
	store, ok := a.Store.(monitoringStore)
	if !ok {
		return nil, errDiagnosisUnsupported
	}
	assessment, snapshot, err := a.readinessAssessment(ctx, store, tenant, endpoint, diagnosisWindowSeconds)
	if err != nil {
		return nil, err
	}
	if assessment.Endpoint == "" {
		assessment.Endpoint = endpoint
	}
	diagnosis := optimizer.DiagnosisFromAssessment(assessment, snapshot.WindowStart, snapshot.WindowEnd)
	if profiles, ok := a.Store.(gpuProfileStore); ok {
		profile, profileErr := profiles.EndpointGPUProfile(ctx, tenant, endpoint)
		switch {
		case profileErr == nil:
			diagnosis.GPUProfile = optimizer.SummarizeGPUProfile(profile, time.Now().UTC(), optimizer.GPUProfileMaxAge)
		case errors.Is(profileErr, gpuprofile.ErrNotRecorded), errors.Is(profileErr, domain.ErrNotFound):
		default:
			return nil, profileErr
		}
	}
	return &diagnosis, nil
}

type operationalMeasurementRequest struct {
	Source        string                        `json:"source"`
	EvidenceClass string                        `json:"evidence_class"`
	ReplicaID     string                        `json:"replica_id,omitempty"`
	ObservedAt    time.Time                     `json:"observed_at"`
	ValidUntil    time.Time                     `json:"valid_until"`
	Measurements  []operationalMeasurementValue `json:"measurements"`
}

type operationalMeasurementValue struct {
	Name        string  `json:"name"`
	Value       float64 `json:"value"`
	Unit        string  `json:"unit"`
	SampleCount int     `json:"sample_count"`
}

func (a API) recordOperationalMeasurements(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(operationalMeasurementStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "operational measurement storage is not configured")
		return
	}
	var request operationalMeasurementRequest
	if !decodeMutationBody(w, r, &request) {
		return
	}
	rows := make([]domain.OperationalMeasurement, 0, len(request.Measurements))
	for _, measurement := range request.Measurements {
		rows = append(rows, domain.OperationalMeasurement{
			ReplicaID: request.ReplicaID, Name: measurement.Name, Value: measurement.Value,
			Unit: measurement.Unit, EvidenceClass: request.EvidenceClass, Source: request.Source,
			SampleCount: measurement.SampleCount, ObservedAt: request.ObservedAt, ValidUntil: request.ValidUntil,
		})
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	persisted, err := store.RecordOperationalMeasurements(r.Context(), actor.TenantID, r.PathValue("name"), rows)
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "deployment was not found")
		return
	}
	if errors.Is(err, domain.ErrConflict) {
		writeError(w, http.StatusConflict, "idempotency_conflict", err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "invalid_measurement_evidence", err.Error())
		return
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "operational_measurements.record", ResourceType: "deployment", ResourceName: r.PathValue("name"), Outcome: "succeeded"})
	writeJSON(w, http.StatusCreated, map[string]any{"data": persisted, "content_recorded": false})
}

type trafficObservationImport struct {
	Source        string `json:"source"`
	SchemaVersion string `json:"schema_version"`
	// Binding narrows an endpoint import to one binding, such as the closed
	// API behind an external binding. Deployment imports refuse it.
	Binding      string               `json:"binding,omitempty"`
	Observations []trafficObservation `json:"observations"`
}

// trafficObservation is deliberately shape-only. Strict request decoding
// rejects prompt, response, tool arguments, log bodies, and any other
// unrecognized content-bearing field before storage is touched.
type trafficObservation struct {
	SourceRequestID     string    `json:"source_request_id"`
	StartedAt           time.Time `json:"started_at"`
	LatencyMS           float64   `json:"latency_ms"`
	TTFTMS              *float64  `json:"ttft_ms,omitempty"`
	QueueMS             *float64  `json:"queue_ms,omitempty"`
	GenerationMS        *float64  `json:"generation_ms,omitempty"`
	InputTokens         *int      `json:"input_tokens,omitempty"`
	OutputTokens        *int      `json:"output_tokens,omitempty"`
	CachedInputTokens   *int      `json:"cached_input_tokens,omitempty"`
	StatusCode          int       `json:"status_code"`
	Operation           string    `json:"operation"`
	Provider            string    `json:"provider,omitempty"`
	Runtime             string    `json:"runtime,omitempty"`
	RequestModel        string    `json:"request_model,omitempty"`
	ResponseModel       string    `json:"response_model,omitempty"`
	SemanticSchema      string    `json:"semantic_convention_schema,omitempty"`
	Streaming           bool      `json:"streaming"`
	RetryCount          int       `json:"retry_count,omitempty"`
	ErrorType           string    `json:"error_type,omitempty"`
	SessionIDHash       string    `json:"session_id_hash,omitempty"`
	ParentSessionIDHash string    `json:"parent_session_id_hash,omitempty"`
	SharedPrefixHash    string    `json:"shared_prefix_hash,omitempty"`
	ToolPauseMS         *float64  `json:"tool_pause_ms,omitempty"`
}

func (a API) importTrafficObservations(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(trafficObservationStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "traffic observation storage is not configured")
		return
	}
	request, ok := decodeTrafficImport(w, r)
	if !ok {
		return
	}
	if request.Binding != "" {
		writeError(w, http.StatusUnprocessableEntity, "validation_failed", "binding applies to an endpoint's traffic, not a deployment's")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	resolved, err := a.Store.ResolveForTenant(r.Context(), actor.TenantID, r.PathValue("name"))
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "deployment was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "deployment could not be resolved")
		return
	}
	a.recordTrafficObservations(w, r, store, request, "deployment", domain.InferenceRecord{DeploymentID: resolved.Deployment.ID, RevisionID: resolved.Deployment.ActiveRevisionID}, resolved.Deployment.ID)
}

// recordTrafficObservations validates and records imported shape-only
// observations under scope: a deployment's revision, or an endpoint and
// optionally one of its bindings. scopeID keeps request IDs of different
// scopes apart, so re-importing the same rows is idempotent per scope.
func (a API) recordTrafficObservations(w http.ResponseWriter, r *http.Request, store trafficObservationStore, request trafficObservationImport, resourceType string, scope domain.InferenceRecord, scopeID string) {
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	now := time.Now().UTC()
	records := make([]domain.InferenceRecord, 0, len(request.Observations))
	for index, observation := range request.Observations {
		if err := validateTrafficObservation(observation, now); err != nil {
			writeError(w, http.StatusUnprocessableEntity, "invalid_traffic_observation", fmt.Sprintf("observation %d: %v", index, err))
			return
		}
		digest := sha256.Sum256([]byte(actor.TenantID + "\x00" + scopeID + "\x00" + request.Source + "\x00" + observation.SourceRequestID))
		provider := observation.Provider
		if provider == "" {
			provider = request.Source
		}
		records = append(records, domain.InferenceRecord{
			RequestID: "import-" + hex.EncodeToString(digest[:]), TenantID: actor.TenantID,
			DeploymentID: scope.DeploymentID, RevisionID: scope.RevisionID,
			EndpointID: scope.EndpointID, LogicalModelID: scope.LogicalModelID, EnvironmentID: scope.EnvironmentID,
			BindingID: scope.BindingID, TargetID: scope.TargetID, CachedInputTokens: observation.CachedInputTokens,
			Provider: provider, Runtime: observation.Runtime, ComputeMode: "imported",
			OperationName: observation.Operation, RequestModel: observation.RequestModel,
			ResponseModel: observation.ResponseModel, SemanticConventionSchema: observation.SemanticSchema,
			StartedAt: observation.StartedAt, StatusCode: observation.StatusCode,
			LatencyMS: observation.LatencyMS, TTFTMS: observation.TTFTMS,
			QueueMS: observation.QueueMS, GenerationMS: observation.GenerationMS,
			InputTokens: observation.InputTokens, OutputTokens: observation.OutputTokens,
			Streaming: observation.Streaming, RetryCount: observation.RetryCount,
			ErrorType: observation.ErrorType, SessionIDHash: observation.SessionIDHash,
			ParentSessionIDHash: observation.ParentSessionIDHash,
			SharedPrefixHash:    observation.SharedPrefixHash, ToolPauseMS: observation.ToolPauseMS,
		})
	}
	for _, record := range records {
		if err := store.RecordRequest(r.Context(), record); err != nil {
			writeError(w, http.StatusInternalServerError, "traffic_import_failed", "traffic observations could not be persisted; retrying the same source request IDs is safe")
			return
		}
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "traffic_observations.import", ResourceType: resourceType, ResourceName: r.PathValue("name"), Outcome: "succeeded"})
	writeJSON(w, http.StatusCreated, map[string]any{
		"imported": len(records), "source": request.Source, "schema_version": request.SchemaVersion,
		"content_recorded": false, "idempotent": true,
	})
}

func validateTrafficObservation(value trafficObservation, now time.Time) error {
	if strings.TrimSpace(value.SourceRequestID) == "" || len(value.SourceRequestID) > 255 {
		return errors.New("source_request_id is required and must be at most 255 characters")
	}
	if value.StartedAt.IsZero() || value.StartedAt.Before(now.Add(-30*24*time.Hour)) || value.StartedAt.After(now.Add(5*time.Minute)) {
		return errors.New("started_at must be within the last 30 days and not in the future")
	}
	if math.IsNaN(value.LatencyMS) || math.IsInf(value.LatencyMS, 0) || value.LatencyMS < 0 || value.LatencyMS > float64((24*time.Hour)/time.Millisecond) {
		return errors.New("latency_ms must be finite and between 0 and 86400000")
	}
	for name, measurement := range map[string]*float64{"ttft_ms": value.TTFTMS, "queue_ms": value.QueueMS, "generation_ms": value.GenerationMS, "tool_pause_ms": value.ToolPauseMS} {
		if measurement != nil && (math.IsNaN(*measurement) || math.IsInf(*measurement, 0) || *measurement < 0 || *measurement > float64((24*time.Hour)/time.Millisecond)) {
			return fmt.Errorf("%s must be finite and between 0 and 86400000", name)
		}
	}
	for name, tokens := range map[string]*int{"input_tokens": value.InputTokens, "output_tokens": value.OutputTokens, "cached_input_tokens": value.CachedInputTokens} {
		if tokens != nil && (*tokens < 0 || *tokens > 10_000_000) {
			return fmt.Errorf("%s must be between 0 and 10000000", name)
		}
	}
	if value.CachedInputTokens != nil && (value.InputTokens == nil || *value.CachedInputTokens > *value.InputTokens) {
		return errors.New("cached_input_tokens is part of input_tokens and cannot exceed it")
	}
	if value.StatusCode < 100 || value.StatusCode > 599 || value.RetryCount < 0 || value.RetryCount > 100 {
		return errors.New("status_code must be 100..599 and retry_count 0..100")
	}
	if strings.TrimSpace(value.Operation) == "" || len(value.Operation) > 64 {
		return errors.New("operation is required and must be at most 64 characters")
	}
	for name, text := range map[string]string{"provider": value.Provider, "runtime": value.Runtime, "request_model": value.RequestModel, "response_model": value.ResponseModel, "semantic_convention_schema": value.SemanticSchema, "error_type": value.ErrorType} {
		if len(text) > 255 {
			return fmt.Errorf("%s must be at most 255 characters", name)
		}
	}
	for name, digest := range map[string]string{"session_id_hash": value.SessionIDHash, "parent_session_id_hash": value.ParentSessionIDHash, "shared_prefix_hash": value.SharedPrefixHash} {
		if digest == "" {
			continue
		}
		decoded, decodeErr := hex.DecodeString(digest)
		if decodeErr != nil || len(decoded) != sha256.Size {
			return fmt.Errorf("%s must be a 64-character SHA-256 hex digest", name)
		}
	}
	return nil
}

type costEvidenceRequest struct {
	Source        string              `json:"source"`
	Currency      string              `json:"currency"`
	EvidenceClass string              `json:"evidence_class"`
	ObservedAt    time.Time           `json:"observed_at"`
	ValidUntil    time.Time           `json:"valid_until"`
	Allocations   []costEvidenceValue `json:"allocations"`
}

type costEvidenceValue struct {
	Scope       string    `json:"scope"`
	Resource    string    `json:"resource"`
	BillingUnit string    `json:"billing_unit"`
	Amount      float64   `json:"amount"`
	WindowStart time.Time `json:"window_start"`
	WindowEnd   time.Time `json:"window_end"`
}

func (a API) recordCostEvidence(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(costEvidenceStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "cost evidence storage is not configured")
		return
	}
	var request costEvidenceRequest
	if !decodeMutationBody(w, r, &request) {
		return
	}
	// This endpoint imports observations supplied by the tenant. It can record
	// measurements from a bounded collector such as OpenCost, but it must never
	// let a caller mint provider authority by choosing a stronger label.
	if request.EvidenceClass != "measured" {
		writeError(w, http.StatusUnprocessableEntity, "invalid_cost_evidence", "imported cost evidence must use evidence_class measured; provider-reported rates come only from provider adapters")
		return
	}
	rows := make([]domain.CostEvidence, 0, len(request.Allocations))
	for _, allocation := range request.Allocations {
		rows = append(rows, domain.CostEvidence{Source: request.Source, Currency: request.Currency, EvidenceClass: request.EvidenceClass, ObservedAt: request.ObservedAt, ValidUntil: request.ValidUntil, Scope: allocation.Scope, Resource: allocation.Resource, BillingUnit: allocation.BillingUnit, Amount: allocation.Amount, WindowStart: allocation.WindowStart, WindowEnd: allocation.WindowEnd})
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	persisted, err := store.RecordCostEvidence(r.Context(), actor.TenantID, r.PathValue("name"), rows)
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "deployment was not found")
		return
	}
	if errors.Is(err, domain.ErrConflict) {
		writeError(w, http.StatusConflict, "idempotency_conflict", err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "invalid_cost_evidence", err.Error())
		return
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "cost_evidence.record", ResourceType: "deployment", ResourceName: r.PathValue("name"), Outcome: "succeeded"})
	writeJSON(w, http.StatusCreated, map[string]any{"data": persisted, "content_recorded": false, "currency_converted": false})
}

func defaultMonitoringBucket(windowSeconds int) int {
	switch {
	case windowSeconds <= 3600:
		return 60
	case windowSeconds <= 6*3600:
		return 300
	case windowSeconds <= 24*3600:
		return 900
	case windowSeconds <= 7*24*3600:
		return 3600
	default:
		return 4 * 3600
	}
}

func (a API) deleteEndpoint(w http.ResponseWriter, r *http.Request) {
	store, ok := a.endpointResources()
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "endpoint resources are not supported by this store")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	if err := store.DeleteEndpointForTenant(r.Context(), actor.TenantID, r.PathValue("name")); err != nil {
		writeEndpointMutationError(w, err)
		return
	}
	refresh := a.refreshEndpoints(r.Context())
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "endpoint.delete", ResourceType: "endpoint", ResourceName: r.PathValue("name"), Outcome: "succeeded"})
	writeJSON(w, http.StatusOK, map[string]string{"endpoint": r.PathValue("name"), "state": "deleted", "route_refresh": refresh})
}

func (a API) createEndpointBinding(w http.ResponseWriter, r *http.Request) {
	store, ok := a.endpointResources()
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "endpoint resources are not supported by this store")
		return
	}
	var request struct {
		Name               string          `json:"name"`
		Kind               string          `json:"kind"`
		OwnershipMode      string          `json:"ownership_mode"`
		Deployment         string          `json:"deployment"`
		Target             string          `json:"target"`
		ProviderConnection string          `json:"provider_connection"`
		Config             json.RawMessage `json:"config"`
	}
	if !decodeMutationBody(w, r, &request) {
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	resolved, err := store.ResolveEndpointForTenant(r.Context(), actor.TenantID, r.PathValue("name"))
	if err != nil {
		writeEndpointMutationError(w, err)
		return
	}
	configJSON := string(request.Config)
	if configJSON == "" {
		configJSON = "{}"
	}
	if request.ProviderConnection != "" {
		connections, supported := a.Store.(providerConnectionStore)
		if !supported {
			writeError(w, http.StatusNotImplemented, "capability_unavailable", "provider connections are not supported by this store")
			return
		}
		if request.Kind != "external" || request.Target != "" {
			writeError(w, http.StatusUnprocessableEntity, "validation_failed", "provider_connection is valid only for an external binding and cannot be combined with target")
			return
		}
		connection, lookupErr := connections.ProviderConnectionForTenant(r.Context(), actor.TenantID, request.ProviderConnection)
		if lookupErr != nil {
			writeEndpointMutationError(w, lookupErr)
			return
		}
		var connectionConfig domain.ManagedExternalBindingConfig
		if err = json.Unmarshal([]byte(configJSON), &connectionConfig); err != nil {
			writeError(w, http.StatusUnprocessableEntity, "validation_failed", "managed external binding config is invalid JSON")
			return
		}
		if connectionConfig.Adapter != "" && connectionConfig.Adapter != connection.Adapter {
			writeError(w, http.StatusUnprocessableEntity, "validation_failed", "binding adapter conflicts with provider connection")
			return
		}
		if connectionConfig.SecretReferenceID != "" && connectionConfig.SecretReferenceID != connection.SecretReferenceID {
			writeError(w, http.StatusUnprocessableEntity, "validation_failed", "binding secret reference conflicts with provider connection")
			return
		}
		connectionConfig.Adapter = connection.Adapter
		connectionConfig.SecretReferenceID = connection.SecretReferenceID
		encoded, encodeErr := json.Marshal(connectionConfig)
		if encodeErr != nil {
			writeError(w, http.StatusInternalServerError, "internal", "provider connection could not be compiled")
			return
		}
		configJSON = string(encoded)
		request.Target = connection.TargetName
	}
	binding := domain.BackendBinding{EndpointID: resolved.Endpoint.ID, Name: request.Name, Kind: request.Kind, OwnershipMode: request.OwnershipMode, ConfigJSON: configJSON}
	if request.Kind == "deployment" {
		deployment, lookupErr := a.Store.ResolveForTenant(r.Context(), actor.TenantID, request.Deployment)
		if lookupErr != nil {
			writeEndpointMutationError(w, lookupErr)
			return
		}
		binding.DeploymentID = deployment.Deployment.ID
	} else if request.Kind == "external" {
		target, lookupErr := a.Store.TargetForTenantByName(r.Context(), actor.TenantID, request.Target)
		if lookupErr != nil {
			writeEndpointMutationError(w, lookupErr)
			return
		}
		binding.TargetID = target.ID
		config, managed, configErr := external.ParseManagedBindingConfig(configJSON)
		providerManaged := external.SupportedAdapter(target.Provider)
		if configErr != nil {
			writeError(w, http.StatusUnprocessableEntity, "validation_failed", configErr.Error())
			return
		}
		if providerManaged && !managed {
			writeError(w, http.StatusUnprocessableEntity, "managed_external_policy_required", "authenticated external provider bindings require reference-only credentials, explicit privacy acknowledgement, and hard request/cost budgets")
			return
		}
		if managed {
			if !authz.AllowedScoped(authz.Role(actor.Role), actor.Scopes, authz.ManageExternal) {
				writeError(w, http.StatusForbidden, "permission_denied", "principal is not allowed to manage external inference capacity")
				return
			}
			if config.BillingMode == "customer_wallet" && actor.ID != "bootstrap" {
				writeError(w, http.StatusForbidden, "managed_billing_operator_required", "customer-wallet bindings and their retail prices can be created only by the bootstrap operator")
				return
			}
			if request.OwnershipMode != "traffic-managed" || config.Adapter != target.Provider {
				writeError(w, http.StatusUnprocessableEntity, "validation_failed", "managed external policy must match a traffic-managed target adapter")
				return
			}
			references, secretErr := a.Store.SecretReferencesForTenant(r.Context(), actor.TenantID)
			if secretErr != nil {
				writeError(w, http.StatusInternalServerError, "internal", "secret references could not be validated")
				return
			}
			secretFound := false
			for _, reference := range references {
				if reference.ID == config.SecretReferenceID {
					secretFound = true
					break
				}
			}
			if !secretFound {
				writeError(w, http.StatusUnprocessableEntity, "secret_reference_not_found", "managed external binding secret reference was not found in the active tenant")
				return
			}
		}
	}
	item, err := store.CreateBackendBinding(r.Context(), actor.TenantID, binding)
	if writeEndpointMutationError(w, err) {
		return
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "endpoint_binding.create", ResourceType: "endpoint", ResourceName: resolved.Endpoint.Name, Outcome: "succeeded"})
	writeJSON(w, http.StatusCreated, map[string]any{"binding": bindingResponse(item)})
}

func (a API) createEndpointPlan(w http.ResponseWriter, r *http.Request) {
	store, ok := a.endpointResources()
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "endpoint resources are not supported by this store")
		return
	}
	var request struct {
		RoutingPolicy string `json:"routing_policy"`
		Bindings      []struct {
			Name     string `json:"name"`
			Priority int    `json:"priority"`
			Weight   int    `json:"weight"`
		} `json:"bindings"`
	}
	if !decodeMutationBody(w, r, &request) {
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	resolved, err := store.ResolveEndpointForTenant(r.Context(), actor.TenantID, r.PathValue("name"))
	if err != nil {
		writeEndpointMutationError(w, err)
		return
	}
	byName := make(map[string]string, len(resolved.Bindings))
	for _, binding := range resolved.Bindings {
		byName[binding.Name] = binding.ID
	}
	plan := domain.ServingPlan{EndpointID: resolved.Endpoint.ID, RoutingPolicy: request.RoutingPolicy}
	for _, requested := range request.Bindings {
		id, found := byName[requested.Name]
		if !found {
			writeError(w, http.StatusUnprocessableEntity, "validation_failed", "serving plan references an unknown endpoint binding: "+requested.Name)
			return
		}
		plan.Bindings = append(plan.Bindings, domain.ServingPlanBinding{BindingID: id, Priority: requested.Priority, Weight: requested.Weight})
	}
	plan, err = store.CreateServingPlan(r.Context(), actor.TenantID, plan)
	if writeEndpointMutationError(w, err) {
		return
	}
	slot := "candidate"
	if resolved.Endpoint.ActiveServingPlanID == "" {
		slot = "active"
	}
	if err = store.SetEndpointPlan(r.Context(), actor.TenantID, resolved.Endpoint.Name, plan.ID, slot); err != nil {
		writeEndpointMutationError(w, err)
		return
	}
	refresh := a.refreshEndpoints(r.Context())
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "serving_plan.create", ResourceType: "endpoint", ResourceName: resolved.Endpoint.Name, Outcome: "succeeded"})
	writeJSON(w, http.StatusCreated, map[string]any{"plan": servingPlanResponse(plan), "slot": slot, "route_refresh": refresh})
}

func (a API) activateEndpointPlan(w http.ResponseWriter, r *http.Request) {
	a.setEndpointPlanSlot(w, r, "active")
}

func (a API) stageEndpointPlan(w http.ResponseWriter, r *http.Request) {
	a.setEndpointPlanSlot(w, r, "candidate")
}

func (a API) setEndpointPlanSlot(w http.ResponseWriter, r *http.Request, slot string) {
	store, ok := a.endpointResources()
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "endpoint resources are not supported by this store")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	if slot == "active" {
		accepted, err := store.EndpointReleaseGuardAccepted(r.Context(), actor.TenantID, r.PathValue("name"), r.PathValue("plan"))
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal", "endpoint Release Guard evidence could not be read")
			return
		}
		if !accepted {
			writeError(w, http.StatusConflict, "release_guard_required", "rolling out the staged plan requires a current PASS decision for the active and staged plans")
			return
		}
	}
	if err := store.SetEndpointPlan(r.Context(), actor.TenantID, r.PathValue("name"), r.PathValue("plan"), slot); err != nil {
		writeEndpointMutationError(w, err)
		return
	}
	refresh := a.refreshEndpoints(r.Context())
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "serving_plan." + slot, ResourceType: "endpoint", ResourceName: r.PathValue("name"), Outcome: "succeeded"})
	writeJSON(w, http.StatusOK, map[string]string{"endpoint": r.PathValue("name"), "plan_id": r.PathValue("plan"), "slot": slot, "route_refresh": refresh})
}

func (a API) endpointGuardPolicy(w http.ResponseWriter, r *http.Request) {
	store, ok := a.endpointResources()
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "endpoint resources are not supported by this store")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	policy, err := store.EndpointReleaseGuardPolicy(r.Context(), actor.TenantID, r.PathValue("name"))
	if writeEndpointMutationError(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"policy": policy})
}

func (a API) setEndpointGuardPolicy(w http.ResponseWriter, r *http.Request) {
	store, ok := a.endpointResources()
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "endpoint resources are not supported by this store")
		return
	}
	var policy domain.EndpointReleaseGuardPolicy
	if !decodeMutationBody(w, r, &policy) {
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	policy, err := store.SetEndpointReleaseGuardPolicy(r.Context(), actor.TenantID, r.PathValue("name"), policy)
	if writeEndpointMutationError(w, err) {
		return
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "endpoint_guard.policy", ResourceType: "endpoint", ResourceName: r.PathValue("name"), Outcome: "succeeded"})
	writeJSON(w, http.StatusOK, map[string]any{"policy": policy})
}

func (a API) evaluateEndpointGuard(w http.ResponseWriter, r *http.Request) {
	store, ok := a.endpointResources()
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "endpoint resources are not supported by this store")
		return
	}
	var request struct {
		WindowSeconds int `json:"window_seconds"`
	}
	if !decodeMutationBody(w, r, &request) {
		return
	}
	if request.WindowSeconds == 0 {
		request.WindowSeconds = 3600
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	evaluation, err := store.EvaluateEndpointReleaseGuard(r.Context(), actor.TenantID, r.PathValue("name"), time.Duration(request.WindowSeconds)*time.Second)
	if writeEndpointMutationError(w, err) {
		return
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "endpoint_guard.evaluate", ResourceType: "endpoint", ResourceName: r.PathValue("name"), Outcome: evaluation.Decision})
	writeJSON(w, http.StatusCreated, map[string]any{"evaluation": endpointGuardEvaluationResponse(evaluation)})
}

func (a API) endpointGuardEvaluations(w http.ResponseWriter, r *http.Request) {
	store, ok := a.endpointResources()
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "endpoint resources are not supported by this store")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	items, err := store.EndpointReleaseGuardEvaluations(r.Context(), actor.TenantID, r.PathValue("name"), 20)
	if writeEndpointMutationError(w, err) {
		return
	}
	data := make([]map[string]any, 0, len(items))
	for _, item := range items {
		data = append(data, endpointGuardEvaluationResponse(item))
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data})
}

func endpointGuardEvaluationResponse(item domain.EndpointReleaseGuardEvaluation) map[string]any {
	decode := func(raw string) any {
		var value any
		if json.Unmarshal([]byte(raw), &value) != nil {
			return nil
		}
		return value
	}
	return map[string]any{"id": item.ID, "tenant_id": item.TenantID, "endpoint_id": item.EndpointID, "active_serving_plan_id": item.ActiveServingPlanID, "candidate_serving_plan_id": item.CandidateServingPlanID, "decision": item.Decision, "reasons": decode(item.ReasonCodesJSON), "metrics": decode(item.MetricsJSON), "policy": decode(item.PolicyJSON), "created_at": item.CreatedAt}
}

func (a API) refreshEndpoints(parent context.Context) string {
	if a.EndpointRefresh == nil {
		return "pending"
	}
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	if err := a.EndpointRefresh(ctx); err != nil {
		return "pending"
	}
	return "converged"
}

func writeEndpointMutationError(w http.ResponseWriter, err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, store.ErrMigrationRead) {
		// A read that failed is a server error; its text stays in the log.
		writeError(w, http.StatusInternalServerError, "internal", "the migration's state could not be read")
	} else if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", err.Error())
	} else if errors.Is(err, domain.ErrConflict) {
		writeError(w, http.StatusConflict, "conflict", err.Error())
	} else {
		writeError(w, http.StatusUnprocessableEntity, "validation_failed", err.Error())
	}
	return true
}

func environmentResponse(item domain.Environment) map[string]any {
	var policy any = map[string]any{}
	if item.PolicyJSON != "" {
		_ = json.Unmarshal([]byte(item.PolicyJSON), &policy)
	}
	return map[string]any{"id": item.ID, "tenant_id": item.TenantID, "name": item.Name, "policy": policy, "created_at": item.CreatedAt, "updated_at": item.UpdatedAt}
}

func logicalModelResponse(item domain.LogicalModel) map[string]any {
	return map[string]any{"id": item.ID, "tenant_id": item.TenantID, "name": item.Name, "description": item.Description, "created_at": item.CreatedAt, "updated_at": item.UpdatedAt}
}

func endpointResponse(item domain.Endpoint) map[string]any {
	residency := item.Residency
	if residency == "" {
		residency = "any"
	}
	return map[string]any{"id": item.ID, "tenant_id": item.TenantID, "logical_model_id": item.LogicalModelID, "environment_id": item.EnvironmentID, "name": item.Name, "desired_state": item.DesiredState, "observed_state": item.ObservedState, "active_serving_plan_id": item.ActiveServingPlanID, "candidate_serving_plan_id": item.CandidateServingPlanID, "residency": residency, "created_at": item.CreatedAt, "updated_at": item.UpdatedAt}
}

func bindingResponse(item domain.BackendBinding) map[string]any {
	var config any = map[string]any{}
	name, targetID := item.Name, item.TargetID
	if item.ConfigJSON != "" {
		var raw map[string]any
		if err := json.Unmarshal([]byte(item.ConfigJSON), &raw); err == nil {
			if billingMode, _ := raw["billing_mode"].(string); billingMode == "customer_wallet" {
				config = customerManagedBindingConfig(raw)
				name, targetID = "infercrane-standard", ""
			} else {
				config = raw
			}
		}
	}
	return map[string]any{"id": item.ID, "tenant_id": item.TenantID, "endpoint_id": item.EndpointID, "name": name, "kind": item.Kind, "ownership_mode": item.OwnershipMode, "deployment_id": item.DeploymentID, "target_id": targetID, "config": config, "created_at": item.CreatedAt, "updated_at": item.UpdatedAt}
}

func customerManagedBindingConfig(raw map[string]any) map[string]any {
	visible := map[string]any{"service": "infercrane-standard", "billing_mode": "customer_wallet"}
	for _, key := range []string{
		"enabled", "request_limit", "cost_limit_microusd", "max_request_cost_microusd",
		"input_microusd_per_mtok", "output_microusd_per_mtok", "rate_card_valid_until",
	} {
		if value, ok := raw[key]; ok {
			visible[key] = value
		}
	}
	return visible
}

func servingPlanResponse(item domain.ServingPlan) map[string]any {
	response := map[string]any{"id": item.ID, "tenant_id": item.TenantID, "endpoint_id": item.EndpointID, "version": item.Version, "routing_policy": item.RoutingPolicy, "spec_digest": item.SpecDigest, "bindings": item.Bindings, "created_at": item.CreatedAt}
	if item.MigrationVerdictID != "" {
		response["migration_verdict_id"] = item.MigrationVerdictID
	}
	return response
}

func resolvedEndpointResponse(item domain.ResolvedEndpoint) map[string]any {
	bindings := make([]map[string]any, 0, len(item.Bindings))
	for _, binding := range item.Bindings {
		bindings = append(bindings, bindingResponse(binding))
	}
	response := map[string]any{"endpoint": endpointResponse(item.Endpoint), "logical_model": logicalModelResponse(item.LogicalModel), "environment": environmentResponse(item.Environment), "active_plan": servingPlanResponse(item.ActivePlan), "bindings": bindings}
	if item.CandidatePlan != nil {
		response["candidate_plan"] = servingPlanResponse(*item.CandidatePlan)
	}
	return response
}

func (a API) whoami(w http.ResponseWriter, r *http.Request) {
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	writeJSON(w, http.StatusOK, map[string]any{"principal": map[string]any{"id": principal.ID, "tenant_id": principal.TenantID, "name": principal.Name, "role": principal.Role, "kind": principal.Kind, "scopes": principal.Scopes}})
}

func (a API) consoleSession(w http.ResponseWriter, r *http.Request) {
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	writeJSON(w, http.StatusOK, map[string]any{
		"principal":    map[string]any{"id": principal.ID, "tenant_id": principal.TenantID, "name": principal.Name, "role": principal.Role, "kind": principal.Kind, "scopes": principal.Scopes},
		"organization": map[string]any{"id": principal.TenantID},
		"entitlements": []string{"web_console_access"},
	})
}

func (a API) configureConsoleAccess(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(consoleIdentityStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "console identity storage is not configured")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	var request domain.ConsoleIdentityProvisioning
	if !decodeMutationBody(w, r, &request) {
		return
	}
	identity, err := store.ProvisionConsoleIdentity(r.Context(), actor.TenantID, request)
	if errors.Is(err, domain.ErrConflict) {
		writeError(w, http.StatusConflict, "conflict", "external identity is already mapped")
		return
	}
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "validation_failed", err.Error())
		return
	}
	outcome := "revoked"
	if identity.Access {
		outcome = "granted"
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "console.access." + outcome, ResourceType: "user", ResourceName: identity.UserID, Outcome: "succeeded"})
	writeJSON(w, http.StatusOK, map[string]any{"identity": identity})
}

func (a API) consoleAccess(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(consoleIdentityListStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "console identity storage is not configured")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	identities, err := store.ConsoleIdentitiesForTenant(r.Context(), actor.TenantID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "console membership lookup failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": identities})
}

func (a API) diagnostics(w http.ResponseWriter, r *http.Request) {
	// The report describes this server, not the caller's workspace: its
	// database, binary paths, and the operator's provider credentials. A
	// workspace on a shared control plane gets none of it.
	if actor, _ := r.Context().Value(identityKey{}).(domain.Principal); !a.operatorWorkspace(actor) {
		writeError(w, http.StatusForbidden, "diagnostics_operator_only", "control-plane diagnostics are for the operator of this control plane; your workspace, sign-in, and endpoints are checked by infercrane doctor on your machine and infercrane doctor ENDPOINT")
		return
	}
	if a.Diagnostics == nil {
		writeError(w, http.StatusServiceUnavailable, "diagnostics_unavailable", "control-plane diagnostics are not configured")
		return
	}
	cloud, err := strconv.ParseBool(defaultValue(r.URL.Query().Get("cloud"), "false"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "cloud must be true or false")
		return
	}
	serverless, err := strconv.ParseBool(defaultValue(r.URL.Query().Get("serverless"), "false"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "serverless must be true or false")
		return
	}
	aws, err := strconv.ParseBool(defaultValue(r.URL.Query().Get("aws"), "false"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "aws must be true or false")
		return
	}
	gcp, err := strconv.ParseBool(defaultValue(r.URL.Query().Get("gcp"), "false"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "gcp must be true or false")
		return
	}
	kubernetes, err := strconv.ParseBool(defaultValue(r.URL.Query().Get("kubernetes"), "false"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "kubernetes must be true or false")
		return
	}
	gpu := strings.TrimSpace(defaultValue(r.URL.Query().Get("gpu"), support.DefaultGPU))
	if gpu == "" || len(gpu) > 100 || strings.ContainsAny(gpu, "\r\n\x00") {
		writeError(w, http.StatusBadRequest, "invalid_request", "gpu must be a valid GPU type")
		return
	}
	writeJSON(w, http.StatusOK, a.Diagnostics(r.Context(), cloud, serverless, aws, gcp, kubernetes, gpu))
}

// operatorWorkspace reports whether a principal belongs to one of the
// operator's own workspaces: the bootstrap key's, or one allowed to read the
// control plane's environment (the Model API operator workspace,
// INFERCRANE_ENV_SECRET_TENANTS, or every workspace when that is "*" on a
// control plane that serves one customer).
func (a API) operatorWorkspace(actor domain.Principal) bool {
	if actor.ID == "bootstrap" || actor.TenantID == secrets.BootstrapTenant {
		return true
	}
	if checker, ok := a.Secrets.(interface{ AllowsTenant(string) bool }); ok && actor.TenantID != "" {
		return checker.AllowsTenant(actor.TenantID)
	}
	return false
}

func (a API) controlPlaneInstances(w http.ResponseWriter, r *http.Request) {
	membership, ok := a.Store.(controlPlaneMembershipStore)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "membership_unavailable", "control-plane membership is not configured")
		return
	}
	instances, err := membership.ControlPlaneInstances(r.Context(), 45*time.Second)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "control-plane membership could not be read")
		return
	}
	data := make([]map[string]any, 0, len(instances))
	for _, instance := range instances {
		data = append(data, map[string]any{"id": instance.ID, "binary_version": instance.BinaryVersion, "protocol_min": instance.ProtocolMin, "protocol_max": instance.ProtocolMax, "started_at": instance.StartedAt, "heartbeat_at": instance.HeartbeatAt, "draining": instance.Draining})
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data, "count": len(data), "live_window_seconds": 45})
}

func defaultValue(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

func (a API) intelligence() (intelligenceStore, bool) {
	store, ok := a.Store.(intelligenceStore)
	return store, ok
}

func (a API) optimization() (optimizationStore, bool) {
	store, ok := a.Store.(optimizationStore)
	return store, ok
}
func (a API) contextBurst() (contextBurstStore, bool) {
	s, ok := a.Store.(contextBurstStore)
	return s, ok
}
func (a API) createContextPassport(w http.ResponseWriter, r *http.Request) {
	s, ok := a.contextBurst()
	if !ok {
		writeError(w, 501, "context_passport_unavailable", "Context Passport storage is not configured")
		return
	}
	var request struct {
		Deployment         string         `json:"deployment"`
		TTLSeconds         int            `json:"ttl_seconds"`
		PreferredBindingID string         `json:"preferred_binding_id"`
		PreferredTargetID  string         `json:"preferred_target_id"`
		CacheHints         map[string]any `json:"cache_hints"`
		Metadata           map[string]any `json:"metadata"`
	}
	if !decodeMutationBody(w, r, &request) {
		return
	}
	if request.TTLSeconds == 0 {
		request.TTLSeconds = 3600
	}
	if request.Deployment == "" || request.TTLSeconds < 60 || request.TTLSeconds > 2592000 {
		writeError(w, 422, "validation_failed", "deployment and ttl_seconds 60..2592000 are required")
		return
	}
	if request.CacheHints == nil {
		request.CacheHints = map[string]any{}
	}
	if request.Metadata == nil {
		request.Metadata = map[string]any{}
	}
	cache, _ := json.Marshal(request.CacheHints)
	metadata, _ := json.Marshal(request.Metadata)
	p := r.Context().Value(identityKey{}).(domain.Principal)
	row, err := s.CreateContextPassport(r.Context(), p.TenantID, request.Deployment, domain.ContextPassport{PreferredBindingID: request.PreferredBindingID, PreferredTargetID: request.PreferredTargetID, CacheHintsJSON: string(cache), MetadataJSON: string(metadata), ExpiresAt: time.Now().UTC().Add(time.Duration(request.TTLSeconds) * time.Second)})
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, 404, "not_found", "deployment was not found")
		return
	}
	if err != nil {
		writeError(w, 422, "validation_failed", err.Error())
		return
	}
	if a.ContextPassports != nil {
		a.ContextPassports.Put(contextpassport.Hint{ID: row.ID, TenantID: row.TenantID, SubjectID: row.DeploymentName, PreferredBindingID: row.PreferredBindingID, PreferredTargetID: row.PreferredTargetID, ExpiresAt: row.ExpiresAt})
	}
	writeJSON(w, 201, map[string]any{"context_passport": contextPassportResponse(row), "durable_kv": false})
}
func (a API) getContextPassport(w http.ResponseWriter, r *http.Request) {
	s, ok := a.contextBurst()
	if !ok {
		writeError(w, 501, "context_passport_unavailable", "Context Passport storage is not configured")
		return
	}
	p := r.Context().Value(identityKey{}).(domain.Principal)
	row, err := s.ContextPassport(r.Context(), p.TenantID, r.PathValue("id"))
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, 404, "not_found", "Context Passport was not found")
		return
	}
	if err != nil {
		writeError(w, 500, "internal", "Context Passport lookup failed")
		return
	}
	writeJSON(w, 200, map[string]any{"context_passport": contextPassportResponse(row), "durable_kv": false})
}
func contextPassportResponse(row domain.ContextPassport) map[string]any {
	return map[string]any{"id": row.ID, "deployment_id": row.DeploymentID, "endpoint_id": row.EndpointID, "status": row.Status, "preferred_binding_id": row.PreferredBindingID, "preferred_target_id": row.PreferredTargetID, "cache_hints": json.RawMessage(row.CacheHintsJSON), "metadata": json.RawMessage(row.MetadataJSON), "last_activity": row.LastActivity, "expires_at": row.ExpiresAt, "created_at": row.CreatedAt, "updated_at": row.UpdatedAt}
}
func (a API) evaluateBurstGuard(w http.ResponseWriter, r *http.Request) {
	s, ok := a.contextBurst()
	if !ok {
		writeError(w, 501, "burst_guard_unavailable", "Burst Guard storage is not configured")
		return
	}
	var request struct {
		Enabled                        bool      `json:"enabled"`
		QueueThreshold                 int       `json:"queue_threshold"`
		BreachIntervals                int       `json:"breach_intervals"`
		RecoveryIntervals              int       `json:"recovery_intervals"`
		CooldownSeconds                int       `json:"cooldown_seconds"`
		SignalMaxAgeSeconds            int       `json:"signal_max_age_seconds"`
		MaxIncrementalCostMicrousdHour int64     `json:"max_incremental_cost_microusd_hour"`
		QueueDepth                     int       `json:"queue_depth"`
		ConsecutiveBreaches            int       `json:"consecutive_breaches"`
		ConsecutiveRecovery            int       `json:"consecutive_recovery"`
		IncrementalCostMicrousdHour    int64     `json:"incremental_cost_microusd_hour"`
		ExternalHealthy                bool      `json:"external_healthy"`
		ObservedAt                     time.Time `json:"observed_at"`
	}
	if !decodeMutationBody(w, r, &request) {
		return
	}
	p := r.Context().Value(identityKey{}).(domain.Principal)
	policy, err := s.SetBurstGuardPolicy(r.Context(), p.TenantID, r.PathValue("name"), domain.BurstGuardPolicy{Enabled: request.Enabled, QueueThreshold: request.QueueThreshold, BreachIntervals: request.BreachIntervals, RecoveryIntervals: request.RecoveryIntervals, CooldownSeconds: request.CooldownSeconds, SignalMaxAgeSeconds: request.SignalMaxAgeSeconds, MaxIncrementalCostMicrousdHour: request.MaxIncrementalCostMicrousdHour})
	if err != nil {
		writeError(w, 422, "policy_required", err.Error())
		return
	}
	decision := burstguard.Evaluate(burstguard.Policy{Enabled: policy.Enabled, QueueThreshold: policy.QueueThreshold, BreachIntervals: policy.BreachIntervals, RecoveryIntervals: policy.RecoveryIntervals, SignalMaxAge: time.Duration(policy.SignalMaxAgeSeconds) * time.Second, MaxIncrementalCostMicrousdHour: policy.MaxIncrementalCostMicrousdHour}, burstguard.Signal{QueueDepth: request.QueueDepth, ConsecutiveBreaches: request.ConsecutiveBreaches, ConsecutiveRecovery: request.ConsecutiveRecovery, IncrementalCostMicrousdHour: request.IncrementalCostMicrousdHour, ObservedAt: request.ObservedAt, ExternalHealthy: request.ExternalHealthy}, time.Now().UTC())
	evidence, _ := json.Marshal(request)
	row, err := s.RecordBurstGuardDecision(r.Context(), domain.BurstGuardDecision{TenantID: p.TenantID, DeploymentID: policy.DeploymentID, PolicyID: policy.ID, Decision: decision.Action, Reason: decision.Reason, IncrementalCostMicrousdHour: decision.Cost, EvidenceJSON: string(evidence)})
	if err != nil {
		writeError(w, 500, "internal", "Burst Guard decision could not be persisted")
		return
	}
	writeJSON(w, 201, map[string]any{"decision": map[string]any{"id": row.ID, "action": row.Decision, "reason": row.Reason, "incremental_cost_microusd_hour": row.IncrementalCostMicrousdHour, "evidence": json.RawMessage(row.EvidenceJSON), "created_at": row.CreatedAt}, "routing_mutation": "policy_controller_only"})
}

func (a API) createFinOpsReport(w http.ResponseWriter, r *http.Request) {
	store, ok := a.optimization()
	if !ok {
		writeError(w, 501, "finops_unavailable", "FinOps storage is not configured")
		return
	}
	var request struct {
		WindowSeconds int `json:"window_seconds"`
	}
	if !decodeMutationBody(w, r, &request) {
		return
	}
	if request.WindowSeconds == 0 {
		request.WindowSeconds = 30 * 86400
	}
	if request.WindowSeconds < 1 || request.WindowSeconds > 365*86400 {
		writeError(w, 422, "validation_failed", "window_seconds must be 1..31536000")
		return
	}
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	name := r.PathValue("name")
	resolved, err := a.Store.ResolveForTenant(r.Context(), principal.TenantID, name)
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, 404, "not_found", "deployment was not found")
		return
	}
	if err != nil {
		writeError(w, 500, "internal", "deployment lookup failed")
		return
	}
	end := time.Now().UTC()
	start := end.Add(-time.Duration(request.WindowSeconds) * time.Second)
	benchmarks, err := a.Store.BenchmarksForDeployment(r.Context(), principal.TenantID, name, 100)
	if err != nil {
		writeError(w, 500, "internal", "cost evidence lookup failed")
		return
	}
	var evidence []finops.CostEvidence
	if costs, available := a.Store.(costEvidenceStore); available {
		rows, lookupErr := costs.CostEvidenceForDeployment(r.Context(), principal.TenantID, name, start, end, 1000)
		if lookupErr != nil {
			writeError(w, 500, "internal", "cost evidence lookup failed")
			return
		}
		for _, row := range rows {
			if row.EvidenceClass != "measured" {
				continue
			}
			validUntil := row.ValidUntil
			evidence = append(evidence, finops.CostEvidence{ID: row.ID, Scope: row.Scope, Resource: row.Resource, Source: row.Source, Currency: row.Currency, BillingUnit: row.BillingUnit, EvidenceClass: row.EvidenceClass, Amount: row.Amount, ObservedAt: row.ObservedAt, ValidUntil: &validUntil})
		}
	}
	// Benchmark price metadata remains a fallback when no current external cost
	// source is connected; unlike units are never silently combined.
	if len(evidence) == 0 {
		for _, b := range benchmarks {
			if b.CreatedAt.Before(start) {
				continue
			}
			var cost struct {
				Available  bool       `json:"available"`
				Hourly     *float64   `json:"hourly"`
				Currency   string     `json:"currency"`
				Source     string     `json:"source"`
				ObservedAt *time.Time `json:"observed_at"`
				ExpiresAt  *time.Time `json:"expires_at"`
			}
			// A benchmark priced at InferCrane's rate is not the customer's
			// cost, so it is no FinOps evidence.
			if json.Unmarshal([]byte(pricewithheld.CostMetadata(a.managedCompute(), b.CostMetadataJSON)), &cost) == nil && cost.Available && cost.Hourly != nil && cost.Source != "" && cost.Currency != "" && cost.ObservedAt != nil && !cost.ObservedAt.Before(start) && !cost.ObservedAt.After(end) {
				evidence = append(evidence, finops.CostEvidence{ID: b.ID, Scope: "deployment_hourly_rate", Resource: name, Source: cost.Source, Currency: cost.Currency, BillingUnit: "gpu_hour", EvidenceClass: "provider_reported", Amount: *cost.Hourly, ObservedAt: *cost.ObservedAt, ValidUntil: cost.ExpiresAt})
			}
		}
	}
	report := finops.Evaluate(end, evidence)
	summary, _ := json.Marshal(report)
	evidenceJSON, _ := json.Marshal(report.Evidence)
	persisted, err := store.RecordFinOpsReport(r.Context(), domain.FinOpsReport{TenantID: principal.TenantID, DeploymentID: resolved.Deployment.ID, DeploymentName: name, WindowStart: start, WindowEnd: end, Currency: report.Currency, Status: report.Status, KnownCost: report.KnownCost, EstimatedAvoidableCost: report.Avoidable, SummaryJSON: string(summary), EvidenceJSON: string(evidenceJSON), InputDigest: report.InputDigest})
	if err != nil {
		writeError(w, 500, "internal", "FinOps report could not be persisted")
		return
	}
	writeJSON(w, 201, map[string]any{"report": finOpsResponse(persisted)})
}

func (a API) finOpsReports(w http.ResponseWriter, r *http.Request) {
	store, ok := a.optimization()
	if !ok {
		writeError(w, 501, "finops_unavailable", "FinOps storage is not configured")
		return
	}
	p := r.Context().Value(identityKey{}).(domain.Principal)
	rows, err := store.FinOpsReports(r.Context(), p.TenantID, r.PathValue("name"), 20)
	if err != nil {
		writeError(w, 500, "internal", "FinOps report lookup failed")
		return
	}
	data := make([]any, 0, len(rows))
	for _, row := range rows {
		data = append(data, finOpsResponse(row))
	}
	writeJSON(w, 200, map[string]any{"data": data})
}
func finOpsResponse(row domain.FinOpsReport) map[string]any {
	return map[string]any{"id": row.ID, "deployment": row.DeploymentName, "window_start": row.WindowStart, "window_end": row.WindowEnd, "currency": row.Currency, "status": row.Status, "known_cost": row.KnownCost, "estimated_avoidable_cost": row.EstimatedAvoidableCost, "summary": json.RawMessage(row.SummaryJSON), "evidence": json.RawMessage(row.EvidenceJSON), "input_digest": row.InputDigest, "created_at": row.CreatedAt}
}

func (a API) createAutopilotPlan(w http.ResponseWriter, r *http.Request) {
	store, ok := a.optimization()
	if !ok {
		writeError(w, 501, "autopilot_unavailable", "Autopilot storage is not configured")
		return
	}
	decisions, ok := a.decisions()
	if !ok {
		writeError(w, 501, "autopilot_unavailable", "recommendation storage is not configured")
		return
	}
	var request struct {
		Objective string `json:"objective"`
	}
	if !decodeMutationBody(w, r, &request) {
		return
	}
	if request.Objective != "minimize_cost" {
		writeError(w, 422, "validation_failed", "v1 supports objective minimize_cost only")
		return
	}
	p := r.Context().Value(identityKey{}).(domain.Principal)
	name := r.PathValue("name")
	resolved, err := a.Store.ResolveForTenant(r.Context(), p.TenantID, name)
	if err != nil {
		writeError(w, 404, "not_found", "deployment was not found")
		return
	}
	rows, err := decisions.InferenceRecommendations(r.Context(), p.TenantID, name, 1)
	if err != nil || len(rows) == 0 || rows[0].Status != "recommended" {
		writeError(w, 409, "recommendation_required", "a current eligible recommendation is required")
		return
	}
	recommendation := rows[0]
	digest := sha256.Sum256([]byte(recommendation.InputSnapshotJSON))
	plan, created, err := store.CreateAutopilotPlan(r.Context(), domain.AutopilotPlan{TenantID: p.TenantID, DeploymentID: resolved.Deployment.ID, DeploymentName: name, RecommendationID: recommendation.ID, Objective: request.Objective, CandidateJSON: recommendation.CandidatesJSON, EvidenceJSON: recommendation.InputSnapshotJSON, InputDigest: hex.EncodeToString(digest[:])})
	if errors.Is(err, domain.ErrConflict) {
		writeError(w, 409, "plan_conflict", "the recommendation already has different plan content")
		return
	}
	if err != nil {
		writeError(w, 500, "internal", "advisory plan could not be persisted")
		return
	}
	status := 200
	if created {
		status = 201
	}
	writeJSON(w, status, map[string]any{"plan": autopilotResponse(plan), "mutation": "none"})
}
func (a API) getAutopilotPlan(w http.ResponseWriter, r *http.Request) {
	store, ok := a.optimization()
	if !ok {
		writeError(w, 501, "autopilot_unavailable", "Autopilot storage is not configured")
		return
	}
	p := r.Context().Value(identityKey{}).(domain.Principal)
	row, err := store.AutopilotPlan(r.Context(), p.TenantID, r.PathValue("id"), "", "")
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, 404, "not_found", "Autopilot plan was not found")
		return
	}
	if err != nil {
		writeError(w, 500, "internal", "Autopilot lookup failed")
		return
	}
	writeJSON(w, 200, map[string]any{"plan": autopilotResponse(row)})
}
func (a API) approveAutopilotPlan(w http.ResponseWriter, r *http.Request) {
	store, ok := a.optimization()
	if !ok {
		writeError(w, 501, "autopilot_unavailable", "Autopilot storage is not configured")
		return
	}
	var body map[string]json.RawMessage
	if !decodeMutationBody(w, r, &body) {
		return
	}
	if len(body) != 0 {
		writeError(w, 400, "invalid_request", "request body must be an empty object")
		return
	}
	p := r.Context().Value(identityKey{}).(domain.Principal)
	row, err := store.ApproveAutopilotPlan(r.Context(), p.TenantID, r.PathValue("id"), p.Name)
	if errors.Is(err, domain.ErrConflict) {
		writeError(w, 409, "invalid_state", "only advisory plans can be approved")
		return
	}
	if err != nil {
		writeError(w, 500, "internal", "plan approval failed")
		return
	}
	writeJSON(w, 200, map[string]any{"plan": autopilotResponse(row), "mutation": "none", "next": "create and validate a candidate explicitly"})
}
func autopilotResponse(row domain.AutopilotPlan) map[string]any {
	return map[string]any{"id": row.ID, "deployment": row.DeploymentName, "recommendation_id": row.RecommendationID, "status": row.Status, "objective": row.Objective, "candidates": json.RawMessage(row.CandidateJSON), "evidence": json.RawMessage(row.EvidenceJSON), "input_digest": row.InputDigest, "approved_by": row.ApprovedBy, "approved_at": row.ApprovedAt, "created_at": row.CreatedAt, "updated_at": row.UpdatedAt}
}

func (a API) captureReplay(w http.ResponseWriter, r *http.Request) {
	store, ok := a.intelligence()
	if !ok {
		writeError(w, http.StatusNotImplemented, "replay_unavailable", "replay storage is not configured")
		return
	}
	var request struct {
		WindowSeconds int `json:"window_seconds"`
		MaxRequests   int `json:"max_requests"`
	}
	if !decodeMutationBody(w, r, &request) {
		return
	}
	if request.WindowSeconds == 0 {
		request.WindowSeconds = 86400
	}
	if request.MaxRequests == 0 {
		request.MaxRequests = 1000
	}
	if request.WindowSeconds < 1 || request.WindowSeconds > 30*86400 || request.MaxRequests < 1 || request.MaxRequests > 10000 {
		writeError(w, http.StatusUnprocessableEntity, "validation_failed", "window_seconds must be 1..2592000 and max_requests 1..10000")
		return
	}
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	trace, err := store.CaptureReplayTrace(r.Context(), principal.TenantID, r.PathValue("name"), time.Duration(request.WindowSeconds)*time.Second, request.MaxRequests)
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, 404, "not_found", "deployment was not found")
		return
	}
	if err != nil {
		writeError(w, 500, "internal", "replay trace could not be captured")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"replay": replayTraceResponse(trace)})
}

func (a API) getReplay(w http.ResponseWriter, r *http.Request) {
	store, ok := a.intelligence()
	if !ok {
		writeError(w, 501, "replay_unavailable", "replay storage is not configured")
		return
	}
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	trace, err := store.ReplayTrace(r.Context(), principal.TenantID, r.PathValue("id"))
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, 404, "not_found", "replay trace was not found")
		return
	}
	if err != nil {
		writeError(w, 500, "internal", "replay trace lookup failed")
		return
	}
	writeJSON(w, 200, map[string]any{"replay": replayTraceResponse(trace)})
}

func (a API) replays(w http.ResponseWriter, r *http.Request) {
	store, ok := a.intelligence()
	if !ok {
		writeError(w, http.StatusNotImplemented, "replay_unavailable", "replay storage is not configured")
		return
	}
	limit := 20
	if raw := r.URL.Query().Get("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 100 {
			writeError(w, http.StatusBadRequest, "invalid_query", "limit must be between 1 and 100")
			return
		}
		limit = parsed
	}
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	traces, err := store.ReplayTraces(r.Context(), principal.TenantID, r.PathValue("name"), limit)
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "deployment was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "replay traces could not be read")
		return
	}
	data := make([]map[string]any, 0, len(traces))
	for _, trace := range traces {
		data = append(data, replayTraceResponse(trace))
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data, "content_recorded": false})
}

func replayTraceResponse(trace domain.ReplayTrace) map[string]any {
	return map[string]any{
		"id": trace.ID, "deployment_id": trace.DeploymentID, "deployment_name": trace.DeploymentName,
		"revision_id": trace.RevisionID, "schema_version": trace.SchemaVersion,
		"shape": json.RawMessage(trace.ShapeJSON), "summary": json.RawMessage(trace.SummaryJSON),
		"shape_digest": trace.ShapeDigest, "request_count": trace.RequestCount,
		"window_start": trace.WindowStart, "window_end": trace.WindowEnd, "created_at": trace.CreatedAt,
		"request_limit_reached": trace.RequestLimitReached,
		"endpoint_id":           trace.EndpointID, "endpoint_name": trace.EndpointName, "binding_id": trace.BindingID,
	}
}

func (a API) capacityIntelligence(w http.ResponseWriter, r *http.Request) {
	store, ok := a.intelligence()
	if !ok {
		writeError(w, 501, "capacity_intelligence_unavailable", "capacity intelligence storage is not configured")
		return
	}
	window := 30 * 24 * time.Hour
	if raw := r.URL.Query().Get("window_seconds"); raw != "" {
		seconds, err := strconv.Atoi(raw)
		if err != nil || seconds < 1 || seconds > 365*86400 {
			writeError(w, 422, "validation_failed", "window_seconds must be 1..31536000")
			return
		}
		window = time.Duration(seconds) * time.Second
	}
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	rows, err := store.CapacityIntelligence(r.Context(), principal.TenantID, window)
	if err != nil {
		writeError(w, 500, "internal", "capacity intelligence lookup failed")
		return
	}
	if rows == nil {
		rows = make([]domain.CapacitySummary, 0)
	}
	writeJSON(w, 200, map[string]any{"capacity": rows, "evidence": "observed", "sample_scope": "tenant", "window_seconds": int(window.Seconds())})
}

func (a API) createSandboxReference(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(externalWorkloadStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "sandbox_composition_unavailable", "sandbox composition storage is not configured")
		return
	}
	var request struct {
		Provider         string         `json:"provider"`
		ExternalID       string         `json:"external_id"`
		ExternalRevision string         `json:"external_revision"`
		Endpoint         string         `json:"endpoint"`
		TTLSeconds       int            `json:"ttl_seconds"`
		Metadata         map[string]any `json:"metadata"`
	}
	if !decodeMutationBody(w, r, &request) {
		return
	}
	if request.TTLSeconds == 0 {
		request.TTLSeconds = 1800
	}
	metadata, err := json.Marshal(request.Metadata)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "validation_failed", "sandbox metadata is invalid")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	reference, credential, err := store.CreateSandboxReference(r.Context(), actor.TenantID, domain.SandboxReference{Provider: request.Provider, ExternalID: request.ExternalID, ExternalRevision: request.ExternalRevision, EndpointName: request.Endpoint, MetadataJSON: string(metadata)}, time.Duration(request.TTLSeconds)*time.Second)
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "endpoint_not_found", "the endpoint was not found")
		return
	}
	if errors.Is(err, domain.ErrConflict) {
		writeError(w, http.StatusConflict, "conflict", err.Error()+"; rotate the existing sandbox credential instead of creating a duplicate")
		return
	}
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "validation_failed", err.Error())
		return
	}
	cacheSynchronized := a.refreshCredentialCache(r.Context())
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "sandbox.reference.create", ResourceType: "sandbox_reference", ResourceName: reference.ID, Outcome: "succeeded"})
	writeJSON(w, http.StatusCreated, map[string]any{
		"reference": sandboxReferenceResponse(reference), "credential": credential,
		"credential_once": true, "credential_cache_synchronized": cacheSynchronized,
		"external_resource_mutated": false,
	})
}

func (a API) sandboxReferences(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(externalWorkloadStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "sandbox_composition_unavailable", "sandbox composition storage is not configured")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	rows, err := store.SandboxReferences(r.Context(), actor.TenantID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "sandbox references could not be read")
		return
	}
	data := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		data = append(data, sandboxReferenceResponse(row))
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data, "execution_boundary": "external_provider"})
}

func (a API) rotateSandboxCredential(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(externalWorkloadStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "sandbox_composition_unavailable", "sandbox composition storage is not configured")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	credential, err := store.RotateSandboxCredential(r.Context(), actor.TenantID, r.PathValue("id"))
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "active sandbox reference was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "sandbox credential could not be rotated")
		return
	}
	cacheSynchronized := a.refreshCredentialCache(r.Context())
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "sandbox.credential.rotate", ResourceType: "sandbox_reference", ResourceName: r.PathValue("id"), Outcome: "succeeded"})
	writeJSON(w, http.StatusOK, map[string]any{"credential": credential, "credential_once": true, "credential_cache_synchronized": cacheSynchronized, "external_resource_mutated": false})
}

func (a API) revokeSandboxReference(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(externalWorkloadStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "sandbox_composition_unavailable", "sandbox composition storage is not configured")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	if err := store.RevokeSandboxReference(r.Context(), actor.TenantID, r.PathValue("id")); errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "sandbox reference was not found")
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "sandbox reference could not be revoked")
		return
	}
	cacheSynchronized := a.refreshCredentialCache(r.Context())
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "sandbox.reference.revoke", ResourceType: "sandbox_reference", ResourceName: r.PathValue("id"), Outcome: "succeeded"})
	writeJSON(w, http.StatusOK, map[string]any{"status": "stopped", "credential_revoked": true, "credential_cache_synchronized": cacheSynchronized, "external_resource_mutated": false})
}

func (a API) refreshCredentialCache(ctx context.Context) bool {
	if a.CredentialRefresh == nil {
		return false
	}
	refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	return a.CredentialRefresh(refreshCtx) == nil
}

func sandboxReferenceResponse(row domain.SandboxReference) map[string]any {
	status := row.Status
	if status == "referenced" && !row.ExpiresAt.After(time.Now().UTC()) {
		status = "expired"
	}
	return map[string]any{
		"id": row.ID, "provider": row.Provider, "external_id": row.ExternalID,
		"external_revision": row.ExternalRevision, "endpoint": row.EndpointName,
		"status": status, "metadata": json.RawMessage(row.MetadataJSON), "expires_at": row.ExpiresAt,
		"created_at": row.CreatedAt, "updated_at": row.UpdatedAt,
	}
}

func (a API) attachTrainingArtifact(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(externalWorkloadStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "training_handoff_unavailable", "training artifact handoff storage is not configured")
		return
	}
	var envelope passport.Envelope
	if !decodeMutationBody(w, r, &envelope) {
		return
	}
	payload, err := trainingartifact.Decode(envelope)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "invalid_training_handoff", err.Error())
		return
	}
	if payload.Deployment != r.PathValue("name") {
		writeError(w, http.StatusUnprocessableEntity, "handoff_binding_mismatch", "signed training handoff deployment does not match the request path")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	handoff := domain.TrainingArtifactHandoff{
		RevisionID: payload.RevisionID, Provider: payload.Provider, ExternalRunID: payload.ExternalRunID,
		Repository: payload.Repository, ImmutableRevision: payload.ImmutableRevision,
		ArtifactDigest: payload.ArtifactDigest, BaseModelIdentity: payload.BaseModelIdentity,
		Method: payload.Method, Framework: payload.Framework, FrameworkVersion: payload.FrameworkVersion,
		DatasetFingerprint: payload.DatasetFingerprint, PayloadDigest: envelope.Digest,
		Signature: envelope.Signature, PublicKey: envelope.PublicKey, Algorithm: envelope.Algorithm, KeyID: envelope.KeyID,
	}
	artifact := domain.ModelArtifact{
		Source: "training-handoff", Repository: payload.Repository, RequestedRevision: payload.ImmutableRevision,
		ImmutableRevision: payload.ImmutableRevision, ModelIdentity: payload.Repository + "@" + payload.ImmutableRevision,
		CacheState: "unknown", RuntimeCompatibilityJSON: "{}",
	}
	handoff, artifact, err = store.AttachTrainingArtifactHandoff(r.Context(), actor.TenantID, payload.Deployment, handoff, artifact)
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "revision_not_found", "the deployment revision was not found")
		return
	}
	if errors.Is(err, domain.ErrConflict) {
		writeError(w, http.StatusConflict, "immutable_artifact_conflict", err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "training_handoff_failed", err.Error())
		return
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "training_artifact.attach", ResourceType: "deployment_revision", ResourceName: payload.RevisionID, Outcome: "succeeded", Payload: `{"artifact_digest":"` + payload.ArtifactDigest + `","key_id":"` + envelope.KeyID + `"}`})
	writeJSON(w, http.StatusCreated, map[string]any{"handoff": trainingHandoffResponse(handoff), "artifact": artifactResponse(handoff.RevisionID, artifact), "training_executed_by_infercrane": false})
}

func (a API) trainingArtifacts(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(externalWorkloadStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "training_handoff_unavailable", "training artifact handoff storage is not configured")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	rows, err := store.TrainingArtifactHandoffs(r.Context(), actor.TenantID, r.PathValue("name"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "training artifact handoffs could not be read")
		return
	}
	data := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		data = append(data, trainingHandoffResponse(row))
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data, "execution_boundary": "external_training_system"})
}

func trainingHandoffResponse(row domain.TrainingArtifactHandoff) map[string]any {
	return map[string]any{
		"id": row.ID, "deployment_id": row.DeploymentID, "revision_id": row.RevisionID,
		"model_artifact_id": row.ModelArtifactID, "provider": row.Provider, "external_run_id": row.ExternalRunID,
		"repository": row.Repository, "immutable_revision": row.ImmutableRevision, "artifact_digest": row.ArtifactDigest,
		"base_model_identity": row.BaseModelIdentity, "method": row.Method, "framework": row.Framework,
		"framework_version": row.FrameworkVersion, "dataset_fingerprint": row.DatasetFingerprint,
		"payload_digest": row.PayloadDigest, "algorithm": row.Algorithm, "key_id": row.KeyID, "created_at": row.CreatedAt,
	}
}

func (a API) recordCacheObservation(w http.ResponseWriter, r *http.Request) {
	store, ok := a.intelligence()
	if !ok {
		writeError(w, 501, "artifact_cache_unavailable", "artifact cache storage is not configured")
		return
	}
	var request struct {
		Provider   string         `json:"provider"`
		Region     string         `json:"region"`
		Location   string         `json:"location"`
		State      string         `json:"state"`
		Source     string         `json:"source"`
		Evidence   map[string]any `json:"evidence"`
		TTLSeconds int            `json:"ttl_seconds"`
	}
	if !decodeMutationBody(w, r, &request) {
		return
	}
	if request.TTLSeconds == 0 {
		request.TTLSeconds = 300
	}
	evidence, _ := json.Marshal(request.Evidence)
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	observed := time.Now().UTC()
	row, err := store.RecordArtifactCacheObservation(r.Context(), principal.TenantID, domain.ArtifactCacheObservation{ModelArtifactID: r.PathValue("id"), Provider: request.Provider, Region: request.Region, Location: request.Location, State: request.State, Source: request.Source, EvidenceJSON: string(evidence), ObservedAt: observed, ExpiresAt: observed.Add(time.Duration(request.TTLSeconds) * time.Second)})
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, 404, "not_found", "model artifact was not found")
		return
	}
	if err != nil {
		writeError(w, 422, "validation_failed", err.Error())
		return
	}
	writeJSON(w, 201, map[string]any{"observation": artifactCacheObservationResponse(row)})
}

func (a API) artifactCacheState(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(artifactCacheStateStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "artifact_cache_unavailable", "artifact cache state is not configured")
		return
	}
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	observations, prefetches, err := store.ArtifactCacheState(r.Context(), principal.TenantID, r.PathValue("id"))
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "model artifact was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "artifact cache state could not be read")
		return
	}
	observationData := make([]map[string]any, 0, len(observations))
	for _, row := range observations {
		observationData = append(observationData, artifactCacheObservationResponse(row))
	}
	prefetchData := make([]map[string]any, 0, len(prefetches))
	for _, row := range prefetches {
		prefetchData = append(prefetchData, artifactPrefetchResponse(row))
	}
	writeJSON(w, http.StatusOK, map[string]any{"artifact_id": r.PathValue("id"), "observations": observationData, "prefetches": prefetchData, "execution_boundary": "provider_adapter"})
}

func (a API) requestPrefetch(w http.ResponseWriter, r *http.Request) {
	store, ok := a.intelligence()
	if !ok {
		writeError(w, 501, "artifact_prefetch_unavailable", "artifact prefetch storage is not configured")
		return
	}
	var request struct {
		Provider       string `json:"provider"`
		Region         string `json:"region"`
		Location       string `json:"location"`
		IdempotencyKey string `json:"idempotency_key"`
	}
	if !decodeMutationBody(w, r, &request) {
		return
	}
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	row, created, err := store.RequestArtifactPrefetch(r.Context(), principal.TenantID, domain.ArtifactPrefetch{ModelArtifactID: r.PathValue("id"), Provider: request.Provider, Region: request.Region, Location: request.Location, IdempotencyKey: request.IdempotencyKey})
	if errors.Is(err, domain.ErrConflict) {
		writeError(w, 409, "idempotency_conflict", "idempotency key already identifies another prefetch request")
		return
	}
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, 404, "not_found", "model artifact was not found")
		return
	}
	if err != nil {
		writeError(w, 422, "validation_failed", err.Error())
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	execution := "already_requested"
	if row.Status == "requested" || row.Status == "succeeded" && row.ErrorCode == "observation_pending" {
		execution = "not_configured"
		adapter := a.ArtifactCacheAdapters[row.Provider]
		executionStore, canExecute := a.Store.(artifactPrefetchExecutionStore)
		if adapter != nil && canExecute {
			durableContext, durableCancel := context.WithTimeout(context.WithoutCancel(r.Context()), 15*time.Second)
			defer durableCancel()
			artifact, artifactErr := executionStore.ModelArtifactForTenantByID(durableContext, principal.TenantID, row.ModelArtifactID)
			if errors.Is(artifactErr, domain.ErrNotFound) {
				row, _ = executionStore.UpdateArtifactPrefetch(durableContext, principal.TenantID, row.ID, "failed", "", "artifact_unavailable")
				execution = "failed"
			} else if artifactErr != nil {
				writeError(w, http.StatusInternalServerError, "prefetch_artifact_read_failed", "artifact identity could not be read; the durable prefetch request remains replayable")
				return
			} else {
				cacheRequest := artifactcache.Request{ArtifactID: artifact.ID, ModelIdentity: artifact.ModelIdentity, Provider: row.Provider, Region: row.Region, Location: row.Location, IdempotencyKey: row.IdempotencyKey}
				if requestErr := cacheRequest.Validate(); requestErr != nil {
					row, _ = executionStore.UpdateArtifactPrefetch(durableContext, principal.TenantID, row.ID, "failed", "", "invalid_prefetch_request")
					execution = "failed"
					writeError(w, http.StatusInternalServerError, "invalid_prefetch_request", "persisted artifact prefetch state could not form a valid provider request")
					return
				}
				adapterContext, cancel := context.WithTimeout(durableContext, 10*time.Second)
				operation, adapterErr := adapter.Prefetch(adapterContext, cacheRequest)
				cancel()
				if adapterErr != nil {
					failureCode, outcomeUnknown := artifactcache.Classify(adapterErr)
					status := "failed"
					execution = "provider_rejected"
					if outcomeUnknown {
						// The provider may have accepted the side effect before the response
						// was lost. Keep the request replayable under the same identity.
						status = "requested"
						execution = "provider_result_unknown"
					}
					row, adapterErr = executionStore.UpdateArtifactPrefetch(durableContext, principal.TenantID, row.ID, status, "", failureCode)
					if adapterErr != nil {
						writeError(w, http.StatusInternalServerError, "prefetch_checkpoint_failed", "provider prefetch result was unknown and its durable checkpoint could not be updated")
						return
					}
				} else {
					operationStatus := operation.Status
					if operationStatus == "" || operationStatus == "requested" {
						operationStatus = "running"
					}
					checkpointErrorCode := operation.ErrorCode
					if operationStatus == "succeeded" && checkpointErrorCode == "" {
						checkpointErrorCode = "observation_pending"
					}
					row, adapterErr = executionStore.UpdateArtifactPrefetch(durableContext, principal.TenantID, row.ID, operationStatus, operation.ProviderOperationID, checkpointErrorCode)
					if adapterErr != nil {
						writeError(w, http.StatusInternalServerError, "prefetch_checkpoint_failed", "provider accepted prefetch but its operation could not be checkpointed")
						return
					}
					execution = "provider_accepted"
					if operationStatus == "succeeded" {
						observeContext, observeCancel := context.WithTimeout(durableContext, 10*time.Second)
						observation, observeErr := adapter.Observe(observeContext, cacheRequest)
						observeCancel()
						observationValid := (observation.State == "present" || observation.State == "prefetching" || observation.State == "missing" || observation.State == "unknown") && json.Valid([]byte(observation.EvidenceJSON)) && !observation.ObservedAt.IsZero() && observation.ExpiresAt.After(observation.ObservedAt)
						if observeErr == nil && observationValid {
							_, observeErr = store.RecordArtifactCacheObservation(durableContext, principal.TenantID, domain.ArtifactCacheObservation{ModelArtifactID: artifact.ID, Provider: row.Provider, Region: row.Region, Location: row.Location, State: observation.State, Source: observation.Source, EvidenceJSON: observation.EvidenceJSON, ObservedAt: observation.ObservedAt, ExpiresAt: observation.ExpiresAt})
						}
						if observeErr != nil || !observationValid {
							execution = "provider_completed_observation_pending"
						} else {
							cleared, clearErr := executionStore.UpdateArtifactPrefetch(durableContext, principal.TenantID, row.ID, "succeeded", operation.ProviderOperationID, operation.ErrorCode)
							if clearErr != nil {
								execution = "provider_completed_observation_pending"
							} else {
								row = cleared
								execution = "provider_completed"
							}
						}
					}
				}
			}
		}
	}
	writeJSON(w, status, map[string]any{"prefetch": artifactPrefetchResponse(row), "created": created, "execution": execution})
}

func artifactCacheObservationResponse(row domain.ArtifactCacheObservation) map[string]any {
	return map[string]any{"id": row.ID, "model_artifact_id": row.ModelArtifactID, "provider": row.Provider, "region": row.Region, "location": row.Location, "state": row.State, "source": row.Source, "evidence": json.RawMessage(row.EvidenceJSON), "observed_at": row.ObservedAt, "expires_at": row.ExpiresAt, "created_at": row.CreatedAt}
}

func artifactPrefetchResponse(row domain.ArtifactPrefetch) map[string]any {
	return map[string]any{"id": row.ID, "model_artifact_id": row.ModelArtifactID, "provider": row.Provider, "region": row.Region, "location": row.Location, "status": row.Status, "idempotency_key": row.IdempotencyKey, "provider_operation_id": row.ProviderOperationID, "error_code": row.ErrorCode, "created_at": row.CreatedAt, "updated_at": row.UpdatedAt}
}

func (a API) runBenchmark(w http.ResponseWriter, r *http.Request) {
	if a.BenchmarkRunner == nil || a.GatewayURL == "" {
		writeError(w, http.StatusServiceUnavailable, "benchmark_unavailable", "AIPerf benchmark execution is not configured")
		return
	}
	var request struct {
		Requests       int     `json:"requests"`
		Concurrency    int     `json:"concurrency"`
		InputTokens    int     `json:"input_tokens"`
		OutputTokens   int     `json:"output_tokens"`
		RandomSeed     int64   `json:"random_seed"`
		Runs           int     `json:"runs"`
		WarmupRequests int     `json:"warmup_requests"`
		Cooldown       int     `json:"run_cooldown_seconds"`
		ArrivalPattern string  `json:"arrival_pattern"`
		RequestRate    float64 `json:"request_rate"`
		Revision       string  `json:"revision"`
		Streaming      *bool   `json:"streaming"`
		TTFTSLOMS      float64 `json:"ttft_slo_ms"`
		TPOTSLOMS      float64 `json:"tpot_slo_ms"`
		LatencySLOMS   float64 `json:"latency_slo_ms"`
		Profile        string  `json:"profile"`
		ProfileVersion string  `json:"profile_version"`
	}
	if !decodeMutationBody(w, r, &request) {
		return
	}
	if request.Requests < 1 || request.Requests > 100000 || request.Concurrency < 1 || request.Concurrency > request.Requests {
		writeError(w, http.StatusUnprocessableEntity, "validation_failed", "requests must be 1..100000 and concurrency must be 1..requests")
		return
	}
	if request.RandomSeed == 0 {
		request.RandomSeed = 17
	}
	if request.Runs == 0 {
		request.Runs = 1
	}
	if request.InputTokens == 0 {
		request.InputTokens = 128
	}
	if request.OutputTokens == 0 {
		request.OutputTokens = 32
	}
	if request.InputTokens < 1 || request.InputTokens > 1000000 || request.OutputTokens < 1 || request.OutputTokens > 1000000 {
		writeError(w, http.StatusUnprocessableEntity, "validation_failed", "input_tokens and output_tokens must be 1..1000000")
		return
	}
	if request.TTFTSLOMS < 0 || request.TPOTSLOMS < 0 || request.LatencySLOMS < 0 {
		writeError(w, http.StatusUnprocessableEntity, "validation_failed", "benchmark SLO thresholds cannot be negative")
		return
	}
	request.ArrivalPattern = strings.ToLower(strings.TrimSpace(request.ArrivalPattern))
	validArrival := request.ArrivalPattern == "" || request.ArrivalPattern == "constant" || request.ArrivalPattern == "poisson" || request.ArrivalPattern == "gamma"
	if request.Runs < 1 || request.Runs > 10 || request.WarmupRequests < 0 || request.WarmupRequests > 100000 || request.Cooldown < 0 || request.Cooldown > 3600 || !validArrival || (request.ArrivalPattern == "") != (request.RequestRate == 0) || request.RequestRate < 0 || math.IsNaN(request.RequestRate) || math.IsInf(request.RequestRate, 0) {
		writeError(w, http.StatusUnprocessableEntity, "validation_failed", "runs must be 1..10; warmup requests 0..100000; cooldown 0..3600; arrival pattern and a finite positive request rate must be supplied together")
		return
	}
	if request.Profile != "" {
		if _, profileErr := performanceprofile.Get(request.Profile); profileErr != nil || request.ProfileVersion != performanceprofile.Version {
			writeError(w, http.StatusUnprocessableEntity, "validation_failed", "benchmark profile and version must identify a supported immutable workload profile")
			return
		}
	}
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	resolved, err := a.Store.ResolveForTenant(r.Context(), principal.TenantID, r.PathValue("name"))
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, 404, "not_found", "deployment was not found")
		return
	}
	if err != nil {
		writeError(w, 500, "internal", "deployment lookup failed")
		return
	}
	deployment := resolved.Deployment
	if deployment.ActiveRevisionID == "" {
		writeError(w, 409, "deployment_not_ready", "deployment has no active revision")
		return
	}
	revisions, err := a.Store.Revisions(r.Context(), principal.TenantID, deployment.Name)
	if err != nil {
		writeError(w, 500, "internal", "revision lookup failed")
		return
	}
	selectedRevisionID := deployment.ActiveRevisionID
	selector := strings.TrimSpace(request.Revision)
	if selector == "" || selector == "active" {
		selector = "active"
	} else if selector == "candidate" {
		if deployment.CandidateRevisionID == "" {
			writeError(w, http.StatusConflict, "candidate_unavailable", "deployment has no staged revision")
			return
		}
		selectedRevisionID = deployment.CandidateRevisionID
	} else {
		selectedRevisionID = selector
	}
	var revision domain.DeploymentRevision
	for _, candidate := range revisions {
		if candidate.ID == selectedRevisionID {
			revision = candidate
			break
		}
	}
	if revision.ID == "" {
		writeError(w, 404, "revision_not_found", "selected revision metadata is unavailable")
		return
	}
	var revisionSpec domain.DeploymentRevisionSpec
	if err = json.Unmarshal([]byte(revision.SpecJSON), &revisionSpec); err != nil {
		writeError(w, 500, "internal", "selected revision specification is invalid")
		return
	}
	artifact, artifactErr := a.Store.ModelArtifactForRevision(r.Context(), principal.TenantID, revision.ID)
	if errors.Is(artifactErr, domain.ErrNotFound) {
		writeError(w, 409, "artifact_unresolved", "selected revision has no immutable ModelArtifact identity")
		return
	}
	if artifactErr != nil {
		writeError(w, 500, "internal", "model artifact lookup failed")
		return
	}
	endpoint, model, apiKeyEnv := a.GatewayURL, deployment.Name, "INFERCRANE_API_KEY"
	credential := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	provider := ""
	if selectedRevisionID != deployment.ActiveRevisionID {
		replicas, replicaErr := a.Store.ReplicasForDeployment(r.Context(), principal.TenantID, deployment.ID)
		if replicaErr != nil {
			writeError(w, 500, "internal", "selected revision replica lookup failed")
			return
		}
		var selected domain.Replica
		selectedOrdinal := int(^uint(0) >> 1)
		for _, replica := range replicas {
			if replica.RevisionID == selectedRevisionID && replica.Health == "healthy" && (replica.LifecycleState == "ready" || replica.LifecycleState == "active") && replica.Endpoint != "" && replica.Ordinal < selectedOrdinal {
				selected, selectedOrdinal = replica, replica.Ordinal
			}
		}
		endpoint, provider = selected.Endpoint, selected.Provider
		if provider == "" {
			writeError(w, 409, "candidate_not_ready", "selected revision has no healthy ready endpoint")
			return
		}
		backend := a.Backends[provider]
		// The replica is sent the credential it was started with and no other:
		// its address belongs to the workload, which may be the tenant's own
		// image in the tenant's own account.
		credential = backend.workerCredential(deployment, selected)
		if credential == "" {
			writeError(w, 503, "benchmark_unavailable", "candidate benchmark credential is not configured for provider "+provider)
			return
		}
		model = revisionSpec.Model
		if backend.APIKeyEnv != "" {
			apiKeyEnv = backend.APIKeyEnv
		}
	}
	streaming := true
	if request.Streaming != nil {
		streaming = *request.Streaming
	}
	benchmarkStartedAt := time.Now().UTC()
	measured, err := a.BenchmarkRunner.Run(r.Context(), benchmark.Config{Binary: a.AIPerfBinary, Endpoint: endpoint, APIKey: credential, APIKeyEnv: apiKeyEnv, Model: model, Tokenizer: artifact.Repository, Requests: request.Requests, Concurrency: request.Concurrency, InputTokens: request.InputTokens, OutputTokens: request.OutputTokens, ProfileRuns: request.Runs, WarmupRequests: request.WarmupRequests, ProfileRunCooldown: time.Duration(request.Cooldown) * time.Second, ArrivalPattern: request.ArrivalPattern, RequestRate: request.RequestRate, RandomSeed: request.RandomSeed, Streaming: &streaming, TTFTSLOMS: request.TTFTSLOMS, TPOTSLOMS: request.TPOTSLOMS, LatencySLOMS: request.LatencySLOMS})
	benchmarkEndedAt := time.Now().UTC()
	if err != nil {
		writeError(w, 502, "benchmark_failed", err.Error())
		return
	}
	if provider == "" && len(resolved.Targets) > 0 {
		provider = resolved.Targets[0].Provider
	}
	benchmarkProvider := revisionSpec.Cloud
	if benchmarkProvider == "" {
		benchmarkProvider = provider
	}
	benchmarkRegion := revisionSpec.Region
	if benchmarkRegion == "" {
		replicas, replicaErr := a.Store.ReplicasForDeployment(r.Context(), principal.TenantID, deployment.ID)
		if replicaErr != nil {
			writeError(w, 500, "internal", "benchmark replica metadata lookup failed")
			return
		}
		for _, replica := range replicas {
			if replica.RevisionID == selectedRevisionID {
				benchmarkRegion = regionFromProviderDetails(replica.ProviderDetails)
				if benchmarkRegion != "" {
					break
				}
			}
		}
	}
	if revisionSpec.RuntimeVersion == "" && revisionSpec.Runtime == support.DefaultRuntime {
		revisionSpec.RuntimeVersion = support.DefaultRuntimeVersion
	}
	modelIdentity, artifactID := artifact.ModelIdentity, artifact.ID
	if revisionSpec.ComputeMode == "" {
		revisionSpec.ComputeMode = "elastic"
	}
	replicas, replicaErr := a.Store.ReplicasForDeployment(r.Context(), principal.TenantID, deployment.ID)
	if replicaErr != nil {
		writeError(w, 500, "internal", "benchmark replica metadata lookup failed")
		return
	}
	benchmarkReplicaCount := 0
	for _, replica := range replicas {
		if replica.RevisionID == selectedRevisionID && replica.Health == "healthy" && (replica.LifecycleState == "ready" || replica.LifecycleState == "active") {
			benchmarkReplicaCount++
		}
	}
	workload, _ := json.Marshal(map[string]any{"endpoint_type": "chat", "streaming": streaming, "request_count": request.Requests, "request_count_per_run": request.Requests, "profile_runs": request.Runs, "warmup_requests": request.WarmupRequests, "run_cooldown_seconds": request.Cooldown, "arrival_pattern": request.ArrivalPattern, "request_rate": request.RequestRate, "concurrency": request.Concurrency, "random_seed": request.RandomSeed, "input_tokens": request.InputTokens, "output_tokens": request.OutputTokens, "profile": request.Profile, "profile_version": request.ProfileVersion, "ttft_slo_ms": request.TTFTSLOMS, "tpot_slo_ms": request.TPOTSLOMS, "latency_slo_ms": request.LatencySLOMS, "confidence_95": measured.Confidence, "server_token_count": true, "revision_selector": selector, "direct_revision_validation": selectedRevisionID != deployment.ActiveRevisionID, "replicas": benchmarkReplicaCount})
	recordedRuntime := support.BenchmarkRuntimeConfig(revisionSpec.RuntimeArgs, revisionSpec.RuntimeEnv)
	if revisionSpec.KernelConfigs != nil {
		// A benchmark of a revision with tuned kernels names the set it served.
		recordedRuntime["kernel_configs"] = revisionSpec.KernelConfigs.Digest
	}
	runtimeConfig, _ := json.Marshal(recordedRuntime)
	var gpuCount *int
	if revisionSpec.GPU != "" {
		count := revisionSpec.GPUCount
		if count == 0 {
			count = 1
		}
		gpuCount = &count
	}
	var gpuUtilization *float64
	if evidenceStore, ok := a.Store.(benchmarkOperationalEvidenceStore); ok {
		gpuEvidence, evidenceErr := evidenceStore.BenchmarkOperationalMeasurement(r.Context(), principal.TenantID, deployment.ID, revision.ID, "gpu_utilization", benchmarkStartedAt, benchmarkEndedAt)
		if evidenceErr == nil && gpuEvidence.Availability == "available" && gpuEvidence.Value != nil && gpuEvidence.EvidenceClass == "measured" {
			gpuUtilization = gpuEvidence.Value
		}
	}
	costMetadata := benchmarkCostMetadata(r.Context(), a.Store, principal.TenantID, deployment.ID, revision.ID, benchmarkStartedAt, benchmarkEndedAt)
	persisted, err := a.Store.RecordBenchmark(r.Context(), domain.BenchmarkResult{TenantID: principal.TenantID, DeploymentID: deployment.ID, DeploymentName: deployment.Name, RevisionID: revision.ID, ModelArtifactID: artifactID, ModelIdentity: modelIdentity, Runtime: revisionSpec.Runtime, RuntimeVersion: revisionSpec.RuntimeVersion, RuntimeConfigJSON: string(runtimeConfig), Provider: benchmarkProvider, Region: benchmarkRegion, GPU: revisionSpec.GPU, GPUCount: gpuCount, ComputeMode: revisionSpec.ComputeMode, Tool: measured.Tool, ToolVersion: measured.ToolVersion, WorkloadJSON: string(workload), ReproductionCommand: measured.Command, RequestCount: measured.Requests, Succeeded: measured.Succeeded, Failed: measured.Failed, DurationSeconds: measured.DurationSeconds, RequestThroughput: measured.RequestThroughput, OutputTokenThroughput: measured.OutputTokenThroughput, TTFTP50MS: measured.TTFTP50MS, TTFTP95MS: measured.TTFTP95MS, TPOTP50MS: measured.TPOTP50MS, TPOTP95MS: measured.TPOTP95MS, LatencyP50MS: measured.LatencyP50MS, LatencyP95MS: measured.LatencyP95MS, Goodput: measured.Goodput, GPUUtilization: gpuUtilization, CostMetadataJSON: string(costMetadata)})
	if err != nil {
		writeError(w, 500, "internal", "benchmark result could not be persisted")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"benchmark": a.benchmarkResponse(persisted)})
}

func benchmarkCostMetadata(ctx context.Context, candidate any, tenant, deploymentID, revisionID string, startedAt, endedAt time.Time) []byte {
	unavailable := func(reason string) []byte {
		encoded, _ := json.Marshal(map[string]any{"available": false, "reason": reason})
		return encoded
	}
	costs, ok := candidate.(costEvidenceStore)
	if !ok {
		return unavailable("qualified provider cost evidence storage is not configured")
	}
	// Cost evidence carries a completed source window and a separate validity
	// window. Search the bounded retention horizon, then require the rate to be
	// valid for the entire benchmark and bound to this exact revision.
	rows, err := costs.CostEvidenceForDeployment(ctx, tenant, deploymentID, startedAt.Add(-366*24*time.Hour), endedAt, 1000)
	if err != nil {
		return unavailable("qualified provider cost evidence lookup failed")
	}
	for _, row := range rows {
		if row.RevisionID != revisionID || row.EvidenceClass != "measured" || row.BillingUnit != "hour" || !strings.HasPrefix(row.Scope, "deployment_hourly_rate/") || row.ObservedAt.After(startedAt) || row.ValidUntil.Before(endedAt) {
			continue
		}
		encoded, _ := json.Marshal(map[string]any{
			"available": true, "hourly": row.Amount, "currency": row.Currency,
			"billing_unit": row.BillingUnit, "source": row.Source, "resource": row.Resource,
			"evidence_class": row.EvidenceClass, "observed_at": row.ObservedAt,
			"valid_until": row.ValidUntil, "revision_id": row.RevisionID,
			// Cost evidence is what the tenant recorded for its deployment.
			pricewithheld.OriginKey: pricewithheld.OriginTenantRecorded,
		})
		return encoded
	}
	return unavailable("no fresh revision-bound deployment hourly cost evidence covered this benchmark")
}

func regionFromProviderDetails(details string) string {
	if strings.TrimSpace(details) == "" {
		return ""
	}
	var value any
	if json.Unmarshal([]byte(details), &value) != nil {
		return ""
	}
	var find func(any) string
	find = func(current any) string {
		switch typed := current.(type) {
		case map[string]any:
			for _, key := range []string{"region", "Region"} {
				if region, ok := typed[key].(string); ok && strings.TrimSpace(region) != "" {
					return strings.TrimSpace(region)
				}
			}
			for _, nested := range typed {
				if region := find(nested); region != "" {
					return region
				}
			}
		case []any:
			for _, nested := range typed {
				if region := find(nested); region != "" {
					return region
				}
			}
		}
		return ""
	}
	return find(value)
}

func (a API) benchmarks(w http.ResponseWriter, r *http.Request) {
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	rows, err := a.Store.BenchmarksForDeployment(r.Context(), principal.TenantID, r.PathValue("name"), limit)
	if err != nil {
		writeError(w, 500, "internal", "benchmark history lookup failed")
		return
	}
	data := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		data = append(data, a.benchmarkResponse(row))
	}
	writeJSON(w, 200, map[string]any{"data": data})
}

// managedCompute says this control plane sells managed compute (InferCrane
// Cloud): a price from the operator's catalog is then InferCrane's, and
// nothing it serves states it (pricewithheld).
func (a API) managedCompute() bool { return a.ManagedDeployments.Enabled }

// withholdInferCraneRate is the benchmarks as a reader may see them: a price
// at InferCrane's rate is replaced by the reason it is not shown.
func (a API) withholdInferCraneRate(rows []domain.BenchmarkResult) []domain.BenchmarkResult {
	out := make([]domain.BenchmarkResult, len(rows))
	for index, row := range rows {
		row.CostMetadataJSON = pricewithheld.CostMetadata(a.managedCompute(), row.CostMetadataJSON)
		out[index] = row
	}
	return out
}

// servedCampaign is a campaign as a reader may see it: each candidate's
// measured evidence carries a copy of its benchmark's cost metadata, which
// passes through the same rule as the benchmark rows.
func (a API) servedCampaign(campaign domain.OptimizationCampaign) domain.OptimizationCampaign {
	candidates := make([]domain.OptimizationCandidateRun, len(campaign.Candidates))
	for index, candidate := range campaign.Candidates {
		candidate.ActualEvidenceJSON = pricewithheld.Evidence(a.managedCompute(), candidate.ActualEvidenceJSON)
		candidates[index] = candidate
	}
	campaign.Candidates = candidates
	return campaign
}

func (a API) benchmarkResponse(row domain.BenchmarkResult) map[string]any {
	row = a.withholdInferCraneRate([]domain.BenchmarkResult{row})[0]
	return map[string]any{"id": row.ID, "deployment": row.DeploymentName, "revision_id": row.RevisionID, "model_artifact_id": row.ModelArtifactID, "model_identity": row.ModelIdentity, "runtime": row.Runtime, "runtime_version": row.RuntimeVersion, "runtime_configuration": json.RawMessage(row.RuntimeConfigJSON), "provider": row.Provider, "region": row.Region, "gpu": row.GPU, "gpu_count": row.GPUCount, "compute_mode": row.ComputeMode, "tool": row.Tool, "tool_version": row.ToolVersion, "workload": json.RawMessage(row.WorkloadJSON), "reproduction_command": row.ReproductionCommand, "request_count": row.RequestCount, "succeeded": row.Succeeded, "failed": row.Failed, "duration_seconds": row.DurationSeconds, "request_throughput": row.RequestThroughput, "output_token_throughput": row.OutputTokenThroughput, "ttft_p50_ms": row.TTFTP50MS, "ttft_p95_ms": row.TTFTP95MS, "tpot_p50_ms": row.TPOTP50MS, "tpot_p95_ms": row.TPOTP95MS, "latency_p50_ms": row.LatencyP50MS, "latency_p95_ms": row.LatencyP95MS, "goodput": row.Goodput, "gpu_utilization": row.GPUUtilization, "cost_metadata": json.RawMessage(row.CostMetadataJSON), "created_at": row.CreatedAt}
}

func (a API) captureRecipe(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(recipeLabStore)
	if !ok {
		writeError(w, 503, "recipe_store_unavailable", "recipe persistence is unavailable")
		return
	}
	var request struct {
		Name        string `json:"name"`
		Version     string `json:"version"`
		BenchmarkID string `json:"benchmark_id,omitempty"`
	}
	if !decodeMutationBody(w, r, &request) {
		return
	}
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	deploymentName := r.PathValue("name")
	resolved, err := a.Store.ResolveForTenant(r.Context(), principal.TenantID, deploymentName)
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, 404, "not_found", "deployment was not found")
		return
	}
	if err != nil || resolved.Deployment.ActiveRevisionID == "" {
		writeError(w, 409, "active_revision_required", "deployment must have an active revision")
		return
	}
	revisions, err := a.Store.Revisions(r.Context(), principal.TenantID, deploymentName)
	if err != nil {
		writeError(w, 500, "internal", "revision history lookup failed")
		return
	}
	var revision domain.DeploymentRevision
	for _, candidate := range revisions {
		if candidate.ID == resolved.Deployment.ActiveRevisionID {
			revision = candidate
			break
		}
	}
	if revision.ID == "" {
		writeError(w, 409, "active_revision_required", "active revision evidence is unavailable")
		return
	}
	artifact, err := a.Store.ModelArtifactForRevision(r.Context(), principal.TenantID, revision.ID)
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, 409, "immutable_artifact_required", "resolve an immutable model artifact before capturing a recipe")
		return
	}
	if err != nil {
		writeError(w, 500, "internal", "model artifact lookup failed")
		return
	}
	benchmarks, err := a.Store.BenchmarksForDeployment(r.Context(), principal.TenantID, deploymentName, 100)
	if err != nil {
		writeError(w, 500, "internal", "benchmark history lookup failed")
		return
	}
	var measured domain.BenchmarkResult
	for _, candidate := range benchmarks {
		if candidate.RevisionID == revision.ID && candidate.ModelIdentity == artifact.ModelIdentity && (request.BenchmarkID == "" || candidate.ID == request.BenchmarkID) {
			measured = candidate
			break
		}
	}
	if measured.ID == "" {
		writeError(w, 409, "measured_benchmark_required", "run an AIPerf benchmark for the active immutable revision before capturing a recipe")
		return
	}
	productVersion := a.ProductVersion
	if productVersion == "" {
		productVersion = "development"
	}
	value, err := recipe.Build(request.Name, request.Version, productVersion, artifact, revision, measured)
	if err != nil {
		writeError(w, 422, "invalid_recipe", err.Error())
		return
	}
	persisted, err := store.CreateModelRecipe(r.Context(), principal.TenantID, value)
	if errors.Is(err, domain.ErrConflict) {
		writeError(w, 409, "recipe_immutable", "recipe name and version already identify different content")
		return
	}
	if err != nil {
		writeError(w, 500, "recipe_persist_failed", "recipe could not be persisted")
		return
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: principal.TenantID, Actor: principal.Name, Action: "recipe.capture", ResourceType: "recipe", ResourceName: persisted.Name + "@" + persisted.Version, Outcome: "succeeded", Payload: `{"digest":"` + persisted.Digest + `"}`})
	writeJSON(w, http.StatusCreated, map[string]any{"recipe": recipeResponse(persisted)})
}

func (a API) recipes(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(recipeLabStore)
	if !ok {
		writeError(w, 503, "recipe_store_unavailable", "recipe persistence is unavailable")
		return
	}
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	rows, err := store.ModelRecipes(r.Context(), principal.TenantID, r.URL.Query().Get("query"), limit)
	if err != nil {
		writeError(w, 500, "internal", "could not list recipes")
		return
	}
	data := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		data = append(data, recipeResponse(row))
	}
	writeJSON(w, 200, map[string]any{"data": data})
}
func (a API) getRecipe(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(recipeLabStore)
	if !ok {
		writeError(w, 503, "recipe_store_unavailable", "recipe persistence is unavailable")
		return
	}
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	row, err := store.ModelRecipe(r.Context(), principal.TenantID, r.PathValue("name"), r.PathValue("version"))
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, 404, "not_found", "recipe was not found")
		return
	}
	if err != nil {
		writeError(w, 500, "internal", "recipe lookup failed")
		return
	}
	writeJSON(w, 200, map[string]any{"recipe": recipeResponse(row)})
}
func recipeResponse(row domain.ModelRecipe) map[string]any {
	return map[string]any{"id": row.ID, "name": row.Name, "version": row.Version, "digest": row.Digest, "payload": json.RawMessage(row.PayloadJSON), "provenance": json.RawMessage(row.ProvenanceJSON), "created_at": row.CreatedAt}
}

func (a API) evaluateLab(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(recipeLabStore)
	if !ok {
		writeError(w, 503, "lab_store_unavailable", "Inference Lab persistence is unavailable")
		return
	}
	var request struct {
		ModelIdentity   string   `json:"model_identity"`
		Objective       string   `json:"objective,omitempty"`
		WorkloadProfile string   `json:"workload_profile,omitempty"`
		MaxTTFTP95MS    *float64 `json:"max_ttft_p95_ms,omitempty"`
		MaxTPOTP95MS    *float64 `json:"max_tpot_p95_ms,omitempty"`
		MaxErrorRate    *float64 `json:"max_error_rate,omitempty"`
		MinGoodput      *float64 `json:"min_goodput,omitempty"`
		MinOutputTPS    *float64 `json:"min_output_tokens_second,omitempty"`
		MaxHourlyCost   *float64 `json:"max_hourly_cost,omitempty"`
		Region          string   `json:"region,omitempty"`
		MaxGPUCount     *int     `json:"max_gpu_count,omitempty"`
		WorkloadDigest  string   `json:"workload_digest,omitempty"`
	}
	if !decodeMutationBody(w, r, &request) {
		return
	}
	if request.Objective == "" {
		request.Objective = lab.ObjectiveLatency
	}
	validObjective := request.Objective == lab.ObjectiveLatency || request.Objective == lab.ObjectiveInteractive || request.Objective == lab.ObjectiveThroughput || request.Objective == lab.ObjectiveCostEfficiency
	validProfile := true
	if request.WorkloadProfile != "" {
		_, profileErr := performanceprofile.Get(request.WorkloadProfile)
		validProfile = profileErr == nil
	}
	validNonnegative := func(value *float64, maximum float64) bool {
		return value == nil || !math.IsNaN(*value) && !math.IsInf(*value, 0) && *value >= 0 && *value <= maximum
	}
	if strings.TrimSpace(request.ModelIdentity) == "" || !validObjective || !validProfile || !validNonnegative(request.MaxTTFTP95MS, 86400000) || !validNonnegative(request.MaxTPOTP95MS, 86400000) || !validNonnegative(request.MaxErrorRate, 1) || !validNonnegative(request.MinGoodput, math.MaxFloat64) || !validNonnegative(request.MinOutputTPS, math.MaxFloat64) || !validNonnegative(request.MaxHourlyCost, math.MaxFloat64) || request.MaxGPUCount != nil && (*request.MaxGPUCount < 1 || *request.MaxGPUCount > 1024) || len(request.Region) > 128 || request.WorkloadDigest != "" && (len(request.WorkloadDigest) != 64 || strings.Trim(request.WorkloadDigest, "0123456789abcdef") != "") {
		writeError(w, 422, "invalid_lab_input", "model identity, a supported objective, bounded measured constraints, optional workload profile, and optional SHA-256 workload digest are required")
		return
	}
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	evidence, err := store.BenchmarksForModel(r.Context(), principal.TenantID, request.ModelIdentity, 500)
	if err != nil {
		writeError(w, 500, "internal", "lab evidence lookup failed")
		return
	}
	// A price at InferCrane's rate is not the customer's: their Lab neither
	// states it nor ranks or limits on it.
	evidence = a.withholdInferCraneRate(evidence)
	value, err := lab.Evaluate(lab.Input{ModelIdentity: request.ModelIdentity, Objective: request.Objective, WorkloadProfile: request.WorkloadProfile, MaxTTFTP95MS: request.MaxTTFTP95MS, MaxTPOTP95MS: request.MaxTPOTP95MS, MaxErrorRate: request.MaxErrorRate, MinGoodput: request.MinGoodput, MinOutputTPS: request.MinOutputTPS, MaxHourlyCost: request.MaxHourlyCost, Region: request.Region, MaxGPUCount: request.MaxGPUCount, WorkloadDigest: request.WorkloadDigest}, evidence)
	if err != nil {
		writeError(w, 500, "internal", "lab evidence could not be canonicalized")
		return
	}
	persisted, err := store.RecordLabEvaluation(r.Context(), principal.TenantID, value)
	if err != nil {
		writeError(w, 500, "internal", "lab evaluation could not be persisted")
		return
	}
	var results json.RawMessage = json.RawMessage(persisted.ResultsJSON)
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: principal.TenantID, Actor: principal.Name, Action: "lab.evaluate", ResourceType: "model", ResourceName: request.ModelIdentity, Outcome: "succeeded", Payload: `{"input_digest":"` + persisted.InputDigest + `"}`})
	writeJSON(w, 201, map[string]any{"evaluation": map[string]any{"id": persisted.ID, "model_identity": persisted.ModelIdentity, "algorithm_version": persisted.AlgorithmVersion, "input": json.RawMessage(persisted.InputJSON), "input_digest": persisted.InputDigest, "results": results, "created_at": persisted.CreatedAt}})
}

func (a API) createPassport(w http.ResponseWriter, r *http.Request) {
	store, ok := a.passportsStore()
	if !ok {
		writeError(w, http.StatusNotImplemented, "passport_unavailable", "passport persistence is unavailable")
		return
	}
	if len(a.PassportPrivateKey) != ed25519.PrivateKeySize {
		writeError(w, http.StatusServiceUnavailable, "passport_signing_unavailable", "configure INFERCRANE_PASSPORT_SIGNING_KEY_FILE before issuing passports")
		return
	}
	var body struct {
		RevisionID string `json:"revision_id"`
	}
	if !decodeMutationBody(w, r, &body) {
		return
	}
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	payload, err := store.InferencePassportPayload(r.Context(), principal.TenantID, r.PathValue("name"), body.RevisionID)
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, 404, "not_found", "deployment or revision was not found")
		return
	}
	if err != nil {
		writeError(w, 500, "internal", "passport evidence could not be assembled")
		return
	}
	// The passport is signed as issued, so a price at InferCrane's rate is
	// left out before its evidence is finalized.
	for index := range payload.Benchmarks {
		payload.Benchmarks[index].CostMetadata = json.RawMessage(pricewithheld.CostMetadata(a.managedCompute(), string(payload.Benchmarks[index].CostMetadata)))
	}
	if guard := payload.GuardEvaluation; guard != nil {
		metrics, reasons := pricewithheld.GuardEvaluation(a.managedCompute(), string(guard.Metrics), string(guard.Reasons))
		guard.Metrics, guard.Reasons = json.RawMessage(metrics), json.RawMessage(reasons)
	}
	payload.Qualification = passport.SelectQualification(a.Integrations, payload.RevisionSpec)
	passport.FinalizeEvidence(&payload)
	envelope, err := passport.Sign(payload, a.PassportPrivateKey)
	if err != nil {
		writeError(w, 500, "passport_signing_failed", err.Error())
		return
	}
	resolved, err := a.Store.ResolveForTenant(r.Context(), principal.TenantID, r.PathValue("name"))
	if err != nil {
		writeError(w, 500, "internal", "deployment identity lookup failed")
		return
	}
	value, err := store.RecordInferencePassport(r.Context(), domain.InferencePassport{TenantID: principal.TenantID, DeploymentID: resolved.Deployment.ID, RevisionID: payload.RevisionID, PayloadJSON: envelope.PayloadJSON, PayloadDigest: envelope.Digest, Signature: envelope.Signature, PublicKey: envelope.PublicKey, Algorithm: envelope.Algorithm, KeyID: envelope.KeyID})
	if err != nil {
		writeError(w, 500, "passport_persist_failed", "signed passport could not be persisted")
		return
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: principal.TenantID, Actor: principal.Name, Action: "passport.issue", ResourceType: "deployment", ResourceName: r.PathValue("name"), Outcome: "succeeded", Payload: `{"digest":"` + value.PayloadDigest + `","key_id":"` + value.KeyID + `"}`})
	writeJSON(w, http.StatusCreated, map[string]any{"passport": passportResponse(value), "verified": passport.Verify(envelope) == nil})
}

func (a API) passports(w http.ResponseWriter, r *http.Request) {
	store, ok := a.passportsStore()
	if !ok {
		writeError(w, http.StatusNotImplemented, "passport_unavailable", "passport persistence is unavailable")
		return
	}
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	rows, err := store.InferencePassports(r.Context(), principal.TenantID, r.PathValue("name"), 100)
	if err != nil {
		writeError(w, 500, "internal", "passport history lookup failed")
		return
	}
	data := make([]any, 0, len(rows))
	for _, row := range rows {
		data = append(data, passportResponse(row))
	}
	writeJSON(w, 200, map[string]any{"data": data})
}

func passportResponse(row domain.InferencePassport) map[string]any {
	envelope := passport.Envelope{PayloadJSON: row.PayloadJSON, Digest: row.PayloadDigest, Signature: row.Signature, PublicKey: row.PublicKey, Algorithm: row.Algorithm, KeyID: row.KeyID}
	var payload passport.Payload
	_ = json.Unmarshal([]byte(row.PayloadJSON), &payload)
	return map[string]any{"id": row.ID, "revision_id": row.RevisionID, "payload": json.RawMessage(row.PayloadJSON), "digest": row.PayloadDigest, "signature": row.Signature, "public_key": row.PublicKey, "algorithm": row.Algorithm, "key_id": row.KeyID, "verified": passport.Verify(envelope) == nil, "complete": len(payload.MissingEvidence) == 0, "missing_evidence": payload.MissingEvidence, "created_at": row.CreatedAt}
}

func (a API) sloPolicy(w http.ResponseWriter, r *http.Request) {
	store, ok := a.decisions()
	if !ok {
		writeError(w, 503, "decision_store_unavailable", "inference decision storage is unavailable")
		return
	}
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	policy, err := store.SLOPolicy(r.Context(), principal.TenantID, r.PathValue("name"))
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, 404, "not_found", "SLO policy was not found")
		return
	}
	if err != nil {
		writeError(w, 500, "internal", "SLO policy lookup failed")
		return
	}
	writeJSON(w, 200, map[string]any{"policy": policy})
}

func (a API) setSLOPolicy(w http.ResponseWriter, r *http.Request) {
	store, ok := a.decisions()
	if !ok {
		writeError(w, 503, "decision_store_unavailable", "inference decision storage is unavailable")
		return
	}
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	var policy domain.SLOPolicy
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&policy); err != nil {
		writeError(w, 400, "invalid_request", "request body must be one strict JSON object")
		return
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeError(w, 400, "invalid_request", "request body must contain exactly one JSON object")
		return
	}
	if err := (decision.SLOPolicy{MaxTTFTP95MS: policy.MaxTTFTP95MS, MaxLatencyP95MS: policy.MaxLatencyP95MS, MaxErrorRate: policy.MaxErrorRate, MinOutputTokensSecond: policy.MinOutputTokensSecond, MaxHourlyCost: policy.MaxHourlyCost}).Validate(); err != nil {
		writeError(w, 422, "invalid_slo_policy", err.Error())
		return
	}
	persisted, err := store.SetSLOPolicy(r.Context(), principal.TenantID, r.PathValue("name"), policy)
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, 404, "not_found", "deployment was not found")
		return
	}
	if err != nil {
		writeError(w, 422, "invalid_slo_policy", err.Error())
		return
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: principal.TenantID, Actor: principal.Name, Action: "slo_policy.update", ResourceType: "deployment", ResourceName: r.PathValue("name"), Outcome: "succeeded"})
	writeJSON(w, 200, map[string]any{"policy": persisted})
}

func (a API) deleteSLOPolicy(w http.ResponseWriter, r *http.Request) {
	store, ok := a.decisions()
	if !ok {
		writeError(w, 503, "decision_store_unavailable", "inference decision storage is unavailable")
		return
	}
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	if err := store.DeleteSLOPolicy(r.Context(), principal.TenantID, r.PathValue("name")); errors.Is(err, domain.ErrNotFound) {
		writeError(w, 404, "not_found", "SLO policy was not found")
		return
	} else if err != nil {
		writeError(w, 500, "internal", "SLO policy could not be deleted")
		return
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: principal.TenantID, Actor: principal.Name, Action: "slo_policy.delete", ResourceType: "deployment", ResourceName: r.PathValue("name"), Outcome: "succeeded"})
	w.WriteHeader(http.StatusNoContent)
}

func (a API) recommendDeployment(w http.ResponseWriter, r *http.Request) {
	store, ok := a.decisions()
	if !ok {
		writeError(w, 503, "decision_store_unavailable", "inference decision storage is unavailable")
		return
	}
	var request map[string]json.RawMessage
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if err := decoder.Decode(&request); err != nil || request == nil || len(request) != 0 {
		writeError(w, 400, "invalid_request", "request body must be an empty JSON object")
		return
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeError(w, 400, "invalid_request", "request body must contain exactly one JSON object")
		return
	}
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	name := r.PathValue("name")
	resolved, err := a.Store.ResolveForTenant(r.Context(), principal.TenantID, name)
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, 404, "not_found", "deployment was not found")
		return
	}
	if err != nil {
		writeError(w, 500, "internal", "deployment lookup failed")
		return
	}
	policy, err := store.SLOPolicy(r.Context(), principal.TenantID, name)
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, 409, "slo_policy_required", "set an explicit SLO policy before requesting a recommendation")
		return
	}
	if err != nil {
		writeError(w, 500, "internal", "SLO policy lookup failed")
		return
	}
	benchmarks, err := a.Store.BenchmarksForDeployment(r.Context(), principal.TenantID, name, 100)
	if err != nil {
		writeError(w, 500, "internal", "benchmark evidence lookup failed")
		return
	}
	decisionPolicy := decision.SLOPolicy{MaxTTFTP95MS: policy.MaxTTFTP95MS, MaxLatencyP95MS: policy.MaxLatencyP95MS, MaxErrorRate: policy.MaxErrorRate, MinOutputTokensSecond: policy.MinOutputTokensSecond, MaxHourlyCost: policy.MaxHourlyCost}
	activeModelIdentity := ""
	if resolved.Deployment.ActiveRevisionID != "" {
		if artifact, artifactErr := a.Store.ModelArtifactForRevision(r.Context(), principal.TenantID, resolved.Deployment.ActiveRevisionID); artifactErr == nil {
			activeModelIdentity = artifact.ModelIdentity
		}
	}
	baselineWorkload := ""
	if len(benchmarks) > 0 {
		baselineWorkload = canonicalJSON(benchmarks[0].WorkloadJSON)
	}
	evidence := make([]decision.Evidence, 0, len(benchmarks))
	for _, benchmark := range benchmarks {
		workload := canonicalJSON(benchmark.WorkloadJSON)
		gpuCount := 1
		if benchmark.GPUCount != nil {
			gpuCount = *benchmark.GPUCount
		}
		row := decision.Evidence{ID: benchmark.ID, ModelIdentity: benchmark.ModelIdentity, Runtime: benchmark.Runtime, RuntimeVersion: benchmark.RuntimeVersion, Provider: benchmark.Provider, Region: benchmark.Region, GPU: benchmark.GPU, GPUCount: gpuCount, ComputeMode: benchmark.ComputeMode, ComparableModel: activeModelIdentity != "" && benchmark.ModelIdentity == activeModelIdentity, ComparableWorkload: baselineWorkload != "" && workload == baselineWorkload, Requests: benchmark.RequestCount, Failed: benchmark.Failed, TTFTP95MS: benchmark.TTFTP95MS, LatencyP95MS: benchmark.LatencyP95MS, OutputTokensSecond: benchmark.OutputTokenThroughput, CreatedAt: benchmark.CreatedAt}
		runtimeVersionQualified := false
		for _, runtimeProfile := range a.Integrations.Runtimes {
			if runtimeProfile.Runtime == row.Runtime && (runtimeProfile.EngineVersion == "" || runtimeProfile.EngineVersion == row.RuntimeVersion) {
				runtimeVersionQualified = true
				break
			}
		}
		if compatibility, found := integration.SelectCompatibility(a.Integrations.Compatibility, row.Runtime, row.Provider, integration.ComputeMode(row.ComputeMode), row.GPU, row.RuntimeVersion); found {
			row.QualificationState = string(compatibility.State)
			row.Qualified = runtimeVersionQualified && (compatibility.State == integration.QualificationReal || compatibility.State == integration.QualificationLocal)
			if !runtimeVersionQualified {
				row.QualificationState = "runtime-version-mismatch"
			}
		}
		if capacity, capacityErr := store.LatestCapacityEvidence(r.Context(), principal.TenantID, row.Provider, row.Runtime, row.ComputeMode, row.Region, row.GPU, row.GPUCount); capacityErr == nil {
			row.CapacityState, row.CapacitySource = capacity.State, capacity.Source
			row.CapacityObservedAt, row.CapacityExpiresAt = &capacity.ObservedAt, &capacity.ExpiresAt
		}
		var cost struct {
			Available  bool       `json:"available"`
			Hourly     *float64   `json:"hourly"`
			Source     string     `json:"source"`
			ObservedAt *time.Time `json:"observed_at"`
		}
		// A price at InferCrane's rate is not the customer's, so the
		// recommendation neither states it nor checks their cost limit with it.
		if json.Unmarshal([]byte(pricewithheld.CostMetadata(a.managedCompute(), benchmark.CostMetadataJSON)), &cost) == nil && cost.Available && cost.Hourly != nil && cost.Source != "" && cost.ObservedAt != nil {
			row.HourlyCost, row.CostSource, row.CostObservedAt = cost.Hourly, cost.Source, cost.ObservedAt
		}
		evidence = append(evidence, row)
	}
	result := decision.Recommend(decisionPolicy, evidence)
	missing, _ := json.Marshal(result.Missing)
	candidates, _ := json.Marshal(result.Candidates)
	snapshot, err := decision.Snapshot(decisionPolicy, evidence, result)
	if err != nil {
		writeError(w, 500, "internal", "recommendation evidence could not be canonicalized")
		return
	}
	persisted, err := store.RecordInferenceRecommendation(r.Context(), domain.InferenceRecommendation{TenantID: principal.TenantID, DeploymentID: resolved.Deployment.ID, Status: result.Status, AlgorithmVersion: result.AlgorithmVersion, SelectedEvidenceID: result.SelectedEvidence, Reason: result.Reason, MissingJSON: string(missing), CandidatesJSON: string(candidates), InputSnapshotJSON: snapshot})
	if err != nil {
		writeError(w, 500, "internal", "recommendation could not be persisted")
		return
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: principal.TenantID, Actor: principal.Name, Action: "recommendation.evaluate", ResourceType: "deployment", ResourceName: name, Outcome: "succeeded"})
	writeJSON(w, 201, map[string]any{"recommendation": recommendationResponse(persisted)})
}

func (a API) recommendations(w http.ResponseWriter, r *http.Request) {
	store, ok := a.decisions()
	if !ok {
		writeError(w, 503, "decision_store_unavailable", "inference decision storage is unavailable")
		return
	}
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	rows, err := store.InferenceRecommendations(r.Context(), principal.TenantID, r.PathValue("name"), limit)
	if err != nil {
		writeError(w, 500, "internal", "recommendation history lookup failed")
		return
	}
	data := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		data = append(data, recommendationResponse(row))
	}
	writeJSON(w, 200, map[string]any{"data": data})
}

func recommendationResponse(row domain.InferenceRecommendation) map[string]any {
	return map[string]any{"id": row.ID, "deployment_id": row.DeploymentID, "status": row.Status, "algorithm_version": row.AlgorithmVersion, "selected_evidence_id": row.SelectedEvidenceID, "reason": row.Reason, "missing": json.RawMessage(row.MissingJSON), "candidates": json.RawMessage(row.CandidatesJSON), "input_snapshot": json.RawMessage(row.InputSnapshotJSON), "input_digest": row.InputDigest, "created_at": row.CreatedAt}
}

func canonicalJSON(value string) string {
	var decoded any
	if json.Unmarshal([]byte(value), &decoded) != nil {
		return ""
	}
	encoded, err := json.Marshal(decoded)
	if err != nil {
		return ""
	}
	return string(encoded)
}

func (a API) deleteDeployment(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" || len(key) > 128 {
		writeError(w, http.StatusBadRequest, "invalid_idempotency_key", "Idempotency-Key is required and must not exceed 128 characters")
		return
	}
	forgetUnreachable := false
	if raw, present := r.URL.Query()["forget_unreachable"]; present {
		if len(raw) != 1 || (raw[0] != "true" && raw[0] != "false") {
			writeError(w, http.StatusBadRequest, "invalid_request", "forget_unreachable must be true or false")
			return
		}
		forgetUnreachable = raw[0] == "true"
	}
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	resolved, err := a.Store.ResolveForTenant(r.Context(), principal.TenantID, r.PathValue("name"))
	if errors.Is(err, domain.ErrNotFound) {
		a.resubmitStalledDeploymentDelete(w, r, principal, key, forgetUnreachable)
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "deployment lookup failed")
		return
	}
	if forgetUnreachable {
		// Forgetting acts only on a deployment whose delete already stalled.
		// A name that resolves is a live deployment, possibly a new one that
		// reuses the name of the one the caller meant, and must get a normal
		// delete that reaches its provider.
		writeError(w, http.StatusConflict, "forget_requires_stalled_delete", fmt.Sprintf("Nothing was changed. %s is a live deployment, and forget_unreachable applies only to a deployment whose delete already failed. Delete it normally first (infercrane delete %s --yes). If that delete fails with provider_backend_unavailable, run it again with --forget-unreachable.", resolved.Deployment.Name, resolved.Deployment.Name))
		return
	}
	request := workflows.DeleteRequest{DeploymentID: resolved.Deployment.ID, Name: resolved.Deployment.Name, Actor: principal.Name, TenantID: principal.TenantID}
	encoded, _ := json.Marshal(request)
	deleteKind := workflows.DeleteKind
	for _, target := range resolved.Targets {
		if a.Backends[target.Provider].Serverless {
			deleteKind = workflows.ServerlessDeleteKind
			break
		}
	}
	// A serverless deploy cancelled before its endpoint registered a target
	// still needs the serverless cleanup.
	if open, openErr := a.Store.ActiveOperationForResource(r.Context(), principal.TenantID, "deployment", resolved.Deployment.Name); openErr == nil && open.Kind == workflows.ServerlessConvergeKind {
		deleteKind = workflows.ServerlessDeleteKind
	}
	deletion, err := a.Store.SubmitDeploymentDeleteCancelling(r.Context(), principal.TenantID, resolved.Deployment.Name, resolved.Deployment.ID, domain.Operation{Kind: deleteKind, IdempotencyKey: key, RequestJSON: string(encoded)}, workflows.DeleteCancelsKinds())
	var open *store.OpenOperationError
	if errors.As(err, &open) {
		writeError(w, http.StatusConflict, "unresolved_operation", unresolvedOperationMessage(open))
		return
	}
	if errors.Is(err, domain.ErrConflict) {
		writeError(w, http.StatusConflict, "conflict", err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "deletion could not be submitted")
		return
	}
	response := map[string]any{"operation": operationResponse(deletion.Operation), "created": deletion.Created}
	if cancelled := deletion.Cancelled; cancelled != nil {
		// Recorded as operation cancel records it.
		_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: principal.TenantID, Actor: principal.Name, Action: "operation.cancel", ResourceType: "operation", ResourceName: cancelled.ID, Outcome: "accepted", Payload: `{"cancelled_by":"deployment.delete"}`})
		response["cancelled_operation"] = operationResponse(*cancelled)
	}
	w.Header().Set("Location", "/api/v1/operations/"+deletion.Operation.ID)
	writeJSON(w, http.StatusAccepted, response)
}

type stalledDeploymentDeleteStore interface {
	StalledDeploymentDeleteForTenant(context.Context, string, string, []string) (store.StalledDeploymentDelete, error)
	ResubmitDeploymentDelete(context.Context, string, string, string, domain.Operation) (store.DeploymentDeletion, error)
}

// resubmitStalledDeploymentDelete retries the delete of a deployment whose
// earlier delete was accepted but failed or was cancelled. Routing was
// withdrawn then, so the deployment no longer resolves by name; only its
// cleanup is queued again, with the same operation kind.
func (a API) resubmitStalledDeploymentDelete(w http.ResponseWriter, r *http.Request, principal domain.Principal, key string, forgetUnreachable bool) {
	stalledStore, ok := a.Store.(stalledDeploymentDeleteStore)
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", "deployment was not found")
		return
	}
	name := r.PathValue("name")
	stalled, err := stalledStore.StalledDeploymentDeleteForTenant(r.Context(), principal.TenantID, name, []string{workflows.DeleteKind, workflows.ServerlessDeleteKind})
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "deployment was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "deployment lookup failed")
		return
	}
	if forgetUnreachable && stalled.Kind == workflows.ServerlessDeleteKind {
		writeForgetUnreachableServerless(w)
		return
	}
	request := workflows.DeleteRequest{DeploymentID: stalled.DeploymentID, Name: name, Actor: principal.Name, TenantID: principal.TenantID, ForgetUnreachable: forgetUnreachable}
	encoded, _ := json.Marshal(request)
	deletion, err := stalledStore.ResubmitDeploymentDelete(r.Context(), principal.TenantID, name, stalled.DeploymentID, domain.Operation{Kind: stalled.Kind, IdempotencyKey: key, RequestJSON: string(encoded)})
	if errors.Is(err, domain.ErrConflict) {
		writeError(w, http.StatusConflict, "conflict", err.Error())
		return
	}
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "deployment was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "deletion could not be submitted")
		return
	}
	w.Header().Set("Location", "/api/v1/operations/"+deletion.Operation.ID)
	response := map[string]any{"operation": operationResponse(deletion.Operation), "created": deletion.Created}
	if deletion.Created {
		// A replayed Idempotency-Key returns the operation it named, which
		// may be the failed delete itself; only a new operation is a retry.
		response["retried_stalled_delete"] = true
	}
	writeJSON(w, http.StatusAccepted, response)
}

// writeForgetUnreachableServerless refuses forget_unreachable for a
// serverless delete: its cleanup runs through the serverless backend that
// created the endpoint and never forgets anything.
func writeForgetUnreachableServerless(w http.ResponseWriter) {
	writeError(w, http.StatusBadRequest, "invalid_request", "forget_unreachable applies only to replica deployments; this deployment is deleted through its serverless backend, which forget_unreachable does not change")
}

// unresolvedOperationMessage says why a delete left the deployment's
// unfinished operation alone, and what to do instead.
func unresolvedOperationMessage(open *store.OpenOperationError) string {
	switch {
	case open.Running && open.Status == "cancelling":
		return fmt.Sprintf("Operation %s (%s) is being cancelled, and a worker is running its cleanup now. Nothing was changed. Follow it with infercrane operation watch %s, and delete again if the deployment is still listed afterwards.", open.ID, open.Kind, open.ID)
	case open.Running:
		return fmt.Sprintf("Operation %s (%s) is running on a worker right now, so deleting now could race the provider calls it is making. Nothing was changed. Delete again when it waits between attempts, usually within a minute, or cancel it with infercrane operation cancel %s.", open.ID, open.Kind, open.ID)
	}
	return fmt.Sprintf("Operation %s (%s) is still %s. Delete cancels an unfinished deploy by itself, but not other changes to a deployment that may be serving traffic. Nothing was changed. Wait for it, or cancel it with infercrane operation cancel %s, then delete again.", open.ID, open.Kind, open.Status, open.ID)
}

func (a API) createCloudDeployment(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" || len(key) > 128 {
		writeError(w, http.StatusBadRequest, "invalid_idempotency_key", "Idempotency-Key is required and must not exceed 128 characters")
		return
	}
	var request workflows.CloudRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "request body is invalid: "+err.Error())
		return
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		writeError(w, http.StatusBadRequest, "invalid_request", "request body must contain one JSON object")
		return
	}
	if request.NoEndpoint {
		writeError(w, http.StatusBadRequest, "invalid_request", "request body is invalid: no_endpoint is reserved for optimization run setups")
		return
	}
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	if request.BillingMode == "" {
		request.BillingMode = "provider_account"
	}
	ownedCompute := request.BillingMode == "provider_account" && request.ComputeConnectionID == "" && a.workspaceOwnsProvider(principal, request.Cloud)
	if request.BillingMode == "provider_account" && principal.ID != "bootstrap" && !ownedCompute {
		if request.ComputeConnectionID == "" || a.ComputeConnections == nil {
			message, remediation := computeConnectionRequired(request.Cloud, a.ComputeConnections != nil)
			writeErrorWithRemediation(w, http.StatusConflict, "compute_connection_required", message, remediation)
			return
		}
		connection, connectionErr := a.ComputeConnections.Get(r.Context(), principal.TenantID, request.ComputeConnectionID)
		if errors.Is(connectionErr, domain.ErrNotFound) {
			writeError(w, http.StatusUnprocessableEntity, "compute_connection_not_found", "compute connection was not found in the active tenant")
			return
		}
		if connectionErr != nil {
			writeError(w, http.StatusInternalServerError, "internal", "compute connection could not be validated")
			return
		}
		if connection.Status != "verified" || connection.Provider != request.Cloud {
			writeError(w, http.StatusUnprocessableEntity, "compute_connection_mismatch", "compute connection is not verified for the selected provider")
			return
		}
		if request.ProviderAdapter != "" && request.ProviderAdapter != connection.Adapter {
			writeError(w, http.StatusUnprocessableEntity, "compute_connection_mismatch", "provider adapter does not match the selected compute connection")
			return
		}
		if refuseUnopenedConnectionLaunch(w, connection) {
			return
		}
		request.ProviderAdapter = connection.Adapter
	} else if request.ProviderAdapter == "" {
		request.ProviderAdapter = a.DefaultProviderAdapters[request.Cloud]
	}
	// Validation fills in a built-in runtime's own workload, so whether the
	// request brought its own image is read before it.
	builtInImage := request.Workload.Empty()
	if err := request.Validate(); err != nil {
		writeError(w, http.StatusUnprocessableEntity, "validation_failed", err.Error())
		return
	}
	managedPolicy := a.ManagedDeployments.Normalize()
	if managedPolicy.Enabled && request.Cloud == managedPolicy.Provider && request.BillingMode != "customer_wallet" && request.ComputeConnectionID == "" {
		writeError(w, http.StatusUnprocessableEntity, "managed_billing_required", "InferCrane-managed compute requires prepaid credit")
		return
	}
	if request.BillingMode != "provider_account" || principal.ID == "bootstrap" {
		if !a.computeProviderSupports(request.Cloud, request.BillingMode) && (principal.ID != "bootstrap" || len(a.ComputeProviders) > 0) {
			if request.BillingMode == "customer_wallet" {
				writeErrorWithRemediation(w, http.StatusConflict, "compute_connection_required", "Prepaid GPUs (InferCrane Cloud) are not open on this control plane.", "Deploy on your own RunPod account instead: connect it in the dashboard under Settings → Connections, then deploy with --compute-connection NAME.")
				return
			}
			writeError(w, http.StatusConflict, "compute_connection_required", "this control plane has no ready compute connection for "+request.Cloud)
			return
		}
	}
	if refused := a.prerequisiteRefusal(request.ProviderAdapter, request.Runtime); refused != "" {
		writeError(w, http.StatusUnprocessableEntity, "prerequisite_not_configured", refused)
		return
	}
	if failure := a.validateModelImports(r.Context(), principal.TenantID, request.Model, request.ModelRevision, request.ModelAdapters); failure != nil {
		writeError(w, failure.Status, failure.Code, failure.Message)
		return
	}
	if request.ModelSecretReferenceID != "" {
		references, secretErr := a.Store.SecretReferencesForTenant(r.Context(), principal.TenantID)
		if secretErr != nil {
			writeError(w, http.StatusInternalServerError, "internal", "model credential reference could not be validated")
			return
		}
		found := false
		for _, reference := range references {
			if reference.ID == request.ModelSecretReferenceID {
				found = true
				break
			}
		}
		if !found {
			writeError(w, http.StatusUnprocessableEntity, "secret_reference_not_found", "model credential reference was not found in the active tenant")
			return
		}
	}
	contextFit := a.fitContextLength(r.Context(), principal.TenantID, &request, builtInImage)
	request.Actor, request.TenantID = principal.Name, principal.TenantID
	if request.ComputeMode == "" {
		request.ComputeMode = "elastic"
	}
	minReplicas, maxReplicas := 1, 1
	operationKind := workflows.ConvergeKind
	if request.ComputeMode == "serverless" {
		minReplicas, operationKind = 0, workflows.ServerlessConvergeKind
	} else if request.MinReplicas > 0 {
		minReplicas = request.MinReplicas
	}
	if request.MaxReplicas > 0 {
		maxReplicas = request.MaxReplicas
	} else {
		maxReplicas = minReplicas
	}
	encoded, _ := json.Marshal(request)
	autoscalingEnabled := request.ComputeMode != "serverless" && maxReplicas > minReplicas
	deploymentInput := domain.Deployment{TenantID: principal.TenantID, Name: request.Name, Model: request.Model, Runtime: request.Runtime, ComputeConnectionID: request.ComputeConnectionID, MinReplicas: minReplicas, MaxReplicas: maxReplicas, AutoscalingEnabled: autoscalingEnabled}
	operationInput := domain.Operation{TenantID: principal.TenantID, Kind: operationKind, IdempotencyKey: key, RequestJSON: string(encoded)}
	var deployment domain.Deployment
	var operation domain.Operation
	var managedReservation domain.ManagedSpendReservation
	var created bool
	var err error
	if request.BillingMode == "customer_wallet" {
		managedStore, supported := a.Store.(managedCloudDeploymentStore)
		if !supported {
			writeError(w, http.StatusNotImplemented, "capability_unavailable", "managed deployment billing storage is not configured")
			return
		}
		quote, quoteErr := a.quoteManagedDeployment(managedDeploymentQuoteRequest{Provider: request.Cloud, Region: request.Region, GPU: request.GPU, GPUCount: request.GPUCount, ComputeMode: request.ComputeMode, RuntimeSeconds: request.ManagedRuntimeSeconds}, time.Now().UTC())
		if quoteErr != nil {
			writeError(w, http.StatusUnprocessableEntity, "managed_quote_unavailable", quoteErr.Error())
			return
		}
		pricingJSON, _ := json.Marshal(quote)
		managedReservation = domain.ManagedSpendReservation{Provider: quote.Provider, SupplierHourlyMicrousd: quote.SupplierHourlyMicrousd, RetailHourlyMicrousd: quote.RetailHourlyMicrousd, ReservedMicrousd: quote.ReservedMicrousd, GrossMarginBPS: quote.GrossMarginBPS, RuntimeLimitSeconds: quote.RuntimeLimitSeconds, CleanupAllowanceSeconds: quote.CleanupAllowanceSeconds, PricingJSON: string(pricingJSON)}
		deployment, operation, managedReservation, created, err = managedStore.SubmitManagedCloudDeployment(r.Context(), deploymentInput, operationInput, managedReservation)
	} else {
		deployment, operation, created, err = a.Store.SubmitCloudDeployment(r.Context(), deploymentInput, operationInput)
	}
	if errors.Is(err, domain.ErrInsufficientCredits) {
		writeError(w, http.StatusPaymentRequired, "insufficient_prepaid_credits", "available prepaid credit is below the required managed deployment hold")
		return
	}
	if errors.Is(err, domain.ErrConflict) {
		writeError(w, http.StatusConflict, "conflict", err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "cloud deployment could not be submitted")
		return
	}
	w.Header().Set("Location", "/api/v1/operations/"+operation.ID)
	status := http.StatusAccepted
	if !created && operation.Status == "succeeded" {
		status = http.StatusOK
	}
	response := map[string]any{"deployment": deploymentResponse(deployment), "operation": operationResponse(operation), "created": created}
	if contextFit != nil {
		response["context_length"] = contextFit
	}
	if managedReservation.ID != "" {
		response["billing"] = map[string]any{"funding_mode": "prepaid", "reservation": managedReservation, "reservation_is_charge": false}
	}
	writeJSON(w, status, response)
}

func (a API) computeProviders(w http.ResponseWriter, r *http.Request) {
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	providers := append([]ComputeProvider(nil), a.ComputeProviders...)
	for index := range providers {
		providers[index].BillingModes = a.computeProviderBillingModes(providers[index])
		providers[index].WorkspaceOwned = a.providerWorkspaceOwned(actor, providers[index])
	}
	sort.SliceStable(providers, func(i, j int) bool { return providers[i].Label < providers[j].Label })
	writeJSON(w, http.StatusOK, map[string]any{"data": providers})
}

func computeConnectionResponse(item domain.ComputeConnection) map[string]any {
	return map[string]any{
		"id": item.ID, "name": item.Name, "provider": item.Provider, "adapter": item.Adapter,
		"status": item.Status, "verified_at": item.VerifiedAt, "created_at": item.CreatedAt, "updated_at": item.UpdatedAt,
	}
}

func (a API) computeConnections(w http.ResponseWriter, r *http.Request) {
	if a.ComputeConnections == nil {
		writeJSON(w, http.StatusOK, map[string]any{"data": []any{}})
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	items, err := a.ComputeConnections.List(r.Context(), actor.TenantID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "compute connections could not be listed")
		return
	}
	data := make([]map[string]any, 0, len(items))
	for _, item := range items {
		data = append(data, computeConnectionResponse(item))
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data})
}

func (a API) createComputeConnection(w http.ResponseWriter, r *http.Request) {
	if a.ComputeConnections == nil {
		writeError(w, http.StatusServiceUnavailable, "capability_unavailable", "tenant compute credential storage is not configured")
		return
	}
	var request computeconnection.CreateRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "request body is invalid")
		return
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid_request", "request body must contain exactly one JSON object")
		return
	}
	if strings.EqualFold(strings.TrimSpace(request.Provider), "aws") {
		a.createAWSConnection(w, r, request)
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	item, err := a.ComputeConnections.Create(r.Context(), actor.TenantID, request)
	if errors.Is(err, domain.ErrConflict) {
		writeError(w, http.StatusConflict, "conflict", err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "verification_failed", err.Error())
		return
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "compute_connection.create", ResourceType: "compute_connection", ResourceName: item.ID, Outcome: "succeeded"})
	writeJSON(w, http.StatusCreated, map[string]any{"connection": computeConnectionResponse(item)})
}

func (a API) deleteComputeConnection(w http.ResponseWriter, r *http.Request) {
	if a.ComputeConnections == nil {
		writeError(w, http.StatusNotFound, "not_found", "compute connection was not found")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	id := r.PathValue("id")
	err := a.ComputeConnections.Delete(r.Context(), actor.TenantID, id)
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "compute connection was not found")
		return
	}
	if errors.Is(err, domain.ErrConflict) {
		writeError(w, http.StatusConflict, "connection_in_use", "delete the attached deployment before removing this compute connection")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "compute connection could not be deleted")
		return
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "compute_connection.delete", ResourceType: "compute_connection", ResourceName: id, Outcome: "succeeded"})
	w.WriteHeader(http.StatusNoContent)
}

func (a API) computeProviderBillingModes(provider ComputeProvider) []string {
	managedPolicy := a.ManagedDeployments.Normalize()
	if managedPolicy.Enabled && provider.ID == managedPolicy.Provider {
		return []string{"customer_wallet"}
	}
	if len(provider.BillingModes) == 0 {
		return []string{"provider_account"}
	}
	return append([]string(nil), provider.BillingModes...)
}

func (a API) computeProviderSupports(providerID, billingMode string) bool {
	for _, provider := range a.ComputeProviders {
		if provider.ID != providerID || provider.State != "ready" {
			continue
		}
		for _, supported := range a.computeProviderBillingModes(provider) {
			if supported == billingMode {
				return true
			}
		}
	}
	return false
}

// providerWorkspaceOwned reports whether the caller may use a ready provider
// with provider-account billing and no tenant compute connection. The
// bootstrap operator owns its own inventory; any other workspace needs an
// explicit operator grant. InferCrane-managed capacity and the operator's
// control-plane supply account are never workspace-owned.
func (a API) providerWorkspaceOwned(actor domain.Principal, provider ComputeProvider) bool {
	if provider.State != "ready" || provider.Mode == "control-plane" || !slices.Contains(a.computeProviderBillingModes(provider), "provider_account") {
		return false
	}
	if actor.ID == "bootstrap" {
		return true
	}
	for _, tenant := range a.OperatorComputeTenants {
		if tenant == "*" || (actor.TenantID != "" && tenant == actor.TenantID) {
			return true
		}
	}
	return false
}

func (a API) workspaceOwnsProvider(actor domain.Principal, providerID string) bool {
	for _, provider := range a.ComputeProviders {
		if provider.ID == providerID {
			return a.providerWorkspaceOwned(actor, provider)
		}
	}
	return false
}

func (a API) validateOptimizationCompute(ctx context.Context, actor domain.Principal, draft optimizer.DeploymentDraft) error {
	if actor.ID == "bootstrap" {
		return nil
	}
	if draft.ComputeConnectionID == "" {
		if a.computeProviderSupports(draft.Provider.Cloud, "customer_wallet") || a.workspaceOwnsProvider(actor, draft.Provider.Cloud) {
			return nil
		}
		return errors.New("optimization execution requires InferCrane-managed compute, compute the operator granted this workspace, or a verified tenant compute connection")
	}
	if a.ComputeConnections == nil {
		return errors.New("optimization compute connection storage is unavailable")
	}
	connection, err := a.ComputeConnections.Get(ctx, actor.TenantID, draft.ComputeConnectionID)
	if err != nil {
		return errors.New("optimization compute connection is unavailable")
	}
	if connection.Status != "verified" || connection.Provider != draft.Provider.Cloud || connection.Adapter != draft.Provider.Adapter {
		return errors.New("optimization compute connection does not match the candidate provider")
	}
	if connection.Provider == "aws" {
		return errors.New("InferCrane does not start GPU servers in a connected AWS account yet")
	}
	return nil
}

type catalogLaunchQuote struct {
	State       string    `json:"state"`
	Provider    string    `json:"provider"`
	Region      string    `json:"region,omitempty"`
	GPU         string    `json:"gpu"`
	GPUCount    int       `json:"gpu_count"`
	Currency    string    `json:"currency,omitempty"`
	HourlyUSD   *float64  `json:"hourly_usd"`
	CostScope   string    `json:"cost_scope,omitempty"`
	Source      string    `json:"source,omitempty"`
	ObservedAt  time.Time `json:"observed_at,omitempty"`
	ValidUntil  time.Time `json:"valid_until,omitempty"`
	Limitations []string  `json:"limitations"`
}

func (a API) probeCapacity(w http.ResponseWriter, r *http.Request) {
	var request provision.LaunchProbeRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "request body must be one strict JSON object")
		return
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid_request", "request body must contain exactly one JSON object")
		return
	}
	request.Provider = strings.ToLower(strings.TrimSpace(request.Provider))
	request.ComputeConnectionID = strings.TrimSpace(request.ComputeConnectionID)
	request.Region, request.GPU = strings.TrimSpace(request.Region), strings.TrimSpace(request.GPU)
	if request.GPUCount == 0 {
		request.GPUCount = 1
	}
	if request.Provider == "" || len(request.Provider) > 64 || request.GPU == "" || len(request.GPU) > 128 || len(request.Region) > 128 || request.GPUCount < 1 || request.GPUCount > 1024 {
		writeError(w, http.StatusUnprocessableEntity, "invalid_capacity_probe", "provider, GPU, optional region, and a GPU count between 1 and 1024 are required")
		return
	}

	now := time.Now().UTC()
	quote := a.catalogLaunchQuote(request, now)
	evidence := provision.LaunchProbeEvidence{
		Provider: request.Provider, Region: request.Region, GPU: request.GPU, GPUCount: request.GPUCount,
		ConnectionState: "connection-required", AvailabilityState: "unknown", QuotaState: "unknown", Deployability: "unknown",
		Source: "control-plane.configuration", ObservedAt: now, ExpiresAt: now.Add(30 * time.Second), Message: "No configured compute connection can probe this provider",
		Limitations: []string{"catalog price does not prove current stock", "capacity probes do not reserve resources"},
	}
	providerReady := false
	var prober provision.LaunchProber
	if request.ComputeConnectionID != "" {
		if a.ComputeConnections == nil {
			writeError(w, http.StatusServiceUnavailable, "capability_unavailable", "tenant compute credential storage is not configured")
			return
		}
		principal := r.Context().Value(identityKey{}).(domain.Principal)
		_, credential, err := a.ComputeConnections.Resolve(r.Context(), principal.TenantID, request.ComputeConnectionID, request.Provider)
		if errors.Is(err, domain.ErrNotFound) {
			writeError(w, http.StatusUnprocessableEntity, "compute_connection_not_found", "compute connection was not found in the active tenant")
			return
		}
		if err != nil {
			writeError(w, http.StatusUnprocessableEntity, "compute_connection_mismatch", "compute connection is not verified for the selected provider")
			return
		}
		factory := a.CredentialLaunchProbers[request.Provider]
		if factory == nil {
			writeError(w, http.StatusUnprocessableEntity, "capacity_probe_unavailable", "the selected compute connection does not support a read-only capacity probe")
			return
		}
		prober = factory(credential)
		if prober == nil {
			writeError(w, http.StatusInternalServerError, "capacity_probe_unavailable", "the selected compute connection probe is not configured")
			return
		}
		providerReady = true
	}
	for _, provider := range a.ComputeProviders {
		if strings.EqualFold(provider.ID, request.Provider) {
			if request.ComputeConnectionID == "" {
				providerReady = provider.State == "ready"
			}
			if !providerReady && provider.Reason != "" {
				evidence.Message = provider.Reason
			}
			break
		}
	}
	if providerReady {
		evidence.ConnectionState = "configured"
		evidence.Message = "Provider is configured, but no read-only stock or quota probe is registered"
		if prober == nil {
			prober = a.LaunchProbers[request.Provider]
		}
		if prober != nil {
			probed, err := prober.ProbeLaunch(r.Context(), request)
			if err == nil {
				evidence = probed
			} else {
				// Provider transport and schema failures cannot become availability
				// claims. Preserve only bounded, customer-actionable state.
				evidence = probed
				evidence.ConnectionState = "configured"
				evidence.AvailabilityState, evidence.QuotaState, evidence.Deployability = "unknown", "unknown", "unknown"
				evidence.Message = "Provider capacity could not be observed; deployability remains unknown"
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"request":            request,
		"catalog_quote":      quote,
		"launch_evidence":    evidence,
		"selection_boundary": "catalog_quote and launch_evidence are advisory; only an accepted provider launch reserves capacity",
	})
}

func (a API) catalogLaunchQuote(request provision.LaunchProbeRequest, now time.Time) catalogLaunchQuote {
	quote := catalogLaunchQuote{
		State: "unavailable", Provider: request.Provider, Region: request.Region, GPU: request.GPU, GPUCount: request.GPUCount,
		Limitations: []string{"no current exact catalog observation was found", "catalog price does not prove stock, quota, or deployability"},
	}
	if a.GPUPriceCatalog == nil {
		return quote
	}
	var selectedRequest pricing.Request
	var selected pricing.Estimate
	found := false
	providerGPU := provideridentity.GPUTypeID(request.Provider, request.GPU)
	for candidate, estimate := range a.GPUPriceCatalog.Snapshot() {
		if !strings.EqualFold(candidate.Cloud, request.Provider) || !strings.EqualFold(candidate.GPU, providerGPU) || candidate.GPUCount != request.GPUCount || candidate.Replicas != 1 || request.Region != "" && !strings.EqualFold(candidate.Region, "global") && !strings.EqualFold(candidate.Region, request.Region) || estimate.Stale(now) || !estimate.DeploymentComparable() {
			continue
		}
		if !found || estimate.Hourly < selected.Hourly {
			selectedRequest, selected, found = candidate, estimate, true
		}
	}
	if !found {
		return quote
	}
	hourly := selected.Hourly
	return catalogLaunchQuote{
		State: "current", Provider: selectedRequest.Cloud, Region: selectedRequest.Region, GPU: selectedRequest.GPU, GPUCount: selectedRequest.GPUCount,
		Currency: selected.Currency, HourlyUSD: &hourly, CostScope: string(pricing.CostScopeInstanceTotal), Source: selected.Source, ObservedAt: selected.ObservedAt, ValidUntil: selected.ObservedAt.Add(selected.StaleAfter),
		Limitations: []string{"price is a catalog observation, not a launch quote", "actual account, region, stock, and billing terms may differ"},
	}
}

type gpuPriceRow struct {
	Provider             string     `json:"provider"`
	Region               string     `json:"region"`
	GPU                  string     `json:"gpu"`
	GPUCount             int        `json:"gpu_count"`
	Replicas             int        `json:"replicas"`
	Currency             string     `json:"currency"`
	HourlyUSD            float64    `json:"hourly_usd"`
	CostScope            string     `json:"cost_scope"`
	PriceAuthority       string     `json:"price_authority"`
	DeploymentComparable bool       `json:"deployment_comparable"`
	Source               string     `json:"source"`
	ObservedAt           time.Time  `json:"observed_at"`
	ValidUntil           time.Time  `json:"valid_until"`
	PriceGuaranteedUntil *time.Time `json:"price_guaranteed_until,omitempty"`
	Current              bool       `json:"current"`
	Availability         string     `json:"availability"`
}

type gpuPriceFacet struct {
	Value string `json:"value"`
	Count int    `json:"count"`
}

func normalizedCostScope(estimate pricing.Estimate) string {
	switch estimate.CostScope {
	case pricing.CostScopeInstanceTotal:
		return string(pricing.CostScopeInstanceTotal)
	case pricing.CostScopeAcceleratorOnly:
		return string(pricing.CostScopeAcceleratorOnly)
	default:
		return string(pricing.CostScopeUnknown)
	}
}

func normalizedObservationCostScope(scope string) string {
	switch scope {
	case string(pricing.CostScopeInstanceTotal), string(pricing.CostScopeAcceleratorOnly):
		return scope
	default:
		return string(pricing.CostScopeUnknown)
	}
}

func normalizedPriceAuthority(authority pricing.PriceAuthority) string {
	switch authority {
	case pricing.PriceAuthorityProviderAPI, pricing.PriceAuthorityAccountContract, pricing.PriceAuthorityMeasuredInvoice:
		return string(authority)
	default:
		return string(pricing.PriceAuthorityUnknown)
	}
}

func normalizedObservationPriceAuthority(authority string) string {
	return normalizedPriceAuthority(pricing.PriceAuthority(authority))
}

func (a API) gpuPrices(w http.ResponseWriter, r *http.Request) {
	now := time.Now().UTC()
	prices := append([]GPUPriceObservation(nil), a.GPUPrices...)
	if a.GPUPriceCatalog != nil {
		prices = prices[:0]
		for request, estimate := range a.GPUPriceCatalog.Snapshot() {
			var guaranteedUntil *time.Time
			if !estimate.GuaranteedUntil.IsZero() {
				value := estimate.GuaranteedUntil.UTC()
				guaranteedUntil = &value
			}
			prices = append(prices, GPUPriceObservation{
				Provider: request.Cloud, Region: request.Region, GPU: request.GPU,
				GPUCount: request.GPUCount, Replicas: request.Replicas,
				Currency: estimate.Currency, HourlyUSD: estimate.Hourly, CostScope: normalizedCostScope(estimate), PriceAuthority: normalizedPriceAuthority(estimate.Authority), Source: estimate.Source,
				ObservedAt: estimate.ObservedAt, ValidUntil: estimate.ObservedAt.Add(estimate.StaleAfter),
				PriceGuaranteedUntil: guaranteedUntil,
			})
		}
	}
	rows := make([]gpuPriceRow, 0, len(prices))
	for _, price := range prices {
		rows = append(rows, gpuPriceRow{
			Provider: price.Provider, Region: price.Region, GPU: price.GPU,
			GPUCount: price.GPUCount, Replicas: price.Replicas,
			Currency: price.Currency, HourlyUSD: price.HourlyUSD, CostScope: normalizedObservationCostScope(price.CostScope), PriceAuthority: normalizedObservationPriceAuthority(price.PriceAuthority),
			DeploymentComparable: pricing.Estimate{CostScope: pricing.CostScope(normalizedObservationCostScope(price.CostScope)), Authority: pricing.PriceAuthority(normalizedObservationPriceAuthority(price.PriceAuthority)), Source: price.Source}.DeploymentComparable(),
			Source:               price.Source, ObservedAt: price.ObservedAt,
			ValidUntil: price.ValidUntil, PriceGuaranteedUntil: price.PriceGuaranteedUntil, Current: price.ValidUntil.After(now),
			Availability: "unknown",
		})
	}

	query := r.URL.Query()
	search := strings.ToLower(strings.TrimSpace(query.Get("q")))
	provider := strings.ToLower(strings.TrimSpace(query.Get("provider")))
	gpu := strings.ToLower(strings.TrimSpace(query.Get("gpu")))
	region := strings.ToLower(strings.TrimSpace(query.Get("region")))
	currentFilter := strings.ToLower(strings.TrimSpace(query.Get("current")))
	if currentFilter != "" && currentFilter != "true" && currentFilter != "false" {
		writeError(w, http.StatusBadRequest, "invalid_query", "current must be true or false")
		return
	}
	comparableFilter := strings.ToLower(strings.TrimSpace(query.Get("deployment_comparable")))
	if comparableFilter != "" && comparableFilter != "true" && comparableFilter != "false" {
		writeError(w, http.StatusBadRequest, "invalid_query", "deployment_comparable must be true or false")
		return
	}

	facetRows := make([]gpuPriceRow, 0, len(rows))
	filtered := make([]gpuPriceRow, 0, len(rows))
	for _, row := range rows {
		if search != "" && !strings.Contains(strings.ToLower(row.Provider+" "+row.GPU+" "+row.Region), search) {
			continue
		}
		if currentFilter == "true" && !row.Current {
			continue
		}
		if currentFilter == "false" && row.Current {
			continue
		}
		if comparableFilter == "true" && !row.DeploymentComparable {
			continue
		}
		if comparableFilter == "false" && row.DeploymentComparable {
			continue
		}
		facetRows = append(facetRows, row)
		if provider != "" && strings.ToLower(row.Provider) != provider {
			continue
		}
		if gpu != "" && !provideridentity.MatchesGPU(row.Provider, row.GPU, gpu) {
			continue
		}
		if region != "" && strings.ToLower(row.Region) != region {
			continue
		}
		filtered = append(filtered, row)
	}
	rows = filtered

	sortField := strings.ToLower(strings.TrimSpace(query.Get("sort")))
	if sortField == "" {
		sortField = "hourly_usd"
	}
	if sortField != "hourly_usd" && sortField != "provider" && sortField != "gpu" && sortField != "observed_at" {
		writeError(w, http.StatusBadRequest, "invalid_query", "sort must be hourly_usd, provider, gpu, or observed_at")
		return
	}
	order := strings.ToLower(strings.TrimSpace(query.Get("order")))
	if order == "" {
		order = "asc"
	}
	if order != "asc" && order != "desc" {
		writeError(w, http.StatusBadRequest, "invalid_query", "order must be asc or desc")
		return
	}
	sort.SliceStable(rows, func(i, j int) bool {
		comparison := 0
		switch sortField {
		case "provider":
			comparison = strings.Compare(strings.ToLower(rows[i].Provider), strings.ToLower(rows[j].Provider))
		case "gpu":
			comparison = strings.Compare(strings.ToLower(rows[i].GPU), strings.ToLower(rows[j].GPU))
		case "observed_at":
			comparison = rows[i].ObservedAt.Compare(rows[j].ObservedAt)
		default:
			if rows[i].HourlyUSD < rows[j].HourlyUSD {
				comparison = -1
			} else if rows[i].HourlyUSD > rows[j].HourlyUSD {
				comparison = 1
			}
		}
		if comparison == 0 {
			comparison = strings.Compare(
				strings.ToLower(rows[i].Provider+"\x00"+rows[i].Region+"\x00"+rows[i].GPU),
				strings.ToLower(rows[j].Provider+"\x00"+rows[j].Region+"\x00"+rows[j].GPU),
			)
		}
		if order == "desc" {
			return comparison > 0
		}
		return comparison < 0
	})

	isPublic := strings.Contains(r.URL.Path, "/public/")
	defaultLimit, maxLimit := len(rows), 5000
	if isPublic {
		defaultLimit, maxLimit = 40, 100
	}
	limit := defaultLimit
	if raw := strings.TrimSpace(query.Get("limit")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > maxLimit {
			writeError(w, http.StatusBadRequest, "invalid_query", "limit must be between 1 and "+strconv.Itoa(maxLimit))
			return
		}
		limit = parsed
	}
	offset := 0
	if raw := strings.TrimSpace(query.Get("offset")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 0 {
			writeError(w, http.StatusBadRequest, "invalid_query", "offset must be zero or greater")
			return
		}
		offset = parsed
	}
	total := len(rows)
	if offset > total {
		offset = total
	}
	end := offset + limit
	if end > total {
		end = total
	}

	providerCounts, gpuCounts := map[string]int{}, map[string]int{}
	for _, row := range facetRows {
		providerCounts[row.Provider]++
		gpuCounts[row.GPU]++
	}
	matchedProviders, matchedGPUs := map[string]bool{}, map[string]bool{}
	currentCount := 0
	latestObservedAt := time.Time{}
	for _, row := range rows {
		matchedProviders[row.Provider] = true
		matchedGPUs[row.GPU] = true
		if row.Current {
			currentCount++
		}
		if row.ObservedAt.After(latestObservedAt) {
			latestObservedAt = row.ObservedAt
		}
	}
	providers, gpus := make([]gpuPriceFacet, 0, len(providerCounts)), make([]gpuPriceFacet, 0, len(gpuCounts))
	for value, count := range providerCounts {
		providers = append(providers, gpuPriceFacet{Value: value, Count: count})
	}
	for value, count := range gpuCounts {
		gpus = append(gpus, gpuPriceFacet{Value: value, Count: count})
	}
	sort.Slice(providers, func(i, j int) bool { return providers[i].Value < providers[j].Value })
	sort.Slice(gpus, func(i, j int) bool { return gpus[i].Value < gpus[j].Value })

	if isPublic {
		// Never cache a response beyond the earliest evidence expiry represented
		// by current=true. In particular, provider-native minute quotes must not
		// remain "current" through stale-while-revalidate.
		maxAge := 15 * time.Second
		for _, row := range rows {
			if !row.Current {
				continue
			}
			remaining := row.ValidUntil.Sub(now)
			if remaining < maxAge {
				maxAge = remaining
			}
		}
		if maxAge < 0 {
			maxAge = 0
		}
		w.Header().Set("Cache-Control", fmt.Sprintf("public, max-age=%d, must-revalidate", int(maxAge/time.Second)))
	}
	if !latestObservedAt.IsZero() {
		w.Header().Set("Last-Modified", latestObservedAt.UTC().Format(http.TimeFormat))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"data":       rows[offset:end],
		"disclosure": "Prices are sourced observations. Stock, account quota, and deployability are checked at launch when provider evidence is available; otherwise they remain unknown.",
		"pagination": map[string]any{"limit": limit, "offset": offset, "total": total, "has_more": end < total},
		"summary":    map[string]any{"providers": len(matchedProviders), "gpus": len(matchedGPUs), "current": currentCount, "latest_observed_at": latestObservedAt},
		"facets":     map[string]any{"providers": providers, "gpus": gpus},
	})
}

// auditEvents pages the tenant's audit log newest first. A full page carries
// next, the before and before_id of the following page; before alone still
// returns the events older than that time.
func (a API) auditEvents(w http.ResponseWriter, r *http.Request) {
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	query := r.URL.Query()
	requested, _ := strconv.Atoi(query.Get("limit"))
	limit := store.AuditPageSize(requested)
	var before domain.AuditCursor
	if raw := query.Get("before"); raw != "" {
		parsed, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			writeError(w, 400, "invalid_cursor", "before must be RFC3339")
			return
		}
		before.CreatedAt = parsed
	}
	if before.ID = query.Get("before_id"); before.ID != "" && before.CreatedAt.IsZero() {
		writeError(w, 400, "invalid_cursor", "before_id needs before")
		return
	}
	rows, err := a.Store.AuditEventsForTenant(r.Context(), principal.TenantID, before, limit)
	if err != nil {
		writeError(w, 500, "internal", "audit lookup failed")
		return
	}
	data := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		data = append(data, map[string]any{"id": row.ID, "actor": row.Actor, "action": row.Action, "resource_type": row.ResourceType, "resource_name": row.ResourceName, "outcome": row.Outcome, "request_id": row.RequestID, "payload": json.RawMessage(row.Payload), "created_at": row.CreatedAt})
	}
	var next any
	if len(rows) == limit {
		last := rows[len(rows)-1]
		next = map[string]string{"before": last.CreatedAt.UTC().Format(time.RFC3339Nano), "before_id": last.ID}
	}
	writeJSON(w, 200, map[string]any{"data": data, "limit": limit, "next": next})
}

func (a API) setQuota(w http.ResponseWriter, r *http.Request) {
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	var request struct {
		MaxDeployments       int `json:"max_deployments"`
		MaxReplicas          int `json:"max_replicas"`
		MaxRequestsPerMinute int `json:"max_requests_per_minute"`
	}
	if !decodeMutationBody(w, r, &request) {
		return
	}
	if err := a.Store.SetTenantQuota(r.Context(), principal.TenantID, request.MaxDeployments, request.MaxReplicas, request.MaxRequestsPerMinute); err != nil {
		writeError(w, 422, "validation_failed", err.Error())
		return
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: principal.TenantID, Actor: principal.Name, Action: "quota.update", ResourceType: "tenant", ResourceName: principal.TenantID, Outcome: "succeeded"})
	w.WriteHeader(http.StatusNoContent)
}
func (a API) createTenant(w http.ResponseWriter, r *http.Request) {
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	if actor.ID != "bootstrap" {
		writeError(w, http.StatusForbidden, "forbidden", "only the bootstrap administrator can create tenants")
		return
	}
	var request struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if !decodeMutationBody(w, r, &request) {
		return
	}
	if request.ID == "" {
		writeError(w, 400, "invalid_request", "tenant id is required")
		return
	}
	if request.Name == "" {
		request.Name = request.ID
	}
	if err := a.Store.CreateTenant(r.Context(), request.ID, request.Name); errors.Is(err, domain.ErrConflict) {
		writeError(w, 409, "conflict", err.Error())
		return
	} else if err != nil {
		writeError(w, 500, "internal", "tenant could not be created")
		return
	}
	writeJSON(w, 201, map[string]any{"tenant": request})
}
func (a API) createPrincipal(w http.ResponseWriter, r *http.Request) {
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	var request struct {
		TenantID string         `json:"tenant_id,omitempty"`
		Name     string         `json:"name"`
		Role     authz.Role     `json:"role"`
		Scopes   []authz.Action `json:"scopes,omitempty"`
	}
	if !decodeMutationBody(w, r, &request) {
		return
	}
	if len(request.Scopes) == 0 {
		request.Scopes = authz.DefaultScopes(request.Role)
	}
	if err := authz.ValidateScopes(request.Role, request.Scopes); err != nil {
		writeError(w, http.StatusUnprocessableEntity, "validation_failed", err.Error())
		return
	}
	tenantID := actor.TenantID
	if request.TenantID != "" && request.TenantID != actor.TenantID {
		if actor.ID != "bootstrap" {
			writeError(w, http.StatusForbidden, "forbidden", "only the bootstrap administrator can create a service principal for another tenant")
			return
		}
		tenantID = request.TenantID
	}
	principal, token, err := a.Store.CreatePrincipalScoped(r.Context(), tenantID, request.Name, request.Role, request.Scopes)
	if errors.Is(err, domain.ErrConflict) {
		writeError(w, 409, "conflict", err.Error())
		return
	}
	if err != nil {
		writeError(w, 422, "validation_failed", err.Error())
		return
	}
	cacheSynchronized := a.refreshCredentialCache(r.Context())
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "principal.create", ResourceType: "principal", ResourceName: principal.ID, Outcome: "succeeded"})
	writeJSON(w, 201, map[string]any{"principal": map[string]any{"id": principal.ID, "name": principal.Name, "role": principal.Role, "kind": principal.Kind, "scopes": principal.Scopes, "tenant_id": principal.TenantID}, "credential": token, "credential_cache_synchronized": cacheSynchronized})
}

func (a API) principals(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(principalListStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "principal listing is not configured")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	items, err := store.PrincipalsForTenant(r.Context(), actor.TenantID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "principal lookup failed")
		return
	}
	data := make([]map[string]any, 0, len(items))
	for _, principal := range items {
		data = append(data, map[string]any{
			"id": principal.ID, "tenant_id": principal.TenantID, "name": principal.Name,
			"role": principal.Role, "kind": principal.Kind, "scopes": principal.Scopes,
			"endpoint_names": principal.EndpointNames, "expires_at": principal.ExpiresAt,
			"disabled": principal.Disabled, "created_at": principal.CreatedAt,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data})
}
func (a API) rotatePrincipal(w http.ResponseWriter, r *http.Request) {
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	token, err := a.Store.RotatePrincipalForTenant(r.Context(), actor.TenantID, r.PathValue("id"))
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, 404, "not_found", "principal was not found")
		return
	}
	if err != nil {
		writeError(w, 500, "internal", "credential rotation failed")
		return
	}
	cacheSynchronized := a.refreshCredentialCache(r.Context())
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "principal.rotate", ResourceType: "principal", ResourceName: r.PathValue("id"), Outcome: "succeeded"})
	writeJSON(w, 200, map[string]any{"credential": token, "credential_cache_synchronized": cacheSynchronized})
}
func (a API) revokePrincipal(w http.ResponseWriter, r *http.Request) {
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	if err := a.Store.RevokePrincipalForTenant(r.Context(), actor.TenantID, r.PathValue("id")); errors.Is(err, domain.ErrNotFound) {
		writeError(w, 404, "not_found", "principal was not found")
		return
	} else if err != nil {
		writeError(w, 500, "internal", "principal revocation failed")
		return
	}
	a.refreshCredentialCache(r.Context())
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "principal.revoke", ResourceType: "principal", ResourceName: r.PathValue("id"), Outcome: "succeeded"})
	w.WriteHeader(http.StatusNoContent)
}

func (a API) secretReferences(w http.ResponseWriter, r *http.Request) {
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	items, err := a.Store.SecretReferencesForTenant(r.Context(), actor.TenantID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "secret references could not be listed")
		return
	}
	if items == nil {
		items = make([]domain.SecretReference, 0)
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": items})
}

func (a API) createSecretReference(w http.ResponseWriter, r *http.Request) {
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	var request struct {
		Name, Resolver, Reference string
		// Value is write-only: sealed at once and never returned or logged.
		Value string
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "request body is invalid")
		return
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid_request", "request body must contain exactly one JSON object")
		return
	}
	request.Name = strings.TrimSpace(request.Name)
	if !secretReferenceName.MatchString(request.Name) {
		writeError(w, http.StatusUnprocessableEntity, "validation_failed", "name must be 1 to 128 letters, numbers, dots, underscores, or dashes, starting with a letter or number")
		return
	}
	if request.Resolver == secrets.ResolverSealed {
		a.createSealedSecret(w, r, actor, request.Name, request.Reference, request.Value)
		return
	}
	if request.Value != "" {
		writeError(w, http.StatusUnprocessableEntity, "validation_failed", "value is accepted only for a sealed secret; this resolver takes a reference")
		return
	}
	// The control plane's environment holds the operator's keys. A workspace the
	// resolver would refuse may not name it at all.
	if checker, ok := a.Secrets.(interface{ AllowsTenant(string) bool }); ok && request.Resolver == "env" && !checker.AllowsTenant(actor.TenantID) {
		writeError(w, http.StatusForbidden, "env_secret_reference_not_allowed", secrets.ErrTenantNotAllowed.Error())
		return
	}
	// A kubernetes or aws-secrets-manager reference names a secret in the
	// operator's own cluster namespace or AWS account. Only a workspace the
	// operator lets deploy there may point a worker at one.
	if secrets.WorkerHeld(request.Resolver) && !a.operatorComputeGranted(actor) {
		writeError(w, http.StatusForbidden, "worker_secret_reference_not_allowed", "kubernetes and aws-secrets-manager references are for workspaces that deploy on the operator's own cluster or AWS account; save a sealed secret instead")
		return
	}
	item, err := a.Store.CreateSecretReference(r.Context(), actor.TenantID, request.Name, request.Resolver, request.Reference)
	if errors.Is(err, domain.ErrConflict) {
		writeError(w, http.StatusConflict, "conflict", err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "validation_failed", err.Error())
		return
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "secret.create", ResourceType: "secret_reference", ResourceName: item.ID, Outcome: "succeeded"})
	writeJSON(w, http.StatusCreated, map[string]any{"secret": item})
}

func (a API) deleteSecretReference(w http.ResponseWriter, r *http.Request) {
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	id := r.PathValue("id")
	if err := a.Store.DeleteSecretReferenceForTenant(r.Context(), actor.TenantID, id); errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "secret reference was not found")
		return
	} else if err != nil {
		writeError(w, http.StatusConflict, "conflict", "secret reference could not be deleted")
		return
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "secret.delete", ResourceType: "secret_reference", ResourceName: id, Outcome: "succeeded"})
	w.WriteHeader(http.StatusNoContent)
}

func (a API) externalTargetPolicy(w http.ResponseWriter, r *http.Request) {
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	resolved, err := a.Store.ResolveForTenant(r.Context(), actor.TenantID, r.PathValue("name"))
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "deployment was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "deployment could not be resolved")
		return
	}
	policy, err := a.Store.ExternalTargetPolicyForDeployment(r.Context(), actor.TenantID, resolved.Deployment.ID)
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "external target policy was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "external target policy could not be read")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"policy": policy})
}

func (a API) setExternalTargetPolicy(w http.ResponseWriter, r *http.Request) {
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	var request struct {
		TargetName             string   `json:"target"`
		Adapter                string   `json:"adapter"`
		SecretReferenceID      string   `json:"secret_reference_id"`
		Enabled                bool     `json:"enabled"`
		PrivacyAcknowledged    bool     `json:"privacy_acknowledged"`
		RequestLimit           int64    `json:"request_limit"`
		CostLimitMicrousd      int64    `json:"cost_limit_microusd"`
		MaxRequestCostMicrousd int64    `json:"max_request_cost_microusd"`
		OverflowMode           string   `json:"overflow_mode"`
		QueueThreshold         *float64 `json:"queue_threshold"`
		BreachIntervals        int      `json:"breach_intervals"`
		RecoveryIntervals      int      `json:"recovery_intervals"`
		CooldownSeconds        int      `json:"cooldown_seconds"`
		SignalMaxAgeSeconds    int      `json:"signal_max_age_seconds"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "request body is invalid")
		return
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid_request", "request body must contain exactly one JSON object")
		return
	}
	if request.Enabled && !request.PrivacyAcknowledged {
		writeError(w, http.StatusUnprocessableEntity, "privacy_acknowledgement_required", "enabled external fallback requires explicit privacy acknowledgement")
		return
	}
	if request.RequestLimit < 1 || request.CostLimitMicrousd < 1 || request.MaxRequestCostMicrousd < 1 || request.MaxRequestCostMicrousd > request.CostLimitMicrousd {
		writeError(w, http.StatusUnprocessableEntity, "budget_required", "positive hard request, cost, and worst-case per-request budgets are required")
		return
	}
	resolved, err := a.Store.ResolveForTenant(r.Context(), actor.TenantID, r.PathValue("name"))
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "deployment was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "deployment could not be resolved")
		return
	}
	target, targetErr := a.Store.TargetForTenantByName(r.Context(), actor.TenantID, request.TargetName)
	if errors.Is(targetErr, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "external target was not found")
		return
	}
	if targetErr != nil {
		writeError(w, http.StatusInternalServerError, "internal", "external target could not be read")
		return
	}
	if target.ID == "" || target.Provider != request.Adapter {
		writeError(w, http.StatusUnprocessableEntity, "validation_failed", "target must match the external adapter")
		return
	}
	policy, err := a.Store.SetExternalTargetPolicyForTenant(r.Context(), domain.ExternalTargetPolicy{TenantID: actor.TenantID, DeploymentID: resolved.Deployment.ID, TargetID: target.ID, Adapter: request.Adapter, SecretReferenceID: request.SecretReferenceID, Enabled: request.Enabled, PrivacyAcknowledged: request.PrivacyAcknowledged, RequestLimit: request.RequestLimit, CostLimitMicrousd: request.CostLimitMicrousd, MaxRequestCostMicrousd: request.MaxRequestCostMicrousd, OverflowMode: request.OverflowMode, QueueThreshold: request.QueueThreshold, BreachIntervals: request.BreachIntervals, RecoveryIntervals: request.RecoveryIntervals, CooldownSeconds: request.CooldownSeconds, SignalMaxAgeSeconds: request.SignalMaxAgeSeconds})
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "target or secret reference was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "validation_failed", err.Error())
		return
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "external_policy.update", ResourceType: "deployment", ResourceName: resolved.Deployment.Name, Outcome: "succeeded"})
	writeJSON(w, http.StatusOK, map[string]any{"policy": policy})
}

func (a API) deployments(w http.ResponseWriter, r *http.Request) {
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	rows, err := a.Store.DeploymentsForTenant(r.Context(), principal.TenantID)
	if err != nil {
		writeError(w, 500, "internal", "deployment lookup failed")
		return
	}
	data := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		data = append(data, deploymentResponse(row))
	}
	writeJSON(w, 200, map[string]any{"data": data})
}
func (a API) deployment(w http.ResponseWriter, r *http.Request) {
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	resolved, err := a.Store.ResolveForTenant(r.Context(), principal.TenantID, r.PathValue("name"))
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, 404, "not_found", "deployment was not found")
		return
	}
	if err != nil {
		writeError(w, 500, "internal", "deployment lookup failed")
		return
	}
	replicas, err := a.Store.ReplicasForDeployment(r.Context(), principal.TenantID, resolved.Deployment.ID)
	if err != nil {
		writeError(w, 500, "internal", "replica lookup failed")
		return
	}
	revisions, err := a.Store.Revisions(r.Context(), principal.TenantID, resolved.Deployment.Name)
	if err != nil {
		writeError(w, 500, "internal", "revision lookup failed")
		return
	}
	stats, err := a.Store.RequestStats(r.Context(), resolved.Deployment.ID, 5*time.Minute)
	if err != nil {
		writeError(w, 500, "internal", "request statistics lookup failed")
		return
	}
	coldStarts, err := a.Store.ColdStartStats(r.Context(), resolved.Deployment.ID, 24*time.Hour)
	if err != nil {
		writeError(w, 500, "internal", "cold-start statistics lookup failed")
		return
	}
	guardEvaluations, err := a.Store.ReleaseGuardEvaluations(r.Context(), principal.TenantID, resolved.Deployment.Name, 20)
	if err != nil {
		writeError(w, 500, "internal", "Release Guard evaluation lookup failed")
		return
	}
	guardPolicy, err := a.Store.ReleaseGuardPolicy(r.Context(), principal.TenantID, resolved.Deployment.Name)
	if err != nil {
		writeError(w, 500, "internal", "Release Guard policy lookup failed")
		return
	}
	activeOperation, operationErr := a.Store.ActiveOperationForResource(r.Context(), principal.TenantID, "deployment", resolved.Deployment.Name)
	if operationErr != nil && !errors.Is(operationErr, domain.ErrNotFound) {
		writeError(w, 500, "internal", "active operation lookup failed")
		return
	}
	targets := make([]map[string]any, 0, len(resolved.Targets))
	for _, target := range resolved.Targets {
		targets = append(targets, targetResponse(target))
	}
	replicaData := make([]map[string]any, 0, len(replicas))
	for _, replica := range replicas {
		replicaData = append(replicaData, replicaResponse(replica))
	}
	revisionData := make([]map[string]any, 0, len(revisions))
	artifactData := make([]map[string]any, 0, len(revisions))
	for _, revision := range revisions {
		revisionData = append(revisionData, revisionResponse(revision))
		modelArtifact, artifactErr := a.Store.ModelArtifactForRevision(r.Context(), principal.TenantID, revision.ID)
		if artifactErr == nil {
			artifactData = append(artifactData, artifactResponse(revision.ID, modelArtifact))
		} else if !errors.Is(artifactErr, domain.ErrNotFound) {
			writeError(w, 500, "internal", "model artifact lookup failed")
			return
		}
	}
	guardData := make([]map[string]any, 0, len(guardEvaluations))
	for _, evaluation := range guardEvaluations {
		evaluation.MetricsJSON, evaluation.ReasonCodesJSON = pricewithheld.GuardEvaluation(a.managedCompute(), evaluation.MetricsJSON, evaluation.ReasonCodesJSON)
		guardData = append(guardData, releaseGuardResponse(evaluation))
	}
	deploymentData := deploymentResponse(resolved.Deployment)
	deploymentData["endpoint_names"] = resolved.EndpointNames
	response := map[string]any{"deployment": deploymentData, "targets": targets, "replicas": replicaData, "revisions": revisionData, "model_artifacts": artifactData, "request_stats": stats, "cold_start_stats": coldStarts, "release_guard_policy": guardPolicy, "release_guard_evaluations": guardData}
	response["lifecycle_status"] = deploymentLifecycleStatus(resolved, replicas, revisions, activeOperation, operationErr == nil)
	if operationErr == nil {
		response["active_operation"] = operationResponse(activeOperation)
	}
	writeJSON(w, 200, response)
}

type lifecycleStatus struct {
	ServingState          string `json:"serving_state"`
	ConvergenceState      string `json:"convergence_state"`
	CandidateState        string `json:"candidate_state"`
	ReadyReplicas         int    `json:"ready_replicas"`
	DesiredReplicas       int    `json:"desired_replicas"`
	ProvisioningReplicas  int    `json:"provisioning_replicas"`
	DrainingReplicas      int    `json:"draining_replicas"`
	UnhealthyTargets      int    `json:"unhealthy_targets"`
	BlockingOperationID   string `json:"blocking_operation_id,omitempty"`
	BlockingOperationKind string `json:"blocking_operation_kind,omitempty"`
}

func deploymentLifecycleStatus(resolved domain.ResolvedDeployment, replicas []domain.Replica, revisions []domain.DeploymentRevision, operation domain.Operation, hasOperation bool) lifecycleStatus {
	status := lifecycleStatus{ServingState: "unavailable", ConvergenceState: "converged", CandidateState: "none", DesiredReplicas: resolved.Deployment.MinReplicas}
	healthyTargets := 0
	primaryTargets := 0
	for _, target := range resolved.Targets {
		if external.SupportedAdapter(target.Provider) {
			// Governed fallback is an alternate serving path, not desired primary
			// replica capacity. Its health is exposed in inspect and external policy
			// views but must not make a healthy primary deployment look degraded.
			if target.Health == "healthy" {
				status.ServingState = "serving"
			}
			continue
		}
		primaryTargets++
		if target.Health == "healthy" {
			status.ServingState = "serving"
			healthyTargets++
		} else {
			status.UnhealthyTargets++
		}
	}
	// Existing-target deployments have no provider-managed replica rows. Their
	// healthy routed targets are the serving capacity and must participate in
	// the same normalized readiness summary without double-counting managed
	// replicas, which also materialize as targets once ready.
	if len(replicas) == 0 {
		status.ReadyReplicas = healthyTargets
		status.DesiredReplicas = primaryTargets
	}
	for _, replica := range replicas {
		if replica.RevisionID == resolved.Deployment.ActiveRevisionID || resolved.Deployment.ActiveRevisionID == "" {
			if replica.Health == "healthy" && (replica.LifecycleState == "active" || replica.LifecycleState == "ready") {
				status.ReadyReplicas++
			}
		}
		switch replica.LifecycleState {
		case "pending", "provisioning", "starting":
			status.ProvisioningReplicas++
		case "draining", "deleting":
			status.DrainingReplicas++
		}
	}
	if status.ServingState == "unavailable" && status.ReadyReplicas > 0 {
		// Route publication can lag a freshly healthy replica by one reconciliation
		// interval. Report it as ready but not yet serving, not as unhealthy.
		status.ServingState = "ready"
	}
	for _, revision := range revisions {
		if revision.ID == resolved.Deployment.CandidateRevisionID {
			status.CandidateState = revision.Status
			break
		}
	}
	if hasOperation {
		status.ConvergenceState = "converging"
		status.BlockingOperationID = operation.ID
		status.BlockingOperationKind = operation.Kind
		var request struct {
			DesiredReplicas int `json:"desired_replicas"`
		}
		if json.Unmarshal([]byte(operation.RequestJSON), &request) == nil && request.DesiredReplicas > 0 {
			status.DesiredReplicas = request.DesiredReplicas
		}
	} else if status.ProvisioningReplicas > 0 || status.DrainingReplicas > 0 {
		status.ConvergenceState = "converging"
	} else if status.UnhealthyTargets > 0 {
		status.ConvergenceState = "degraded"
	}
	return status
}
func (a API) deploymentEvents(w http.ResponseWriter, r *http.Request) {
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	rows, err := a.Store.EventsForTenant(r.Context(), principal.TenantID, r.PathValue("name"))
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, 404, "not_found", "deployment was not found")
		return
	}
	if err != nil {
		writeError(w, 500, "internal", "deployment event lookup failed")
		return
	}
	data := make([]map[string]any, 0, len(rows))
	for _, event := range rows {
		data = append(data, map[string]any{"id": event.ID, "type": event.Type, "summary": event.Summary, "payload": json.RawMessage(event.Payload), "target_id": event.TargetID, "created_at": event.CreatedAt})
	}
	writeJSON(w, 200, map[string]any{"data": data})
}
func (a API) revisions(w http.ResponseWriter, r *http.Request) {
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	rows, err := a.Store.Revisions(r.Context(), principal.TenantID, r.PathValue("name"))
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, 404, "not_found", "deployment was not found")
		return
	} else if err != nil {
		writeError(w, 500, "internal", "revision lookup failed")
		return
	}
	data := make([]map[string]any, 0, len(rows))
	for _, revision := range rows {
		data = append(data, revisionResponse(revision))
	}
	writeJSON(w, 200, map[string]any{"data": data})
}

func (a API) createRollout(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Spec json.RawMessage `json:"spec"`
	}
	if !decodeMutationBody(w, r, &body) {
		return
	}
	a.enqueueRollout(w, r, workflows.RolloutCreateKind, workflows.RolloutRequest{Name: r.PathValue("name"), Spec: body.Spec})
}

func (a API) evaluateReleaseGuard(w http.ResponseWriter, r *http.Request) {
	a.enqueueRollout(w, r, workflows.ReleaseGuardEvaluateKind, workflows.RolloutRequest{Name: r.PathValue("name")})
}

func (a API) releaseGuardPolicy(w http.ResponseWriter, r *http.Request) {
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	policy, err := a.Store.ReleaseGuardPolicy(r.Context(), principal.TenantID, r.PathValue("name"))
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "deployment was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "Release Guard policy lookup failed")
		return
	}
	writeJSON(w, http.StatusOK, policy)
}

func (a API) setReleaseGuardPolicy(w http.ResponseWriter, r *http.Request) {
	var policy domain.ReleaseGuardPolicy
	if !decodeMutationBody(w, r, &policy) {
		return
	}
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	updated, err := a.Store.SetReleaseGuardPolicy(r.Context(), principal.TenantID, r.PathValue("name"), policy)
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "deployment was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "validation_failed", err.Error())
		return
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: principal.TenantID, Actor: principal.Name, Action: "release_guard.policy.update", ResourceType: "deployment", ResourceName: r.PathValue("name"), Outcome: "succeeded"})
	writeJSON(w, http.StatusOK, updated)
}

func (a API) promoteRollout(w http.ResponseWriter, r *http.Request) {
	a.enqueueRollout(w, r, workflows.RolloutPromoteKind, workflows.RolloutRequest{Name: r.PathValue("name"), CandidateID: r.PathValue("revision")})
}

func (a API) provisionRollout(w http.ResponseWriter, r *http.Request) {
	a.enqueueRollout(w, r, workflows.RolloutProvisionKind, workflows.RolloutRequest{Name: r.PathValue("name"), CandidateID: r.PathValue("revision")})
}

func (a API) rejectRollout(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Reason string `json:"reason"`
	}
	if !decodeMutationBody(w, r, &body) {
		return
	}
	a.enqueueRollout(w, r, workflows.RolloutRejectKind, workflows.RolloutRequest{Name: r.PathValue("name"), CandidateID: r.PathValue("revision"), Reason: body.Reason})
}

func (a API) rollbackDeployment(w http.ResponseWriter, r *http.Request) {
	var body struct {
		RevisionID string `json:"revision_id"`
		Reason     string `json:"reason"`
	}
	if !decodeMutationBody(w, r, &body) {
		return
	}
	a.enqueueRollout(w, r, workflows.RolloutRollbackKind, workflows.RolloutRequest{Name: r.PathValue("name"), RevisionID: body.RevisionID, Reason: body.Reason})
}

func decodeMutationBody(w http.ResponseWriter, r *http.Request, destination any) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "request body is invalid: "+err.Error())
		return false
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		writeError(w, http.StatusBadRequest, "invalid_request", "request body must contain one JSON object")
		return false
	}
	return true
}

func (a API) enqueueRollout(w http.ResponseWriter, r *http.Request, kind string, request workflows.RolloutRequest) {
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" || len(key) > 128 {
		writeError(w, http.StatusBadRequest, "invalid_idempotency_key", "Idempotency-Key is required and must not exceed 128 characters")
		return
	}
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	request.Actor, request.TenantID = principal.Name, principal.TenantID
	encoded, _ := json.Marshal(request)
	maxAttempts := 5
	if kind == workflows.RolloutProvisionKind || kind == workflows.RolloutPromoteKind || kind == workflows.RolloutRejectKind {
		maxAttempts = 120
	}
	operation, created, err := a.Store.EnqueueOperation(r.Context(), domain.Operation{TenantID: principal.TenantID, Kind: kind, ResourceType: "deployment", ResourceName: request.Name, IdempotencyKey: key, RequestJSON: string(encoded), MaxAttempts: maxAttempts})
	if errors.Is(err, domain.ErrConflict) {
		writeError(w, http.StatusConflict, "conflict", err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "rollout operation could not be queued")
		return
	}
	w.Header().Set("Location", "/api/v1/operations/"+operation.ID)
	status := http.StatusAccepted
	if !created && operation.Status == "succeeded" {
		status = http.StatusOK
	}
	writeJSON(w, status, map[string]any{"operation": operationResponse(operation), "created": created})
}
func (a API) scalingDecisions(w http.ResponseWriter, r *http.Request) {
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	rows, err := a.Store.ScalingDecisionsForTenant(r.Context(), principal.TenantID, r.PathValue("name"), limit)
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, 404, "not_found", "deployment was not found")
		return
	} else if err != nil {
		writeError(w, 500, "internal", "scaling decision lookup failed")
		return
	}
	data := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		data = append(data, map[string]any{"id": row.ID, "action": row.Action, "old_replicas": row.OldReplicas, "new_replicas": row.NewReplicas, "reason": row.Reason, "signals": json.RawMessage(row.SignalsJSON), "created_at": row.CreatedAt})
	}
	writeJSON(w, 200, map[string]any{"data": data})
}
func (a API) setRoute(w http.ResponseWriter, r *http.Request) {
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	var request struct {
		Strategy string `json:"strategy"`
	}
	if !decodeMutationBody(w, r, &request) {
		return
	}
	if request.Strategy == "" {
		writeError(w, 400, "invalid_request", "routing strategy is required")
		return
	}
	if err := a.Store.SetRouteForTenant(r.Context(), principal.TenantID, r.PathValue("name"), request.Strategy); errors.Is(err, domain.ErrNotFound) {
		writeError(w, 404, "not_found", "deployment was not found")
		return
	} else if err != nil {
		writeError(w, 422, "validation_failed", err.Error())
		return
	}
	writeJSON(w, 200, map[string]string{"deployment": r.PathValue("name"), "routing_strategy": request.Strategy})
}
func (a API) targets(w http.ResponseWriter, r *http.Request) {
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	rows, err := a.Store.TargetsForTenant(r.Context(), principal.TenantID)
	if err != nil {
		writeError(w, 500, "internal", "target lookup failed")
		return
	}
	data := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		data = append(data, targetResponse(row))
	}
	writeJSON(w, 200, map[string]any{"data": data})
}
func (a API) orphans(w http.ResponseWriter, r *http.Request) {
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	rows, err := a.Store.OrphanedTargetsForTenant(r.Context(), principal.TenantID)
	if err != nil {
		writeError(w, 500, "internal", "orphan lookup failed")
		return
	}
	data := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		data = append(data, map[string]any{"target_id": row.TargetID, "name": row.Name, "provider": row.Provider, "provider_resource_id": row.ProviderResourceID, "created_at": row.CreatedAt})
	}
	writeJSON(w, 200, map[string]any{"data": data})
}
func (a API) addTarget(w http.ResponseWriter, r *http.Request) {
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	var request struct {
		Name          string `json:"name"`
		URL           string `json:"url"`
		Provider      string `json:"provider,omitempty"`
		Runtime       string `json:"runtime"`
		UpstreamModel string `json:"upstream_model,omitempty"`
	}
	if !decodeMutationBody(w, r, &request) {
		return
	}
	if request.Provider == "" {
		request.Provider = "existing"
	}
	if request.Runtime == "" {
		request.Runtime = support.DefaultRuntime
		if request.Provider != "existing" {
			request.Runtime = "openai-compatible-api"
		}
	}
	if request.Provider != "existing" && !external.SupportedAdapter(request.Provider) {
		writeError(w, 422, "validation_failed", "provider must be existing or a supported managed external adapter")
		return
	}
	if request.Provider != "existing" {
		if request.UpstreamModel == "" {
			writeError(w, 422, "validation_failed", "external targets require an explicit upstream_model")
			return
		}
		if !authz.AllowedScoped(authz.Role(principal.Role), principal.Scopes, authz.ManageExternal) {
			writeError(w, http.StatusForbidden, "forbidden", "principal is not allowed to register external targets")
			return
		}
	}
	parsed, err := url.Parse(request.URL)
	if request.Name == "" || err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" {
		writeError(w, 422, "validation_failed", "name and an absolute HTTP(S) URL without credentials or a fragment are required")
		return
	}
	if request.Provider != "existing" && parsed.RawQuery != "" {
		writeError(w, 422, "validation_failed", "external target URLs cannot contain query parameters")
		return
	}
	target, err := a.Store.AddTargetForTenant(r.Context(), principal.TenantID, domain.Target{Name: request.Name, URL: request.URL, Provider: request.Provider, Runtime: request.Runtime, UpstreamModel: request.UpstreamModel})
	if errors.Is(err, domain.ErrConflict) {
		writeError(w, 409, "conflict", err.Error())
		return
	}
	if err != nil {
		writeError(w, 500, "internal", "target could not be registered")
		return
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: principal.TenantID, Actor: principal.Name, Action: "target.create", ResourceType: "target", ResourceName: request.Name, Outcome: "succeeded"})
	writeJSON(w, 201, map[string]any{"target": targetResponse(target)})
}

func (a API) providerConnections(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(providerConnectionStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "provider connections are not supported by this store")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	rows, err := store.ProviderConnectionsForTenant(r.Context(), actor.TenantID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "provider connections could not be read")
		return
	}
	data := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		data = append(data, providerConnectionResponse(row))
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data})
}

func (a API) createProviderConnection(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(providerConnectionStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "provider connections are not supported by this store")
		return
	}
	var request struct {
		Name              string `json:"name"`
		Adapter           string `json:"adapter"`
		Target            string `json:"target"`
		SecretReferenceID string `json:"secret_reference_id"`
	}
	if !decodeMutationBody(w, r, &request) {
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	target, err := a.Store.TargetForTenantByName(r.Context(), actor.TenantID, request.Target)
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusUnprocessableEntity, "target_not_found", "provider connection target was not found in the active tenant")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "provider connection target could not be validated")
		return
	}
	item, err := store.CreateProviderConnection(r.Context(), actor.TenantID, domain.ProviderConnection{
		Name: request.Name, Adapter: request.Adapter, TargetID: target.ID, SecretReferenceID: request.SecretReferenceID,
	})
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusUnprocessableEntity, "secret_reference_not_found", "provider connection secret reference was not found in the active tenant")
		return
	}
	if errors.Is(err, domain.ErrConflict) {
		writeError(w, http.StatusConflict, "conflict", err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "validation_failed", err.Error())
		return
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "provider_connection.create", ResourceType: "provider_connection", ResourceName: request.Name, Outcome: "succeeded"})
	writeJSON(w, http.StatusCreated, map[string]any{"connection": providerConnectionResponse(item)})
}

func (a API) deleteProviderConnection(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(providerConnectionStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "provider connections are not supported by this store")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	name := r.PathValue("name")
	if err := store.DeleteProviderConnectionForTenant(r.Context(), actor.TenantID, name); errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "provider connection was not found")
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "provider connection could not be deleted")
		return
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "provider_connection.delete", ResourceType: "provider_connection", ResourceName: name, Outcome: "succeeded"})
	writeJSON(w, http.StatusOK, map[string]any{"connection": name, "deleted": true, "existing_bindings_unchanged": true})
}

func deploymentResponse(row domain.Deployment) map[string]any {
	return map[string]any{"id": row.ID, "tenant_id": row.TenantID, "name": row.Name, "model": row.Model, "runtime": row.Runtime, "routing_strategy": row.RoutingStrategy, "compute_mode": row.ComputeMode, "compute_connection_id": row.ComputeConnectionID, "desired_state": row.DesiredState, "observed_state": row.ObservedState, "min_replicas": row.MinReplicas, "max_replicas": row.MaxReplicas, "autoscaling_enabled": row.AutoscalingEnabled, "active_revision_id": row.ActiveRevisionID, "candidate_revision_id": row.CandidateRevisionID, "created_at": row.CreatedAt, "updated_at": row.UpdatedAt}
}
func targetResponse(row domain.Target) map[string]any {
	return map[string]any{"id": row.ID, "name": row.Name, "url": row.URL, "provider": row.Provider, "runtime": row.Runtime, "upstream_model": row.UpstreamModel, "health": row.Health, "provider_resource_id": row.ProviderResourceID, "created_at": row.CreatedAt, "updated_at": row.UpdatedAt}
}
func providerConnectionResponse(row domain.ProviderConnection) map[string]any {
	return map[string]any{
		"id": row.ID, "name": row.Name, "adapter": row.Adapter,
		"target_id": row.TargetID, "target": row.TargetName,
		"secret_reference_id": row.SecretReferenceID, "secret_reference": row.SecretReferenceName,
		"created_at": row.CreatedAt, "updated_at": row.UpdatedAt,
	}
}
func replicaResponse(row domain.Replica) map[string]any {
	return map[string]any{"id": row.ID, "revision_id": row.RevisionID, "ordinal": row.Ordinal, "external_key": row.ExternalKey, "lifecycle_state": row.LifecycleState, "provider": row.Provider, "provider_request_id": row.ProviderRequestID, "provider_resource_id": row.ProviderResourceID, "endpoint": row.Endpoint, "health": row.Health, "provider_details": json.RawMessage(row.ProviderDetails), "last_observed_at": row.LastObservedAt, "created_at": row.CreatedAt, "updated_at": row.UpdatedAt}
}
func revisionResponse(row domain.DeploymentRevision) map[string]any {
	return map[string]any{"id": row.ID, "number": row.Number, "status": row.Status, "spec": json.RawMessage(row.SpecJSON), "source_revision_id": row.SourceRevisionID, "reason": row.Reason, "created_at": row.CreatedAt, "activated_at": row.ActivatedAt, "completed_at": row.CompletedAt}
}
func artifactResponse(revisionID string, row domain.ModelArtifact) map[string]any {
	return map[string]any{"id": row.ID, "revision_id": revisionID, "source": row.Source, "repository": row.Repository, "requested_revision": row.RequestedRevision, "immutable_revision": row.ImmutableRevision, "model_identity": row.ModelIdentity, "approximate_size_bytes": row.ApproximateSizeBytes, "cache_state": row.CacheState, "runtime_compatibility": json.RawMessage(row.RuntimeCompatibilityJSON), "resolved_at": row.ResolvedAt}
}

func releaseGuardResponse(row domain.ReleaseGuardEvaluation) map[string]any {
	return map[string]any{"id": row.ID, "active_revision_id": row.ActiveRevisionID, "candidate_revision_id": row.CandidateRevisionID, "decision": row.Decision, "reasons": json.RawMessage(row.ReasonCodesJSON), "metrics": json.RawMessage(row.MetricsJSON), "policy": json.RawMessage(row.PolicyJSON), "created_at": row.CreatedAt}
}

func (a API) applyDeployment(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" || len(key) > 128 {
		writeError(w, http.StatusBadRequest, "invalid_idempotency_key", "Idempotency-Key is required and must not exceed 128 characters")
		return
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	var request workflows.ApplyExistingRequest
	if err := decoder.Decode(&request); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "request body is invalid: "+err.Error())
		return
	}
	if err := request.Validate(); err != nil {
		writeError(w, http.StatusUnprocessableEntity, "validation_failed", err.Error())
		return
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		writeError(w, http.StatusBadRequest, "invalid_request", "request body must contain one JSON object")
		return
	}
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	request.Actor = principal.Name
	request.TenantID = principal.TenantID
	encoded, _ := json.Marshal(request)
	operation, created, err := a.Store.EnqueueOperation(r.Context(), domain.Operation{TenantID: principal.TenantID, Kind: workflows.ApplyExistingKind, ResourceType: "deployment", ResourceName: request.Name, IdempotencyKey: key, RequestJSON: string(encoded)})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "operation could not be queued")
		return
	}
	w.Header().Set("Location", "/api/v1/operations/"+operation.ID)
	status := http.StatusAccepted
	if !created && operation.Status == "succeeded" {
		status = http.StatusOK
	}
	writeJSON(w, status, map[string]any{"operation": operationResponse(operation), "created": created})
}
func (a API) auth(action authz.Action, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		header := r.Header.Get("Authorization")
		token := strings.TrimPrefix(header, "Bearer ")
		var principal domain.Principal
		expected := "Bearer " + a.APIKey
		if a.APIKey != "" && subtle.ConstantTimeCompare([]byte(header), []byte(expected)) == 1 {
			principal = domain.Principal{ID: "bootstrap", TenantID: "global", Name: "bootstrap", Role: string(authz.Admin), Kind: "bootstrap", Scopes: authz.DefaultScopeNames(authz.Admin)}
		} else if a.Authenticator != nil && token != "" {
			resolved, err := a.Authenticator.AuthenticatePrincipal(r.Context(), token)
			if errors.Is(err, domain.ErrWorkspaceSuspended) {
				writeError(w, http.StatusForbidden, "workspace_suspended", "this workspace is suspended; contact InferCrane to restore access")
				return
			}
			if errors.Is(err, domain.ErrRateLimited) {
				w.Header().Set("Retry-After", "60")
				writeError(w, http.StatusTooManyRequests, "signup_rate_limited", "Many people are signing up right now, so your workspace could not be created yet. Your sign-in worked; reload the page in a minute.")
				return
			}
			if errors.Is(err, domain.ErrIdentityUnavailable) {
				w.Header().Set("Retry-After", "5")
				writeError(w, http.StatusServiceUnavailable, "identity_unavailable", "Your sign-in could not be checked just now. Retry in a few seconds.")
				return
			}
			if err == nil {
				principal = resolved
			}
		}
		if principal.ID == "" {
			writeError(w, http.StatusUnauthorized, "unauthenticated", "valid bearer authentication is required")
			return
		}
		if principal.Kind == "inference_token" {
			writeError(w, http.StatusForbidden, "forbidden", "endpoint-scoped inference credentials cannot access the control-plane API")
			return
		}
		if principal.Kind == domain.AgentPrincipalKind {
			writeError(w, http.StatusForbidden, "forbidden", "InferCrane agent keys can call only the agent API")
			return
		}
		if principal.Kind == clilogin.PrincipalKind {
			a.CLISessionUsage.Touch(r.Context(), principal.ID, r.Header.Get("User-Agent"))
		}
		if !authz.AllowedScoped(authz.Role(principal.Role), principal.Scopes, action) {
			writeError(w, http.StatusForbidden, "forbidden", "principal is not allowed to perform this action")
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), identityKey{}, principal)))
	}
}
func (a API) operation(w http.ResponseWriter, r *http.Request) {
	op, err := a.Store.Operation(r.Context(), r.PathValue("id"))
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "operation was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "operation lookup failed")
		return
	}
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	if op.TenantID != principal.TenantID {
		writeError(w, http.StatusNotFound, "not_found", "operation was not found")
		return
	}
	var acceleratorProgress map[string]any
	if store, ok := a.Store.(operationStepStore); ok {
		steps, stepErr := store.OperationSteps(r.Context(), op.ID, 1)
		if stepErr != nil {
			writeError(w, http.StatusInternalServerError, "internal", "operation step lookup failed")
			return
		}
		if len(steps) > 0 {
			op.CurrentStep = steps[0].Name
			op.CurrentStepStatus = steps[0].Status
			if op.Kind == acceleratorlab.ExecuteKind {
				var checkpoint struct {
					Stage       string                  `json:"stage"`
					CostUSD     float64                 `json:"cost_usd"`
					MaxCostUSD  float64                 `json:"max_cost_usd"`
					Accelerator string                  `json:"accelerator"`
					Runtime     string                  `json:"runtime"`
					Modality    acceleratorlab.Modality `json:"modality"`
				}
				if json.Unmarshal([]byte(steps[0].CheckpointJSON), &checkpoint) == nil && checkpoint.Stage != "" {
					acceleratorProgress = map[string]any{
						"stage": checkpoint.Stage, "cost_usd": checkpoint.CostUSD, "max_cost_usd": checkpoint.MaxCostUSD,
						"accelerator": checkpoint.Accelerator, "runtime": checkpoint.Runtime, "modality": checkpoint.Modality,
					}
				}
			}
		}
	}
	response := operationResponse(op)
	if acceleratorProgress != nil {
		response["optimization_progress"] = acceleratorProgress
	}
	writeJSON(w, http.StatusOK, response)
}
func (a API) operations(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(operationListStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "operation listing is not configured")
		return
	}
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	var before time.Time
	if raw := r.URL.Query().Get("before"); raw != "" {
		parsed, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_cursor", "before must be RFC3339")
			return
		}
		before = parsed
	}
	items, err := store.OperationsForTenant(r.Context(), principal.TenantID, before, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "operation lookup failed")
		return
	}
	data := make([]map[string]any, 0, len(items))
	for _, operation := range items {
		data = append(data, operationResponse(operation))
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data})
}
func (a API) operationEvents(w http.ResponseWriter, r *http.Request) {
	op, err := a.Store.Operation(r.Context(), r.PathValue("id"))
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	if err != nil || op.TenantID != principal.TenantID {
		writeError(w, http.StatusNotFound, "not_found", "operation was not found")
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	rows, err := a.Store.OperationEvents(r.Context(), op.ID, limit)
	if err != nil {
		writeError(w, 500, "internal", "operation event lookup failed")
		return
	}
	data := make([]map[string]any, 0, len(rows))
	for _, event := range rows {
		data = append(data, map[string]any{"sequence": event.Sequence, "level": event.Level, "type": event.Type, "message": event.Message, "payload": json.RawMessage(event.Payload), "created_at": event.CreatedAt})
	}
	writeJSON(w, 200, map[string]any{"data": data})
}
func (a API) cancel(w http.ResponseWriter, r *http.Request) {
	op, lookupErr := a.Store.Operation(r.Context(), r.PathValue("id"))
	principal := r.Context().Value(identityKey{}).(domain.Principal)
	if lookupErr != nil || op.TenantID != principal.TenantID {
		writeError(w, http.StatusNotFound, "not_found", "operation was not found")
		return
	}
	err := a.Store.RequestOperationCancel(r.Context(), r.PathValue("id"))
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusConflict, "not_cancellable", "operation is missing or already terminal")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "cancellation request failed")
		return
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: principal.TenantID, Actor: principal.Name, Action: "operation.cancel", ResourceType: "operation", ResourceName: r.PathValue("id"), Outcome: "accepted"})
	writeJSON(w, http.StatusAccepted, map[string]string{"operation_id": r.PathValue("id"), "status": "cancellation_requested"})
}
func operationResponse(op domain.Operation) map[string]any {
	response := map[string]any{"id": op.ID, "tenant_id": op.TenantID, "kind": op.Kind, "resource_type": op.ResourceType, "resource_name": op.ResourceName, "status": op.Status, "progress": op.Progress, "message": op.Message, "error_code": op.ErrorCode, "attempt": op.Attempt, "max_attempts": op.MaxAttempts, "retryable": op.Retryable, "cancel_requested": op.CancelRequested, "created_at": op.CreatedAt, "updated_at": op.UpdatedAt, "completed_at": op.CompletedAt, "next_attempt_at": op.NextAttemptAt}
	if op.CurrentStep != "" {
		response["current_step"] = op.CurrentStep
		response["current_step_status"] = op.CurrentStepStatus
	}
	if op.ResultJSON != "" {
		var result map[string]any
		if json.Unmarshal([]byte(op.ResultJSON), &result) == nil && len(result) > 0 {
			response["result"] = result
		}
	}
	return response
}
func writeError(w http.ResponseWriter, status int, code, message string) {
	category, retryable, remediation := classifyError(status, code)
	writeJSON(w, status, map[string]any{"error": map[string]any{"code": code, "category": category, "message": message, "retryable": retryable, "remediation": remediation}})
}

// writeErrorWithRemediation is writeError for a refusal with one known fix,
// which replaces the remediation its status class would get.
func writeErrorWithRemediation(w http.ResponseWriter, status int, code, message, remediation string) {
	category, retryable, _ := classifyError(status, code)
	writeJSON(w, status, map[string]any{"error": map[string]any{"code": code, "category": category, "message": message, "retryable": retryable, "remediation": remediation}})
}

// computeConnectionRequired words the refusal of a deployment by a workspace
// that has no compute of its own on the cloud: what is missing, and the one
// place or command that fixes it. A workspace can connect only its own RunPod
// account, and only where the control plane can store the key.
func computeConnectionRequired(cloud string, connectionsStored bool) (message, remediation string) {
	switch {
	case !connectionsStored:
		return "This workspace has no compute of its own on " + cloud + ", and this control plane cannot store compute connections.",
			"Ask its operator to set INFERCRANE_CREDENTIAL_ENCRYPTION_KEY so workspaces can connect a RunPod account, or to open " + cloud + " to this workspace with INFERCRANE_OPERATOR_COMPUTE_TENANTS."
	case cloud == "runpod":
		return "No RunPod account is connected for this deployment. A deployment here runs on your own RunPod account.",
			"Connect your RunPod account in the dashboard under Settings → Connections, then deploy again with --compute-connection NAME (compute_connection_id in the API)."
	case cloud == "aws":
		return "This workspace has no compute of its own on aws, and InferCrane does not start GPU servers in a connected AWS account yet.",
			"Deploy on a RunPod account you connect in the dashboard under Settings → Connections (--cloud runpod --compute-connection NAME). You can connect your AWS account there now to check its role and GPU quota, or ask this control plane's operator to open aws to this workspace."
	default:
		return "This workspace has no compute of its own on " + cloud + ".",
			"Deploy on a RunPod account you connect in the dashboard under Settings → Connections (--cloud runpod --compute-connection NAME), or ask this control plane's operator to open " + cloud + " to this workspace."
	}
}

func classifyError(status int, code string) (category string, retryable bool, remediation string) {
	switch {
	case code == "unauthenticated":
		return "authentication", false, "Run infercrane login, or configure a valid control-plane credential with infercrane init or INFERCRANE_API_KEY."
	case code == "forbidden":
		return "authorization", false, "Use a principal whose role permits this operation."
	case status == http.StatusNotFound:
		return "not_found", false, "Inspect the deployment, revision, or operation name and retry with an existing resource."
	case status == http.StatusBadRequest || status == http.StatusUnprocessableEntity:
		return "validation", false, "Correct the request described by the message; infercrane plan can validate deployment changes without mutation."
	case status == http.StatusConflict:
		return "conflict", false, "Inspect current status and active durable operations before retrying with the same idempotency key."
	case status == http.StatusTooManyRequests:
		return "rate_limit", true, "Wait for provider or tenant capacity and retry with the same idempotency key."
	case status == http.StatusBadGateway || status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout:
		return "dependency", true, "Inspect durable operation events and provider status, then retry with the same idempotency key."
	case status >= http.StatusInternalServerError:
		return "internal", true, "Inspect control-plane logs and durable events, then retry without changing the idempotency key."
	default:
		return "request", false, "Inspect the error message and current deployment state before retrying."
	}
}
func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
