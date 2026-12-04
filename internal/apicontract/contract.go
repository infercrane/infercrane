// Package apicontract owns the public control-plane API description used by
// documentation, generated clients, and route-drift qualification.
package apicontract

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

const Version = "2.4.0"

type Route struct {
	Method      string
	Path        string
	OperationID string
	Tag         string
	Summary     string
	Request     string
	Response    string
	Status      int
	Idempotent  bool
}

// Routes is the complete /api/v1 contract. Keep route behavior in the handler
// and this metadata in lockstep; TestServerRouteCoverage makes drift a release
// failure. Routes under /public and the verified billing webhook are explicitly
// unauthenticated in the generated document.
var Routes = []Route{
	{"GET", "/operations/{id}", "getOperation", "Operations", "Inspect a durable operation", "", "Operation", 200, false},
	{"GET", "/operations", "listOperations", "Operations", "List durable operations for the authenticated organization", "", "ObjectList", 200, false},
	{"GET", "/doctor", "getDoctor", "System", "Run control-plane diagnostics", "", "Object", 200, false},
	{"GET", "/whoami", "getCurrentPrincipal", "Identity", "Inspect the authenticated principal", "", "Object", 200, false},
	{"POST", "/cli/logins", "startCLILogin", "Identity", "Start a CLI sign-in that a person approves in the dashboard; unauthenticated", "CLILoginStart", "CLILoginStartResponse", 201, false},
	{"POST", "/cli/logins/token", "exchangeCLILogin", "Identity", "Poll a CLI sign-in with its device code and receive the key once it is approved; unauthenticated", "CLILoginExchangeRequest", "CLILoginExchangeResponse", 200, false},
	{"GET", "/cli/logins/{code}", "getCLILogin", "Identity", "Show the device and status of a CLI sign-in before approving it", "", "CLILoginEnvelope", 200, false},
	{"POST", "/cli/logins/{code}/approve", "approveCLILogin", "Identity", "Approve a CLI sign-in with the caller's own tenant, role, and scopes", "", "CLILoginEnvelope", 200, false},
	{"POST", "/cli/logins/{code}/deny", "denyCLILogin", "Identity", "Deny a CLI sign-in", "", "CLILoginEnvelope", 200, false},
	{"GET", "/cli/sessions", "listCLISessions", "Identity", "List active CLI keys; administrators see every member's keys", "", "CLISessionList", 200, false},
	{"DELETE", "/cli/sessions/current", "revokeCurrentCLISession", "Identity", "Revoke the CLI key making this request", "", "Empty", 204, false},
	{"DELETE", "/cli/sessions/{id}", "revokeCLISession", "Identity", "Revoke a CLI key", "", "Empty", 204, false},
	{"GET", "/console/session", "getConsoleSession", "Identity", "Resolve the authenticated console organization and entitlements", "", "Object", 200, false},
	{"PUT", "/console/access", "configureConsoleAccess", "Identity", "Map a hosted identity and grant or revoke private-console access", "ConsoleIdentityProvisioning", "Object", 200, false},
	{"GET", "/console/access", "listConsoleAccess", "Identity", "List private-console members for the authenticated organization", "", "ObjectList", 200, false},
	{"GET", "/integrations", "listIntegrations", "System", "Inspect registered integration capabilities", "", "Object", 200, false},
	{"GET", "/catalog/models", "listCatalogModels", "Model catalog", "Search reviewed model starting points", "", "ObjectList", 200, false},
	{"GET", "/catalog/models/{name}", "getCatalogModel", "Model catalog", "Inspect one reviewed model and its serving profiles", "", "Object", 200, false},
	{"GET", "/catalog/hugging-face/models", "listHuggingFaceCatalogModels", "Model catalog", "List reviewed model identities and publisher-optimized checkpoint candidates", "", "Object", 200, false},
	{"GET", "/catalog/hugging-face/search", "searchHuggingFaceModels", "Model catalog", "Search public Hugging Face text-generation, vision-language, and embedding models; results are not reviewed", "", "Object", 200, false},
	{"GET", "/catalog/hugging-face/check", "checkHuggingFaceModel", "Model catalog", "Check automatically whether an unreviewed Hugging Face model runs on the pinned runtimes and which GPUs it fits; not a performance claim", "", "ModelCheckEnvelope", 200, false},
	{"GET", "/catalog/hugging-face/adapter-check", "checkHuggingFaceAdapter", "Model catalog", "Pin a Hugging Face LoRA adapter to a commit and read its adapter_config.json: rank and declared base model; not a performance claim", "", "AdapterCheck", 200, false},
	{"GET", "/model-imports", "listModelImports", "Model catalog", "List weights and LoRA adapters imported from the workspace's own S3 or GCS buckets", "", "ModelImportList", 200, false},
	{"POST", "/model-imports", "createModelImport", "Model catalog", "Import weights or a LoRA adapter from the workspace's own S3 or GCS bucket by file manifest; InferCrane never reads the bucket, and workers check every file's sha256", "ModelImportRequest", "ModelImportEnvelope", 201, false},
	{"POST", "/planning/intents", "planIntent", "Planning", "Compile bounded user intent into an editable reviewed configuration", "IntentPlanRequest", "IntentPlanEnvelope", 200, false},
	{"GET", "/model-api-catalog", "listModelAPICatalog", "Model APIs", "Browse supplier-neutral managed Model API identities", "", "ObjectList", 200, false},
	{"GET", "/model-api-catalog/{id}", "getModelAPICatalogEntry", "Model APIs", "Inspect one managed Model API identity without supplier disclosure", "", "Object", 200, false},
	{"POST", "/model-api-catalog/{id}/activate", "activateModelAPICatalogEntry", "Model APIs", "Activate the current qualified Model API route for the authenticated workspace", "", "Object", 200, false},
	{"GET", "/model-api-usage", "getHostedModelAPIUsage", "Model APIs", "Read tenant-scoped hosted Model API settlement evidence", "", "HostedModelAPIUsage", 200, false},
	{"POST", "/admin/model-api/products", "publishModelAPIProduct", "Model API administration", "Publish an immutable shared Model API product contract", "Object", "Object", 201, false},
	{"POST", "/admin/model-api/rates", "publishModelAPIRetailRate", "Model API administration", "Publish an immutable customer-visible Model API rate", "Object", "Object", 201, false},
	{"POST", "/admin/model-api/offers", "publishModelAPISupplierOffer", "Model API administration", "Publish an immutable supplier offer using a credential reference", "Object", "Object", 201, false},
	{"POST", "/admin/model-api/qualifications", "publishModelAPIQualification", "Model API administration", "Publish measured qualification evidence for an exact supplier offer", "Object", "Object", 201, false},
	{"POST", "/admin/model-api/target-bindings", "publishModelAPITargetBinding", "Model API administration", "Bind a Model API product to an immutable operator execution target", "Object", "Object", 201, false},
	{"POST", "/admin/model-api/plans", "compileModelAPISupplyPlan", "Model API administration", "Compile and publish a deterministic qualified supply plan", "Object", "Object", 201, false},
	{"POST", "/admin/model-api/publications", "publishModelAPIRoute", "Model API administration", "Publish a qualified shared Model API route", "Object", "Object", 201, false},
	{"POST", "/admin/model-api/entitlements", "publishModelAPIEntitlement", "Model API administration", "Grant a customer workspace bounded access to a published Model API", "Object", "Object", 201, false},
	{"GET", "/admin/model-api/usage-reservations", "listModelAPIUsageHolds", "Model API administration", "List hosted requests that still hold customer balance, oldest first", "", "ModelAPIUsageHoldList", 200, false},
	{"POST", "/admin/model-api/usage-reservations/{id}/resolution", "resolveModelAPIUsageHold", "Model API administration", "Release or settle one open hosted hold with a reason, audited", "ModelAPIUsageHoldResolutionRequest", "ModelAPIUsageHoldEnvelope", 200, false},
	{"POST", "/admin/model-api/usage-reservations/{id}/evidence", "recordModelAPIUsageReconciliationEvidence", "Model API administration", "Record authoritative content-free evidence for one ambiguous supplier attempt", "ModelAPIUsageReconciliationEvidenceRequest", "ModelAPIUsageReconciliationEvidenceEnvelope", 202, false},
	{"POST", "/admin/marketplace/receipts", "recordMarketplaceReceipt", "Marketplace administration", "Persist one content-free marketplace request receipt", "Object", "Object", 201, false},
	{"POST", "/admin/marketplace/billing/requests", "lookupMarketplaceBillingRequests", "Marketplace administration", "Reconcile marketplace request costs by channel and request identifier", "Object", "Object", 200, false},
	{"GET", "/compute/providers", "listComputeProviders", "Compute", "List real execution readiness separately from adapter registration", "", "ComputeProviderList", 200, false},
	{"GET", "/compute/connections", "listComputeConnections", "Compute", "List verified tenant-owned compute connections without returning credentials", "", "ComputeConnectionList", 200, false},
	{"POST", "/compute/connections", "createComputeConnection", "Compute", "Verify and store a write-only tenant compute credential", "ComputeConnectionCreate", "ComputeConnectionEnvelope", 201, false},
	{"GET", "/compute/connections/aws-setup", "getAWSConnectionSetup", "Compute", "Get this workspace's AWS external ID and the CloudFormation quick-create link that creates the role InferCrane assumes", "", "AWSConnectionSetup", 200, false},
	{"POST", "/compute/connections/{id}/verify", "verifyComputeConnection", "Compute", "Check an AWS connection again: role, external ID, launch permission (EC2 dry run), GPU quota, and GPU offerings. Nothing is created in AWS", "", "ComputeConnectionVerification", 200, false},
	{"DELETE", "/compute/connections/{id}", "deleteComputeConnection", "Compute", "Delete an unused tenant compute connection", "", "Empty", 204, false},
	{"POST", "/managed-deployment-quotes", "quoteManagedDeployment", "Compute", "Quote a time-boxed prepaid InferCrane Cloud deployment", "ManagedDeploymentQuoteRequest", "ManagedDeploymentQuoteEnvelope", 200, false},
	{"GET", "/catalog/gpu-prices", "listGPUPrices", "Compute", "List timestamped GPU price observations without claiming stock", "", "ObjectList", 200, false},
	{"GET", "/catalog/accelerators", "listAccelerators", "Compute", "List reviewed accelerators outside the default CUDA platform, the runtime image pinned for each platform, and where each platform may run", "", "Object", 200, false},
	{"GET", "/public/catalog/gpu-prices", "listPublicGPUPrices", "Compute", "List public timestamped GPU price observations without claiming stock", "", "ObjectList", 200, false},
	{"GET", "/system/instances", "listControlPlaneInstances", "System", "List live control-plane instances and protocol compatibility", "", "ObjectList", 200, false},
	{"GET", "/environments", "listEnvironments", "Endpoints", "List endpoint environments", "", "ObjectList", 200, false},
	{"POST", "/environments", "createEnvironment", "Endpoints", "Create an endpoint environment", "EnvironmentCreate", "Object", 201, false},
	{"POST", "/environment-promotions", "stageEnvironmentPromotion", "Endpoints", "Stage one environment endpoint's immutable plan as another endpoint's candidate", "EnvironmentPromotionRequest", "Object", 201, true},
	{"GET", "/logical-models", "listLogicalModels", "Endpoints", "List logical model identities", "", "ObjectList", 200, false},
	{"POST", "/logical-models", "createLogicalModel", "Endpoints", "Create a logical model identity", "LogicalModelCreate", "Object", 201, false},
	{"GET", "/endpoints", "listEndpoints", "Endpoints", "List stable application endpoints", "", "ObjectList", 200, false},
	{"POST", "/endpoints", "createEndpoint", "Endpoints", "Create a stable application endpoint", "EndpointCreate", "Object", 201, false},
	{"POST", "/agents", "createAgent", "Agents", "Create an InferCrane agent key for one machine; the key is returned once and can call only the agent API", "AgentCreate", "AgentCreated", 201, false},
	{"GET", "/agents", "listAgents", "Agents", "List InferCrane agents with their last report and connection state", "", "AgentList", 200, false},
	{"GET", "/agents/{id}", "getAgent", "Agents", "Inspect one agent and the servers observed through it", "", "AgentDetail", 200, false},
	{"DELETE", "/agents/{id}", "revokeAgent", "Agents", "Revoke an agent; it stops at its next sync and its servers are marked unhealthy", "", "AgentEnvelope", 200, true},
	{"POST", "/agent/sync", "syncAgent", "Agents", "Agent key only: report hardware, servers, health, filtered engine metrics, and content-free request shapes", "AgentSyncRequest", "AgentSyncResponse", 200, false},
	{"POST", "/agent/servers", "registerAgentServer", "Agents", "Agent key only: observe one local server as an observe-only endpoint", "AgentServerRegistration", "AgentServerRegistrationResponse", 201, true},
	{"GET", "/agent/data-plane", "agentDataPlane", "Agents", "Agent key only: routes, API key digests, admission policies, and request quota for this agent's agent-managed endpoints", "", "AgentDataPlaneSnapshot", 200, false},
	{"POST", "/agent/quota-leases", "leaseAgentQuota", "Agents", "Agent key only: lease part of the current minute's workspace request quota", "AgentQuotaLeaseRequest", "AgentQuotaLease", 200, false},
	{"GET", "/agent/commands", "agentCommands", "Agents", "Agent key only: long-poll (at most 25 s) for candidate runs queued for this agent", "", "AgentCommands", 200, false},
	{"POST", "/agent/commands/{id}", "updateAgentCommand", "Agents", "Agent key only: report progress or the content-free result of one command", "AgentCommandUpdate", "AgentCommandUpdateResponse", 200, false},
	{"POST", "/agents/{id}/candidate-runs", "createCandidateRun", "Agents", "Queue a candidate run in the agent's own cluster: start the candidate, measure it against the current setup with AIPerf, run the answer check, and remove it", "CandidateRunCreate", "CandidateRunEnvelope", 201, false},
	{"GET", "/agents/{id}/candidate-runs", "listCandidateRuns", "Agents", "List an agent's candidate runs, newest first", "", "CandidateRunList", 200, false},
	{"GET", "/agents/{id}/candidate-runs/{run}", "getCandidateRun", "Agents", "Inspect one candidate run: state, phase, and content-free result", "", "CandidateRunEnvelope", 200, false},
	{"DELETE", "/agents/{id}/candidate-runs/{run}", "cancelCandidateRun", "Agents", "Cancel a queued or running candidate run; the agent removes the candidate", "", "CandidateRunEnvelope", 200, true},
	{"PUT", "/endpoints/{name}/residency", "setEndpointResidency", "Endpoints", "Set where an endpoint's request content may go: any, or customer-cloud (only servers an InferCrane agent owns; the hosted gateway refuses it)", "EndpointResidency", "Object", 200, true},
	{"POST", "/adoptions/endpoints", "adoptEndpoint", "Adoption", "Adopt an existing inference endpoint without transferring lifecycle ownership", "EndpointAdoption", "Object", 201, false},
	{"PUT", "/adoptions/endpoints/{name}/ownership", "promoteAdoptionOwnership", "Adoption", "Change who serves an adopted endpoint: traffic-managed (the control plane), agent-managed (its InferCrane agent, inside your cloud), or back to observe-only from agent-managed", "AdoptionOwnership", "Object", 200, false},
	{"GET", "/requests/{id}", "inspectRequest", "Diagnostics", "Inspect persisted request metadata without content", "", "Object", 200, false},
	{"GET", "/endpoints/{name}", "getEndpoint", "Endpoints", "Inspect an endpoint and its serving plans", "", "Object", 200, false},
	{"GET", "/endpoints/{name}/monitoring", "getEndpointMonitoring", "Monitoring", "Read bounded normalized inference and lifecycle evidence", "", "EndpointMonitoring", 200, false},
	{"GET", "/metrics", "getWorkspaceResultMetrics", "Monitoring", "Read the workspace's Release Guard, rollback, routing, and optimization run results as Prometheus series, or as JSON when Accept is application/json", "", "Object", 200, false},
	{"GET", "/endpoints/{name}/gpu-profile", "getEndpointGPUProfile", "Monitoring", "Read the newest content-free GPU profile capture of the active revision behind an endpoint", "", "GPUProfile", 200, false},
	{"GET", "/endpoints/{name}/gpu-profiles", "listEndpointGPUProfiles", "Monitoring", "List every retained GPU profile capture behind an endpoint, including revisions that no longer serve", "", "GPUProfileSummaryList", 200, false},
	{"GET", "/endpoints/{name}/gpu-profiles/compare", "compareEndpointGPUProfiles", "Monitoring", "Compare two analyzed GPU profile captures behind an endpoint, for example before and after a rollout", "", "GPUProfileComparison", 200, false},
	{"GET", "/endpoints/{name}/gpu-profiles/{id}", "getEndpointGPUProfileByID", "Monitoring", "Read one retained GPU profile capture behind an endpoint", "", "GPUProfile", 200, false},
	{"GET", "/endpoints/{name}/optimization-readiness", "getEndpointOptimizationReadiness", "Inference optimization", "Turn content-free monitoring into a conservative next profiling action", "", "Object", 200, false},
	{"POST", "/endpoints/{name}/doctor", "diagnoseEndpoint", "Diagnostics", "Persist deterministic endpoint findings", "Object", "ObjectList", 200, false},
	{"GET", "/endpoints/{name}/alerts", "listAlertPolicies", "Alerts", "List signed webhook alert policies", "", "ObjectList", 200, false},
	{"POST", "/endpoints/{name}/alerts", "createAlertPolicy", "Alerts", "Create a signed webhook alert policy", "AlertPolicyCreate", "Object", 201, false},
	{"POST", "/endpoints/{name}/alerts/evaluate", "evaluateAlerts", "Alerts", "Evaluate deterministic findings and deliver eligible alerts", "Object", "Object", 200, false},
	{"GET", "/endpoints/{name}/admission", "getAdmissionPolicy", "Admission", "Inspect bounded endpoint admission policy", "", "Object", 200, false},
	{"PUT", "/endpoints/{name}/admission", "setAdmissionPolicy", "Admission", "Set bounded endpoint admission policy", "AdmissionPolicy", "Object", 200, false},
	{"POST", "/endpoints/{name}/async", "submitAsyncInference", "Async inference", "Submit one encrypted durable inference job", "AsyncInferenceSubmit", "Object", 202, true},
	{"GET", "/async/jobs/{id}", "getAsyncInferenceJob", "Async inference", "Inspect an async job and its result when complete", "", "Object", 200, false},
	{"DELETE", "/async/jobs/{id}", "cancelAsyncInferenceJob", "Async inference", "Cancel queued or executing async inference", "", "Empty", 204, false},
	{"DELETE", "/endpoints/{name}", "deleteEndpoint", "Endpoints", "Delete an endpoint without deleting its bound deployment", "", "Object", 200, false},
	{"POST", "/endpoints/{name}/bindings", "createEndpointBinding", "Endpoints", "Attach a backend binding to an endpoint", "EndpointBindingCreate", "Object", 201, false},
	{"POST", "/endpoints/{name}/plans", "createServingPlan", "Endpoints", "Create and stage an immutable serving plan", "ServingPlanCreate", "Object", 201, false},
	{"PUT", "/endpoints/{name}/plans/{plan}/active", "activateServingPlan", "Endpoints", "Promote a serving plan for future requests", "Object", "Object", 200, false},
	{"PUT", "/endpoints/{name}/plans/{plan}/candidate", "stageServingPlan", "Endpoints", "Stage a candidate serving plan", "Object", "Object", 200, false},
	{"GET", "/endpoints/{name}/release-guard/policy", "getEndpointReleaseGuardPolicy", "Endpoints", "Inspect endpoint Release Guard policy", "", "Object", 200, false},
	{"PUT", "/endpoints/{name}/release-guard/policy", "setEndpointReleaseGuardPolicy", "Endpoints", "Set endpoint Release Guard policy", "EndpointReleaseGuardPolicy", "Object", 200, false},
	{"POST", "/endpoints/{name}/release-guard/evaluate", "evaluateEndpointReleaseGuard", "Endpoints", "Evaluate active and candidate serving plans", "EndpointGuardEvaluationRequest", "Object", 201, false},
	{"GET", "/endpoints/{name}/release-guard/evaluations", "listEndpointReleaseGuardEvaluations", "Endpoints", "List endpoint Release Guard decisions", "", "ObjectList", 200, false},
	{"POST", "/endpoints/{name}/replays", "captureEndpointReplay", "Replay", "Capture a privacy-preserving workload shape from an endpoint's requests, or from one of its bindings such as a closed API", "EndpointReplayCaptureRequest", "Object", 201, false},
	{"GET", "/endpoints/{name}/replays", "listEndpointReplays", "Replay", "List workload-shape traces captured from one endpoint", "", "ObjectList", 200, false},
	{"POST", "/endpoints/{name}/traffic-observations", "importEndpointTrafficObservations", "Monitoring", "Import bounded content-free request shapes for an endpoint or one of its bindings, such as a closed API's own logs", "TrafficObservationImport", "Object", 201, false},
	{"PUT", "/endpoints/{name}/bindings/{binding}/rate-card", "setBindingRateCard", "Migration Proof", "Record what a closed API behind an external binding charges per token: its list price or your contract, valid until a date", "BindingRateCard", "Object", 201, false},
	{"GET", "/endpoints/{name}/bindings/{binding}/rate-card", "getBindingRateCard", "Migration Proof", "Inspect a closed API's rate card; null means its cost is unknown", "", "Object", 200, false},
	{"POST", "/endpoints/{name}/bindings/{binding}/quality-evidence", "attachBindingQualityEvidence", "Migration Proof", "Attach your evaluator's signed result for the closed API behind an external binding (revision_id binding:<id>)", "SignedEvidenceEnvelope", "Object", 201, false},
	{"GET", "/endpoints/{name}/bindings/{binding}/quality-evidence", "listBindingQualityEvidence", "Migration Proof", "List signed quality evidence for a migration baseline's binding, a closed API's or a deployment's, without prompt or output content", "", "ObjectList", 200, false},
	{"POST", "/endpoints/{name}/migration", "stageEndpointMigration", "Migration Proof", "Take one step of the staged switch from a baseline to an owned deployment: canary, primary, rollback, finish, or abandon", "EndpointMigrationStep", "Object", 200, false},
	{"GET", "/operations/{id}/events", "listOperationEvents", "Operations", "List durable operation events", "", "ObjectList", 200, false},
	{"POST", "/operations/{id}/cancel", "cancelOperation", "Operations", "Request cooperative operation cancellation", "", "Object", 202, false},
	{"POST", "/deployments/apply", "applyDeployment", "Deployments", "Apply a DeploymentSpec", "DeploymentSpec", "OperationEnvelope", 202, true},
	{"POST", "/deployments", "createDeployment", "Deployments", "Create a provider-managed deployment", "DeploymentCreate", "DeploymentOperationEnvelope", 202, true},
	{"DELETE", "/deployments/{name}", "deleteDeployment", "Deployments", "Delete a logical deployment", "", "DeploymentDeleteEnvelope", 202, true},
	{"GET", "/deployments", "listDeployments", "Deployments", "List logical deployments", "", "DeploymentList", 200, false},
	{"GET", "/deployments/{name}", "getDeployment", "Deployments", "Inspect deployment lifecycle state", "", "DeploymentView", 200, false},
	{"POST", "/deployments/{name}/measurements", "recordOperationalMeasurements", "Monitoring", "Attach bounded content-free operational measurements to the active revision", "OperationalMeasurementIngest", "ObjectList", 201, false},
	{"POST", "/deployments/{name}/gpu-profiles", "recordGPUProfile", "Monitoring", "Attach one bounded content-free GPU profile capture to the active revision", "GPUProfileRecording", "GPUProfileReceipt", 201, false},
	{"POST", "/deployments/{name}/traffic-observations", "importTrafficObservations", "Monitoring", "Import bounded content-free production request shapes for monitoring and replay", "TrafficObservationImport", "Object", 201, false},
	{"POST", "/deployments/{name}/cost-evidence", "recordCostEvidence", "FinOps", "Attach bounded currency-explicit cost evidence to the active revision", "CostEvidenceIngest", "ObjectList", 201, false},
	{"GET", "/deployments/{name}/events", "listDeploymentEvents", "Deployments", "List deployment events", "", "ObjectList", 200, false},
	{"POST", "/deployments/{name}/quality-evidence", "attachQualityEvidence", "Release evidence", "Attach signed aggregate semantic quality evidence to an immutable revision", "SignedEvidenceEnvelope", "Object", 201, true},
	{"POST", "/quality/eval-sets", "uploadQualityEvalSet", "Release evidence", "Upload a customer eval set for the built-in answer check; it is addressed by the SHA-256 digest of the exact bytes", "QualityEvalSetUpload", "QualityEvalSetEnvelope", 201, false},
	{"GET", "/quality/eval-sets/{digest}", "getQualityEvalSet", "Release evidence", "Inspect an uploaded eval set without its prompts", "", "QualityEvalSetEnvelope", 200, false},
	{"POST", "/datasets", "registerDataset", "Data", "Register an evaluation or training set by its manifest: names, counts, digests, licence, and dates, never text; the set stays where you keep it. The same set rebuilt with new dates returns its first registration", "DatasetManifest", "DatasetEnvelope", 201, false},
	{"GET", "/datasets", "listDatasets", "Data", "List registered evaluation and training sets, newest first", "", "DatasetList", 200, false},
	{"GET", "/datasets/{digest}", "getDataset", "Data", "Inspect a registered set's manifest", "", "DatasetEnvelope", 200, false},
	{"DELETE", "/datasets/{digest}", "deleteDataset", "Data", "Delete a set's registration; its files are deleted where they live, and with with_upload=true the copy uploaded to InferCrane goes too", "", "Empty", 204, false},
	{"DELETE", "/quality/eval-sets/{digest}", "deleteQualityEvalSet", "Release evidence", "Delete an uploaded eval set; campaigns that name it wait until it is uploaded again", "", "Empty", 204, false},
	{"GET", "/deployments/{name}/quality-evidence", "listQualityEvidence", "Release evidence", "List revision-bound semantic quality evidence and per-eval PASS, WATCH, or BLOCK verdicts without prompt or output content", "", "QualityEvidenceList", 200, false},
	{"POST", "/deployments/{name}/benchmarks", "runBenchmark", "Benchmarks", "Run and persist an AIPerf benchmark", "BenchmarkRequest", "Object", 201, false},
	{"GET", "/deployments/{name}/benchmarks", "listBenchmarks", "Benchmarks", "List benchmark history", "", "ObjectList", 200, false},
	{"POST", "/deployments/{name}/recipes", "captureRecipe", "Recipes", "Capture an immutable evidence-backed recipe", "RecipeCaptureRequest", "Object", 201, false},
	{"GET", "/recipes", "listRecipes", "Recipes", "Search immutable model recipes", "", "ObjectList", 200, false},
	{"GET", "/recipes/{name}/{version}", "getRecipe", "Recipes", "Get one immutable model recipe", "", "Object", 200, false},
	{"POST", "/lab/evaluations", "evaluateLab", "Inference Lab", "Compare persisted serving evidence", "LabEvaluationRequest", "Object", 201, false},
	{"POST", "/deployments/{name}/replays", "captureReplay", "Replay", "Capture a privacy-preserving production workload shape", "ReplayCaptureRequest", "Object", 201, false},
	{"GET", "/deployments/{name}/replays", "listReplays", "Replay", "List privacy-preserving workload-shape traces for one deployment", "", "ObjectList", 200, false},
	{"GET", "/replays/{id}", "getReplay", "Replay", "Inspect a persisted workload-shape trace", "", "Object", 200, false},
	{"GET", "/capacity/intelligence", "capacityIntelligence", "Capacity intelligence", "Summarize tenant-scoped observed capacity evidence", "", "Object", 200, false},
	{"POST", "/capacity/probes", "probeLaunchCapacity", "Capacity intelligence", "Compare a current catalog quote with read-only provider launch evidence", "LaunchProbeRequest", "LaunchProbeEnvelope", 200, false},
	{"POST", "/artifacts/{id}/cache-observations", "recordArtifactCacheObservation", "Model artifacts", "Record bounded provider-native artifact cache evidence", "ArtifactCacheObservationRequest", "Object", 201, false},
	{"POST", "/artifacts/{id}/prefetches", "requestArtifactPrefetch", "Model artifacts", "Request provider-adapter artifact prefetch", "ArtifactPrefetchRequest", "Object", 201, true},
	{"GET", "/artifacts/{id}/cache", "inspectArtifactCache", "Model artifacts", "Inspect fresh and expired cache observations separately from prefetch intent", "", "Object", 200, false},
	{"GET", "/workload-profiles", "listWorkloadProfiles", "Inference optimization", "List content-free public workload priors for day-zero screening", "", "ObjectList", 200, false},
	{"GET", "/workload-profiles/{name}", "getWorkloadProfile", "Inference optimization", "Inspect one immutable public workload prior and its optimizer binding", "", "Object", 200, false},
	{"POST", "/optimization/proposals", "proposeOptimization", "Inference optimization", "Generate bounded reviewed configuration candidates without provider mutation or performance claims", "OptimizationProposalRequest", "Object", 200, false},
	{"POST", "/optimization/kernel-opportunities", "planKernelOpportunities", "Inference optimization", "Search reviewed existing kernel sources before bounded custom-kernel experiments", "KernelOpportunityRequest", "Object", 200, false},
	{"GET", "/optimization/accelerator-lab/capabilities", "getAcceleratorLabCapabilities", "Inference optimization", "Inspect exact accelerator, runtime, topology, profiler, and modality adapter contracts", "", "Object", 200, false},
	{"POST", "/optimization/accelerator-lab/runs", "runAcceleratorLab", "Inference optimization", "Queue a budget-bounded profile, isolated build, and exact-target qualification operation", "Object", "OperationEnvelope", 202, true},
	{"GET", "/optimization/accelerator-lab/runs", "listAcceleratorLabRuns", "Inference optimization", "List the organization's Accelerator Lab runs, newest first, with their target, policy, and recorded evidence", "", "AcceleratorLabRunList", 200, false},
	{"GET", "/optimization/campaigns", "listOptimizationCampaigns", "Inference optimization", "List durable evidence-gated optimization campaigns", "", "ObjectList", 200, false},
	{"POST", "/optimization/campaigns", "createOptimizationCampaign", "Inference optimization", "Persist a bounded immutable proposal without mutating provider infrastructure", "OptimizationCampaignCreate", "Object", 201, true},
	{"GET", "/optimization/campaigns/{id}", "getOptimizationCampaign", "Inference optimization", "Inspect predicted and measured campaign evidence", "", "OptimizationCampaignEnvelope", 200, false},
	{"GET", "/optimization/campaigns/{id}/migration-verdicts", "listMigrationVerdicts", "Migration Proof", "List the signed verdicts comparing a migration campaign's setups with the closed API", "", "ObjectList", 200, false},
	{"GET", "/optimization/proof-report", "getProofReport", "Inference optimization", "Read finished runs as a signed before-and-after Proof Report: output per GPU, latency against your limits, cost per million tokens where the price is known, answer quality, and the verified saving", "", "ProofReportEnvelope", 200, false},
	{"GET", "/changes", "getChangeReport", "Changes", "Read every change InferCrane tried on the organization's models in a time window: kept, passed its Proof but not rolled out, refused, or not known, each with its recorded reason and the records that hold its evidence", "", "ChangeReport", 200, false},
	{"GET", "/optimization/band-study", "getOptimizationBandStudy", "Inference optimization", "Read finished campaigns, one per load, as a verdict per load band with the band table a per-server switch serves from", "", "OptimizationBandStudy", 200, false},
	{"GET", "/optimization/results", "listResultRecords", "Inference optimization", "List the organization's measured results, newest first; another organization's results are never returned", "", "ResultRecordList", 200, false},
	{"POST", "/optimization/results", "importResultRecords", "Inference optimization", "Add measured results to the organization's own, private unless sharing is numbers", "ResultRecordImport", "ResultRecordImportReceipt", 200, false},
	{"POST", "/optimization/results/rank", "rankResultSetups", "Inference optimization", "Rank setups to measure by the measured results of similar traffic, loads, GPUs and models, by the lower bound of their gain over the current setup", "ResultRankQuery", "ResultRanking", 200, false},
	{"GET", "/optimization/results/{id}", "getResultRecord", "Inference optimization", "Read one of the organization's measured results", "", "ResultRecord", 200, false},
	{"GET", "/optimization/campaigns/{id}/report", "getOptimizationCampaignReport", "Inference optimization", "Compare the baseline and the winning setup of one campaign on cost, speed, and answer quality", "", "OptimizationCampaignReportEnvelope", 200, false},
	{"POST", "/optimization/campaigns/{id}/approve", "approveOptimizationCampaign", "Inference optimization", "Validate bounded cost authority and queue durable optimization execution", "OptimizationCampaignApproval", "Object", 202, false},
	{"POST", "/optimization/campaigns/{id}/activate", "activateOptimizationCampaign", "Inference optimization", "Queue explicit activation or guarded promotion for a qualified candidate", "OptimizationCampaignActivation", "Object", 202, false},
	{"POST", "/optimization/campaigns/{id}/cancel", "cancelOptimizationCampaign", "Inference optimization", "Cancel future campaign work and require cleanup", "Object", "Object", 202, false},
	{"POST", "/optimization/campaigns/{id}/candidates/{candidate_id}/chat/completions", "createOptimizationCandidateChatCompletion", "Inference optimization", "Send one chat completion to the exact revision of a decided candidate; refused while the run is still measuring it, never recorded as a request trace", "ChatCompletionRequest", "Object", 200, false},
	{"POST", "/playground/chat/completions", "createPlaygroundChatCompletion", "Inference", "Send one chat completion to an endpoint as the authenticated control-plane principal, on the same routing, admission, quota, billing and recording path as /v1/chat/completions", "ChatCompletionRequest", "Object", 200, false},
	{"GET", "/notifications/subscriptions", "listNotificationSubscriptions", "Notifications", "List workspace destinations for optimization run events without returning URLs or secrets", "", "NotificationSubscriptionList", 200, false},
	{"POST", "/notifications/subscriptions", "createNotificationSubscription", "Notifications", "Add a webhook or Slack destination; a webhook's signing secret is returned once", "NotificationSubscriptionCreate", "NotificationSubscriptionCreated", 201, false},
	{"PATCH", "/notifications/subscriptions/{id}", "updateNotificationSubscription", "Notifications", "Change a destination's name, URL, events, or enabled state", "NotificationSubscriptionUpdate", "NotificationSubscriptionEnvelope", 200, false},
	{"DELETE", "/notifications/subscriptions/{id}", "deleteNotificationSubscription", "Notifications", "Delete a destination and its pending deliveries", "", "Empty", 204, false},
	{"POST", "/notifications/subscriptions/{id}/test", "testNotificationSubscription", "Notifications", "Send one signed test event now and return its delivery result", "", "NotificationDeliveryEnvelope", 200, false},
	{"GET", "/deployments/{name}/continual-optimization/policy", "getContinualOptimizationPolicy", "Inference optimization", "Inspect the bounded continual optimization policy", "", "Object", 200, false},
	{"PUT", "/deployments/{name}/continual-optimization/policy", "setContinualOptimizationPolicy", "Inference optimization", "Set workload, evidence, experiment budget, reliability, and promotion boundaries", "Object", "Object", 200, false},
	{"POST", "/deployments/{name}/continual-optimization/evaluate", "evaluateContinualOptimization", "Inference optimization", "Check now: read the deployment's own traffic, prices, and engine and model releases, record a decision, and propose a run that waits for approval", "Object", "Object", 201, false},
	{"GET", "/deployments/{name}/continual-optimization/decisions", "listContinualOptimizationDecisions", "Inference optimization", "List immutable continual optimization decisions", "", "ObjectList", 200, false},
	{"GET", "/deployments/{name}/continual-optimization/suggestions", "listContinualOptimizationSuggestions", "Inference optimization", "List runs Stay optimized proposed with their reason, expected change, and estimated cost, plus the check schedule and custom-kernel engine pins", "", "ObjectList", 200, false},
	{"GET", "/optimized-artifacts", "listOptimizedArtifacts", "Inference optimization", "List immutable optimized artifact provenance", "", "ObjectList", 200, false},
	{"POST", "/optimized-artifacts", "createOptimizedArtifact", "Inference optimization", "Plan a digest-pinned external artifact build", "OptimizedArtifactPlan", "Object", 201, true},
	{"GET", "/optimized-artifacts/{id}", "getOptimizedArtifact", "Inference optimization", "Inspect optimized artifact provenance and evidence state", "", "Object", 200, false},
	{"POST", "/optimized-artifacts/{id}/build", "beginOptimizedArtifactBuild", "Inference optimization", "Record that the external digest-pinned builder started", "Object", "Object", 200, false},
	{"POST", "/optimized-artifacts/{id}/attest", "attestOptimizedArtifactBuild", "Inference optimization", "Attach immutable output identity or a stable external builder failure", "OptimizedArtifactAttestation", "Object", 200, false},
	{"POST", "/optimized-artifacts/{id}/qualify", "qualifyOptimizedArtifact", "Inference optimization", "Bind passing signed quality evidence from the exact candidate revision", "OptimizedArtifactQualification", "Object", 200, false},
	{"GET", "/sandboxes/capabilities", "getSandboxCapabilities", "Sandboxes", "Inspect the configured private-tenant sandbox provider and its exact implemented capabilities", "", "Object", 200, false},
	{"GET", "/sandboxes", "listSandboxes", "Sandboxes", "List tenant-owned sandboxes without provider identities or customer content", "", "ObjectList", 200, false},
	{"POST", "/sandboxes", "createSandbox", "Sandboxes", "Create a durable sandbox from an approved immutable environment", "Object", "Object", 202, true},
	{"GET", "/sandboxes/usage", "getSandboxUsage", "Sandboxes", "Read content-free sandbox usage and prepaid metering state", "", "Object", 200, false},
	{"GET", "/sandboxes/{id}", "getSandbox", "Sandboxes", "Inspect one tenant-owned sandbox", "", "Object", 200, false},
	{"POST", "/sandboxes/{id}/commands", "runSandboxCommand", "Sandboxes", "Run one bounded command and stream base64 NDJSON output through InferCrane", "Object", "Object", 200, false},
	{"PUT", "/sandboxes/{id}/files", "writeSandboxFile", "Sandboxes", "Stream a bounded file into the durable workspace", "Object", "Object", 200, true},
	{"GET", "/sandboxes/{id}/files", "readSandboxFile", "Sandboxes", "Stream a file from the durable workspace", "", "Object", 200, false},
	{"POST", "/sandboxes/{id}/ports/{port}/leases", "createSandboxPortLease", "Sandboxes", "Create a short-lived InferCrane-brokered HTTP preview", "Object", "Object", 201, false},
	{"GET", "/sandboxes/{id}/events", "getSandboxEvents", "Sandboxes", "List content-free sandbox activity", "", "ObjectList", 200, false},
	{"GET", "/sandboxes/{id}/receipt", "getSandboxReceipt", "Sandboxes", "Read redacted execution receipt evidence without provider identity", "", "Object", 200, false},
	{"GET", "/sandbox-previews/{sandbox}/{token}/{path...}", "getSandboxPreview", "Sandboxes", "Proxy a tenant-scoped short-lived sandbox preview", "", "Object", 200, false},
	{"HEAD", "/sandbox-previews/{sandbox}/{token}/{path...}", "headSandboxPreview", "Sandboxes", "Inspect a tenant-scoped short-lived sandbox preview", "", "Empty", 200, false},
	{"POST", "/sandboxes/{id}/pause", "pauseSandbox", "Sandboxes", "Put a sandbox to sleep while retaining its workspace", "", "Object", 202, true},
	{"POST", "/sandboxes/{id}/resume", "resumeSandbox", "Sandboxes", "Wake a sandbox with its durable workspace attached", "", "Object", 202, true},
	{"DELETE", "/sandboxes/{id}", "deleteSandbox", "Sandboxes", "Delete a sandbox and durably clean up its workspace", "", "Object", 202, true},
	{"POST", "/sandboxes/references", "createSandboxReference", "Sandboxes", "Register an externally owned sandbox and issue an expiring endpoint-scoped credential", "SandboxReferenceCreate", "Object", 201, false},
	{"GET", "/sandboxes/references", "listSandboxReferences", "Sandboxes", "List external sandbox references without command, file, prompt, or output content", "", "ObjectList", 200, false},
	{"POST", "/sandboxes/references/{id}/credential/rotate", "rotateSandboxCredential", "Sandboxes", "Rotate the expiring endpoint-scoped credential for an active sandbox reference", "", "Object", 200, false},
	{"DELETE", "/sandboxes/references/{id}", "revokeSandboxReference", "Sandboxes", "Revoke InferCrane access without mutating the external sandbox", "", "Object", 200, false},
	{"POST", "/deployments/{name}/training-artifacts", "attachTrainingArtifact", "Training lineage", "Verify and attach a signed immutable checkpoint handoff", "SignedEvidenceEnvelope", "Object", 201, true},
	{"GET", "/deployments/{name}/training-artifacts", "listTrainingArtifacts", "Training lineage", "List content-free external training provenance for deployment revisions", "", "ObjectList", 200, false},
	{"POST", "/deployments/{name}/finops/reports", "createFinOpsReport", "FinOps", "Persist a sourced cost report without invented savings", "FinOpsReportRequest", "Object", 201, false},
	{"GET", "/deployments/{name}/finops/reports", "listFinOpsReports", "FinOps", "List persisted FinOps evidence", "", "ObjectList", 200, false},
	{"POST", "/deployments/{name}/autopilot/plans", "createAutopilotPlan", "Autopilot", "Create an advisory plan from a persisted recommendation", "AutopilotPlanRequest", "Object", 201, true},
	{"GET", "/autopilot/plans/{id}", "getAutopilotPlan", "Autopilot", "Inspect an immutable advisory plan", "", "Object", 200, false},
	{"POST", "/autopilot/plans/{id}/approve", "approveAutopilotPlan", "Autopilot", "Record human approval without mutating serving state", "Object", "Object", 200, true},
	{"POST", "/context-passports", "createContextPassport", "Context Passport", "Create bounded durable logical session identity", "ContextPassportRequest", "Object", 201, false},
	{"GET", "/context-passports/{id}", "getContextPassport", "Context Passport", "Inspect logical session identity and best-effort affinity", "", "Object", 200, false},
	{"POST", "/deployments/{name}/burst-guard/evaluate", "evaluateBurstGuard", "Burst Guard", "Persist a fresh budget-bounded overflow decision", "BurstGuardEvaluationRequest", "Object", 201, false},
	{"POST", "/deployments/{name}/passports", "createInferencePassport", "Release evidence", "Issue a signed Inference Passport", "Object", "Object", 201, false},
	{"GET", "/deployments/{name}/passports", "listInferencePassports", "Release evidence", "List signed Inference Passports", "", "ObjectList", 200, false},
	{"GET", "/deployments/{name}/slo-policy", "getSLOPolicy", "Inference decisions", "Inspect deterministic SLO policy", "", "SLOPolicyEnvelope", 200, false},
	{"PUT", "/deployments/{name}/slo-policy", "setSLOPolicy", "Inference decisions", "Set deterministic SLO policy", "SLOPolicy", "SLOPolicyEnvelope", 200, false},
	{"DELETE", "/deployments/{name}/slo-policy", "deleteSLOPolicy", "Inference decisions", "Delete deterministic SLO policy", "", "Empty", 204, false},
	{"POST", "/deployments/{name}/recommendations", "createRecommendation", "Inference decisions", "Evaluate and persist a recommendation", "RecommendationRequest", "RecommendationEnvelope", 201, false},
	{"GET", "/deployments/{name}/recommendations", "listRecommendations", "Inference decisions", "List persisted recommendation history", "", "ObjectList", 200, false},
	{"GET", "/deployments/{name}/revisions", "listRevisions", "Revisions", "List immutable deployment revisions", "", "ObjectList", 200, false},
	{"POST", "/deployments/{name}/rollouts", "createRollout", "Revisions", "Create a candidate revision", "Object", "OperationEnvelope", 202, true},
	{"POST", "/deployments/{name}/rollouts/guard/evaluate", "evaluateReleaseGuard", "Release Guard", "Evaluate active and candidate revisions", "Object", "OperationEnvelope", 202, true},
	{"GET", "/deployments/{name}/release-guard/policy", "getReleaseGuardPolicy", "Release Guard", "Inspect the persisted guard policy", "", "Object", 200, false},
	{"PUT", "/deployments/{name}/release-guard/policy", "setReleaseGuardPolicy", "Release Guard", "Set the persisted guard policy", "ReleaseGuardPolicy", "Object", 200, false},
	{"POST", "/deployments/{name}/rollouts/{revision}/promote", "promoteRollout", "Revisions", "Promote a validated candidate", "", "OperationEnvelope", 202, true},
	{"POST", "/deployments/{name}/rollouts/{revision}/provision", "provisionRollout", "Revisions", "Provision candidate capacity", "", "OperationEnvelope", 202, true},
	{"POST", "/deployments/{name}/rollouts/{revision}/reject", "rejectRollout", "Revisions", "Reject a candidate revision", "Object", "OperationEnvelope", 202, true},
	{"POST", "/deployments/{name}/rollback", "rollbackDeployment", "Revisions", "Roll back to a prior revision", "Object", "OperationEnvelope", 202, true},
	{"GET", "/deployments/{name}/scaling-decisions", "listScalingDecisions", "Scaling", "List persisted scaling decisions", "", "ObjectList", 200, false},
	{"PUT", "/deployments/{name}/route", "setDeploymentRoute", "Routing", "Set the active route target", "Object", "Object", 200, false},
	{"GET", "/targets", "listTargets", "Targets", "List inference targets", "", "ObjectList", 200, false},
	{"POST", "/targets", "createTarget", "Targets", "Register an inference target", "TargetCreate", "Object", 201, false},
	{"GET", "/provider-connections", "listProviderConnections", "Providers", "List reusable external provider connections", "", "ObjectList", 200, false},
	{"POST", "/provider-connections", "createProviderConnection", "Providers", "Create a secret-reference-only external provider connection", "ProviderConnectionCreate", "Object", 201, false},
	{"DELETE", "/provider-connections/{name}", "deleteProviderConnection", "Providers", "Delete provider configuration without mutating immutable endpoint bindings", "", "Object", 200, false},
	{"GET", "/billing/wallet", "getManagedWallet", "Billing", "Inspect prepaid managed Model API funds and active reservations", "", "ManagedWalletEnvelope", 200, false},
	{"GET", "/billing/ledger", "listManagedWalletLedger", "Billing", "List append-only managed Model API settlements and credits", "", "ManagedWalletLedgerList", 200, false},
	{"POST", "/billing/checkout-sessions", "createManagedCheckoutSession", "Billing", "Idempotently create a durable fixed-price hosted checkout without changing the prepaid balance", "ManagedCheckoutRequest", "ManagedCheckoutEnvelope", 201, true},
	{"POST", "/billing/webhooks/stripe", "processStripeBillingWebhook", "Billing", "Verify and atomically apply an idempotent Stripe prepaid payment event", "Object", "ManagedPaymentWebhookResponse", 200, false},
	{"GET", "/admin/workspaces/suspensions", "listWorkspaceSuspensions", "Workspace administration", "List suspended workspaces using bootstrap authority", "", "WorkspaceSuspensionList", 200, false},
	{"POST", "/admin/workspaces/{id}/suspension", "suspendWorkspace", "Workspace administration", "Suspend a workspace's API keys, sessions, and model calls, audited", "WorkspaceSuspensionRequest", "WorkspaceSuspensionEnvelope", 201, false},
	{"DELETE", "/admin/workspaces/{id}/suspension", "liftWorkspaceSuspension", "Workspace administration", "Lift a workspace suspension, audited", "WorkspaceSuspensionRequest", "WorkspaceSuspensionLift", 200, false},
	{"POST", "/admin/billing/credits", "creditManagedWallet", "Billing administration", "Post an externally collected prepaid payment using bootstrap authority", "ManagedWalletCredit", "ManagedWalletEnvelope", 201, true},
	{"GET", "/admin/billing/reservations", "listManagedUsageReservations", "Billing administration", "List tenant reservations requiring operator reconciliation", "", "ManagedUsageReservationList", 200, false},
	{"POST", "/admin/billing/reservations/{id}/settlement", "settleManagedUsage", "Billing administration", "Settle a reservation from externally verified token usage", "ManagedUsageSettlement", "ManagedUsageReservationEnvelope", 200, true},
	{"POST", "/admin/billing/reservations/{id}/release", "releaseManagedUsage", "Billing administration", "Release a reservation after external non-billing is verified", "ManagedUsageRelease", "Object", 200, true},
	{"GET", "/orphans", "listOrphans", "Infrastructure", "List orphaned provider resources", "", "ObjectList", 200, false},
	{"GET", "/audit-events", "listAuditEvents", "Audit", "List tenant audit events, newest first", "", "AuditEventList", 200, false},
	{"PUT", "/tenant/quota", "setTenantQuota", "Identity", "Set tenant safety quotas", "Object", "Empty", 204, false},
	{"POST", "/tenants", "createTenant", "Identity", "Create a tenant", "Object", "Object", 201, false},
	{"POST", "/principals", "createPrincipal", "Identity", "Create a scoped service account", "Object", "Object", 201, false},
	{"GET", "/principals", "listPrincipals", "Identity", "List service accounts for the authenticated organization", "", "ObjectList", 200, false},
	{"POST", "/principals/{id}/rotate", "rotatePrincipal", "Identity", "Rotate a service-account credential", "", "Object", 200, false},
	{"DELETE", "/principals/{id}", "revokePrincipal", "Identity", "Revoke a service account", "", "Empty", 204, false},
	{"GET", "/secrets", "listSecretReferences", "Secrets", "List secret references", "", "ObjectList", 200, false},
	{"POST", "/secrets", "createSecretReference", "Secrets", "Seal a workspace secret, or name one in the workspace's own cluster or AWS account; values are never returned", "SecretReferenceCreate", "Object", 201, false},
	{"DELETE", "/secrets/{id}", "deleteSecretReference", "Secrets", "Delete a secret reference", "", "Empty", 204, false},
	{"GET", "/deployments/{name}/external-policy", "getExternalPolicy", "External capacity", "Inspect governed external fallback", "", "ExternalPolicyEnvelope", 200, false},
	{"PUT", "/deployments/{name}/external-policy", "setExternalPolicy", "External capacity", "Configure governed external fallback", "ExternalPolicyRequest", "ExternalPolicyEnvelope", 200, false},
}

func Document() (map[string]any, error) {
	paths := map[string]any{}
	tags := map[string]bool{}
	seen := map[string]bool{}
	for _, route := range Routes {
		key := route.Method + " " + route.Path
		if seen[key] || route.OperationID == "" || route.Status == 0 {
			return nil, fmt.Errorf("invalid duplicate or incomplete API route %q", key)
		}
		seen[key], tags[route.Tag] = true, true
		documentPath := "/api/v1" + route.Path
		pathItem, _ := paths[documentPath].(map[string]any)
		if pathItem == nil {
			pathItem = map[string]any{}
			paths[documentPath] = pathItem
		}
		operation := map[string]any{
			"operationId": route.OperationID,
			"summary":     route.Summary,
			"tags":        []string{route.Tag},
			"security":    []map[string][]string{{"bearerAuth": {}}},
			"responses":   responses(route),
		}
		if route.Path == "/billing/webhooks/stripe" || strings.HasPrefix(route.Path, "/public/") || route.Path == "/cli/logins" || route.Path == "/cli/logins/token" {
			operation["security"] = []any{}
		}
		parameters := pathParameters(route.Path)
		if route.Path == "/catalog/gpu-prices" || route.Path == "/public/catalog/gpu-prices" {
			parameters = append(parameters, gpuPriceQueryParameters(route.Path == "/public/catalog/gpu-prices")...)
		}
		if route.Path == "/model-api-usage" {
			parameters = append(parameters, hostedModelAPIUsageQueryParameters()...)
		}
		if route.Path == "/catalog/hugging-face/search" {
			parameters = append(parameters, huggingFaceSearchQueryParameters()...)
		}
		if route.Path == "/admin/model-api/usage-reservations" && route.Method == "GET" {
			parameters = append(parameters,
				map[string]any{"name": "older_than_minutes", "in": "query", "required": false, "description": "Only holds whose request started at least this many minutes ago.", "schema": map[string]any{"type": "integer", "minimum": 0, "maximum": 525600, "default": 0}},
				map[string]any{"name": "limit", "in": "query", "required": false, "description": "Holds returned, oldest first.", "schema": map[string]any{"type": "integer", "minimum": 1, "maximum": 500, "default": 100}})
		}
		if route.Path == "/audit-events" {
			parameters = append(parameters, auditEventQueryParameters()...)
		}
		if route.Path == "/datasets" && route.Method == "GET" {
			parameters = append(parameters, map[string]any{"name": "limit", "in": "query", "required": false, "description": "Sets returned, newest first.", "schema": map[string]any{"type": "integer", "minimum": 1, "maximum": 500, "default": 200}})
		}
		if route.Path == "/deployments/{name}" && route.Method == "DELETE" {
			parameters = append(parameters, map[string]any{"name": "forget_unreachable", "in": "query", "required": false, "description": "Only for a deployment whose earlier delete failed or was cancelled: a name that resolves to a live deployment is refused with forget_requires_stalled_delete (HTTP 409) and nothing is changed, so delete normally first. true then removes replicas whose provider has no replica backend registered in this control plane from InferCrane's records only. Nothing at that provider is touched, so any resource left there must be deleted there; the finished operation's result lists those replicas under records_only. Replicas on a registered provider are still deleted at the provider and verified absent. Without it, such a replica fails the deletion with provider_backend_unavailable. A replica with no recorded provider is never forgotten (provider_backend_ambiguous). Refused with HTTP 400 for a serverless deployment, whose cleanup runs through its serverless backend. Only true and false are accepted (HTTP 400 otherwise).", "schema": map[string]any{"type": "string", "enum": []string{"true", "false"}, "default": "false"}})
		}
		if route.Path == "/compute/connections/aws-setup" {
			parameters = append(parameters, map[string]any{"name": "region", "in": "query", "required": false, "description": "The AWS region the quick-create link opens in. Defaults to us-east-1.", "schema": map[string]any{"type": "string", "pattern": "^[a-z]{2}(-gov)?-[a-z]+-[0-9]$", "default": "us-east-1"}})
		}
		if route.Path == "/datasets/{digest}" && route.Method == "DELETE" {
			parameters = append(parameters, map[string]any{"name": "with_upload", "in": "query", "required": false, "description": "true also deletes the copy of the set uploaded to InferCrane under the same digest (stored_by_infercrane), in the same transaction: the answer is 200 with what was removed and what still names the set. A set without an uploaded copy is refused with dataset_upload_not_found (HTTP 409) and nothing is deleted. Runs and Stay optimized policies that name the set then wait until it is uploaded again. Only true and false are accepted (HTTP 422 otherwise).", "schema": map[string]any{"type": "string", "enum": []string{"true", "false"}, "default": "false"}})
		}
		if route.Path == "/endpoints/{name}/gpu-profiles/compare" {
			parameters = append(parameters,
				map[string]any{"name": "base", "in": "query", "required": true, "description": "The earlier capture, for example the starting point.", "schema": map[string]any{"type": "string", "pattern": "^gpc-[0-9a-f]{32}$"}},
				map[string]any{"name": "head", "in": "query", "required": true, "description": "The later capture, for example after an optimization rolled out.", "schema": map[string]any{"type": "string", "pattern": "^gpc-[0-9a-f]{32}$"}})
		}
		if route.Path == "/catalog/hugging-face/check" {
			parameters = append(parameters, modelCheckQueryParameters()...)
		}
		if route.Path == "/catalog/hugging-face/adapter-check" {
			parameters = append(parameters,
				map[string]any{"name": "repository", "in": "query", "required": true, "description": "Exact owner/name Hugging Face adapter repository.", "schema": map[string]any{"type": "string", "minLength": 3, "maxLength": 193}},
				map[string]any{"name": "revision", "in": "query", "required": false, "description": "Branch, tag, or commit. Defaults to main; the check reports the commit it read.", "schema": map[string]any{"type": "string", "maxLength": 128}},
				map[string]any{"name": "model_secret_reference_id", "in": "query", "required": false, "description": "The workspace's saved Hugging Face token, for a private adapter. The token is sent only to Hugging Face.", "schema": map[string]any{"type": "string", "maxLength": 255}},
				map[string]any{"name": "base_model", "in": "query", "required": false, "description": "The base model the adapter will be served on, compared with the base model adapter_config.json declares.", "schema": map[string]any{"type": "string", "maxLength": 256}})
		}
		if route.Path == "/optimization/band-study" {
			parameters = append(parameters, map[string]any{"name": "campaigns", "in": "query", "required": true,
				"description": "2 to 8 campaign IDs, comma-separated: one finished campaign per load, with the same model, current setup, and objective.",
				"schema":      map[string]any{"type": "string", "minLength": 3, "maxLength": 1024}})
		}
		if route.Path == "/optimization/proof-report" {
			parameters = append(parameters, proofReportQueryParameters()...)
		}
		if route.Path == "/changes" {
			parameters = append(parameters, changeReportQueryParameters()...)
		}
		if route.Method == "GET" && route.Path == "/optimization/results" {
			parameters = append(parameters, resultRecordQueryParameters()...)
		}
		if route.Method == "GET" && route.Path == "/optimization/accelerator-lab/runs" {
			parameters = append(parameters, acceleratorLabRunQueryParameters()...)
		}
		if route.Path == "/billing/webhooks/stripe" {
			parameters = append(parameters, map[string]any{"name": "Stripe-Signature", "in": "header", "required": true, "description": "Stripe webhook HMAC signature; the request is unauthenticated by bearer token and grants balance only after verification.", "schema": map[string]any{"type": "string"}})
		}
		if route.Idempotent {
			parameters = append(parameters, map[string]any{"name": "Idempotency-Key", "in": "header", "required": true, "description": "Stable key used to adopt the original durable operation after retries or disconnects.", "schema": map[string]any{"type": "string", "maxLength": 128}})
		}
		if len(parameters) > 0 {
			operation["parameters"] = parameters
		}
		if route.Request != "" {
			operation["requestBody"] = map[string]any{"required": true, "content": map[string]any{"application/json": map[string]any{"schema": ref(route.Request)}}}
		}
		if route.Path == "/optimization/proof-report" {
			// format=markdown and format=html return the same report rendered.
			content := operation["responses"].(map[string]any)["200"].(map[string]any)["content"].(map[string]any)
			content["text/markdown"] = map[string]any{"schema": map[string]any{"type": "string", "description": "The report as Markdown, ready to print or convert to PDF."}}
			content["text/html"] = map[string]any{"schema": map[string]any{"type": "string", "description": "The report as one self-contained, print-ready HTML page: no scripts or network requests."}}
		}
		pathItem[strings.ToLower(route.Method)] = operation
	}
	tags["Inference"] = true
	paths["/v1/models"] = map[string]any{"get": map[string]any{"operationId": "listInferenceModels", "summary": "List logical inference models", "tags": []string{"Inference"}, "security": []map[string][]string{{"bearerAuth": {}}}, "responses": map[string]any{"200": map[string]any{"description": "OpenAI-compatible model list", "content": map[string]any{"application/json": map[string]any{"schema": ref("Object")}}}, "default": map[string]any{"description": "Typed API error", "content": map[string]any{"application/json": map[string]any{"schema": ref("ErrorEnvelope")}}}}}}
	paths["/v1/chat/completions"] = map[string]any{"post": map[string]any{"operationId": "createChatCompletion", "summary": "Create a buffered or streaming chat completion", "description": "When stream=true, the response is an SSE sequence of data JSON events terminated by data: [DONE]. InferCrane never replays a partially transmitted stream.", "tags": []string{"Inference"}, "security": []map[string][]string{{"bearerAuth": {}}}, "requestBody": map[string]any{"required": true, "content": map[string]any{"application/json": map[string]any{"schema": ref("ChatCompletionRequest")}}}, "responses": map[string]any{"200": map[string]any{"description": "Buffered JSON or streaming SSE response", "content": map[string]any{"application/json": map[string]any{"schema": ref("Object")}, "text/event-stream": map[string]any{"schema": map[string]any{"type": "string", "description": "SSE data events ending with [DONE]."}}}}, "default": map[string]any{"description": "Typed API error", "content": map[string]any{"application/json": map[string]any{"schema": ref("ErrorEnvelope")}}}}}}
	for path, operation := range map[string]string{"/v1/responses": "createResponse", "/v1/embeddings": "createEmbedding", "/v1/completions": "createCompletion", "/v1/chat/completions/batch": "createChatCompletionBatch"} {
		paths[path] = map[string]any{"post": map[string]any{"operationId": operation, "summary": "Proxy a capability-qualified OpenAI-compatible request", "description": "The selected endpoint must explicitly qualify this protocol. InferCrane rewrites only the logical model identity and otherwise preserves the request and response.", "tags": []string{"Inference"}, "security": []map[string][]string{{"bearerAuth": {}}}, "requestBody": map[string]any{"required": true, "content": map[string]any{"application/json": map[string]any{"schema": ref("Object")}}}, "responses": map[string]any{"200": map[string]any{"description": "Protocol-native JSON or streaming response", "content": map[string]any{"application/json": map[string]any{"schema": ref("Object")}, "text/event-stream": map[string]any{"schema": map[string]any{"type": "string"}}}}, "422": map[string]any{"description": "The selected endpoint has not qualified this protocol", "content": map[string]any{"application/json": map[string]any{"schema": ref("ErrorEnvelope")}}}, "default": map[string]any{"description": "Typed API error", "content": map[string]any{"application/json": map[string]any{"schema": ref("ErrorEnvelope")}}}}}}
	}
	tagList := make([]string, 0, len(tags))
	for tag := range tags {
		tagList = append(tagList, tag)
	}
	sort.Strings(tagList)
	tagObjects := make([]map[string]string, 0, len(tagList))
	for _, tag := range tagList {
		tagObjects = append(tagObjects, map[string]string{"name": tag})
	}
	return map[string]any{
		"openapi":    "3.1.0",
		"info":       map[string]any{"title": "InferCrane Control API", "version": Version, "description": "Durable, authenticated control-plane operations. Mutation responses may outlive the requesting client."},
		"servers":    []map[string]string{{"url": "http://127.0.0.1:18000", "description": "Local InferCrane API and gateway"}},
		"tags":       tagObjects,
		"paths":      paths,
		"components": map[string]any{"securitySchemes": map[string]any{"bearerAuth": map[string]any{"type": "http", "scheme": "bearer"}}, "schemas": schemas()},
	}, nil
}

func Marshal() ([]byte, error) {
	doc, err := Document()
	if err != nil {
		return nil, err
	}
	return json.MarshalIndent(doc, "", "  ")
}

func responses(route Route) map[string]any {
	result := map[string]any{fmt.Sprint(route.Status): map[string]any{"description": httpDescription(route.Status)}}
	if route.Response != "Empty" {
		result[fmt.Sprint(route.Status)].(map[string]any)["content"] = map[string]any{"application/json": map[string]any{"schema": ref(route.Response)}}
	}
	if route.Path == "/metrics" {
		result[fmt.Sprint(route.Status)].(map[string]any)["content"].(map[string]any)["text/plain"] = map[string]any{"schema": map[string]any{"type": "string", "description": "Prometheus text exposition format 0.0.4, returned unless Accept names application/json."}}
	}
	if route.Path == "/datasets/{digest}" && route.Method == "DELETE" {
		result["200"] = map[string]any{"description": "with_upload=true: the registration and the uploaded copy were both removed", "content": map[string]any{"application/json": map[string]any{"schema": ref("DatasetDeletion")}}}
	}
	result["default"] = map[string]any{"description": "Typed API error", "content": map[string]any{"application/json": map[string]any{"schema": ref("ErrorEnvelope")}}}
	return result
}

func httpDescription(status int) string {
	switch status {
	case 200:
		return "Success"
	case 201:
		return "Created"
	case 202:
		return "Durable operation accepted"
	case 204:
		return "No content"
	}
	return "Response"
}

func pathParameters(path string) []map[string]any {
	parameters := []map[string]any{}
	for _, part := range strings.Split(path, "/") {
		if strings.HasPrefix(part, "{") && strings.HasSuffix(part, "}") {
			name := strings.TrimSuffix(strings.TrimPrefix(part, "{"), "}")
			parameters = append(parameters, map[string]any{"name": name, "in": "path", "required": true, "schema": map[string]any{"type": "string", "minLength": 1}})
		}
	}
	return parameters
}

func gpuPriceQueryParameters(public bool) []map[string]any {
	maxLimit := 5000
	if public {
		maxLimit = 100
	}
	return []map[string]any{
		{"name": "q", "in": "query", "required": false, "description": "Case-insensitive search across provider, GPU, and region.", "schema": map[string]any{"type": "string"}},
		{"name": "provider", "in": "query", "required": false, "description": "Exact provider filter.", "schema": map[string]any{"type": "string"}},
		{"name": "gpu", "in": "query", "required": false, "description": "Exact GPU model filter.", "schema": map[string]any{"type": "string"}},
		{"name": "region", "in": "query", "required": false, "description": "Exact region filter.", "schema": map[string]any{"type": "string"}},
		{"name": "current", "in": "query", "required": false, "description": "Filter observations by evidence freshness; this is not a stock claim.", "schema": map[string]any{"type": "boolean"}},
		{"name": "deployment_comparable", "in": "query", "required": false, "description": "Filter to complete instance totals from an accepted pricing authority. This still does not claim launch capacity.", "schema": map[string]any{"type": "boolean"}},
		{"name": "sort", "in": "query", "required": false, "description": "Sort field.", "schema": map[string]any{"type": "string", "enum": []string{"hourly_usd", "provider", "gpu", "observed_at"}, "default": "hourly_usd"}},
		{"name": "order", "in": "query", "required": false, "description": "Sort direction.", "schema": map[string]any{"type": "string", "enum": []string{"asc", "desc"}, "default": "asc"}},
		{"name": "limit", "in": "query", "required": false, "description": "Maximum observations returned.", "schema": map[string]any{"type": "integer", "minimum": 1, "maximum": maxLimit}},
		{"name": "offset", "in": "query", "required": false, "description": "Zero-based result offset.", "schema": map[string]any{"type": "integer", "minimum": 0, "default": 0}},
	}
}

func auditEventQueryParameters() []map[string]any {
	return []map[string]any{
		{"name": "limit", "in": "query", "required": false, "description": "Events per page. Missing or below 1 returns 100; above 500 returns 500.", "schema": map[string]any{"type": "integer", "default": 100}},
		{"name": "before", "in": "query", "required": false, "description": "RFC3339 time; returns events older than it. With before_id, the position of the last event already read: pass next.before and next.before_id from the previous page.", "schema": map[string]any{"type": "string", "format": "date-time"}},
		{"name": "before_id", "in": "query", "required": false, "description": "ID of the last event already read. Requires before; together they also return the remaining events that share before's timestamp.", "schema": map[string]any{"type": "string"}},
	}
}

func huggingFaceSearchQueryParameters() []map[string]any {
	return []map[string]any{
		{"name": "query", "in": "query", "required": true, "description": "Text matched against public Hugging Face model repository names. Two to 100 characters.", "schema": map[string]any{"type": "string", "minLength": 2, "maxLength": 100}},
		{"name": "limit", "in": "query", "required": false, "description": "Maximum models returned across the text-generation, image-text-to-text, and feature-extraction pipelines, most downloaded first.", "schema": map[string]any{"type": "integer", "minimum": 1, "maximum": 50, "default": 20}},
	}
}

func modelCheckQueryParameters() []map[string]any {
	return []map[string]any{
		{"name": "repository", "in": "query", "required": true, "description": "Exact owner/name Hugging Face repository.", "schema": map[string]any{"type": "string", "minLength": 3, "maxLength": 193}},
		{"name": "revision", "in": "query", "required": false, "description": "Branch, tag, or commit. Defaults to main; the check always reports the commit it read.", "schema": map[string]any{"type": "string", "maxLength": 128}},
		{"name": "model_secret_reference_id", "in": "query", "required": false, "description": "The workspace's saved Hugging Face token reference, for gated or private models. The token is never returned.", "schema": map[string]any{"type": "string", "maxLength": 255}},
		{"name": "context_tokens", "in": "query", "required": false, "description": "Tokens per request the GPU is sized for. Defaults to 8192, capped at the model's declared context length.", "schema": map[string]any{"type": "integer", "minimum": 256, "maximum": 1048576}},
		{"name": "concurrency", "in": "query", "required": false, "description": "Concurrent requests the GPU is sized for. Defaults to 8.", "schema": map[string]any{"type": "integer", "minimum": 1, "maximum": 1024}},
	}
}

func hostedModelAPIUsageQueryParameters() []map[string]any {
	return []map[string]any{
		{"name": "window_seconds", "in": "query", "required": false, "description": "Lookback window for funded supplier attempts.", "schema": map[string]any{"type": "integer", "minimum": 60, "maximum": 2592000, "default": 86400}},
		{"name": "bucket_seconds", "in": "query", "required": false, "description": "Time-series bucket size; the response is limited to 500 buckets.", "schema": map[string]any{"type": "integer", "minimum": 60, "maximum": 86400, "default": 900}},
		{"name": "model", "in": "query", "required": false, "description": "Exact public Model API product ID. Omit to include all hosted products for the authenticated tenant.", "schema": map[string]any{"type": "string", "maxLength": 256}},
	}
}

func ref(name string) map[string]any { return map[string]any{"$ref": "#/components/schemas/" + name} }

func schemas() map[string]any {
	stringMap := map[string]any{"type": "object", "additionalProperties": true}
	result := map[string]any{
		"Object":     stringMap,
		"ObjectList": map[string]any{"type": "object", "required": []string{"data"}, "properties": map[string]any{"data": map[string]any{"type": "array", "items": stringMap}}},
		"AuditEventList": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"data", "limit", "next"}, "properties": map[string]any{
			"data":  map[string]any{"type": "array", "items": stringMap},
			"limit": map[string]any{"type": "integer", "description": "Page size served, after clamping the requested limit to 1 through 500."},
			"next": map[string]any{"description": "Query values for the next page when this page is full; null otherwise.", "oneOf": []any{map[string]any{"type": "object", "additionalProperties": false, "required": []string{"before", "before_id"}, "properties": map[string]any{
				"before": map[string]any{"type": "string", "format": "date-time"}, "before_id": map[string]any{"type": "string"},
			}}, map[string]any{"type": "null"}}},
		}},
		"Error":                       map[string]any{"type": "object", "required": []string{"code", "message"}, "properties": map[string]any{"code": map[string]any{"type": "string"}, "category": map[string]any{"type": "string"}, "message": map[string]any{"type": "string"}, "request_id": map[string]any{"type": "string"}, "retryable": map[string]any{"type": "boolean"}, "remediation": map[string]any{"type": "string"}}},
		"ErrorEnvelope":               map[string]any{"type": "object", "required": []string{"error"}, "properties": map[string]any{"error": ref("Error")}},
		"ConsoleIdentityProvisioning": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"provider", "external_user_id", "external_organization_id", "display_name", "role", "access"}, "properties": map[string]any{"provider": map[string]any{"type": "string", "enum": []string{"clerk"}}, "external_user_id": map[string]any{"type": "string", "minLength": 1, "maxLength": 255}, "external_organization_id": map[string]any{"type": "string", "minLength": 1, "maxLength": 255}, "display_name": map[string]any{"type": "string", "minLength": 1, "maxLength": 255}, "role": map[string]any{"type": "string", "enum": []string{"viewer", "operator", "admin"}}, "scopes": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "maxItems": 32}, "access": map[string]any{"type": "boolean"}}},
		"IntentPlanRequest":           map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{"intent": map[string]any{"type": "string", "maxLength": 2048}, "model": map[string]any{"type": "string", "maxLength": 256, "description": "Reviewed catalog name or Hugging Face repository. A repository outside the reviewed catalog is checked automatically when the operator enabled Hugging Face metadata access."}, "provider": map[string]any{"type": "string", "maxLength": 64}, "region": map[string]any{"type": "string", "maxLength": 128}, "gpu": map[string]any{"type": "string", "maxLength": 128}, "objective": map[string]any{"type": "string", "enum": []string{"interactive", "latency", "throughput", "cost-efficiency"}}, "compute_mode": map[string]any{"type": "string", "enum": []string{"elastic", "serverless"}}, "model_revision": map[string]any{"type": "string", "maxLength": 128, "description": "Branch, tag, or commit of an unreviewed model; the plan pins the commit it read. Reviewed models always use their reviewed commit."}, "model_secret_reference_id": map[string]any{"type": "string", "maxLength": 255, "description": "Saved Hugging Face token reference for gated or private models. The token never enters the plan."}, "context_tokens": map[string]any{"type": "integer", "minimum": 256, "maximum": 1048576, "description": "Tokens per request an unreviewed model's GPU is sized for. Defaults to 8192."}, "concurrency": map[string]any{"type": "integer", "minimum": 1, "maximum": 1024, "description": "Concurrent requests an unreviewed model's GPU is sized for. Defaults to 8."}, "workload": map[string]any{"allOf": []any{ref("StartWorkloadRequest")}, "description": "Asks for a starting setup: the plan's start answer suggests one setup and up to two alternatives for this traffic."}, "monthly_budget_usd": map[string]any{"type": "number", "exclusiveMinimum": 0, "maximum": 10000000, "description": "Monthly budget the start answer's setups are checked against, at providers' listed prices."}, "current_closed_model": map[string]any{"type": "string", "maxLength": 128, "description": "The closed model used today. InferCrane does not guess an open equivalent; the start answer points to the migration Proof."}}, "anyOf": []map[string]any{{"required": []string{"intent"}}, {"required": []string{"model"}}, {"required": []string{"workload"}}, {"required": []string{"current_closed_model"}}, {"required": []string{"monthly_budget_usd"}}}},
		"IntentPlanOption":            intentPlanOptionSchema(),
		"IntentPlanChoice":            intentPlanChoiceSchema(),
		"IntentPlanMissingChoice":     intentPlanMissingChoiceSchema(),
		"IntentPlanInterpretation":    intentPlanInterpretationSchema(),
		"IntentPlanModel":             intentPlanModelSchema(),
		"IntentPlanConfiguration":     intentPlanConfigurationSchema(),
		"IntentPlanPriceEvidence":     intentPlanPriceEvidenceSchema(),
		"IntentPlanEvidence":          intentPlanEvidenceSchema(),
		"IntentPlanNode":              intentPlanNodeSchema(),
		"IntentPlanEdge":              intentPlanEdgeSchema(),
		"IntentPlanArchitecture":      intentPlanArchitectureSchema(),
		"IntentPlan":                  intentPlanSchema(),
		"IntentPlanEnvelope":          intentPlanEnvelopeSchema(),
		"ModelCheck":                  modelCheckSchema(),
		"KernelConfigSet": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"operator", "runtime", "runtime_version", "device", "tuner", "digest", "files"},
			"description": "The engine's own kernels tuned for one GPU and the step sizes of one workload, as data the engine reads at start (vLLM's fused-MoE tile files). It carries no code. The server accepts only reviewed engine versions, file names in the engine's form for the set's device, canonical files of tile settings, and matching sha256 digests.",
			"properties": map[string]any{"operator": map[string]any{"type": "string", "enum": []string{"fused-moe"}}, "runtime": map[string]any{"type": "string", "enum": []string{"vllm"}}, "runtime_version": map[string]any{"type": "string", "maxLength": 32},
				"device": map[string]any{"type": "string", "pattern": `^[A-Za-z0-9_.-]{1,64}$`, "description": "The GPU's name as the engine writes it in a file name, such as NVIDIA_H100_80GB_HBM3."}, "tuner": map[string]any{"type": "string", "maxLength": 64},
				"digest": map[string]any{"type": "string", "pattern": "^sha256:[a-f0-9]{64}$"},
				"files": map[string]any{"type": "array", "minItems": 1, "maxItems": 8, "items": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"name", "content", "sha256"}, "properties": map[string]any{
					"name": map[string]any{"type": "string", "maxLength": 160}, "content": map[string]any{"type": "string", "maxLength": 32768, "description": "The file's exact bytes: a JSON object of step sizes to tile settings, in canonical form."}, "sha256": map[string]any{"type": "string", "pattern": "^[a-f0-9]{64}$"}}}}}},
		"SpeculativeDraft": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"name", "source", "method", "repository", "revision", "base_model", "base_revision", "draft_tokens"}, "description": "A speculative-decoding draft for exactly the plan's model and commit. A trained draft was trained on prompts from your own traffic in your own account; a published draft was trained by its publisher. InferCrane stores this record only, never the draft's files or the data it learned from.", "properties": map[string]any{
			"name": map[string]any{"type": "string", "pattern": `^[a-z0-9](?:[a-z0-9._-]{0,62}[a-z0-9])?$`}, "source": map[string]any{"type": "string", "enum": []string{"trained", "published"}}, "method": map[string]any{"type": "string", "enum": []string{"eagle3"}},
			"repository": map[string]any{"type": "string", "maxLength": 512, "description": "Hugging Face OWNER/NAME (a private repository uses the plan's model_secret_reference_id), or an s3:// or gs:// location. Bucket drafts are recorded but not yet served: the worker fetch step for them is not built."},
			"revision":   map[string]any{"type": "string", "pattern": "^([a-f0-9]{40}|sha256:[a-f0-9]{64})$", "description": "40-character commit of the repository, or the sha256 manifest digest of a bucket location."},
			"base_model": map[string]any{"type": "string", "maxLength": 193, "description": "Hugging Face OWNER/NAME of the model the draft was trained against; it must be the plan's model."}, "base_revision": map[string]any{"type": "string", "pattern": "^[a-f0-9]{40}$", "description": "Commit of that model; it must be the plan's model_revision."},
			"draft_tokens":    map[string]any{"type": "integer", "minimum": 1, "maximum": 8, "description": "Tokens the server drafts per step."},
			"artifact_digest": map[string]any{"type": "string", "pattern": "^sha256:[a-f0-9]{64}$", "description": "sha256 of the draft's file manifest from its training report; required for a trained draft. A bucket draft's revision is this digest."},
			"pinned": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"engine", "engine_version", "accelerator"}, "description": "The engine version and GPU the draft was built and qualified for. A setup elsewhere serves without the draft.", "properties": map[string]any{
				"engine": map[string]any{"type": "string", "maxLength": 64}, "engine_version": map[string]any{"type": "string", "maxLength": 64}, "accelerator": map[string]any{"type": "string", "maxLength": 64},
			}},
			"training": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"framework", "framework_version", "data_source", "dataset_fingerprint", "examples", "held_out_examples", "training_tokens", "produced_at"}, "description": "Content-free provenance a training job reports: counts, a fingerprint of the examples, and offline acceptance. Required for a trained draft.", "properties": map[string]any{
				"framework": map[string]any{"type": "string", "maxLength": 64}, "framework_version": map[string]any{"type": "string", "maxLength": 64}, "data_source": map[string]any{"type": "string", "enum": []string{"prompt_set", "capture", "public_dataset"}},
				"dataset_fingerprint": map[string]any{"type": "string", "pattern": "^sha256:[a-f0-9]{64}$"}, "examples": map[string]any{"type": "integer", "minimum": 1, "maximum": 200000}, "held_out_examples": map[string]any{"type": "integer", "minimum": 0, "maximum": 200000},
				"training_tokens":     map[string]any{"type": "integer", "minimum": 1, "maximum": 200000000},
				"held_out_acceptance": map[string]any{"type": "array", "maxItems": 8, "items": map[string]any{"type": "number", "minimum": 0, "maximum": 1}, "description": "Per draft position, the share of held-out positions where the draft's token equalled the model's own. An offline estimate; only a campaign measures speed."},
				"start_acceptance":    map[string]any{"type": "array", "maxItems": 8, "items": map[string]any{"type": "number", "minimum": 0, "maximum": 1}, "description": "The same estimate for the draft training started from."},
				"produced_at":         map[string]any{"type": "string", "format": "date-time"},
			}},
		}},
		"ModelAdapter":                  map[string]any{"type": "object", "additionalProperties": false, "required": []string{"name", "repository", "revision"}, "description": "A LoRA adapter served on the model. The endpoint answers with the adapter; one endpoint serves one adapter.", "properties": map[string]any{"name": map[string]any{"type": "string", "pattern": `^[a-z0-9](?:[a-z0-9._-]{0,62}[a-z0-9])?$`, "description": "Model name the endpoint answers to."}, "repository": map[string]any{"type": "string", "maxLength": 1024, "description": "Hugging Face OWNER/NAME, or an imported s3:// or gs:// location."}, "revision": map[string]any{"type": "string", "pattern": `^([0-9a-f]{40}|sha256:[0-9a-f]{64})$`, "description": "The adapter's 40-character Hugging Face commit, or the sha256 manifest digest of its import."}, "rank": map[string]any{"type": "integer", "minimum": 1, "maximum": 512, "description": "LoRA rank r from adapter_config.json; sets the runtime's maximum rank. Read from the import when omitted."}}},
		"ModelFile":                     map[string]any{"type": "object", "additionalProperties": false, "required": []string{"path", "size", "sha256"}, "properties": map[string]any{"path": map[string]any{"type": "string", "maxLength": 512, "pattern": `^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)*$`}, "size": map[string]any{"type": "integer", "minimum": 0}, "sha256": map[string]any{"type": "string", "pattern": "^[0-9a-f]{64}$"}}},
		"ModelImportCheck":              map[string]any{"type": "object", "additionalProperties": false, "required": []string{"verified", "unknown", "failed", "total_bytes"}, "description": "What the manifest and the configuration bytes sent with it prove. Unknown stays unknown: workers check the downloaded bytes.", "properties": map[string]any{"verified": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}, "unknown": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}, "failed": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}, "total_bytes": map[string]any{"type": "integer", "minimum": 0}, "architecture": map[string]any{"type": "string"}, "model_type": map[string]any{"type": "string"}, "adapter_rank": map[string]any{"type": "integer"}, "adapter_base_model": map[string]any{"type": "string"}, "config_digest": map[string]any{"type": "string"}, "tokenizer_files": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}}},
		"ModelImport":                   map[string]any{"type": "object", "additionalProperties": false, "required": []string{"id", "kind", "source", "uri", "manifest_digest", "files", "checks", "created_at"}, "properties": map[string]any{"id": map[string]any{"type": "string"}, "kind": map[string]any{"type": "string", "enum": []string{"weights", "adapter"}}, "source": map[string]any{"type": "string", "enum": []string{"s3", "gs"}}, "uri": map[string]any{"type": "string"}, "manifest_digest": map[string]any{"type": "string", "pattern": "^sha256:[0-9a-f]{64}$", "description": "Pin a deployment to it with model_revision or an adapter's revision."}, "files": map[string]any{"type": "array", "items": ref("ModelFile")}, "checks": ref("ModelImportCheck"), "created_at": map[string]any{"type": "string", "format": "date-time"}}},
		"ModelImportRequest":            map[string]any{"type": "object", "additionalProperties": false, "required": []string{"kind", "uri", "files"}, "properties": map[string]any{"kind": map[string]any{"type": "string", "enum": []string{"weights", "adapter"}}, "uri": map[string]any{"type": "string", "pattern": `^(s3|gs)://[a-z0-9][a-z0-9._-]{1,61}[a-z0-9](/[A-Za-z0-9._/=+-]*)?$`, "description": "Location in the workspace's own bucket."}, "files": map[string]any{"type": "array", "minItems": 1, "maxItems": 4096, "items": ref("ModelFile"), "description": "Every file at the location; infercrane models import builds it from a local copy."}, "config_base64": map[string]any{"type": "string", "description": "Weights only: config.json bytes, checked against its manifest entry and read for the architecture."}, "adapter_config_base64": map[string]any{"type": "string", "description": "Adapter only: adapter_config.json bytes, checked against its manifest entry and read for the rank and base model."}, "base_model": map[string]any{"type": "string", "maxLength": 256, "description": "Adapter only: the base model it will be served on."}}},
		"ModelImportEnvelope":           map[string]any{"type": "object", "additionalProperties": false, "required": []string{"import", "performance_claims"}, "properties": map[string]any{"import": ref("ModelImport"), "check": map[string]any{"description": "Weights only: the automatic model check of the imported configuration.", "oneOf": []any{ref("ModelCheck"), map[string]any{"type": "null"}}}, "performance_claims": map[string]any{"type": "boolean", "const": false}}},
		"ModelImportList":               map[string]any{"type": "object", "additionalProperties": false, "required": []string{"data"}, "properties": map[string]any{"data": map[string]any{"type": "array", "items": ref("ModelImport")}}},
		"AdapterCheck":                  map[string]any{"type": "object", "additionalProperties": false, "required": []string{"repository", "requested_revision", "revision", "private", "gated", "token_used", "checks", "performance_claims"}, "properties": map[string]any{"repository": map[string]any{"type": "string"}, "requested_revision": map[string]any{"type": "string"}, "revision": map[string]any{"type": "string", "description": "The commit read; pin the adapter to it."}, "private": map[string]any{"type": "boolean"}, "gated": map[string]any{"type": "boolean"}, "token_used": map[string]any{"type": "boolean"}, "checks": ref("ModelImportCheck"), "performance_claims": map[string]any{"type": "boolean", "const": false}}},
		"SecretReferenceCreate":         map[string]any{"type": "object", "additionalProperties": false, "required": []string{"name", "resolver"}, "properties": map[string]any{"name": map[string]any{"type": "string", "pattern": `^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`}, "resolver": map[string]any{"type": "string", "enum": []string{"sealed", "env", "kubernetes", "aws-secrets-manager"}, "description": "sealed keeps the value encrypted in InferCrane and never returns it. env names the control plane's environment and is for the operator's workspaces only. kubernetes (SECRET/KEY in the cluster's InferCrane namespace) and aws-secrets-manager (an ARN) stay in the customer's own cluster or account and are read only by workers, for workspaces the operator lets deploy there."}, "reference": map[string]any{"type": "string", "maxLength": 2048, "description": "For env, kubernetes, and aws-secrets-manager."}, "value": map[string]any{"type": "string", "minLength": 1, "maxLength": 8192, "writeOnly": true, "description": "For sealed only: one line of printable ASCII. Sealed at once and never returned or logged."}}},
		"ModelCheckEnvelope":            map[string]any{"type": "object", "additionalProperties": false, "required": []string{"check", "reviewed_model", "performance_claims"}, "properties": map[string]any{"check": ref("ModelCheck"), "reviewed_model": map[string]any{"type": []string{"string", "null"}, "description": "Reviewed catalog name for this repository, when one exists. Prefer the reviewed setup."}, "performance_claims": map[string]any{"type": "boolean", "const": false}}},
		"Operation":                     map[string]any{"type": "object", "required": []string{"id", "kind", "status", "progress"}, "properties": map[string]any{"id": map[string]any{"type": "string"}, "kind": map[string]any{"type": "string"}, "resource_type": map[string]any{"type": "string"}, "resource_name": map[string]any{"type": "string"}, "status": map[string]any{"type": "string", "enum": []string{"pending", "leased", "running", "waiting", "cancelling", "succeeded", "failed", "cancelled"}}, "progress": map[string]any{"type": "integer", "minimum": 0, "maximum": 100}, "message": map[string]any{"type": "string"}, "current_step": map[string]any{"type": "string"}, "current_step_status": map[string]any{"type": "string", "enum": []string{"pending", "running", "waiting", "succeeded", "failed", "cancelled"}}, "error_code": map[string]any{"type": "string"}, "retryable": map[string]any{"type": "boolean"}, "cancel_requested": map[string]any{"type": "boolean"}, "attempt": map[string]any{"type": "integer"}, "max_attempts": map[string]any{"type": "integer"}, "result": stringMap, "created_at": map[string]any{"type": "string", "format": "date-time"}, "updated_at": map[string]any{"type": "string", "format": "date-time"}}},
		"OperationEnvelope":             map[string]any{"type": "object", "required": []string{"operation"}, "properties": map[string]any{"operation": ref("Operation"), "created": map[string]any{"type": "boolean"}}},
		"DeploymentOperationEnvelope":   map[string]any{"allOf": []map[string]any{ref("OperationEnvelope"), {"type": "object", "properties": map[string]any{"deployment": ref("Deployment"), "context_length": ref("ContextLength")}}}},
		"ContextLength":                 map[string]any{"type": "object", "additionalProperties": false, "required": []string{"tokens", "model_tokens", "set_by", "reason"}, "description": "The context length a new deployment's built-in runtime serves, and why. Absent for a custom image or a serving graph.", "properties": map[string]any{"tokens": map[string]any{"type": []string{"integer", "null"}, "minimum": 1, "description": "The bound in the engine arguments, or null when they set none and the runtime takes the model's own maximum."}, "model_tokens": map[string]any{"type": []string{"integer", "null"}, "minimum": 1, "description": "The context length the model's config.json declares, when InferCrane read it."}, "set_by": map[string]any{"type": "string", "enum": []string{"request", "infercrane", "runtime"}, "description": "request: the deployment's engine arguments set it. infercrane: one request at the model's own maximum does not fit the chosen GPU next to the weights by InferCrane's estimate, so InferCrane bounded it. runtime: no bound is set."}, "reason": map[string]any{"type": "string"}}},
		"DeploymentDeleteEnvelope":      map[string]any{"allOf": []map[string]any{ref("OperationEnvelope"), {"type": "object", "properties": map[string]any{"cancelled_operation": map[string]any{"allOf": []map[string]any{ref("Operation")}, "description": "The deployment's unfinished deploy, cancelled in the same transaction that queued the deletion. Absent when there was none. Another unfinished operation, or a deploy a worker is running right now, refuses the deletion with unresolved_operation (HTTP 409)."}, "retried_stalled_delete": map[string]any{"type": "boolean", "description": "true when the deployment's earlier delete had already withdrawn it and then failed or was cancelled, and this request queued a new cleanup operation with the same kind. Absent when the Idempotency-Key replays an earlier request: the response then returns that request's operation as it is, with created false."}}}}},
		"Deployment":                    map[string]any{"type": "object", "required": []string{"name", "model", "runtime"}, "properties": map[string]any{"id": map[string]any{"type": "string"}, "name": map[string]any{"type": "string"}, "endpoint_names": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}, "model": map[string]any{"type": "string"}, "runtime": map[string]any{"type": "string"}, "compute_mode": map[string]any{"type": "string"}, "compute_connection_id": map[string]any{"type": "string"}, "observed_state": map[string]any{"type": "string"}, "min_replicas": map[string]any{"type": "integer"}, "max_replicas": map[string]any{"type": "integer"}, "active_revision_id": map[string]any{"type": "string"}, "candidate_revision_id": map[string]any{"type": "string"}}},
		"DeploymentList":                map[string]any{"type": "object", "required": []string{"data"}, "properties": map[string]any{"data": map[string]any{"type": "array", "items": ref("Deployment")}}},
		"DeploymentView":                map[string]any{"type": "object", "required": []string{"deployment", "lifecycle_status"}, "properties": map[string]any{"deployment": ref("Deployment"), "lifecycle_status": stringMap, "active_operation": ref("Operation"), "targets": map[string]any{"type": "array", "items": stringMap}, "replicas": map[string]any{"type": "array", "items": stringMap}, "revisions": map[string]any{"type": "array", "items": stringMap}}},
		"RuntimeWorkload":               map[string]any{"type": "object", "required": []string{"image", "command", "protocol", "port", "readiness_path", "models_path", "metrics_path", "cancellation", "drain", "shutdown_grace_seconds"}, "properties": map[string]any{"image": map[string]any{"type": "string", "pattern": `@sha256:[a-f0-9]{64}$`}, "command": map[string]any{"type": "array", "minItems": 1, "items": map[string]any{"type": "string"}}, "protocol": map[string]any{"type": "string", "enum": []string{"openai"}}, "port": map[string]any{"type": "integer", "minimum": 1, "maximum": 65535}, "readiness_path": map[string]any{"type": "string", "enum": []string{"/health"}}, "models_path": map[string]any{"type": "string", "enum": []string{"/v1/models"}}, "metrics_path": map[string]any{"type": "string", "enum": []string{"/metrics"}}, "cancellation": map[string]any{"type": "string", "enum": []string{"http-disconnect"}}, "drain": map[string]any{"type": "string", "enum": []string{"connection"}}, "shutdown_grace_seconds": map[string]any{"type": "integer", "minimum": 1, "maximum": 3600}}, "additionalProperties": false},
		"ServingPool":                   map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{"replicas": map[string]any{"type": "integer", "minimum": 0, "maximum": 10000}, "tensor_parallelism": map[string]any{"type": "integer", "minimum": 0, "maximum": 1024}}},
		"ServingTopology":               map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{"schema_version": map[string]any{"type": "string", "enum": []string{"infercrane.serving/v1"}}, "backend": map[string]any{"type": "string", "enum": []string{"dynamo"}}, "profile": map[string]any{"type": "string", "enum": []string{"baseline", "custom"}}, "mode": map[string]any{"type": "string", "enum": []string{"aggregated", "disaggregated"}}, "routing": map[string]any{"type": "string", "enum": []string{"direct", "kv-aware"}}, "worker": ref("ServingPool"), "prefill": ref("ServingPool"), "decode": ref("ServingPool"), "autoscaling": map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{"owner": map[string]any{"type": "string", "enum": []string{"disabled", "dynamo-planner", "external"}}, "min": map[string]any{"type": "integer", "minimum": 0, "maximum": 10000}, "max": map[string]any{"type": "integer", "minimum": 0, "maximum": 10000}}}, "cache": map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{"backend": map[string]any{"type": "string", "enum": []string{"none", "kvbm", "lmcache", "hicache"}}, "host_gib": map[string]any{"type": "integer", "minimum": 0}, "disk_gib": map[string]any{"type": "integer", "minimum": 0}, "memory_gib": map[string]any{"type": "integer", "minimum": 0}, "storage_claim": map[string]any{"type": "string"}, "configuration_ref": map[string]any{"type": "string"}, "metrics": map[string]any{"type": "boolean"}}}}},
		"DeploymentCreate":              map[string]any{"type": "object", "additionalProperties": false, "required": []string{"name", "model", "cloud", "gpu"}, "properties": map[string]any{"name": map[string]any{"type": "string"}, "endpoint_name": map[string]any{"type": "string", "description": "Stable application endpoint alias. Defaults to the deployment name.", "pattern": `^[a-z0-9](?:[a-z0-9._-]{0,62}[a-z0-9])?$`}, "model": map[string]any{"type": "string", "description": "Hugging Face OWNER/NAME, or the s3:// or gs:// location of weights imported into this workspace (served from the worker's verified local copy under this name)."}, "runtime": map[string]any{"type": "string", "default": "vllm", "enum": []string{"vllm", "sglang", "custom-oci"}}, "cloud": map[string]any{"type": "string"}, "provider_adapter": map[string]any{"type": "string", "description": "Exact provider profile for this immutable revision; omit only when the cloud/runtime default is unambiguous."}, "compute_connection_id": map[string]any{"type": "string", "description": "Verified tenant-owned compute connection. Required for provider-account deployments unless the selected provider reports workspace_owned."}, "compute_mode": map[string]any{"type": "string", "enum": []string{"elastic", "serverless"}}, "billing_mode": map[string]any{"type": "string", "default": "provider_account", "enum": []string{"provider_account", "customer_wallet"}}, "managed_runtime_seconds": map[string]any{"type": "integer", "minimum": 900, "maximum": 86400, "multipleOf": 60}, "gpu": map[string]any{"type": "string"}, "gpu_count": map[string]any{"type": "integer", "minimum": 1, "maximum": 1024, "default": 1, "description": "Accelerators allocated to each runtime replica."}, "region": map[string]any{"type": "string"}, "port": map[string]any{"type": "integer", "minimum": 1, "maximum": 65535}, "min_replicas": map[string]any{"type": "integer", "minimum": 0}, "max_replicas": map[string]any{"type": "integer", "minimum": 0}, "runtime_version": map[string]any{"type": "string", "description": "Engine release. Built-in runtimes default to the current pinned release (vLLM 0.34.0, SGLang 0.5.23); vLLM 0.22.1 and SGLang 0.5.12 are kept only for revisions that already record them. A release without a pinned image is rejected for an elastic deployment that uses the built-in image; serverless and Dynamo deployments record the operator image's release."}, "runtime_args": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}, "runtime_env": map[string]any{"type": "object", "maxProperties": 8, "additionalProperties": map[string]any{"type": "string"}, "description": "Reviewed engine environment switches for the runtime's pinned image on the GPU's platform: VLLM_ROCM_USE_AITER (0 or 1) for vLLM 0.34.0 and 0.22.1 on AMD Instinct MI300X, MI325X, MI350X, and MI355X, and VLLM_USE_RUST_FRONTEND (0 or 1) for vLLM 0.34.0 on NVIDIA GPUs. Any other name or value is rejected, and adapters that cannot pass it refuse the deployment before provisioning. Never put credentials here."}, "workload": ref("RuntimeWorkload"), "serving": ref("ServingTopology"), "model_revision": map[string]any{"type": "string", "description": "Hugging Face branch, tag, or commit; for an imported s3:// or gs:// model, the sha256 manifest digest of its import."}, "model_secret_reference_id": map[string]any{"type": "string", "description": "Workspace secret with the Hugging Face token for a private or gated model. The provider delivers it natively: a RunPod secret in the account that runs the Pod (sealed), a Kubernetes secretKeyRef (kubernetes), or a Secrets Manager ARN read by the instance profile (aws-secrets-manager)."}, "model_adapters": map[string]any{"type": "array", "maxItems": 1, "items": ref("ModelAdapter"), "description": "LoRA adapter served on the model with the vllm or sglang runtime. LoRA flags come from here, never from runtime_args."}, "kernel_configs": map[string]any{"allOf": []map[string]any{ref("KernelConfigSet")}, "description": "The engine's own MoE kernel tuned for this GPU and workload, as files the engine reads at start. Only for the engine version and GPU the set was tuned for, on the pinned image; Kubernetes delivers it and other adapters refuse the deployment before provisioning."}}},
		"ComputeConnection":             map[string]any{"type": "object", "additionalProperties": false, "required": []string{"id", "name", "provider", "adapter", "status", "verified_at", "created_at", "updated_at"}, "properties": map[string]any{"id": map[string]any{"type": "string"}, "name": map[string]any{"type": "string"}, "provider": map[string]any{"type": "string", "enum": []string{"runpod", "aws"}}, "adapter": map[string]any{"type": "string", "enum": []string{"runpod-pods", "aws-ec2"}}, "status": map[string]any{"type": "string", "enum": []string{"verified", "revoked"}}, "verified_at": map[string]any{"type": "string", "format": "date-time"}, "created_at": map[string]any{"type": "string", "format": "date-time"}, "updated_at": map[string]any{"type": "string", "format": "date-time"}}},
		"ComputeConnectionCreate":       map[string]any{"type": "object", "additionalProperties": false, "required": []string{"name", "provider"}, "description": "RunPod connects with credential. AWS connects with role_arn and region and never takes a key: the external ID is this workspace's, from getAWSConnectionSetup. An AWS role that fails a check is refused with verification_failed (HTTP 422) and the checks under verification.", "properties": map[string]any{"name": map[string]any{"type": "string", "minLength": 1, "maxLength": 64, "description": "Human-readable connection name. It is normalized to lowercase and may contain letters, numbers, dots, underscores, and hyphens."}, "provider": map[string]any{"type": "string", "enum": []string{"runpod", "aws"}}, "credential": map[string]any{"type": "string", "minLength": 16, "maxLength": 4096, "writeOnly": true, "description": "RunPod only. Write-only provider API key. The plaintext value is never returned."}, "role_arn": map[string]any{"type": "string", "pattern": "^arn:aws:iam::[0-9]{12}:role/.+$", "description": "AWS only. The RoleArn output of the InferCrane CloudFormation stack."}, "region": map[string]any{"type": "string", "pattern": "^[a-z]{2}(-gov)?-[a-z]+-[0-9]$", "description": "AWS only. The region GPU servers would run in."}, "subnet_ids": map[string]any{"type": "array", "maxItems": 16, "items": map[string]any{"type": "string", "pattern": "^subnet-[0-9a-f]{8,17}$"}, "description": "AWS only. Subnets to launch into; the account's default VPC when empty."}, "security_group_ids": map[string]any{"type": "array", "maxItems": 5, "items": map[string]any{"type": "string", "pattern": "^sg-[0-9a-f]{8,17}$"}, "description": "AWS only. Security groups for GPU servers."}}},
		"ComputeConnectionEnvelope":     map[string]any{"type": "object", "additionalProperties": false, "required": []string{"connection"}, "properties": map[string]any{"connection": ref("ComputeConnection"), "verification": ref("AWSVerification")}},
		"ComputeConnectionVerification": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"connection", "verification"}, "properties": map[string]any{"connection": ref("ComputeConnection"), "verification": ref("AWSVerification")}},
		"AWSConnectionSetup":            map[string]any{"type": "object", "additionalProperties": false, "required": []string{"state"}, "properties": map[string]any{"state": map[string]any{"type": "string", "enum": []string{"ready", "unavailable"}}, "reason": map[string]any{"type": "string", "description": "Why AWS cannot be connected on this control plane, when unavailable."}, "external_id": map[string]any{"type": "string", "description": "This workspace's external ID. Derived by InferCrane, never chosen; the role refuses InferCrane without it."}, "principal_arn": map[string]any{"type": "string", "description": "The InferCrane identity the role trusts."}, "template_url": map[string]any{"type": "string", "format": "uri"}, "region": map[string]any{"type": "string"}, "stack_name": map[string]any{"type": "string"}, "quick_create_url": map[string]any{"type": "string", "format": "uri", "description": "Opens CloudFormation with the template and both parameters filled in."}}},
		"AWSVerification":               map[string]any{"type": "object", "additionalProperties": false, "required": []string{"verified", "region", "checks", "checked_at", "limitations"}, "properties": map[string]any{"verified": map[string]any{"type": "boolean", "description": "True only when the role is assumable with the external ID, refuses without it, and may launch InferCrane-tagged EC2 instances."}, "account_id": map[string]any{"type": "string"}, "region": map[string]any{"type": "string"}, "checks": map[string]any{"type": "array", "items": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"name", "state", "message"}, "properties": map[string]any{"name": map[string]any{"type": "string", "enum": []string{"assume_role", "external_id_required", "account", "launch_permission", "gpu_quota", "gpu_quota_large", "gpu_offerings"}}, "state": map[string]any{"type": "string", "enum": []string{"passed", "failed", "warning", "unknown"}}, "message": map[string]any{"type": "string"}}}}, "quota_vcpus": map[string]any{"type": "object", "description": "On-demand vCPU quota by EC2 family (G, P); a family that could not be read is absent.", "additionalProperties": map[string]any{"type": "integer"}}, "gpus": map[string]any{"type": "array", "items": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"gpu", "instance_type", "vcpus", "quota_family", "offered", "quota", "capacity"}, "properties": map[string]any{"gpu": map[string]any{"type": "string"}, "instance_type": map[string]any{"type": "string"}, "vcpus": map[string]any{"type": "integer"}, "quota_family": map[string]any{"type": "string", "enum": []string{"G", "P"}}, "offered": map[string]any{"type": "string", "enum": []string{"offered", "not_offered", "unknown"}}, "zones": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}, "quota": map[string]any{"type": "string", "enum": []string{"enough", "too_low", "unknown"}}, "capacity": map[string]any{"type": "string", "enum": []string{"unknown"}, "description": "EC2 reports free capacity only at launch."}}}}, "checked_at": map[string]any{"type": "string", "format": "date-time"}, "limitations": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}}},
		"ComputeProvider":               map[string]any{"type": "object", "additionalProperties": false, "required": []string{"id", "label", "mode", "state", "billing_modes", "workspace_owned"}, "properties": map[string]any{"id": map[string]any{"type": "string"}, "label": map[string]any{"type": "string"}, "mode": map[string]any{"type": "string", "description": "How the control plane reaches this provider, for example BYOC, SkyPilot, or control-plane."}, "state": map[string]any{"type": "string", "description": "ready only when this control plane can create a billable resource; other values carry a reason."}, "reason": map[string]any{"type": "string"}, "billing_modes": map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": []string{"provider_account", "customer_wallet"}}}, "workspace_owned": map[string]any{"type": "boolean", "description": "Computed for the caller. True when the calling workspace may deploy and optimize on this ready provider with provider_account billing and no compute_connection_id, because it is the bootstrap operator or INFERCRANE_OPERATOR_COMPUTE_TENANTS grants it."}}},
		"ComputeProviderList":           map[string]any{"type": "object", "additionalProperties": false, "required": []string{"data"}, "properties": map[string]any{"data": map[string]any{"type": "array", "items": ref("ComputeProvider")}}},
		"ComputeConnectionList":         map[string]any{"type": "object", "additionalProperties": false, "required": []string{"data"}, "properties": map[string]any{"data": map[string]any{"type": "array", "items": ref("ComputeConnection")}}},
		"LaunchProbeRequest":            map[string]any{"type": "object", "additionalProperties": false, "required": []string{"provider", "gpu"}, "properties": map[string]any{"provider": map[string]any{"type": "string", "minLength": 1, "maxLength": 64}, "compute_connection_id": map[string]any{"type": "string", "description": "Verified tenant-owned compute connection used for this read-only probe."}, "region": map[string]any{"type": "string", "maxLength": 128}, "gpu": map[string]any{"type": "string", "minLength": 1, "maxLength": 128}, "gpu_count": map[string]any{"type": "integer", "minimum": 1, "maximum": 1024, "default": 1}}},
		"CatalogLaunchQuote":            map[string]any{"type": "object", "additionalProperties": false, "required": []string{"state", "provider", "gpu", "gpu_count", "hourly_usd", "limitations"}, "properties": map[string]any{"state": map[string]any{"type": "string", "enum": []string{"current", "unavailable"}}, "provider": map[string]any{"type": "string"}, "region": map[string]any{"type": "string"}, "gpu": map[string]any{"type": "string"}, "gpu_count": map[string]any{"type": "integer"}, "currency": map[string]any{"type": "string"}, "hourly_usd": nullableNumberSchema(), "cost_scope": map[string]any{"type": "string", "enum": []string{"instance_total"}}, "source": map[string]any{"type": "string"}, "observed_at": map[string]any{"type": "string", "format": "date-time"}, "valid_until": map[string]any{"type": "string", "format": "date-time"}, "limitations": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}}},
		"LaunchProbeEvidence":           map[string]any{"type": "object", "additionalProperties": false, "required": []string{"provider", "gpu", "gpu_count", "connection_state", "availability_state", "quota_state", "deployability", "source", "observed_at", "expires_at", "message"}, "properties": map[string]any{"provider": map[string]any{"type": "string"}, "region": map[string]any{"type": "string"}, "gpu": map[string]any{"type": "string"}, "gpu_count": map[string]any{"type": "integer"}, "connection_state": map[string]any{"type": "string", "enum": []string{"configured", "connection-required"}}, "availability_state": map[string]any{"type": "string", "enum": []string{"available", "constrained", "unavailable", "unknown"}}, "quota_state": map[string]any{"type": "string", "enum": []string{"available", "constrained", "unavailable", "unknown"}}, "deployability": map[string]any{"type": "string", "enum": []string{"available", "constrained", "unavailable", "unknown"}}, "source": map[string]any{"type": "string"}, "observed_at": map[string]any{"type": "string", "format": "date-time"}, "expires_at": map[string]any{"type": "string", "format": "date-time"}, "message": map[string]any{"type": "string"}, "limitations": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}}},
		"LaunchProbeEnvelope":           map[string]any{"type": "object", "additionalProperties": false, "required": []string{"request", "catalog_quote", "launch_evidence", "selection_boundary"}, "properties": map[string]any{"request": ref("LaunchProbeRequest"), "catalog_quote": ref("CatalogLaunchQuote"), "launch_evidence": ref("LaunchProbeEvidence"), "selection_boundary": map[string]any{"type": "string"}}},
		"ManagedDeploymentQuoteRequest": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"provider", "gpu", "gpu_count", "compute_mode", "runtime_seconds"}, "properties": map[string]any{
			"provider": map[string]any{"type": "string", "minLength": 1, "maxLength": 64}, "region": map[string]any{"type": "string", "maxLength": 128}, "gpu": map[string]any{"type": "string", "minLength": 1, "maxLength": 128}, "gpu_count": map[string]any{"type": "integer", "const": 1}, "compute_mode": map[string]any{"type": "string", "const": "elastic"}, "runtime_seconds": map[string]any{"type": "integer", "minimum": 900, "maximum": 86400, "multipleOf": 60},
		}},
		"ManagedDeploymentQuote": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"state", "provider", "gpu", "gpu_count", "currency", "retail_hourly_microusd", "reserved_microusd", "runtime_limit_seconds", "cleanup_allowance_seconds", "observed_at", "valid_until"}, "properties": map[string]any{
			"state": map[string]any{"type": "string", "const": "current"}, "provider": map[string]any{"type": "string"}, "region": map[string]any{"type": "string"}, "gpu": map[string]any{"type": "string"}, "gpu_count": map[string]any{"type": "integer", "const": 1}, "currency": map[string]any{"type": "string", "const": "USD"}, "retail_hourly_microusd": map[string]any{"type": "integer", "minimum": 1}, "reserved_microusd": map[string]any{"type": "integer", "minimum": 1}, "runtime_limit_seconds": map[string]any{"type": "integer", "minimum": 900, "maximum": 86400}, "cleanup_allowance_seconds": map[string]any{"type": "integer", "minimum": 60}, "observed_at": map[string]any{"type": "string", "format": "date-time"}, "valid_until": map[string]any{"type": "string", "format": "date-time"},
		}},
		"ManagedDeploymentQuoteEnvelope": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"quote", "wallet", "affordable", "shortfall_microusd", "funding_mode", "reservation_is_charge", "disclosure"}, "properties": map[string]any{
			"quote": ref("ManagedDeploymentQuote"), "wallet": ref("ManagedWallet"), "affordable": map[string]any{"type": "boolean"}, "shortfall_microusd": map[string]any{"type": "integer", "minimum": 0}, "funding_mode": map[string]any{"type": "string", "const": "prepaid"}, "reservation_is_charge": map[string]any{"type": "boolean", "const": false}, "disclosure": map[string]any{"type": "string"},
		}},
		"DeploymentSpec":                              map[string]any{"type": "object", "additionalProperties": false, "required": []string{"name", "model", "targets"}, "properties": map[string]any{"name": map[string]any{"type": "string"}, "endpoint_name": map[string]any{"type": "string", "description": "Stable application endpoint alias. Defaults to the deployment name.", "pattern": `^[a-z0-9](?:[a-z0-9._-]{0,62}[a-z0-9])?$`}, "model": map[string]any{"type": "string"}, "targets": map[string]any{"type": "array", "minItems": 1, "items": map[string]any{"type": "string"}}, "routing_strategy": map[string]any{"type": "string"}, "min_replicas": map[string]any{"type": "integer", "minimum": 0}, "max_replicas": map[string]any{"type": "integer", "minimum": 0}, "autoscaling_enabled": map[string]any{"type": "boolean"}}},
		"TargetCreate":                                map[string]any{"type": "object", "required": []string{"name", "url", "provider", "runtime"}, "properties": map[string]any{"name": map[string]any{"type": "string"}, "url": map[string]any{"type": "string", "format": "uri"}, "provider": map[string]any{"type": "string"}, "runtime": map[string]any{"type": "string"}, "upstream_model": map[string]any{"type": "string"}}},
		"ProviderConnectionCreate":                    map[string]any{"type": "object", "additionalProperties": false, "required": []string{"name", "adapter", "target", "secret_reference_id"}, "properties": map[string]any{"name": map[string]any{"type": "string"}, "adapter": map[string]any{"type": "string", "enum": []string{"openrouter", "openai-compatible-external", "modal", "runpod-serverless-api", "fly-io", "baseten", "fireworks"}}, "target": map[string]any{"type": "string"}, "secret_reference_id": map[string]any{"type": "string"}}},
		"ManagedWallet":                               map[string]any{"type": "object", "additionalProperties": false, "required": []string{"tenant_id", "currency", "balance_microusd", "reserved_microusd", "debt_microusd", "available_microusd", "updated_at"}, "properties": map[string]any{"tenant_id": map[string]any{"type": "string"}, "currency": map[string]any{"type": "string", "const": "USD"}, "balance_microusd": map[string]any{"type": "integer"}, "reserved_microusd": map[string]any{"type": "integer", "minimum": 0}, "debt_microusd": map[string]any{"type": "integer", "minimum": 0}, "available_microusd": map[string]any{"type": "integer"}, "updated_at": map[string]any{"type": "string", "format": "date-time"}}},
		"ManagedWalletEnvelope":                       map[string]any{"type": "object", "required": []string{"data", "funding_mode", "funding_available", "funding_provider", "checkout_amounts_microusd"}, "properties": map[string]any{"data": ref("ManagedWallet"), "funding_mode": map[string]any{"type": "string", "const": "prepaid"}, "funding_available": map[string]any{"type": "boolean"}, "funding_provider": map[string]any{"type": "string", "enum": []string{"", "stripe"}}, "checkout_amounts_microusd": map[string]any{"type": "array", "items": map[string]any{"type": "integer", "enum": []int64{10000000, 25000000, 50000000, 100000000, 250000000, 500000000}}}, "payment_collection": map[string]any{"type": "string"}, "credit_id": map[string]any{"type": "string"}, "payment_collected_by_infercrane": map[string]any{"type": "boolean"}}},
		"HostedModelAPIUsageSummary":                  hostedModelAPIUsageSummarySchema(),
		"HostedModelAPIUsageModel":                    map[string]any{"type": "object", "additionalProperties": false, "required": []string{"product_id", "latest_request_at", "usage"}, "properties": map[string]any{"product_id": map[string]any{"type": "string"}, "latest_request_at": map[string]any{"type": "string", "format": "date-time"}, "usage": ref("HostedModelAPIUsageSummary")}},
		"HostedModelAPIUsageBucket":                   map[string]any{"type": "object", "additionalProperties": false, "required": []string{"started_at", "usage"}, "properties": map[string]any{"started_at": map[string]any{"type": "string", "format": "date-time"}, "usage": ref("HostedModelAPIUsageSummary")}},
		"HostedModelAPIUsageEvidence":                 hostedModelAPIUsageEvidenceSchema(),
		"HostedModelAPIUsage":                         hostedModelAPIUsageSchema(),
		"ManagedCheckoutRequest":                      map[string]any{"type": "object", "additionalProperties": false, "required": []string{"amount_microusd"}, "properties": map[string]any{"amount_microusd": map[string]any{"type": "integer", "enum": []int64{10000000, 25000000, 50000000, 100000000, 250000000, 500000000}}}},
		"ManagedCheckoutSession":                      map[string]any{"type": "object", "additionalProperties": false, "required": []string{"funding_intent_id", "provider", "provider_id", "url", "amount_microusd", "currency", "expires_at"}, "properties": map[string]any{"funding_intent_id": map[string]any{"type": "string", "pattern": `^funding_[a-f0-9]{32}$`}, "provider": map[string]any{"type": "string", "const": "stripe"}, "provider_id": map[string]any{"type": "string", "minLength": 1}, "url": map[string]any{"type": "string", "format": "uri"}, "amount_microusd": map[string]any{"type": "integer", "minimum": 1}, "currency": map[string]any{"type": "string", "const": "USD"}, "expires_at": map[string]any{"type": "string", "format": "date-time"}}},
		"ManagedCheckoutEnvelope":                     map[string]any{"type": "object", "additionalProperties": false, "required": []string{"checkout", "balance_changed", "credit_authority"}, "properties": map[string]any{"checkout": ref("ManagedCheckoutSession"), "balance_changed": map[string]any{"type": "boolean", "const": false}, "credit_authority": map[string]any{"type": "string", "const": "verified_provider_webhook"}}},
		"ManagedPaymentWebhookResponse":               map[string]any{"type": "object", "additionalProperties": false, "required": []string{"received", "status", "credit_applied"}, "properties": map[string]any{"received": map[string]any{"type": "boolean", "const": true}, "status": map[string]any{"type": "string", "enum": []string{"ignored", "applied"}}, "credit_applied": map[string]any{"type": "boolean"}}},
		"ManagedWalletCredit":                         map[string]any{"type": "object", "additionalProperties": false, "required": []string{"tenant_id", "amount_microusd", "description"}, "properties": map[string]any{"tenant_id": map[string]any{"type": "string", "minLength": 1}, "amount_microusd": map[string]any{"type": "integer", "minimum": 1}, "description": map[string]any{"type": "string", "minLength": 1, "maxLength": 255}}},
		"ManagedWalletLedgerEntry":                    map[string]any{"type": "object", "additionalProperties": false, "required": []string{"id", "tenant_id", "kind", "currency", "amount_microusd", "description", "created_at"}, "properties": map[string]any{"id": map[string]any{"type": "string"}, "tenant_id": map[string]any{"type": "string"}, "reservation_id": map[string]any{"type": "string", "description": "The usage reservation a settlement closes. A hosted Model API settlement names a hosted reservation, prefixed model_usage_ (the same ID that GET /requests/{id} reports for the call); an external binding settlement names a managed usage reservation, prefixed usage_. The two come from different tables, so read the prefix, not only the presence of this field."}, "spend_reservation_id": map[string]any{"type": "string", "description": "The compute spend reservation a settlement closes, for managed deployments and sandboxes."}, "kind": map[string]any{"type": "string", "enum": []string{"credit", "settlement", "refund"}}, "currency": map[string]any{"type": "string", "const": "USD"}, "amount_microusd": map[string]any{"type": "integer"}, "description": map[string]any{"type": "string"}, "created_at": map[string]any{"type": "string", "format": "date-time"}}},
		"ManagedWalletLedgerList":                     map[string]any{"type": "object", "required": []string{"data"}, "properties": map[string]any{"data": map[string]any{"type": "array", "items": ref("ManagedWalletLedgerEntry")}, "content_recorded": map[string]any{"type": "boolean"}}},
		"ManagedUsageReservation":                     map[string]any{"type": "object", "additionalProperties": false, "required": []string{"id", "tenant_id", "binding_id", "supplier", "model", "reserved_microusd", "actual_microusd", "state", "resolution", "created_at", "updated_at"}, "properties": map[string]any{"id": map[string]any{"type": "string"}, "tenant_id": map[string]any{"type": "string"}, "binding_id": map[string]any{"type": "string"}, "supplier": map[string]any{"type": "string"}, "model": map[string]any{"type": "string"}, "reserved_microusd": map[string]any{"type": "integer", "minimum": 0}, "actual_microusd": map[string]any{"type": "integer", "minimum": 0}, "input_tokens": map[string]any{"type": "integer", "minimum": 0}, "output_tokens": map[string]any{"type": "integer", "minimum": 0}, "state": map[string]any{"type": "string", "enum": []string{"reserved", "settled", "released", "pending_reconciliation"}}, "resolution": map[string]any{"type": "string"}, "created_at": map[string]any{"type": "string", "format": "date-time"}, "updated_at": map[string]any{"type": "string", "format": "date-time"}}},
		"ManagedUsageReservationList":                 map[string]any{"type": "object", "required": []string{"data"}, "properties": map[string]any{"data": map[string]any{"type": "array", "items": ref("ManagedUsageReservation")}, "content_recorded": map[string]any{"type": "boolean"}}},
		"ManagedUsageReservationEnvelope":             map[string]any{"type": "object", "required": []string{"data"}, "properties": map[string]any{"data": ref("ManagedUsageReservation"), "content_recorded": map[string]any{"type": "boolean"}}},
		"ManagedUsageSettlement":                      map[string]any{"type": "object", "additionalProperties": false, "required": []string{"tenant_id", "input_tokens", "output_tokens"}, "properties": map[string]any{"tenant_id": map[string]any{"type": "string", "minLength": 1}, "input_tokens": map[string]any{"type": "integer", "minimum": 0}, "output_tokens": map[string]any{"type": "integer", "minimum": 0}}},
		"ManagedUsageRelease":                         map[string]any{"type": "object", "additionalProperties": false, "required": []string{"tenant_id", "reason"}, "properties": map[string]any{"tenant_id": map[string]any{"type": "string", "minLength": 1}, "reason": map[string]any{"type": "string", "minLength": 1, "maxLength": 255}}},
		"WorkspaceSuspension":                         map[string]any{"type": "object", "additionalProperties": false, "required": []string{"workspace_id", "reason", "suspended_by", "suspended_at"}, "properties": map[string]any{"workspace_id": map[string]any{"type": "string"}, "reason": map[string]any{"type": "string"}, "suspended_by": map[string]any{"type": "string"}, "suspended_at": map[string]any{"type": "string", "format": "date-time"}}},
		"WorkspaceSuspensionList":                     map[string]any{"type": "object", "additionalProperties": false, "required": []string{"data"}, "properties": map[string]any{"data": map[string]any{"type": "array", "items": ref("WorkspaceSuspension")}}},
		"WorkspaceSuspensionRequest":                  map[string]any{"type": "object", "additionalProperties": false, "required": []string{"reason"}, "properties": map[string]any{"reason": map[string]any{"type": "string", "minLength": 1, "maxLength": 400}}},
		"WorkspaceSuspensionEnvelope":                 map[string]any{"type": "object", "additionalProperties": false, "required": []string{"data", "created", "in_effect"}, "properties": map[string]any{"data": ref("WorkspaceSuspension"), "created": map[string]any{"type": "boolean"}, "in_effect": map[string]any{"type": "boolean"}}},
		"WorkspaceSuspensionLift":                     map[string]any{"type": "object", "additionalProperties": false, "required": []string{"workspace_id", "lifted", "in_effect"}, "properties": map[string]any{"workspace_id": map[string]any{"type": "string"}, "lifted": map[string]any{"type": "boolean"}, "in_effect": map[string]any{"type": "boolean"}}},
		"ModelAPIUsageHold":                           map[string]any{"type": "object", "additionalProperties": false, "required": []string{"id", "request_id", "customer_tenant_id", "product_id", "supplier", "state", "resolution", "reserved_microusd", "has_evidence", "created_at", "updated_at"}, "properties": map[string]any{"id": map[string]any{"type": "string"}, "request_id": map[string]any{"type": "string"}, "customer_tenant_id": map[string]any{"type": "string"}, "product_id": map[string]any{"type": "string"}, "supplier": map[string]any{"type": "string"}, "state": map[string]any{"type": "string", "enum": []string{"reserved", "transmitted", "response_started", "pending_reconciliation", "settled", "released"}}, "resolution": map[string]any{"type": "string"}, "reserved_microusd": map[string]any{"type": "integer"}, "actual_microusd": map[string]any{"type": "integer"}, "input_tokens": map[string]any{"type": "integer"}, "output_tokens": map[string]any{"type": "integer"}, "has_evidence": map[string]any{"type": "boolean"}, "transmitted_at": map[string]any{"type": "string", "format": "date-time"}, "response_started_at": map[string]any{"type": "string", "format": "date-time"}, "created_at": map[string]any{"type": "string", "format": "date-time"}, "updated_at": map[string]any{"type": "string", "format": "date-time"}}},
		"ModelAPIUsageHoldList":                       map[string]any{"type": "object", "additionalProperties": false, "required": []string{"data", "older_than_minutes"}, "properties": map[string]any{"data": map[string]any{"type": "array", "items": ref("ModelAPIUsageHold")}, "older_than_minutes": map[string]any{"type": "integer"}}},
		"ModelAPIUsageHoldEnvelope":                   map[string]any{"type": "object", "additionalProperties": false, "required": []string{"data"}, "properties": map[string]any{"data": ref("ModelAPIUsageHold")}},
		"ModelAPIUsageHoldResolutionRequest":          map[string]any{"type": "object", "additionalProperties": false, "required": []string{"action", "reason"}, "properties": map[string]any{"action": map[string]any{"type": "string", "enum": []string{"release", "settle"}}, "reason": map[string]any{"type": "string", "minLength": 1, "maxLength": 400}, "input_tokens": map[string]any{"type": "integer", "minimum": 0}, "cached_input_tokens": map[string]any{"type": "integer", "minimum": 0}, "output_tokens": map[string]any{"type": "integer", "minimum": 0}}},
		"ModelAPIUsageReconciliationEvidenceRequest":  map[string]any{"type": "object", "additionalProperties": false, "required": []string{"customer_tenant_id", "outcome", "evidence_reference", "observed_at"}, "properties": map[string]any{"customer_tenant_id": map[string]any{"type": "string", "minLength": 1}, "outcome": map[string]any{"type": "string", "enum": []string{"usage", "no_charge"}}, "supplier_request_id": map[string]any{"type": "string", "maxLength": 256}, "evidence_reference": map[string]any{"type": "string", "minLength": 1, "maxLength": 512}, "input_tokens": map[string]any{"type": "integer", "minimum": 0}, "cached_input_tokens": map[string]any{"type": "integer", "minimum": 0}, "output_tokens": map[string]any{"type": "integer", "minimum": 0}, "observed_at": map[string]any{"type": "string", "format": "date-time"}}},
		"ModelAPIUsageReconciliationEvidence":         map[string]any{"type": "object", "additionalProperties": false, "required": []string{"reservation_id", "customer_tenant_id", "supplier", "outcome", "authority", "evidence_reference", "recorded_by", "observed_at", "recorded_at"}, "properties": map[string]any{"reservation_id": map[string]any{"type": "string"}, "customer_tenant_id": map[string]any{"type": "string"}, "supplier": map[string]any{"type": "string"}, "supplier_request_id": map[string]any{"type": "string"}, "outcome": map[string]any{"type": "string", "enum": []string{"usage", "no_charge"}}, "authority": map[string]any{"type": "string", "enum": []string{"supplier_adapter", "operator_verified"}}, "evidence_reference": map[string]any{"type": "string"}, "recorded_by": map[string]any{"type": "string"}, "input_tokens": map[string]any{"type": "integer", "minimum": 0}, "cached_input_tokens": map[string]any{"type": "integer", "minimum": 0}, "output_tokens": map[string]any{"type": "integer", "minimum": 0}, "observed_at": map[string]any{"type": "string", "format": "date-time"}, "recorded_at": map[string]any{"type": "string", "format": "date-time"}}},
		"ModelAPIUsageReconciliationEvidenceEnvelope": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"data", "created", "reconciliation", "content_recorded"}, "properties": map[string]any{"data": ref("ModelAPIUsageReconciliationEvidence"), "created": map[string]any{"type": "boolean"}, "reconciliation": map[string]any{"type": "string", "const": "queued"}, "content_recorded": map[string]any{"type": "boolean", "const": false}}},
		"EnvironmentCreate":                           map[string]any{"type": "object", "additionalProperties": false, "required": []string{"name"}, "properties": map[string]any{"name": map[string]any{"type": "string"}, "policy": stringMap}},
		"EnvironmentPromotionRequest":                 map[string]any{"type": "object", "additionalProperties": false, "required": []string{"source_endpoint", "destination_endpoint", "idempotency_key"}, "properties": map[string]any{"source_endpoint": map[string]any{"type": "string", "minLength": 1}, "destination_endpoint": map[string]any{"type": "string", "minLength": 1}, "idempotency_key": map[string]any{"type": "string", "minLength": 1, "maxLength": 255}}},
		"LogicalModelCreate":                          map[string]any{"type": "object", "additionalProperties": false, "required": []string{"name"}, "properties": map[string]any{"name": map[string]any{"type": "string"}, "description": map[string]any{"type": "string", "maxLength": 4096}}},
		"EndpointCreate":                              map[string]any{"type": "object", "additionalProperties": false, "required": []string{"name", "logical_model", "environment"}, "properties": map[string]any{"name": map[string]any{"type": "string"}, "logical_model": map[string]any{"type": "string"}, "environment": map[string]any{"type": "string"}}},
		"EndpointAdoption":                            map[string]any{"type": "object", "additionalProperties": false, "required": []string{"name", "logical_model", "source", "ownership_mode", "runtime"}, "properties": map[string]any{"upstream_credential": map[string]any{"type": "string", "minLength": 1, "maxLength": 4096, "writeOnly": true, "description": "Write-only bearer token for the server, used for discovery and health checks. Requires discover. Stored encrypted with the tenant credential key; refused with upstream_credential_unavailable when none is configured."}, "name": map[string]any{"type": "string"}, "logical_model": map[string]any{"type": "string"}, "upstream_model": map[string]any{"type": "string"}, "url": map[string]any{"type": "string", "format": "uri", "description": "Required unless provider_connection supplies the private endpoint."}, "provider_connection": map[string]any{"type": "string", "description": "Tenant-scoped server-side credential and endpoint reference used for authenticated discovery."}, "source": map[string]any{"type": "string", "enum": []string{"vllm", "openai-compatible"}}, "ownership_mode": map[string]any{"type": "string", "enum": []string{"observe-only", "traffic-managed"}}, "runtime": map[string]any{"type": "string"}, "discover": map[string]any{"type": "boolean", "description": "Ask the control plane to verify /v1/models and resolve the selected model before adoption."}, "connector": map[string]any{"type": "string", "enum": []string{"auto", "vllm", "litellm", "openai-compatible"}}}},
		"MeasurementEvidence":                         measurementEvidenceSchema(),
		"MonitoringSummary":                           monitoringSummarySchema(),
		"MonitoringBucket":                            monitoringBucketSchema(),
		"MonitoringBreakdown":                         monitoringBreakdownSchema(),
		"MonitoringEvent":                             monitoringEventSchema(),
		"MonitoringEvidence":                          monitoringEvidenceSchema(),
		"AdmissionMonitoring":                         map[string]any{"type": "object", "additionalProperties": false, "required": []string{"capacity_state", "scope", "instance_id", "active", "waiting", "max_concurrent", "max_queue_depth", "rejected", "queue_timeouts", "observed_at"}, "properties": map[string]any{"capacity_state": map[string]any{"type": "string", "enum": []string{"accepting", "queueing", "saturated"}}, "scope": map[string]any{"type": "string", "enum": []string{"gateway_instance"}}, "instance_id": map[string]any{"type": "string"}, "active": map[string]any{"type": "integer", "minimum": 0}, "waiting": map[string]any{"type": "integer", "minimum": 0}, "max_concurrent": map[string]any{"type": "integer", "minimum": 1}, "max_queue_depth": map[string]any{"type": "integer", "minimum": 0}, "rejected": map[string]any{"type": "integer", "minimum": 0}, "queue_timeouts": map[string]any{"type": "integer", "minimum": 0}, "observed_at": map[string]any{"type": "string", "format": "date-time"}}},
		"EndpointMonitoring":                          map[string]any{"type": "object", "additionalProperties": false, "required": []string{"endpoint", "logical_model", "environment", "window_start", "window_end", "bucket_seconds", "summary", "series", "breakdowns", "events", "evidence"}, "properties": map[string]any{"endpoint": map[string]any{"type": "string"}, "logical_model": map[string]any{"type": "string"}, "environment": map[string]any{"type": "string"}, "window_start": map[string]any{"type": "string", "format": "date-time"}, "window_end": map[string]any{"type": "string", "format": "date-time"}, "bucket_seconds": map[string]any{"type": "integer", "minimum": 60}, "summary": ref("MonitoringSummary"), "series": map[string]any{"type": "array", "maxItems": 500, "items": ref("MonitoringBucket")}, "breakdowns": map[string]any{"type": "array", "maxItems": 50, "items": ref("MonitoringBreakdown")}, "events": map[string]any{"type": "array", "maxItems": 200, "items": ref("MonitoringEvent")}, "evidence": ref("MonitoringEvidence"), "admission": ref("AdmissionMonitoring")}},
		"OperationalMeasurementValue":                 map[string]any{"type": "object", "additionalProperties": false, "required": []string{"name", "value", "unit", "sample_count"}, "properties": map[string]any{"name": map[string]any{"type": "string", "pattern": "^[a-z][a-z0-9_]{0,63}$"}, "value": map[string]any{"type": "number"}, "unit": map[string]any{"type": "string", "pattern": "^[a-z][a-z0-9_]{0,63}$"}, "sample_count": map[string]any{"type": "integer", "minimum": 1}}},
		"OperationalMeasurementIngest":                map[string]any{"type": "object", "additionalProperties": false, "required": []string{"source", "evidence_class", "observed_at", "valid_until", "measurements"}, "properties": map[string]any{"source": map[string]any{"type": "string", "minLength": 1, "maxLength": 128}, "evidence_class": map[string]any{"type": "string", "enum": []string{"measured", "provider_reported"}}, "replica_id": map[string]any{"type": "string", "maxLength": 255}, "observed_at": map[string]any{"type": "string", "format": "date-time"}, "valid_until": map[string]any{"type": "string", "format": "date-time"}, "measurements": map[string]any{"type": "array", "minItems": 1, "maxItems": 32, "items": ref("OperationalMeasurementValue")}}},
		"TrafficObservation": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"source_request_id", "started_at", "latency_ms", "status_code", "operation", "streaming"}, "properties": map[string]any{
			"source_request_id": map[string]any{"type": "string", "minLength": 1, "maxLength": 255}, "started_at": map[string]any{"type": "string", "format": "date-time"}, "latency_ms": map[string]any{"type": "number", "minimum": 0, "maximum": 86400000}, "ttft_ms": map[string]any{"type": "number", "minimum": 0, "maximum": 86400000}, "queue_ms": map[string]any{"type": "number", "minimum": 0, "maximum": 86400000}, "generation_ms": map[string]any{"type": "number", "minimum": 0, "maximum": 86400000}, "input_tokens": map[string]any{"type": "integer", "minimum": 0, "maximum": 10000000}, "output_tokens": map[string]any{"type": "integer", "minimum": 0, "maximum": 10000000}, "cached_input_tokens": map[string]any{"type": "integer", "minimum": 0, "maximum": 10000000, "description": "Part of input_tokens served from the upstream's prompt cache."}, "status_code": map[string]any{"type": "integer", "minimum": 100, "maximum": 599}, "operation": map[string]any{"type": "string", "minLength": 1, "maxLength": 64}, "provider": map[string]any{"type": "string", "maxLength": 255}, "runtime": map[string]any{"type": "string", "maxLength": 255}, "request_model": map[string]any{"type": "string", "maxLength": 255}, "response_model": map[string]any{"type": "string", "maxLength": 255}, "semantic_convention_schema": map[string]any{"type": "string", "maxLength": 255}, "streaming": map[string]any{"type": "boolean"}, "retry_count": map[string]any{"type": "integer", "minimum": 0, "maximum": 100}, "error_type": map[string]any{"type": "string", "maxLength": 255}, "session_id_hash": map[string]any{"type": "string", "pattern": "^[a-fA-F0-9]{64}$"}, "parent_session_id_hash": map[string]any{"type": "string", "pattern": "^[a-fA-F0-9]{64}$"}, "shared_prefix_hash": map[string]any{"type": "string", "pattern": "^[a-fA-F0-9]{64}$"}, "tool_pause_ms": map[string]any{"type": "number", "minimum": 0, "maximum": 86400000},
		}},
		"TrafficObservationImport":       map[string]any{"type": "object", "additionalProperties": false, "required": []string{"source", "schema_version", "observations"}, "properties": map[string]any{"source": map[string]any{"type": "string", "enum": []string{"opentelemetry", "datadog", "baseten", "fireworks", "openai", "anthropic", "custom"}}, "schema_version": map[string]any{"type": "string", "const": "infercrane.traffic-observations/v1"}, "binding": map[string]any{"type": "string", "maxLength": 128, "description": "Endpoint imports only: the binding the requests went to, such as a closed API's external binding."}, "observations": map[string]any{"type": "array", "minItems": 1, "maxItems": 1000, "items": ref("TrafficObservation")}}},
		"EndpointReplayCaptureRequest":   map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{"binding": map[string]any{"type": "string", "maxLength": 128, "description": "Capture only this binding's requests, such as the closed API's external binding."}, "window_seconds": map[string]any{"type": "integer", "minimum": 1, "maximum": 2592000, "default": 86400}, "max_requests": map[string]any{"type": "integer", "minimum": 1, "maximum": 10000, "default": 1000}}},
		"BindingRateCard":                map[string]any{"type": "object", "additionalProperties": false, "required": []string{"authority", "currency", "input_microusd_per_million", "output_microusd_per_million", "valid_until"}, "properties": map[string]any{"authority": map[string]any{"type": "string", "enum": []string{"list_price", "contract"}, "description": "list_price is the supplier's published price; contract is your own negotiated price."}, "currency": map[string]any{"type": "string", "const": "USD"}, "input_microusd_per_million": map[string]any{"type": "integer", "minimum": 0}, "cached_input_microusd_per_million": map[string]any{"type": "integer", "minimum": 0, "description": "Price of input served from the prompt cache; uncached input price when absent."}, "output_microusd_per_million": map[string]any{"type": "integer", "minimum": 0}, "source": map[string]any{"type": "string", "maxLength": 512}, "valid_until": map[string]any{"type": "string", "format": "date-time", "description": "After this time the rate card prices nothing and cost is unknown."}}},
		"EndpointMigrationStep":          map[string]any{"type": "object", "additionalProperties": false, "required": []string{"step"}, "properties": map[string]any{"step": map[string]any{"type": "string", "enum": []string{"canary", "primary", "rollback", "finish", "abandon"}, "description": "canary, primary (the baseline as fallback), and rollback (the baseline alone) apply to any baseline. finish (the owned deployment alone; rollback ends) and abandon (the baseline alone if it is ready, otherwise the owned deployment alone on its PASS verdict) apply to a deployment baseline only. From primary, abandon while the baseline cannot serve is refused with migration_abandon_would_commit (HTTP 409), and nothing changes: finish commits to the new model."}, "verdict_id": map[string]any{"type": "string", "description": "The signed PASS migration verdict a canary rests on; primary uses the canary's when omitted. A PASS that a BLOCK or UNKNOWN for the same run and revision supersedes is refused by Release Guard with reason migration_verdict_superseded, in the usual 409 migration body."}, "expected_plan_id": map[string]any{"type": "string", "minLength": 1, "maxLength": 255, "description": "The active serving plan the caller decided from (the endpoint's active_serving_plan_id). When the endpoint serves another, the step is refused with migration_plan_changed (HTTP 409) and nothing changes; a step that another step overtook is refused the same way. Plans are reused by their content, so the same stage reached again has the same id: the field stops a page rendered at another stage (primary, say) from acting on a canary, and it does not cover the models' readiness. Omitted, the step is taken against the plan the endpoint serves when it is read; sent empty, it is refused (HTTP 422). Requires a control plane with this field: an older one refuses the unknown field (HTTP 400)."}, "canary_basis_points": map[string]any{"type": "integer", "minimum": 1, "maximum": 500, "default": 500, "description": "Share of traffic the canary sends to the owned deployment, in basis points (500 = 5%)."}, "window_seconds": map[string]any{"type": "integer", "minimum": 60, "maximum": 2592000, "default": 3600, "description": "Release Guard window for the per-binding comparison."}}},
		"CostEvidenceValue":              map[string]any{"type": "object", "additionalProperties": false, "required": []string{"scope", "resource", "billing_unit", "amount", "window_start", "window_end"}, "properties": map[string]any{"scope": map[string]any{"type": "string", "minLength": 1, "maxLength": 255}, "resource": map[string]any{"type": "string", "minLength": 1, "maxLength": 255}, "billing_unit": map[string]any{"type": "string", "enum": []string{"hour"}}, "amount": map[string]any{"type": "number", "minimum": 0}, "window_start": map[string]any{"type": "string", "format": "date-time"}, "window_end": map[string]any{"type": "string", "format": "date-time"}}},
		"CostEvidenceIngest":             map[string]any{"type": "object", "additionalProperties": false, "required": []string{"source", "currency", "evidence_class", "observed_at", "valid_until", "allocations"}, "properties": map[string]any{"source": map[string]any{"type": "string", "minLength": 1, "maxLength": 255}, "currency": map[string]any{"type": "string", "pattern": "^[A-Z]{3}$"}, "evidence_class": map[string]any{"type": "string", "enum": []string{"measured"}, "description": "Tenant-imported cost evidence is measured. Provider-reported authority is assigned only by provider adapters."}, "observed_at": map[string]any{"type": "string", "format": "date-time"}, "valid_until": map[string]any{"type": "string", "format": "date-time"}, "allocations": map[string]any{"type": "array", "minItems": 1, "maxItems": 128, "items": ref("CostEvidenceValue")}}},
		"AdoptionOwnership":              map[string]any{"type": "object", "additionalProperties": false, "required": []string{"ownership_mode"}, "properties": map[string]any{"ownership_mode": map[string]any{"type": "string", "enum": []string{"traffic-managed", "agent-managed", "observe-only"}, "description": "agent-managed needs a server an InferCrane agent owns and sets the endpoint's residency to customer-cloud; observe-only is allowed only from agent-managed."}}},
		"EndpointResidency":              map[string]any{"type": "object", "additionalProperties": false, "required": []string{"residency"}, "properties": map[string]any{"residency": map[string]any{"type": "string", "enum": []string{"any", "customer-cloud"}}}},
		"AlertPolicyCreate":              map[string]any{"type": "object", "additionalProperties": false, "required": []string{"name", "webhook_url", "secret_reference_id"}, "properties": map[string]any{"name": map[string]any{"type": "string"}, "webhook_url": map[string]any{"type": "string", "format": "uri", "pattern": "^https://"}, "secret_reference_id": map[string]any{"type": "string"}, "minimum_severity": map[string]any{"type": "string", "enum": []string{"info", "warning", "critical"}}, "enabled": map[string]any{"type": "boolean"}, "max_attempts": map[string]any{"type": "integer", "minimum": 1, "maximum": 5}}},
		"AdmissionPolicy":                map[string]any{"type": "object", "additionalProperties": false, "required": []string{"max_concurrency", "max_queue_depth", "queue_timeout_ms", "request_timeout_ms", "max_request_bytes", "max_output_tokens", "allowed_priorities", "retry_budget", "enabled"}, "properties": map[string]any{"max_concurrency": map[string]any{"type": "integer", "minimum": 1, "maximum": 10000}, "max_queue_depth": map[string]any{"type": "integer", "minimum": 0, "maximum": 100000}, "queue_timeout_ms": map[string]any{"type": "integer", "minimum": 1, "maximum": 300000}, "request_timeout_ms": map[string]any{"type": "integer", "minimum": 1000, "maximum": 3600000, "description": "Absolute end-to-end deadline from gateway arrival through admission, retries, and response streaming."}, "max_request_bytes": map[string]any{"type": "integer", "minimum": 1024, "maximum": 16777216}, "max_output_tokens": map[string]any{"type": "integer", "minimum": 1, "maximum": 1048576}, "allowed_priorities": map[string]any{"type": "array", "minItems": 1, "maxItems": 3, "uniqueItems": true, "items": map[string]any{"type": "string", "enum": []string{"low", "normal", "high"}}}, "retry_budget": map[string]any{"type": "integer", "minimum": 0, "maximum": 3}, "enabled": map[string]any{"type": "boolean"}}},
		"AsyncInferenceSubmit":           map[string]any{"type": "object", "additionalProperties": false, "required": []string{"input", "idempotency_key", "store_encrypted_content"}, "properties": map[string]any{"protocol": map[string]any{"type": "string", "enum": []string{"chat", "responses", "embeddings", "completions", "batch"}, "default": "chat"}, "input": map[string]any{"type": "object", "description": "Protocol-native request body; encrypted before persistence."}, "idempotency_key": map[string]any{"type": "string", "minLength": 1, "maxLength": 255}, "priority": map[string]any{"type": "integer", "minimum": -100, "maximum": 100}, "execution_deadline_seconds": map[string]any{"type": "integer", "minimum": 1, "maximum": 86400}, "retention_seconds": map[string]any{"type": "integer", "minimum": 2, "maximum": 604800}, "webhook_url": map[string]any{"type": "string", "format": "uri", "pattern": "^https://"}, "webhook_secret_reference_id": map[string]any{"type": "string"}, "store_encrypted_content": map[string]any{"type": "boolean", "const": true}}},
		"EndpointBindingCreate":          map[string]any{"type": "object", "additionalProperties": false, "required": []string{"name", "kind", "ownership_mode"}, "properties": map[string]any{"name": map[string]any{"type": "string"}, "kind": map[string]any{"type": "string", "enum": []string{"deployment", "external"}}, "ownership_mode": map[string]any{"type": "string", "enum": []string{"observe-only", "traffic-managed", "lifecycle-managed"}}, "deployment": map[string]any{"type": "string"}, "target": map[string]any{"type": "string"}, "provider_connection": map[string]any{"type": "string"}, "config": stringMap}},
		"ServingPlanCreate":              map[string]any{"type": "object", "additionalProperties": false, "required": []string{"routing_policy", "bindings"}, "properties": map[string]any{"routing_policy": map[string]any{"type": "string", "enum": []string{"manual", "primary-fallback", "weighted"}}, "bindings": map[string]any{"type": "array", "minItems": 1, "maxItems": 32, "items": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"name", "priority", "weight"}, "properties": map[string]any{"name": map[string]any{"type": "string"}, "priority": map[string]any{"type": "integer", "minimum": 0}, "weight": map[string]any{"type": "integer", "minimum": 1, "maximum": 10000}}}}}},
		"EndpointReleaseGuardPolicy":     map[string]any{"type": "object", "additionalProperties": false, "required": []string{"enabled", "minimum_requests", "max_ttft_regression_percent", "max_latency_regression_percent", "max_error_rate_increase", "max_output_throughput_drop_percent", "require_compatibility_evidence"}, "properties": map[string]any{"enabled": map[string]any{"type": "boolean"}, "minimum_requests": map[string]any{"type": "integer", "minimum": 1, "maximum": 100000}, "max_ttft_regression_percent": map[string]any{"type": "number", "minimum": 0}, "max_latency_regression_percent": map[string]any{"type": "number", "minimum": 0}, "max_error_rate_increase": map[string]any{"type": "number", "minimum": 0, "maximum": 1}, "max_output_throughput_drop_percent": map[string]any{"type": "number", "minimum": 0}, "require_compatibility_evidence": map[string]any{"type": "boolean"}}},
		"ReleaseGuardPolicy":             map[string]any{"type": "object", "additionalProperties": false, "required": []string{"enabled", "minimum_requests", "require_compatibility_evidence", "require_synthetic_evidence", "require_quality_evidence"}, "properties": map[string]any{"enabled": map[string]any{"type": "boolean"}, "minimum_requests": map[string]any{"type": "integer", "minimum": 1}, "max_ttft_regression_percent": map[string]any{"type": "number", "minimum": 0}, "max_latency_regression_percent": map[string]any{"type": "number", "minimum": 0}, "max_error_rate_increase": map[string]any{"type": "number", "minimum": 0, "maximum": 1}, "max_output_throughput_drop_percent": map[string]any{"type": "number", "minimum": 0}, "require_compatibility_evidence": map[string]any{"type": "boolean"}, "require_synthetic_evidence": map[string]any{"type": "boolean"}, "max_cost_regression_percent": map[string]any{"type": "number", "minimum": 0}, "auto_rollback_enabled": map[string]any{"type": "boolean"}, "auto_rollback_window_seconds": map[string]any{"type": "integer", "minimum": 0}, "validation_max_requests": map[string]any{"type": "integer", "minimum": 1}, "validation_max_concurrency": map[string]any{"type": "integer", "minimum": 1}, "require_quality_evidence": map[string]any{"type": "boolean"}, "minimum_quality_score": map[string]any{"type": "number", "minimum": 0, "maximum": 1}, "max_quality_regression_percent": map[string]any{"type": "number", "minimum": 0, "maximum": 100}, "quality_watch_regression_percent": map[string]any{"type": "number", "minimum": 0, "maximum": 100, "description": "Per-eval drop above which a candidate is WATCH: promotable, with a recorded follow-up. Requires max_quality_regression_percent and must not exceed it."}}},
		"EndpointGuardEvaluationRequest": map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{"window_seconds": map[string]any{"type": "integer", "minimum": 1, "maximum": 2592000}}},
		"SignedEvidenceEnvelope":         map[string]any{"type": "object", "additionalProperties": false, "required": []string{"payload", "digest", "signature", "public_key", "algorithm", "key_id"}, "properties": map[string]any{"payload": map[string]any{"type": "string", "description": "Canonical aggregate evidence JSON. Prompt and output content are not accepted by the v1 schema."}, "digest": map[string]any{"type": "string"}, "signature": map[string]any{"type": "string"}, "public_key": map[string]any{"type": "string"}, "algorithm": map[string]any{"type": "string", "enum": []string{"Ed25519-SHA256"}}, "key_id": map[string]any{"type": "string"}}},
		"BenchmarkRequest": map[string]any{"type": "object", "required": []string{"requests", "concurrency"}, "properties": map[string]any{
			"requests": map[string]any{"type": "integer", "minimum": 1, "maximum": 100000}, "concurrency": map[string]any{"type": "integer", "minimum": 1}, "input_tokens": map[string]any{"type": "integer", "minimum": 1, "maximum": 1000000, "default": 128}, "output_tokens": map[string]any{"type": "integer", "minimum": 1, "maximum": 1000000, "default": 32}, "random_seed": map[string]any{"type": "integer", "default": 17}, "runs": map[string]any{"type": "integer", "minimum": 1, "maximum": 10, "default": 1}, "warmup_requests": map[string]any{"type": "integer", "minimum": 0, "maximum": 100000, "default": 0}, "run_cooldown_seconds": map[string]any{"type": "integer", "minimum": 0, "maximum": 3600, "default": 0}, "arrival_pattern": map[string]any{"type": "string", "enum": []string{"constant", "poisson", "gamma"}}, "request_rate": map[string]any{"type": "number", "exclusiveMinimum": 0}, "revision": map[string]any{"type": "string"}, "streaming": map[string]any{"type": "boolean", "default": true},
			"profile": map[string]any{"type": "string", "enum": []string{"balanced", "buffered", "interactive", "long-context", "long-generation", "overload", "public-decode-heavy", "public-interactive", "public-long-prefill", "throughput"}}, "profile_version": map[string]any{"type": "string", "enum": []string{"benchmark-profile-v1"}},
			"ttft_slo_ms": map[string]any{"type": "number", "minimum": 0}, "tpot_slo_ms": map[string]any{"type": "number", "minimum": 0}, "latency_slo_ms": map[string]any{"type": "number", "minimum": 0},
		}},
		"ReplayCaptureRequest":            map[string]any{"type": "object", "properties": map[string]any{"window_seconds": map[string]any{"type": "integer", "minimum": 1, "maximum": 2592000, "default": 86400}, "max_requests": map[string]any{"type": "integer", "minimum": 1, "maximum": 10000, "default": 1000}}},
		"ArtifactCacheObservationRequest": map[string]any{"type": "object", "required": []string{"provider", "location", "state", "source"}, "properties": map[string]any{"provider": map[string]any{"type": "string"}, "region": map[string]any{"type": "string"}, "location": map[string]any{"type": "string"}, "state": map[string]any{"type": "string", "enum": []string{"present", "prefetching", "missing", "unknown"}}, "source": map[string]any{"type": "string"}, "evidence": map[string]any{"type": "object"}, "ttl_seconds": map[string]any{"type": "integer", "minimum": 1, "maximum": 86400, "default": 300}}},
		"ArtifactPrefetchRequest":         map[string]any{"type": "object", "required": []string{"provider", "location", "idempotency_key"}, "properties": map[string]any{"provider": map[string]any{"type": "string"}, "region": map[string]any{"type": "string"}, "location": map[string]any{"type": "string"}, "idempotency_key": map[string]any{"type": "string", "minLength": 1}}},
		"OptimizationProposalRequest": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"model_identity", "provider", "gpu"}, "properties": map[string]any{
			"model_identity": map[string]any{"type": "string", "minLength": 1, "maxLength": 256}, "model_revision": map[string]any{"type": "string", "pattern": "^([a-fA-F0-9]{40,64}|sha256:[a-f0-9]{64})$", "description": "Model commit, or the sha256 manifest digest of imported s3:// or gs:// weights."}, "model_adapters": map[string]any{"type": "array", "maxItems": 1, "items": ref("ModelAdapter"), "description": "LoRA adapter every candidate serves on the model. Checkpoint swaps are skipped because the adapter was trained on this checkpoint."}, "provider": map[string]any{"type": "string", "minLength": 1, "maxLength": 128}, "compute_connection_id": map[string]any{"type": "string", "maxLength": 255, "description": "Verified tenant compute connection used to derive and immutably bind the executable provider adapter."}, "region": map[string]any{"type": "string", "maxLength": 128}, "gpu": map[string]any{"type": "string", "minLength": 1, "maxLength": 128}, "gpu_count": map[string]any{"type": "integer", "minimum": 1, "maximum": 1024, "default": 1}, "runtimes": map[string]any{"type": "array", "maxItems": 16, "uniqueItems": true, "items": map[string]any{"type": "string", "minLength": 1, "maxLength": 64}}, "objective": map[string]any{"type": "string", "enum": []string{"interactive", "latency", "throughput", "cost-efficiency", "useful-output"}, "default": "interactive", "description": "useful-output ranks on output tokens per second of requests that met max_ttft_p95_ms as a per-request first-token limit (1000 ms when unset)."}, "workload_profile": map[string]any{"type": "string", "enum": []string{"balanced", "buffered", "interactive", "long-context", "long-generation", "overload", "public-decode-heavy", "public-interactive", "public-long-prefill", "throughput"}}, "max_ttft_p95_ms": map[string]any{"type": "number", "minimum": 0}, "max_tpot_p95_ms": map[string]any{"type": "number", "minimum": 0}, "max_error_rate": map[string]any{"type": "number", "minimum": 0, "maximum": 1}, "min_goodput": map[string]any{"type": "number", "minimum": 0}, "min_output_tokens_second": map[string]any{"type": "number", "minimum": 0}, "max_hourly_cost": map[string]any{"type": "number", "minimum": 0}, "include_simulated": map[string]any{"type": "boolean", "default": false}, "workload_source": map[string]any{"type": "string", "enum": []string{"reviewed_default", "public_prior", "customer_observed"}}, "workload_fingerprint": map[string]any{"type": "string", "maxLength": 256}, "target_concurrency": map[string]any{"type": "number", "exclusiveMinimum": 0, "description": "Observed or expected concurrent requests. A campaign measures at this load, rounded up to whole requests (1 to 512); without it, at the workload profile's concurrency."}, "max_candidates": map[string]any{"type": "integer", "minimum": 1, "maximum": 100, "default": 10}, "search": map[string]any{"type": "string", "enum": []string{"setups"}, "description": "Adds bounded, unmeasured setups to try ahead of the reviewed candidates."}, "model_features": map[string]any{"type": "array", "maxItems": 16, "uniqueItems": true, "items": map[string]any{"type": "string", "enum": []string{"fused_moe_fp8_block", "native_mtp"}}, "description": "Capabilities declared by the pinned model configuration: native_mtp (the model's own prediction head) and fused_moe_fp8_block (MoE layers on the engine's block-FP8 fused-MoE kernel). They gate techniques and experiments and are never performance evidence."}, "model_config_digest": map[string]any{"type": "string", "pattern": "^sha256:[a-fA-F0-9]{64}$", "description": "Digest of the pinned model configuration that declared model_features."}, "model_tokenizers": map[string]any{"type": "object", "maxProperties": 16, "additionalProperties": map[string]any{"type": "string", "pattern": "^sha256:[a-f0-9]{64}$"}, "description": "Recorded by the server, never taken from a client: the tokenizer digest of each model the setups serve, keyed MODEL@REVISION, when they serve more than one model. A divergence between two models is read only when both digests are recorded and equal; otherwise it is unknown."}, "quality_check": map[string]any{"type": "string", "enum": []string{"builtin", "customer_evidence"}, "default": "builtin", "description": "builtin runs InferCrane's answer check against the campaign control; customer_evidence waits for evidence the customer signs and attaches. Attached customer evidence wins in both modes."}, "max_model_len": map[string]any{"type": "integer", "minimum": 256, "maximum": 1048576, "description": "Context bound for untuned baselines of models outside the reviewed catalog. When Hugging Face metadata access is on and it is omitted, the server sets it to the length the model was checked for. Reviewed profiles keep their own arguments."}, "model_secret_reference_id": map[string]any{"type": "string", "maxLength": 255, "description": "Workspace secret with the Hugging Face token for a private or gated model. It checks a model outside the reviewed catalog and is delivered to every candidate's worker natively by the provider. The reference enters the proposal; the token never does."}, "declared_setup": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"engine", "version"}, "description": "What the server of the endpoint in diagnosis_endpoint runs, declared by its operator, when one InferCrane agent serves that endpoint and no deployment revision can be read: the plan starts from it, a run's copy is started from it, and the answer rules compare setups with it. Without it a run on an agent's endpoint makes every setup show its answers held.", "properties": map[string]any{"engine": map[string]any{"type": "string", "minLength": 1, "maxLength": 64}, "version": map[string]any{"type": "string", "minLength": 1, "maxLength": 64}, "args": map[string]any{"type": "array", "maxItems": 256, "items": map[string]any{"type": "string", "maxLength": 8192}}, "env": map[string]any{"type": "object", "maxProperties": 64, "additionalProperties": map[string]any{"type": "string"}}, "gpu": map[string]any{"type": "string", "maxLength": 128}, "gpu_count": map[string]any{"type": "integer", "minimum": 1, "maximum": 1024}}}, "diagnosis_endpoint": map[string]any{"type": "string", "minLength": 1, "maxLength": 255, "description": "Endpoint whose recorded diagnosis (readiness assessment over the last hour, engine metrics, and a GPU profile summary when one was captured in the last 7 days: kernel shares, plus the fired trace analysis findings with measured values and thresholds for a capture recorded with infercrane profile) chooses and orders the candidates. The proposal then holds the starting setup plus only setups a diagnosis rule chose; when no rule applies it holds the starting setup alone and diagnosis.needed_evidence says what to collect. The server reads the diagnosis; a client cannot supply one. The proposal records it in input.diagnosis and explains the order in diagnosis and each candidate's reason."}, "speculative_drafts": map[string]any{"type": "array", "maxItems": 2, "items": ref("SpeculativeDraft"), "description": "Drafts for exactly this model and commit: at most one trained on your traffic and one published. Needs diagnosis_endpoint. Each becomes a setup measured against the starting setup, beside the model's own prediction head and, when the starting setup speculates, no speculation. vLLM only."}, "quality_eval_set": map[string]any{"type": "string", "pattern": "^sha256:[a-f0-9]{64}$", "description": "Digest of an uploaded customer eval set that replaces the built-in prompts. Only with quality_check builtin. A migration needs a graded set (grading and expected answers, at least 30 prompts). It is read trimmed and in lower case, and anything other than sha256:<64 hex characters> is refused (invalid_quality_eval_set). A set registered in Data is refused past its expiry (quality_eval_set_expired), when it is registered for training only (quality_eval_set_training_only), and, for a migration or a model change, when its kind holds no graded answers (quality_eval_set_not_graded)."}, "kernel_configs": map[string]any{"allOf": []map[string]any{ref("KernelConfigSet")}, "description": "A tuned kernel set for this GPU and engine. The proposal adds the starting setup with it as one candidate, which the campaign measures against the same engine untuned and checks for answer quality; a set that does not fit the starting setup's engine version adds nothing and a warning says why."}, "migration": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"endpoint", "binding"}, "description": "Makes the campaign a migration Proof: the baseline is this endpoint's binding, a closed API behind an external binding or a deployment you already serve, and the setups are compared with it on cost, speed, and graded answer quality. A deployment baseline's cost is unknown. Needs workload_fingerprint from a trace captured on that endpoint.", "properties": map[string]any{"endpoint": map[string]any{"type": "string", "minLength": 1, "maxLength": 128}, "binding": map[string]any{"type": "string", "minLength": 1, "maxLength": 128}, "dialect": map[string]any{"type": "string", "enum": []string{"openai", "openai-compatible"}, "default": "openai-compatible", "description": "openai sends max_completion_tokens; both omit model-server-only fields."}, "max_quality_regression_percent": map[string]any{"type": "number", "exclusiveMinimum": 0, "maximum": 50, "default": 5, "description": "Largest graded-quality drop, at the upper bound of the paired-bootstrap interval, a setup may show and still pass."}}},
		}},
		"OptimizationCampaignCreate":       map[string]any{"type": "object", "additionalProperties": false, "required": []string{"proposal"}, "properties": map[string]any{"proposal": map[string]any{"type": "object", "description": "A complete infercrane.optimizer.proposal/v1 document whose normalized digest is revalidated by the server."}, "intent": map[string]any{"type": "string", "enum": []string{"new_endpoint", "evolve_endpoint"}, "default": "new_endpoint"}, "target_deployment": map[string]any{"type": "string", "description": "For an evolve_endpoint campaign: the stable deployment whose candidate revision will be compared. Name it or target_endpoint, not both."}, "target_endpoint": map[string]any{"type": "string", "description": "For an evolve_endpoint campaign on an endpoint one InferCrane agent serves: the agent measures every setup in the customer's cluster against the endpoint's own server, and only numbers come back. Name it or target_deployment, not both."}}},
		"OptimizationCampaignApproval":     map[string]any{"type": "object", "additionalProperties": false, "required": []string{"max_cost_usd", "expires_in_seconds"}, "properties": map[string]any{"max_cost_usd": map[string]any{"type": "number", "exclusiveMinimum": 0, "maximum": 1000000}, "expires_in_seconds": map[string]any{"type": "integer", "minimum": 60, "maximum": 86400}}},
		"OptimizationCampaignActivation":   map[string]any{"type": "object", "additionalProperties": false, "required": []string{"candidate_id"}, "properties": map[string]any{"candidate_id": map[string]any{"type": "string", "minLength": 1}}},
		"OptimizationCampaign":             optimizationCampaignSchema(),
		"QualityEvidenceList":              qualityEvidenceListSchema(),
		"QualityVerdicts":                  qualityVerdictsSchema(),
		"QualityEvalVerdict":               qualityEvalVerdictSchema(),
		"QualitySubject":                   map[string]any{"type": "object", "additionalProperties": false, "required": []string{"revision_id", "model"}, "properties": map[string]any{"revision_id": map[string]any{"type": "string"}, "model": map[string]any{"type": "string", "description": "Resolved immutable model identity, else the model the revision requested; empty when neither is recorded."}}},
		"OptimizationCampaignCandidate":    optimizationCampaignCandidateSchema(),
		"OptimizationCandidateTechnique":   optimizationCandidateTechniqueSchema(),
		"OptimizationCandidateMeasurement": optimizationCandidateMeasurementSchema(),
		"OptimizationRunProgress":          optimizationRunProgressSchema(),
		"OptimizationRunSpend":             optimizationRunSpendSchema(),
		"OptimizationCandidateReason":      optimizationCandidateReasonSchema(),
		"OptimizationDiagnosisPlan":        optimizationDiagnosisPlanSchema(),
		"OptimizationCandidateQuality":     optimizationCandidateQualitySchema(),
		"QualityEvalSetUpload":             qualityEvalSetUploadSchema(),
		"QualityEvalSetEnvelope":           map[string]any{"type": "object", "additionalProperties": false, "required": []string{"eval_set"}, "properties": map[string]any{"eval_set": ref("QualityEvalSet"), "created": map[string]any{"type": "boolean"}}},
		"QualityEvalSet":                   map[string]any{"type": "object", "additionalProperties": false, "required": []string{"digest", "name", "version", "prompt_count", "created_at"}, "properties": map[string]any{"digest": map[string]any{"type": "string", "pattern": "^sha256:[a-f0-9]{64}$"}, "name": map[string]any{"type": "string"}, "version": map[string]any{"type": "string"}, "prompt_count": map[string]any{"type": "integer", "minimum": 1, "maximum": 1000, "description": "Up to 200 prompts, or 1,000 items in a task set."}, "created_at": map[string]any{"type": "string", "format": "date-time"}}},
		"DatasetManifest":                  datasetManifestSchema(),
		"Dataset":                          map[string]any{"type": "object", "additionalProperties": false, "required": []string{"content_digest", "name", "kind", "records", "manifest", "registered_at", "expired", "stored_by_infercrane"}, "properties": map[string]any{"content_digest": map[string]any{"type": "string", "pattern": "^sha256:[a-f0-9]{64}$"}, "name": map[string]any{"type": "string"}, "kind": map[string]any{"type": "string", "enum": []string{"capture", "prompt_set", "pairs_set", "graded_eval_set", "task_set"}}, "records": map[string]any{"type": "integer", "minimum": 1}, "manifest": ref("DatasetManifest"), "registered_at": map[string]any{"type": "string", "format": "date-time"}, "expires_at": map[string]any{"type": "string", "format": "date-time"}, "expired": map[string]any{"type": "boolean"}, "stored_by_infercrane": map[string]any{"type": "boolean", "description": "True when an eval set with the same digest was uploaded, so InferCrane stores its text too."}}},
		"DatasetDeletion": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"removed", "still_referenced_by"}, "description": "What a delete with with_upload=true removed, and what still names the set. A set without an uploaded copy is refused with dataset_upload_not_found (HTTP 409) and nothing is removed.", "properties": map[string]any{
			"removed":             map[string]any{"type": "object", "additionalProperties": false, "required": []string{"registration", "uploaded_copy"}, "properties": map[string]any{"registration": map[string]any{"type": "boolean"}, "uploaded_copy": map[string]any{"type": "boolean"}}},
			"still_referenced_by": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"runs_awaiting_approval", "runs_in_progress", "stay_optimized_policies"}, "description": "Counts of what names the set in this workspace; each waits for its quality step until the set is uploaded again (optimization_quality_eval_set_pending). A finished run keeps its verdicts.", "properties": map[string]any{"runs_awaiting_approval": map[string]any{"type": "integer", "minimum": 0}, "runs_in_progress": map[string]any{"type": "integer", "minimum": 0, "description": "Approved, running, or ranked."}, "stay_optimized_policies": map[string]any{"type": "integer", "minimum": 0}}},
		}},
		"DatasetEnvelope":              map[string]any{"type": "object", "additionalProperties": false, "required": []string{"dataset"}, "properties": map[string]any{"dataset": ref("Dataset"), "created": map[string]any{"type": "boolean"}}},
		"DatasetList":                  map[string]any{"type": "object", "additionalProperties": false, "required": []string{"data"}, "properties": map[string]any{"data": map[string]any{"type": "array", "items": ref("Dataset")}}},
		"OptimizationCampaignEnvelope": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"campaign"}, "properties": map[string]any{"campaign": ref("OptimizationCampaign")}},

		"CLILoginStart":            map[string]any{"type": "object", "additionalProperties": false, "required": []string{"device_name", "client_os", "client_version"}, "properties": map[string]any{"device_name": map[string]any{"type": "string", "minLength": 1, "maxLength": 120}, "client_os": map[string]any{"type": "string", "minLength": 1, "maxLength": 64}, "client_version": map[string]any{"type": "string", "minLength": 1, "maxLength": 64}}},
		"CLILoginStartResponse":    map[string]any{"type": "object", "additionalProperties": false, "required": []string{"device_code", "user_code", "expires_at", "expires_in", "interval"}, "properties": map[string]any{"device_code": map[string]any{"type": "string", "description": "Secret the CLI polls with. Returned once; only its hash is stored."}, "user_code": map[string]any{"type": "string", "pattern": "^[BCDFGHJKLMNPQRSTVWXZ]{4}-[BCDFGHJKLMNPQRSTVWXZ]{4}$"}, "expires_at": map[string]any{"type": "string", "format": "date-time"}, "expires_in": map[string]any{"type": "integer", "minimum": 1}, "interval": map[string]any{"type": "integer", "minimum": 1}, "verification_uri": map[string]any{"type": "string", "format": "uri"}, "verification_uri_complete": map[string]any{"type": "string", "format": "uri"}}},
		"CLILoginExchangeRequest":  map[string]any{"type": "object", "additionalProperties": false, "required": []string{"device_code"}, "properties": map[string]any{"device_code": map[string]any{"type": "string", "minLength": 68, "maxLength": 68}}},
		"CLILoginExchangeResponse": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"status"}, "properties": map[string]any{"status": map[string]any{"type": "string", "enum": []string{"pending", "slow_down", "approved", "denied", "expired", "consumed"}}, "interval": map[string]any{"type": "integer", "minimum": 1}, "credential": map[string]any{"type": "string", "description": "Returned once, on the poll that consumes an approved sign-in."}, "principal": ref("Object"), "credential_cache_synchronized": map[string]any{"type": "boolean"}, "owner_name": map[string]any{"type": "string"}, "console_url": map[string]any{"type": "string", "format": "uri"}}},
		"CLILogin":                 map[string]any{"type": "object", "additionalProperties": false, "required": []string{"user_code", "device_name", "client_os", "client_version", "status", "created_at", "expires_at"}, "properties": map[string]any{"user_code": map[string]any{"type": "string"}, "device_name": map[string]any{"type": "string"}, "client_os": map[string]any{"type": "string"}, "client_version": map[string]any{"type": "string"}, "status": map[string]any{"type": "string", "enum": []string{"pending", "approved", "denied", "consumed", "expired"}}, "created_at": map[string]any{"type": "string", "format": "date-time"}, "expires_at": map[string]any{"type": "string", "format": "date-time"}, "decided_at": map[string]any{"type": "string", "format": "date-time"}, "decided_by": map[string]any{"type": "string"}}},
		"CLILoginEnvelope":         map[string]any{"type": "object", "additionalProperties": false, "required": []string{"login"}, "properties": map[string]any{"login": ref("CLILogin")}},
		"CLISession":               map[string]any{"type": "object", "additionalProperties": false, "required": []string{"id", "device_name", "client_os", "client_version", "owner_name", "created_at", "last_used_at", "expires_at", "current"}, "properties": map[string]any{"id": map[string]any{"type": "string"}, "device_name": map[string]any{"type": "string"}, "client_os": map[string]any{"type": "string"}, "client_version": map[string]any{"type": "string"}, "owner_name": map[string]any{"type": "string"}, "created_at": map[string]any{"type": "string", "format": "date-time"}, "last_used_at": map[string]any{"type": []string{"string", "null"}, "format": "date-time"}, "expires_at": map[string]any{"type": []string{"string", "null"}, "format": "date-time"}, "current": map[string]any{"type": "boolean"}}},
		"CLISessionList":           map[string]any{"type": "object", "additionalProperties": false, "required": []string{"data"}, "properties": map[string]any{"data": map[string]any{"type": "array", "items": ref("CLISession")}}},
		"OptimizationBandStudy":    optimizationBandStudySchema(),
		"OptimizationCampaignReportEnvelope": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"report", "signature"}, "properties": map[string]any{
			"report":          ref("OptimizationCampaignReport"),
			"signature":       map[string]any{"oneOf": []any{ref("OptimizationCampaignReportSignature"), map[string]any{"type": "null"}}, "description": "Ed25519 signature of a finished run's report by the control plane's passport signing key; null before the run finishes or without a key, never made up. Verify a saved response with `infercrane optimize report verify FILE`."},
			"unsigned_reason": map[string]any{"type": "string", "enum": []string{"run_not_finished", "signing_key_not_configured"}, "description": "Why signature is null; absent when the report is signed."},
		}},
		"OptimizationCampaignReportSignature": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"algorithm", "key_id", "public_key", "digest", "signature"}, "properties": map[string]any{
			"algorithm":  map[string]any{"type": "string", "enum": []string{"Ed25519-SHA256"}},
			"key_id":     map[string]any{"type": "string", "pattern": "^sha256:[0-9a-f]{16}$", "description": "sha256: and the first 8 bytes of the SHA-256 of the public key; the same key ID Inference Passports carry."},
			"public_key": map[string]any{"type": "string", "description": "Base64 Ed25519 public key. Compare it, or its key ID, with the key the control plane's operator publishes."},
			"digest":     map[string]any{"type": "string", "pattern": "^sha256:[0-9a-f]{64}$", "description": "The report's report_digest: SHA-256 of the compact report JSON with report_digest emptied."},
			"signature":  map[string]any{"type": "string", "description": "Base64 Ed25519 signature over the 32 digest bytes."},
		}},
		"OptimizationCampaignReport": optimizationCampaignReportSchema(),

		"KernelOpportunityRequest": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"schema_version", "model", "runtime", "hardware", "workload", "profile", "policy"}, "properties": map[string]any{
			"schema_version": map[string]any{"type": "string", "const": "infercrane.kernel-opportunity-request/v1"},
			"model":          map[string]any{"type": "object", "additionalProperties": false, "required": []string{"repository", "revision"}, "properties": map[string]any{"repository": map[string]any{"type": "string", "minLength": 1}, "revision": map[string]any{"type": "string", "pattern": "^[a-fA-F0-9]{40,64}$"}}},
			"runtime":        map[string]any{"type": "object", "additionalProperties": false, "required": []string{"name", "version", "image_digest"}, "properties": map[string]any{"name": map[string]any{"type": "string", "minLength": 1}, "version": map[string]any{"type": "string", "minLength": 1}, "image_digest": map[string]any{"type": "string", "pattern": "^sha256:[a-fA-F0-9]{64}$"}}},
			"hardware":       map[string]any{"type": "object", "additionalProperties": false, "required": []string{"vendor", "accelerator"}, "properties": map[string]any{"vendor": map[string]any{"type": "string", "const": "nvidia"}, "accelerator": map[string]any{"type": "string", "minLength": 1}, "compute_capability": map[string]any{"type": "string"}}},
			"workload":       map[string]any{"type": "object", "additionalProperties": false, "required": []string{"digest", "phase", "batch_size", "concurrency", "input_tokens", "output_tokens"}, "properties": map[string]any{"digest": map[string]any{"type": "string", "pattern": "^sha256:[a-fA-F0-9]{64}$"}, "phase": map[string]any{"type": "string", "enum": []string{"prefill", "decode", "mixed"}}, "batch_size": map[string]any{"type": "integer", "minimum": 1}, "concurrency": map[string]any{"type": "integer", "minimum": 1}, "input_tokens": map[string]any{"type": "integer", "minimum": 1}, "output_tokens": map[string]any{"type": "integer", "minimum": 1}}},
			"profile":        map[string]any{"type": "object", "description": "Exact profiler identity and bounded operator hotspots; request-level monitoring alone is insufficient."},
			"policy":         map[string]any{"type": "object", "description": "Amdahl materiality, target speedup, measured-evidence, and candidate-budget gates."},
		}},
		"OptimizedArtifactPlan": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"base_model_artifact_id", "kind", "format", "tool", "tool_version", "algorithm", "builder_image_digest", "license_spdx", "configuration", "hardware_constraints", "requires_quality_review"}, "properties": map[string]any{
			"base_model_artifact_id": map[string]any{"type": "string", "minLength": 1}, "kind": map[string]any{"type": "string", "enum": []string{"quantized_checkpoint", "speculator_checkpoint", "tensorrt_engine"}}, "format": map[string]any{"type": "string", "minLength": 1}, "tool": map[string]any{"type": "string", "enum": []string{"llm-compressor", "modelopt", "vllm-speculators", "tensorrt-llm"}}, "tool_version": map[string]any{"type": "string", "minLength": 1}, "algorithm": map[string]any{"type": "string", "minLength": 1}, "builder_image_digest": map[string]any{"type": "string", "pattern": "^sha256:[a-fA-F0-9]{64}$"}, "calibration_digest": map[string]any{"type": "string", "pattern": "^sha256:[a-fA-F0-9]{64}$"}, "license_spdx": map[string]any{"type": "string", "minLength": 1}, "configuration": map[string]any{"type": "object"}, "hardware_constraints": map[string]any{"type": "object"}, "requires_quality_review": map[string]any{"type": "boolean", "const": true},
		}},
		"OptimizedArtifactAttestation":   map[string]any{"type": "object", "additionalProperties": false, "required": []string{"state", "attestation"}, "properties": map[string]any{"state": map[string]any{"type": "string", "enum": []string{"ready", "failed"}}, "attestation": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"build_evidence"}, "properties": map[string]any{"output_repository": map[string]any{"type": "string"}, "output_immutable_revision": map[string]any{"type": "string"}, "output_digest": map[string]any{"type": "string", "pattern": "^sha256:[a-fA-F0-9]{64}$"}, "build_evidence": map[string]any{"type": "object"}, "failure_code": map[string]any{"type": "string"}}}}},
		"OptimizedArtifactQualification": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"candidate_run_id", "quality_evidence_id"}, "properties": map[string]any{"candidate_run_id": map[string]any{"type": "string", "minLength": 1}, "quality_evidence_id": map[string]any{"type": "string", "minLength": 1}}},
		"SandboxReferenceCreate":         map[string]any{"type": "object", "additionalProperties": false, "required": []string{"provider", "external_id", "endpoint"}, "properties": map[string]any{"provider": map[string]any{"type": "string", "minLength": 1, "maxLength": 256}, "external_id": map[string]any{"type": "string", "minLength": 1, "maxLength": 256}, "external_revision": map[string]any{"type": "string", "maxLength": 256}, "endpoint": map[string]any{"type": "string", "minLength": 1, "maxLength": 256}, "ttl_seconds": map[string]any{"type": "integer", "minimum": 60, "maximum": 86400, "default": 1800}, "metadata": map[string]any{"type": "object", "description": "Bounded content-free labels. Commands, files, prompts, outputs, credentials, and secrets are rejected."}}},
		"FinOpsReportRequest":            map[string]any{"type": "object", "properties": map[string]any{"window_seconds": map[string]any{"type": "integer", "minimum": 1, "maximum": 31536000, "default": 2592000}}},
		"AutopilotPlanRequest":           map[string]any{"type": "object", "required": []string{"objective"}, "properties": map[string]any{"objective": map[string]any{"type": "string", "enum": []string{"minimize_cost"}}}},
		"ContextPassportRequest":         map[string]any{"type": "object", "required": []string{"deployment"}, "properties": map[string]any{"deployment": map[string]any{"type": "string", "minLength": 1}, "ttl_seconds": map[string]any{"type": "integer", "minimum": 60, "maximum": 2592000, "default": 3600}, "preferred_binding_id": map[string]any{"type": "string"}, "preferred_target_id": map[string]any{"type": "string"}, "cache_hints": map[string]any{"type": "object"}, "metadata": map[string]any{"type": "object"}}},
		"BurstGuardEvaluationRequest":    map[string]any{"type": "object", "required": []string{"max_incremental_cost_microusd_hour", "observed_at"}, "properties": map[string]any{"enabled": map[string]any{"type": "boolean"}, "queue_threshold": map[string]any{"type": "integer", "minimum": 0}, "breach_intervals": map[string]any{"type": "integer", "minimum": 1}, "recovery_intervals": map[string]any{"type": "integer", "minimum": 1}, "cooldown_seconds": map[string]any{"type": "integer", "minimum": 1}, "signal_max_age_seconds": map[string]any{"type": "integer", "minimum": 1, "maximum": 300}, "max_incremental_cost_microusd_hour": map[string]any{"type": "integer", "minimum": 1}, "queue_depth": map[string]any{"type": "integer", "minimum": 0}, "incremental_cost_microusd_hour": map[string]any{"type": "integer", "minimum": 0}, "external_healthy": map[string]any{"type": "boolean"}, "observed_at": map[string]any{"type": "string", "format": "date-time"}}},
		"SLOPolicy":                      map[string]any{"type": "object", "minProperties": 1, "additionalProperties": false, "properties": map[string]any{"max_ttft_p95_ms": map[string]any{"type": "number", "minimum": 0}, "max_latency_p95_ms": map[string]any{"type": "number", "minimum": 0}, "max_error_rate": map[string]any{"type": "number", "minimum": 0, "maximum": 1}, "min_output_tokens_second": map[string]any{"type": "number", "minimum": 0}, "max_hourly_cost": map[string]any{"type": "number", "minimum": 0}}},
		"SLOPolicyEnvelope":              map[string]any{"type": "object", "required": []string{"policy"}, "properties": map[string]any{"policy": ref("SLOPolicy")}},
		"RecommendationRequest":          map[string]any{"type": "object", "maxProperties": 0, "additionalProperties": false},
		"RecommendationCandidate":        map[string]any{"type": "object", "required": []string{"evidence_id", "configuration", "eligible"}, "properties": map[string]any{"evidence_id": map[string]any{"type": "string"}, "configuration": map[string]any{"type": "string"}, "qualification_state": map[string]any{"type": "string"}, "capacity_state": map[string]any{"type": "string", "enum": []string{"available", "constrained", "unavailable", "unknown"}}, "capacity_source": map[string]any{"type": "string"}, "capacity_observed_at": map[string]any{"type": "string", "format": "date-time"}, "capacity_expires_at": map[string]any{"type": "string", "format": "date-time"}, "eligible": map[string]any{"type": "boolean"}, "missing": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}, "violations": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}, "disclosures": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}, "score": map[string]any{"type": "number"}}},
		"Recommendation":                 map[string]any{"type": "object", "required": []string{"id", "status", "algorithm_version", "reason", "input_snapshot", "input_digest", "created_at"}, "properties": map[string]any{"id": map[string]any{"type": "string"}, "status": map[string]any{"type": "string", "enum": []string{"recommended", "no_match", "unknown"}}, "algorithm_version": map[string]any{"type": "string"}, "selected_evidence_id": map[string]any{"type": "string"}, "reason": map[string]any{"type": "string"}, "missing": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}, "candidates": map[string]any{"type": "array", "items": ref("RecommendationCandidate")}, "input_snapshot": map[string]any{"type": "object", "additionalProperties": true}, "input_digest": map[string]any{"type": "string", "pattern": "^[a-f0-9]{64}$"}, "created_at": map[string]any{"type": "string", "format": "date-time"}}},
		"RecommendationEnvelope":         map[string]any{"type": "object", "required": []string{"recommendation"}, "properties": map[string]any{"recommendation": ref("Recommendation")}},
		"RecipeCaptureRequest":           map[string]any{"type": "object", "additionalProperties": false, "required": []string{"name", "version"}, "properties": map[string]any{"name": map[string]any{"type": "string", "minLength": 1, "maxLength": 128}, "version": map[string]any{"type": "string", "minLength": 1, "maxLength": 64}, "benchmark_id": map[string]any{"type": "string"}}},
		"LabEvaluationRequest":           map[string]any{"type": "object", "additionalProperties": false, "required": []string{"model_identity"}, "properties": map[string]any{"model_identity": map[string]any{"type": "string", "minLength": 1}, "objective": map[string]any{"type": "string", "default": "latency", "enum": []string{"interactive", "latency", "throughput", "cost-efficiency"}}, "workload_profile": map[string]any{"type": "string", "enum": []string{"balanced", "buffered", "interactive", "long-context", "long-generation", "overload", "public-decode-heavy", "public-interactive", "public-long-prefill", "throughput"}}, "max_ttft_p95_ms": map[string]any{"type": "number", "minimum": 0}, "max_tpot_p95_ms": map[string]any{"type": "number", "minimum": 0}, "max_error_rate": map[string]any{"type": "number", "minimum": 0, "maximum": 1}, "min_goodput": map[string]any{"type": "number", "minimum": 0}, "min_output_tokens_second": map[string]any{"type": "number", "minimum": 0}, "max_hourly_cost": map[string]any{"type": "number", "minimum": 0}, "region": map[string]any{"type": "string", "maxLength": 128}, "max_gpu_count": map[string]any{"type": "integer", "minimum": 1, "maximum": 1024}, "workload_digest": map[string]any{"type": "string", "pattern": "^[a-f0-9]{64}$"}}},
		"ExternalPolicyRequest":          map[string]any{"type": "object", "required": []string{"target", "adapter", "secret_reference_id", "enabled", "privacy_acknowledged", "request_limit", "cost_limit_microusd", "max_request_cost_microusd"}, "additionalProperties": false, "properties": map[string]any{"target": map[string]any{"type": "string", "minLength": 1}, "adapter": map[string]any{"type": "string", "enum": []string{"openrouter", "openai-compatible-external", "modal", "runpod-serverless-api", "fly-io"}}, "secret_reference_id": map[string]any{"type": "string", "minLength": 1}, "enabled": map[string]any{"type": "boolean"}, "privacy_acknowledged": map[string]any{"type": "boolean"}, "request_limit": map[string]any{"type": "integer", "minimum": 1}, "cost_limit_microusd": map[string]any{"type": "integer", "minimum": 1}, "max_request_cost_microusd": map[string]any{"type": "integer", "minimum": 1}, "billing_mode": map[string]any{"type": "string", "enum": []string{"byoc", "customer_wallet"}}, "input_microusd_per_mtok": map[string]any{"type": "integer", "minimum": 0}, "output_microusd_per_mtok": map[string]any{"type": "integer", "minimum": 0}, "cost_basis_input_microusd_per_mtok": map[string]any{"type": "integer", "minimum": 0}, "cost_basis_output_microusd_per_mtok": map[string]any{"type": "integer", "minimum": 0}, "minimum_gross_margin_bps": map[string]any{"type": "integer", "minimum": 1500, "maximum": 9999}, "cost_basis_provenance": map[string]any{"type": "string", "minLength": 1}, "rate_card_valid_until": map[string]any{"type": "string", "format": "date-time"}, "overflow_mode": map[string]any{"type": "string", "enum": []string{"health", "health_and_queue"}, "default": "health"}, "queue_threshold": map[string]any{"type": "number", "exclusiveMinimum": 0}, "breach_intervals": map[string]any{"type": "integer", "minimum": 1, "maximum": 100, "default": 1}, "recovery_intervals": map[string]any{"type": "integer", "minimum": 1, "maximum": 100, "default": 2}, "cooldown_seconds": map[string]any{"type": "integer", "minimum": 0, "maximum": 86400, "default": 60}, "signal_max_age_seconds": map[string]any{"type": "integer", "minimum": 1, "maximum": 600, "default": 30}}},
		"ExternalPolicy":                 map[string]any{"type": "object", "required": []string{"id", "deployment_id", "target_id", "adapter", "enabled", "privacy_acknowledged", "request_limit", "cost_limit_microusd", "max_request_cost_microusd", "overflow_mode"}, "properties": map[string]any{"id": map[string]any{"type": "string"}, "deployment_id": map[string]any{"type": "string"}, "target_id": map[string]any{"type": "string"}, "adapter": map[string]any{"type": "string"}, "secret_reference_id": map[string]any{"type": "string"}, "enabled": map[string]any{"type": "boolean"}, "privacy_acknowledged": map[string]any{"type": "boolean"}, "request_limit": map[string]any{"type": "integer"}, "requests_reserved": map[string]any{"type": "integer"}, "cost_limit_microusd": map[string]any{"type": "integer"}, "max_request_cost_microusd": map[string]any{"type": "integer"}, "cost_reserved_microusd": map[string]any{"type": "integer"}, "overflow_mode": map[string]any{"type": "string", "enum": []string{"health", "health_and_queue"}}, "queue_threshold": map[string]any{"type": "number"}, "breach_intervals": map[string]any{"type": "integer"}, "recovery_intervals": map[string]any{"type": "integer"}, "cooldown_seconds": map[string]any{"type": "integer"}, "signal_max_age_seconds": map[string]any{"type": "integer"}, "created_at": map[string]any{"type": "string", "format": "date-time"}, "updated_at": map[string]any{"type": "string", "format": "date-time"}}},
		"ExternalPolicyEnvelope":         map[string]any{"type": "object", "required": []string{"policy"}, "properties": map[string]any{"policy": ref("ExternalPolicy")}},
		"ChatCompletionRequest":          map[string]any{"type": "object", "required": []string{"model", "messages"}, "properties": map[string]any{"model": map[string]any{"type": "string", "description": "Stable InferCrane endpoint name; migrated v1 deployment aliases remain compatible endpoints."}, "messages": map[string]any{"type": "array", "minItems": 1, "items": map[string]any{"type": "object", "required": []string{"role", "content"}, "properties": map[string]any{"role": map[string]any{"type": "string"}, "content": map[string]any{"type": "string"}}}}, "stream": map[string]any{"type": "boolean", "default": false}}, "additionalProperties": true},
		"Empty":                          map[string]any{"type": "null"},
	}
	supportedExternalAdapters := []string{"openrouter", "openai-compatible-external", "modal", "runpod-serverless-api", "fly-io", "baseten", "fireworks"}
	for _, schemaName := range []string{"ProviderConnectionCreate", "ExternalPolicyRequest"} {
		result[schemaName].(map[string]any)["properties"].(map[string]any)["adapter"].(map[string]any)["enum"] = supportedExternalAdapters
	}
	for name, schema := range gpuProfileSchemas() {
		result[name] = schema
	}
	for name, schema := range notificationSchemas() {
		result[name] = schema
	}
	for name, schema := range agentSchemas() {
		result[name] = schema
	}
	for name, schema := range acceleratorLabRunSchemas() {
		result[name] = schema
	}
	for name, schema := range proofReportSchemas() {
		result[name] = schema
	}
	for name, schema := range changeReportSchemas() {
		result[name] = schema
	}
	for name, schema := range resultRecordSchemas() {
		result[name] = schema
	}
	for name, schema := range startSchemas() {
		result[name] = schema
	}
	return result
}

func hostedModelAPIUsageSummarySchema() map[string]any {
	nonNegativeInteger := func() map[string]any { return map[string]any{"type": "integer", "minimum": 0} }
	nullableNonNegativeInteger := func() map[string]any { return map[string]any{"type": []string{"integer", "null"}, "minimum": 0} }
	return map[string]any{
		"type": "object", "additionalProperties": false,
		"required": []string{"transmitted_requests", "settled_requests", "in_flight_requests", "pending_reconciliation_requests", "confirmed_no_charge_requests", "token_usage_samples", "settlement_entries", "input_tokens", "output_tokens", "settled_spend_microusd"},
		"properties": map[string]any{
			"transmitted_requests":            nonNegativeInteger(),
			"settled_requests":                nonNegativeInteger(),
			"in_flight_requests":              nonNegativeInteger(),
			"pending_reconciliation_requests": nonNegativeInteger(),
			"confirmed_no_charge_requests":    nonNegativeInteger(),
			"token_usage_samples":             nonNegativeInteger(),
			"settlement_entries":              nonNegativeInteger(),
			"input_tokens":                    nullableNonNegativeInteger(),
			"output_tokens":                   nullableNonNegativeInteger(),
			"settled_spend_microusd":          nonNegativeInteger(),
		},
	}
}

func hostedModelAPIUsageEvidenceSchema() map[string]any {
	return map[string]any{
		"type": "object", "additionalProperties": false,
		"required": []string{"source", "request_scope", "latest_request_at", "token_usage_complete", "reconciliation_complete", "content_recorded", "available", "unavailable"},
		"properties": map[string]any{
			"source":                  map[string]any{"type": "string", "const": "model_api_usage_reservations+model_api_usage_ledger"},
			"request_scope":           map[string]any{"type": "string", "const": "funded_supplier_attempts"},
			"latest_request_at":       map[string]any{"type": []string{"string", "null"}, "format": "date-time"},
			"token_usage_complete":    map[string]any{"type": "boolean"},
			"reconciliation_complete": map[string]any{"type": "boolean"},
			"content_recorded":        map[string]any{"type": "boolean", "const": false},
			"available":               map[string]any{"type": "array", "uniqueItems": true, "items": map[string]any{"type": "string", "enum": []string{"requests", "reconciliation_state", "settled_spend", "tokens"}}},
			"unavailable":             map[string]any{"type": "array", "uniqueItems": true, "items": map[string]any{"type": "string", "enum": []string{"errors", "latency", "ttft", "tokens"}}},
		},
	}
}

func hostedModelAPIUsageSchema() map[string]any {
	return map[string]any{
		"type": "object", "additionalProperties": false,
		"required": []string{"window_start", "window_end", "bucket_seconds", "currency", "summary", "models", "series", "evidence"},
		"properties": map[string]any{
			"window_start":   map[string]any{"type": "string", "format": "date-time"},
			"window_end":     map[string]any{"type": "string", "format": "date-time"},
			"bucket_seconds": map[string]any{"type": "integer", "minimum": 60, "maximum": 86400},
			"currency":       map[string]any{"type": "string", "const": "USD"},
			"summary":        ref("HostedModelAPIUsageSummary"),
			"models":         map[string]any{"type": "array", "items": ref("HostedModelAPIUsageModel")},
			"series":         map[string]any{"type": "array", "maxItems": 500, "items": ref("HostedModelAPIUsageBucket")},
			"evidence":       ref("HostedModelAPIUsageEvidence"),
		},
	}
}

func intentPlanOptionSchema() map[string]any {
	return map[string]any{"type": "object", "additionalProperties": false, "required": []string{"value", "label"}, "properties": map[string]any{
		"value": map[string]any{"type": "string"}, "label": map[string]any{"type": "string"},
		"state": map[string]any{"type": "string"}, "reason": map[string]any{"type": "string"},
	}}
}

func intentPlanChoiceSchema() map[string]any {
	return map[string]any{"type": "object", "additionalProperties": false, "required": []string{"field", "label", "editable", "required"}, "properties": map[string]any{
		"field": map[string]any{"type": "string"}, "label": map[string]any{"type": "string"}, "value": map[string]any{"oneOf": []map[string]any{{"type": "string"}, {"type": "integer"}}},
		"editable": map[string]any{"type": "boolean"}, "required": map[string]any{"type": "boolean"},
		"options": map[string]any{"type": "array", "items": ref("IntentPlanOption")},
	}}
}

func intentPlanMissingChoiceSchema() map[string]any {
	return map[string]any{"type": "object", "additionalProperties": false, "required": []string{"field", "prompt", "reason", "remediation"}, "properties": map[string]any{
		"field": map[string]any{"type": "string"}, "prompt": map[string]any{"type": "string"}, "reason": map[string]any{"type": "string"},
		"options": map[string]any{"type": "array", "items": ref("IntentPlanOption")}, "remediation": map[string]any{"type": "string"},
	}}
}

func intentPlanInterpretationSchema() map[string]any {
	return map[string]any{"type": "object", "additionalProperties": false, "required": []string{"action", "objective"}, "properties": map[string]any{
		"action":       map[string]any{"type": "string", "enum": []string{"deploy", "optimize"}},
		"objective":    map[string]any{"type": "string", "enum": []string{"interactive", "latency", "throughput", "cost-efficiency"}},
		"compute_mode": map[string]any{"type": "string", "enum": []string{"elastic", "serverless"}},
	}}
}

func intentPlanModelSchema() map[string]any {
	return map[string]any{"type": "object", "additionalProperties": false, "required": []string{"review", "name", "display_name", "repository", "revision", "runtime", "tasks", "gated", "evidence_class", "evidence_summary"}, "properties": map[string]any{
		"review": map[string]any{"type": "string", "enum": []string{"reviewed", "checked_automatically"}, "description": "reviewed: a reviewed catalog entry. checked_automatically: not reviewed; its setup comes from the automatic check in model_check."},
		"name":   map[string]any{"type": "string"}, "display_name": map[string]any{"type": "string"}, "repository": map[string]any{"type": "string"},
		"revision": map[string]any{"type": "string"}, "runtime": map[string]any{"type": "string"}, "tasks": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		"gated": map[string]any{"type": "boolean"}, "evidence_class": map[string]any{"type": "string"}, "evidence_summary": map[string]any{"type": "string"},
	}}
}

func intentPlanConfigurationSchema() map[string]any {
	return map[string]any{"type": "object", "additionalProperties": false, "required": []string{"model", "model_revision", "runtime", "runtime_args", "profile", "compute_mode", "gpu", "gpu_count", "min_replicas", "max_replicas", "routing"}, "properties": map[string]any{
		"model": map[string]any{"type": "string"}, "model_revision": map[string]any{"type": "string"}, "runtime": map[string]any{"type": "string"},
		"runtime_version": map[string]any{"type": "string"}, "runtime_args": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		"profile": map[string]any{"type": "string"}, "compute_mode": map[string]any{"type": "string", "enum": []string{"elastic", "serverless"}},
		"provider": map[string]any{"type": "string"}, "provider_adapter": map[string]any{"type": "string"}, "region": map[string]any{"type": "string"},
		"gpu": map[string]any{"type": "string"}, "gpu_count": map[string]any{"type": "integer", "minimum": 1, "maximum": 1024},
		"min_replicas": map[string]any{"type": "integer", "minimum": 0}, "max_replicas": map[string]any{"type": "integer", "minimum": 0}, "routing": map[string]any{"type": "string"},
		"runtime_env": map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}, "description": "Reviewed engine environment switches the profile sets."},
	}}
}

func intentPlanPriceEvidenceSchema() map[string]any {
	return map[string]any{"type": "object", "additionalProperties": false, "required": []string{"state", "deployment_comparable", "reason"}, "properties": map[string]any{
		"state": map[string]any{"type": "string", "enum": []string{"current", "unavailable", "not_shown"}, "description": "not_shown: on a control plane that sells managed compute, the provider is not one the caller uses with its own account, so the price is InferCrane's rate, which is not shown."}, "currency": map[string]any{"type": "string"},
		"hourly_usd_per_replica": map[string]any{"type": "number", "minimum": 0}, "cost_scope": map[string]any{"type": "string"},
		"price_authority": map[string]any{"type": "string"}, "source": map[string]any{"type": "string"},
		"observed_at": map[string]any{"type": "string", "format": "date-time"}, "valid_until": map[string]any{"type": "string", "format": "date-time"},
		"deployment_comparable": map[string]any{"type": "boolean"}, "reason": map[string]any{"type": "string"},
	}}
}

func intentPlanEvidenceSchema() map[string]any {
	return map[string]any{"type": "object", "additionalProperties": false, "required": []string{"configuration", "performance", "capacity", "price"}, "properties": map[string]any{
		"configuration": map[string]any{"type": "string"}, "performance": map[string]any{"type": "string"},
		"capacity": map[string]any{"type": "string"}, "price": ref("IntentPlanPriceEvidence"),
	}}
}

func intentPlanNodeSchema() map[string]any {
	return map[string]any{"type": "object", "additionalProperties": false, "required": []string{"id", "kind", "label", "state"}, "properties": map[string]any{
		"id": map[string]any{"type": "string"}, "kind": map[string]any{"type": "string"}, "label": map[string]any{"type": "string"}, "state": map[string]any{"type": "string"},
	}}
}

func intentPlanEdgeSchema() map[string]any {
	return map[string]any{"type": "object", "additionalProperties": false, "required": []string{"from", "to", "label"}, "properties": map[string]any{
		"from": map[string]any{"type": "string"}, "to": map[string]any{"type": "string"}, "label": map[string]any{"type": "string"},
	}}
}

func intentPlanArchitectureSchema() map[string]any {
	return map[string]any{"type": "object", "additionalProperties": false, "required": []string{"nodes", "edges"}, "properties": map[string]any{
		"nodes": map[string]any{"type": "array", "items": ref("IntentPlanNode")}, "edges": map[string]any{"type": "array", "items": ref("IntentPlanEdge")},
	}}
}

func intentPlanSchema() map[string]any {
	return map[string]any{"type": "object", "additionalProperties": false, "description": "configuration is absent, never null, when no configuration is formed: for example when start suggests nothing.", "required": []string{"schema_version", "status", "mutation", "interpretation", "choices", "missing_choices", "architecture", "evidence", "warnings"}, "properties": map[string]any{
		"schema_version": map[string]any{"type": "string", "const": "infercrane.intent-plan/v1"}, "status": map[string]any{"type": "string", "enum": []string{"ready", "needs_input", "unsupported"}, "description": "unsupported: the automatic check found the model cannot run on the pinned runtimes; missing_choices names the reason and the nearest reviewed models."},
		"mutation": map[string]any{"type": "string", "const": "none"}, "interpretation": ref("IntentPlanInterpretation"), "model": ref("IntentPlanModel"),
		"configuration": ref("IntentPlanConfiguration"), "choices": map[string]any{"type": "array", "items": ref("IntentPlanChoice")},
		"missing_choices": map[string]any{"type": "array", "items": ref("IntentPlanMissingChoice")}, "architecture": ref("IntentPlanArchitecture"),
		"evidence": ref("IntentPlanEvidence"), "warnings": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		"model_check": ref("ModelCheck"),
		"start":       map[string]any{"allOf": []any{ref("StartAnswer")}, "description": "Present when the request sent workload, monthly_budget_usd, or current_closed_model."},
	}}
}

// modelCheckSchema describes the automatic check of an unreviewed model.
// Nullable fields are null when Hugging Face or config.json did not say.
func modelCheckSchema() map[string]any {
	text := map[string]any{"type": "string"}
	nullableText := map[string]any{"type": []string{"string", "null"}}
	nullableInteger := map[string]any{"type": []string{"integer", "null"}}
	state := func(values ...string) map[string]any { return map[string]any{"type": "string", "enum": values} }
	object := func(required []string, properties map[string]any) map[string]any {
		return map[string]any{"type": "object", "additionalProperties": false, "required": required, "properties": properties}
	}
	source := object([]string{"runtime", "version", "commit", "source_url"}, map[string]any{"runtime": text, "version": text, "commit": text, "source_url": text})
	layout := object([]string{"gpu", "gpu_count", "gpu_memory_gib", "per_gpu_required_bytes"}, map[string]any{"gpu": text, "gpu_count": map[string]any{"type": "integer"}, "gpu_memory_gib": map[string]any{"type": "integer"}, "per_gpu_required_bytes": map[string]any{"type": "integer"}})
	item := object([]string{"name", "state", "label", "detail"}, map[string]any{"name": state("architecture", "weights", "quantization", "memory", "license", "access", "custom_code"), "state": state("pass", "fail", "unknown", "info"), "label": text, "detail": text})
	return object([]string{"schema_version", "repository", "requested_revision", "revision", "source", "source_url", "checked_at", "reviewed", "performance_claims", "verdict", "reason", "task", "pipeline_tag", "license", "access", "architecture", "weights", "config", "memory", "checks"}, map[string]any{
		"schema_version": map[string]any{"type": "string", "const": "infercrane.model-check/v1"}, "repository": text, "requested_revision": text,
		"revision": map[string]any{"type": "string", "description": "The immutable commit the check read."}, "source": map[string]any{"type": "string", "const": "hugging-face"}, "source_url": text,
		"checked_at": map[string]any{"type": "string", "format": "date-time"}, "reviewed": map[string]any{"type": "boolean", "const": false}, "performance_claims": map[string]any{"type": "boolean", "const": false},
		"verdict": map[string]any{"type": "string", "enum": []string{"supported", "unsupported", "unknown"}, "description": "supported: the architecture is in a pinned runtime's registry, the model fits a priced GPU layout, and it can be read. unsupported: one of those is known to fail. unknown: something could not be read."},
		"reason":  text, "task": map[string]any{"type": "string", "enum": []string{"chat", "embeddings", ""}}, "pipeline_tag": nullableText, "license": nullableText,
		"access":       object([]string{"state", "gated", "gated_mode", "private", "token_used"}, map[string]any{"state": state("public", "token_used", "token_required"), "gated": map[string]any{"type": "boolean"}, "gated_mode": nullableText, "private": map[string]any{"type": "boolean"}, "token_used": map[string]any{"type": "boolean"}}),
		"architecture": object([]string{"state", "name", "model_type", "runtime", "runtime_version", "reason", "custom_code", "sources"}, map[string]any{"state": state("supported", "unsupported", "unknown"), "name": nullableText, "model_type": nullableText, "runtime": nullableText, "runtime_version": nullableText, "reason": text, "custom_code": map[string]any{"type": "boolean"}, "sources": map[string]any{"type": "array", "items": source, "description": "The committed runtime registry snapshots the check read."}}),
		"weights":      object([]string{"state", "format", "parameters", "stored_bytes", "dtypes", "quantization", "reason"}, map[string]any{"state": state("read", "unknown"), "format": state("safetensors", "gguf", "pytorch", "unknown"), "parameters": nullableInteger, "stored_bytes": nullableInteger, "dtypes": map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "integer"}}, "quantization": nullableText, "reason": text}),
		"config":       object([]string{"state", "digest", "layers", "hidden_size", "attention_heads", "kv_heads", "head_dim", "context_length", "dtype", "kv_cache_bytes_per_token"}, map[string]any{"state": state("read", "token_required", "not_found", "invalid"), "digest": nullableText, "layers": nullableInteger, "hidden_size": nullableInteger, "attention_heads": nullableInteger, "kv_heads": nullableInteger, "head_dim": nullableInteger, "context_length": nullableInteger, "dtype": nullableText, "kv_cache_bytes_per_token": nullableInteger}),
		"memory":       object([]string{"state", "reason", "gpu", "gpu_count", "gpu_memory_gib", "context_tokens", "concurrency", "weights_bytes", "kv_cache_bytes", "required_bytes", "layouts", "assumptions", "considered_gpus"}, map[string]any{"state": state("fits", "does_not_fit", "unknown"), "reason": text, "gpu": nullableText, "gpu_count": nullableInteger, "gpu_memory_gib": nullableInteger, "context_tokens": map[string]any{"type": "integer"}, "concurrency": map[string]any{"type": "integer"}, "weights_bytes": nullableInteger, "kv_cache_bytes": nullableInteger, "required_bytes": nullableInteger, "layouts": map[string]any{"type": "array", "items": layout, "description": "Every priced GPU type the model fits, with the fewest GPUs that hold it; fewest GPUs, then smallest GPU, first."}, "assumptions": map[string]any{"type": "array", "items": text}, "considered_gpus": map[string]any{"type": "array", "items": text, "description": "GPUs with a current price observation that the fit considered."}}),
		"checks":       map[string]any{"type": "array", "items": item, "description": "What was checked, one line each, for people."},
	})
}

func intentPlanEnvelopeSchema() map[string]any {
	return map[string]any{"type": "object", "additionalProperties": false, "description": "deployment_draft is present only when plan.status is ready; otherwise it is absent, never null (for example when plan.start suggests nothing).", "required": []string{"plan", "provider_mutation", "capacity_reserved", "performance_claims", "selection_boundary"}, "properties": map[string]any{
		"plan": ref("IntentPlan"), "deployment_draft": ref("DeploymentCreate"), "provider_mutation": map[string]any{"type": "boolean", "const": false},
		"capacity_reserved": map[string]any{"type": "boolean", "const": false}, "performance_claims": map[string]any{"type": "boolean", "const": false},
		"selection_boundary": map[string]any{"type": "string"},
	}}
}

func optimizationCampaignSchema() map[string]any {
	text, timestamp := map[string]any{"type": "string"}, map[string]any{"type": "string", "format": "date-time"}
	nullableTimestamp := map[string]any{"type": []string{"string", "null"}, "format": "date-time"}
	return map[string]any{"type": "object", "additionalProperties": false, "required": []string{"id", "input_digest", "model_identity", "objective", "source", "intent", "target_deployment", "state", "max_candidates", "approved_max_cost_usd", "approval_expires_at", "approved_by", "approved_at", "cancel_requested", "failure_code", "created_at", "updated_at", "candidates", "proof_boundary", "progress"}, "properties": map[string]any{
		"id": text, "input_digest": text, "model_identity": text, "objective": text, "source": text,
		"intent": map[string]any{"type": "string", "enum": []string{"new_endpoint", "evolve_endpoint"}}, "target_deployment": text, "state": text,
		"target_endpoint": map[string]any{"type": []string{"string", "null"}, "description": "The endpoint an InferCrane agent serves, when the run evolves one; its agent measures every setup in the customer's cluster and target_deployment is empty."},
		"agent_id":        map[string]any{"type": []string{"string", "null"}, "description": "The agent that measures the run's setups, when it runs on an agent's endpoint."},
		"max_candidates":  map[string]any{"type": "integer"}, "approved_max_cost_usd": nullableNumberSchema(), "approval_expires_at": nullableTimestamp,
		"approved_by": text, "approved_at": nullableTimestamp, "cancel_requested": map[string]any{"type": "boolean"}, "failure_code": text,
		"created_at": timestamp, "updated_at": timestamp, "candidates": map[string]any{"type": "array", "items": ref("OptimizationCampaignCandidate")}, "proof_boundary": text,
		"progress":  ref("OptimizationRunProgress"),
		"spend":     map[string]any{"allOf": []any{ref("OptimizationRunSpend")}, "description": "Returned by GET /optimization/campaigns/{id} only."},
		"warnings":  map[string]any{"type": "array", "items": text, "description": "Warnings recorded on the immutable proposal, such as skipped experiments or unmeasured arms. Empty when the proposal recorded none; absent when the stored proposal cannot be read. Warnings are not performance evidence."},
		"diagnosis": ref("OptimizationDiagnosisPlan"),
		"migration": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"endpoint", "binding", "dialect", "max_quality_regression_percent", "baseline_kind"}, "description": "Present for a migration Proof: the baseline the setups are compared with and would replace.", "properties": map[string]any{"endpoint": map[string]any{"type": "string"}, "binding": map[string]any{"type": "string"}, "dialect": map[string]any{"type": "string", "enum": []string{"openai", "openai-compatible"}}, "max_quality_regression_percent": map[string]any{"type": "number"}, "baseline_kind": map[string]any{"type": "string", "enum": []string{"closed_api", "deployment", "unknown"}, "description": "Recorded when the run was created: closed_api for a closed API behind an external binding, deployment for an open model the endpoint already serves. unknown for a run created before the kind was recorded, including one created by an older control plane during a rolling upgrade; it is not read from the binding, which may have changed since."}}},
		"workload": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"source", "fingerprint", "profile"}, "description": "The load the immutable proposal bound this campaign to. Absent when the stored proposal cannot be read or recorded no workload source. It states what the campaign replays, not what was measured.", "properties": map[string]any{
			"source":      map[string]any{"type": "string", "enum": []string{"reviewed_default", "public_prior", "customer_observed"}, "description": "customer_observed replays the customer's recorded content-free Replay; public_prior uses the public workload prior; reviewed_default uses a reviewed synthetic profile."},
			"fingerprint": map[string]any{"type": "string", "description": "For customer_observed, the bound Replay shape digest. For public_prior, the public prior's digest. Empty for reviewed_default."},
			"profile":     map[string]any{"type": "string", "description": "Workload profile recorded on the proposal."},
		}},
	}}
}

// optimizationCampaignReportSchema documents the customer outcome report. Every
// nullable number is null when its input is missing or incomparable; the
// report never substitutes zero or an estimate, and unknown lists those
// fields by path.
func optimizationCampaignReportSchema() map[string]any {
	text, boolean, integer, number := map[string]any{"type": "string"}, map[string]any{"type": "boolean"}, map[string]any{"type": "integer"}, map[string]any{"type": "number"}
	nullable, nullableInteger := nullableNumberSchema(), map[string]any{"type": []string{"integer", "null"}}
	texts := map[string]any{"type": "array", "items": text}
	decision := map[string]any{"type": "string", "enum": []string{"improved", "regressed", "no_measurable_difference", "unchanged", "unknown"}}
	verdict := map[string]any{"type": "string", "enum": []string{"PASS", "WATCH", "BLOCK", "UNKNOWN"}}
	object := func(required []string, properties map[string]any) map[string]any {
		return map[string]any{"type": "object", "additionalProperties": false, "required": required, "properties": properties}
	}
	metric := object([]string{"key", "label", "unit", "higher_is_better", "baseline", "winner", "change_percent", "noise_floor_percent", "decision", "basis"}, map[string]any{
		"key":   map[string]any{"type": "string", "enum": []string{"cost_per_million_output_tokens", "ttft_p95_ms", "output_tokens_per_second_per_user", "output_tokens_per_second_per_accelerator", "requests_per_second", "useful_output_tokens_per_second"}},
		"label": text, "unit": text, "higher_is_better": boolean,
		"baseline": nullable, "winner": nullable,
		"change_percent":      map[string]any{"type": []string{"number", "null"}, "description": "Winner relative to baseline, in percent."},
		"noise_floor_percent": map[string]any{"type": []string{"number", "null"}, "description": "Noise floor from the interleaved control runs; null without them."},
		"decision":            decision,
		"basis":               map[string]any{"type": "string", "enum": []string{"interleaved_control", "separate_runs", "baseline_kept", "unknown"}},
		"reason":              text,
		"withheld":            withheldSchema("A cost value is null and the decision stands. change_percent stays between two setups both at InferCrane's rate."),
	})
	qualityEval := object([]string{"suite", "evaluator", "verdict", "baseline_score", "winner_score", "delta", "regression_percent", "message"}, map[string]any{
		"suite": text, "evaluator": text, "verdict": verdict, "baseline_score": nullable, "winner_score": number, "delta": nullable, "regression_percent": nullable, "message": text, "follow_up": text,
	})
	setup := object([]string{"candidate_id", "label", "model", "engine", "engine_version", "args", "accelerator", "accelerator_count", "accelerator_class", "provider", "min_replicas", "max_replicas", "hourly_usd_per_replica"}, map[string]any{
		"candidate_id": text, "label": text, "model": text, "engine": text, "engine_version": text, "args": texts, "image": text,
		"env":         map[string]any{"type": "object", "additionalProperties": text, "description": "Reviewed engine environment switches the setup ran with; absent when none were set."},
		"accelerator": text, "accelerator_count": nullableInteger,
		"accelerator_class": map[string]any{"type": "string", "enum": []string{"gpu", "simulated_cpu", "unknown"}, "description": "simulated_cpu numbers are never GPU results."},
		"provider":          text, "region": text, "compute_mode": text, "min_replicas": integer, "max_replicas": integer,
		"deployment_name": text, "revision_id": text,
		"hourly_usd_per_replica": map[string]any{"type": []string{"number", "null"}, "description": "Sourced hourly price divided by the quoted maximum replica count; null without a sourced price, or when price_withheld is set."},
		"price_source":           text,
		"price_withheld":         withheldSchema("hourly_usd_per_replica and price_source are empty."),
	})
	nullableSetup := map[string]any{"oneOf": []any{setup, map[string]any{"type": "null"}}}
	guard := object([]string{"code", "metric", "baseline", "value", "basis", "reason"}, map[string]any{
		"code":     map[string]any{"type": "string", "enum": []string{"measured_error_rate_regression", "measured_output_length_regression"}},
		"metric":   map[string]any{"type": "string", "enum": []string{"error_rate_percent", "output_tokens_per_request"}},
		"baseline": number, "value": number,
		"basis":  map[string]any{"type": "string", "enum": []string{"same_window", "separate_runs"}, "description": "same_window compares with the baseline's runs measured in the same time window as the setup's, each on its own server; separate_runs with the baseline's own runs."},
		"reason": text,
	})
	comparison := object([]string{"metric", "change_percent", "noise_floor_percent", "decision"}, map[string]any{"metric": text, "change_percent": number, "noise_floor_percent": number, "decision": decision,
		"basis": map[string]any{"type": "string", "enum": []string{"interleaved_control", "drifted_control_runs"}, "description": "Set on a regression: drifted_control_runs is read from runs whose control drifted and can show a setup is worse, never better."}})
	return object([]string{"schema_version", "algorithm_version", "campaign_id", "model_identity", "objective", "intent", "campaign_state", "finished", "simulated_accelerator", "outcome", "metrics", "quality", "noise", "monthly", "workload", "candidates", "warnings", "bottleneck", "appendix", "unknown", "report_digest"}, map[string]any{
		"schema_version": map[string]any{"type": "string", "const": "infercrane.optimization-report/v1"}, "algorithm_version": text,
		"campaign_id": text, "model_identity": text, "objective": text, "intent": text, "campaign_state": text, "finished": boolean,
		"objective_metric":      map[string]any{"type": "string", "enum": []string{"ttft_p95_ms", "latency_p95_ms", "output_token_throughput", "useful_output_throughput"}, "description": "Measured metric the objective ranked on: p95 time to first token for interactive and latency, p95 request latency for those two on a non-streaming (buffered) profile, output throughput for throughput and cost-efficiency, which divides it by the sourced hourly cost, and output throughput of requests within the first-token limit for useful-output."},
		"objective_note":        map[string]any{"type": "string", "description": "Why the objective ranked on another metric than its usual one; absent when it did not."},
		"simulated_accelerator": map[string]any{"type": "boolean", "description": "True when any setup ran on a simulated accelerator or a CPU. Its numbers prove the pipeline, not GPU speed."},
		"banner":                map[string]any{"type": "string", "description": "Fixed text every renderer must show: present only for simulated or CPU runs."},
		"outcome": object([]string{"kind", "headline", "baseline_candidate_id", "baseline_label", "winner_candidate_id", "winner_label", "activated"}, map[string]any{
			"kind":     map[string]any{"type": "string", "enum": []string{"winner_selected", "baseline_kept", "no_winner", "in_progress", "cancelled", "unknown"}},
			"headline": text, "baseline_candidate_id": text, "baseline_label": text, "winner_candidate_id": text, "winner_label": text, "activated": boolean,
		}),
		"metrics": map[string]any{"type": "array", "items": metric},
		"quality": object([]string{"verdict", "basis", "baseline_score", "winner_score", "delta", "regression_percent", "watch_threshold_percent", "block_threshold_percent", "evals"}, map[string]any{
			"verdict": verdict, "basis": map[string]any{"type": "string", "enum": []string{"release_guard", "campaign_quality_gate", "builtin_answer_check", "baseline_kept", "unknown"}}, "source": map[string]any{"type": "string", "enum": []string{"infercrane", "customer"}, "description": "Who produced the winner's deciding evidence."},
			"eval": text, "baseline_score": nullable, "winner_score": nullable, "delta": nullable, "regression_percent": nullable,
			"watch_threshold_percent": nullable, "block_threshold_percent": nullable, "release_guard_evaluation_id": text, "reason": text,
			"evals": map[string]any{"type": "array", "items": qualityEval},
		}),
		"noise": object([]string{"basis", "control_runs", "candidate_runs", "control_drift_percent", "drift_limit_percent", "objective_change_percent", "objective_noise_floor_percent", "objective_decision"}, map[string]any{
			"basis": map[string]any{"type": "string", "enum": []string{"interleaved_control", "unknown"}}, "candidate_id": text,
			"control_runs": integer, "candidate_runs": integer, "control_drift_percent": nullable, "drift_limit_percent": nullable,
			"objective_metric": text, "objective_change_percent": nullable, "objective_noise_floor_percent": nullable, "objective_decision": decision, "reason": text,
		}),
		"monthly": object([]string{"basis", "window_seconds", "capture_window_seconds", "capture_cut_off", "requests_in_window", "output_tokens_in_window", "monthly_output_tokens", "hours_per_month", "baseline_usd", "winner_usd", "change_usd", "change_percent", "decision"}, map[string]any{
			"basis": map[string]any{"type": "string", "enum": []string{"replayed_traffic", "unknown"}}, "trace_digest": text,
			"window_seconds":         map[string]any{"type": []string{"number", "null"}, "description": "Time the replayed volume is divided by: the capture window, or, when the capture was cut off at its request limit, the span from the first to the last kept request."},
			"capture_window_seconds": map[string]any{"type": []string{"number", "null"}, "description": "The whole capture window."},
			"capture_cut_off":        map[string]any{"type": []string{"boolean", "null"}, "description": "True when the capture reached its request limit and kept only its newest requests. Null for a capture that did not record it; such a projection may be too low."},
			"requests_in_window":     nullableInteger, "output_tokens_in_window": nullableInteger, "monthly_output_tokens": nullable,
			"hours_per_month": number, "baseline_usd": nullable, "winner_usd": nullable, "change_usd": nullable, "change_percent": nullable,
			"decision": decision, "assumption": text, "reason": text,
			"withheld": withheldSchema("The dollar amounts are null; change_percent and the decision stand when both setups are at InferCrane's rate."),
		}),
		"workload": object([]string{"source", "concurrency", "requests_per_run"}, map[string]any{"source": text, "profile": text, "concurrency": nullableInteger, "requests_per_run": nullableInteger, "method": text}),
		"candidates": map[string]any{"type": "array", "items": object([]string{"id", "label", "role", "state", "output_tokens_per_second", "requests_per_second", "ttft_p95_ms", "tpot_p95_ms", "latency_p95_ms", "cost_per_million_output_tokens", "error_rate_percent", "output_tokens_per_request", "versus_baseline"}, map[string]any{
			"id": text, "label": text, "role": map[string]any{"type": "string", "enum": []string{"baseline", "baseline_kept", "winner", "candidate"}}, "state": text, "failure_code": text,
			"output_tokens_per_second": nullable, "requests_per_second": nullable, "ttft_p95_ms": nullable, "tpot_p95_ms": nullable, "latency_p95_ms": nullable, "cost_per_million_output_tokens": nullable, "cost_withheld": withheldSchema("cost_per_million_output_tokens is null."),
			"error_rate_percent":        map[string]any{"type": []string{"number", "null"}, "description": "Share of the setup's measured requests that failed, in percent. Null when not recorded."},
			"output_tokens_per_request": map[string]any{"type": []string{"number", "null"}, "description": "Mean server-counted output tokens of a successful request in the setup's own runs. Null when any run did not record it."},
			"guards":                    map[string]any{"type": "array", "items": guard, "description": "Why the setup cannot be chosen whatever it gained: it failed more requests than the baseline, or answered more than 5% shorter."},
			"versus_baseline":           map[string]any{"oneOf": []any{comparison, map[string]any{"type": "null"}}}, "reason": text,
			"confirmation": map[string]any{"allOf": []any{comparison}, "description": "The objective comparison measured again on fresh servers. A gain in versus_baseline counts only when this shows it too. Absent when no second window was measured."},
			"answer_check": object([]string{"verdict", "score", "regression_percent", "watch_threshold_percent", "block_threshold_percent", "reason"}, map[string]any{
				"verdict": verdict, "source": map[string]any{"type": "string", "enum": []string{"infercrane", "customer"}}, "suite": text,
				"reference": map[string]any{"type": "boolean", "description": "True for the setup whose answers the others are compared with."},
				"score":     nullable, "regression_percent": nullable, "watch_threshold_percent": nullable, "block_threshold_percent": nullable,
				"prompts": integer, "tool_call_cases": integer, "tool_calls_broken": integer, "evidence_id": text, "reason": text,
			}),
			"regressions": map[string]any{"type": "array", "items": comparison, "description": "Headline outcomes (throughput, p95 time to first token, p95 latency) on which the setup measured worse than the baseline in its own window."},
			"technique":   ref("OptimizationCandidateTechnique"),
		})},
		"warnings": map[string]any{"type": "array", "items": text, "description": "One line per setup that failed more requests or answered shorter than the baseline. A speed or cost gain may come from that."},
		"bottleneck": object([]string{"state", "source", "gpu_telemetry", "signals"}, map[string]any{
			"state": map[string]any{"type": "string", "enum": []string{"measured", "unknown"}}, "source": text, "gpu_telemetry": text, "reason": text,
			"signals": map[string]any{"type": "array", "items": object([]string{"name", "stat", "baseline", "winner"}, map[string]any{"name": text, "stat": text, "unit": text, "baseline": nullable, "winner": nullable})},
		}),
		"appendix": object([]string{"winner", "baseline", "evidence"}, map[string]any{
			"winner": nullableSetup, "baseline": nullableSetup,
			"evidence": map[string]any{"type": "array", "items": object([]string{"kind", "digest"}, map[string]any{"kind": text, "id": text, "digest": text, "subject": text})},
		}),
		"unknown":       map[string]any{"type": "array", "items": text, "description": "Paths of report fields whose input is missing or incomparable."},
		"report_digest": map[string]any{"type": "string", "pattern": "^sha256:[a-f0-9]{64}$"},
		"current_api":   currentAPISchema(object, text, nullable, nullableInteger, verdict),
	})
}

// currentAPISchema documents the closed API a migration campaign compares
// with. It is present only for migration campaigns.
func currentAPISchema(object func([]string, map[string]any) map[string]any, text, nullable, nullableInteger, verdict map[string]any) map[string]any {
	nullableTime := map[string]any{"type": []string{"string", "null"}, "format": "date-time"}
	schema := object([]string{"endpoint", "binding", "model", "cost", "latency", "quality"}, map[string]any{
		"endpoint": text, "binding": text, "model": text,
		"baseline_kind": map[string]any{"type": "string", "enum": []string{"deployment"}, "description": "Set when the baseline is an open model the endpoint already serves; absent for a closed API. A deployment has no rate card, so its cost and any change against it stay null."},
		"cost": object([]string{"basis", "valid_until", "input_tokens", "cached_input_tokens", "output_tokens", "blended_usd_per_million_tokens", "usd_per_million_output_tokens", "monthly_usd", "winner_monthly_usd", "monthly_change_usd", "monthly_change_percent"}, map[string]any{
			"basis":     map[string]any{"type": "string", "enum": []string{"rate_card_at_replayed_volume", "unknown"}},
			"authority": map[string]any{"type": "string", "enum": []string{"list_price", "contract"}}, "rate_card_id": text, "source": text, "valid_until": nullableTime,
			"input_tokens": nullableInteger, "cached_input_tokens": nullableInteger, "output_tokens": nullableInteger,
			"blended_usd_per_million_tokens": map[string]any{"type": []string{"number", "null"}, "description": "Cost of the captured requests divided by all their input and output tokens, per million."},
			"usd_per_million_output_tokens":  map[string]any{"type": []string{"number", "null"}, "description": "Cost of the captured requests per million output tokens, comparable with the setups' cost per million output tokens."},
			"monthly_usd":                    nullable, "winner_monthly_usd": nullable, "monthly_change_usd": nullable, "monthly_change_percent": nullable, "reason": text,
			"withheld": withheldSchema("The chosen setup's monthly cost and the change against this API are null, since with this API's own cost either would state the rate."),
		}),
		"latency": object([]string{"basis", "window_start", "window_end", "requests", "ttft_p95_ms", "latency_p95_ms", "winner_ttft_p95_ms", "note"}, map[string]any{
			"basis":        map[string]any{"type": "string", "enum": []string{"observed_live_traffic", "unknown"}},
			"window_start": nullableTime, "window_end": nullableTime, "requests": map[string]any{"type": "integer"},
			"ttft_p95_ms": nullable, "latency_p95_ms": nullable, "winner_ttft_p95_ms": nullable,
			"note": map[string]any{"type": "string", "description": "Observed on live traffic in a different window from the setups' measurements; not a side-by-side run."}, "reason": text,
		}),
		"quality": object([]string{"verdict", "basis", "margin_percent", "current_api_score", "winner_score", "interval_lower_percent", "interval_upper_percent"}, map[string]any{
			"verdict": verdict, "basis": map[string]any{"type": "string", "enum": []string{"signed_migration_verdict", "unknown"}},
			"verdict_id": text, "suite": text, "evaluator": text, "margin_percent": nullable, "current_api_score": nullable, "winner_score": nullable,
			"interval_lower_percent": nullable, "interval_upper_percent": nullable, "reason": text,
		}),
	})
	schema["description"] = "Present only for a migration campaign: the baseline the setups would replace, a closed API measured by its rate card at your replayed traffic (an open model you serve has no rate card, so its cost is unknown), its observed live latency, and the chosen setup's signed quality verdict against it."
	return schema
}

func optimizationCampaignCandidateSchema() map[string]any {
	text, timestamp, object := map[string]any{"type": "string"}, map[string]any{"type": "string", "format": "date-time"}, map[string]any{"type": "object"}
	return map[string]any{"type": "object", "additionalProperties": false, "required": []string{"id", "proposal_candidate_id", "rank", "state", "evidence_state", "target_endpoint", "deployment_spec", "predicted_evidence", "actual_evidence", "deployment_name", "revision_id", "benchmark_id", "quality_evidence_id", "lab_evaluation_id", "release_guard_evaluation_id", "optimized_artifact_id", "failure_code", "created_at", "updated_at", "label", "control", "state_entered_at", "measurement"}, "properties": map[string]any{
		"id": text, "proposal_candidate_id": text, "rank": map[string]any{"type": "integer", "minimum": 1}, "state": text, "evidence_state": text, "target_endpoint": text,
		"deployment_spec": object, "predicted_evidence": object, "actual_evidence": object,
		"deployment_name": text, "revision_id": text, "benchmark_id": text, "quality_evidence_id": text, "lab_evaluation_id": text, "release_guard_evaluation_id": text, "optimized_artifact_id": text, "failure_code": text,
		"quality":    ref("OptimizationCandidateQuality"),
		"reason":     ref("OptimizationCandidateReason"),
		"created_at": timestamp, "updated_at": timestamp,
		"label":                map[string]any{"type": "string", "description": "What the setup changes, in plain words: the description written into the proposal when it has one, else the recognized serving flags (for example \"Speculative decoding (n-gram)\"), else \"<engine> defaults\". It describes configuration, never performance."},
		"control":              map[string]any{"type": "boolean", "description": "True for the campaign control, the current setup every other candidate is measured against."},
		"state_entered_at":     map[string]any{"type": "object", "additionalProperties": timestamp, "description": "First time the candidate entered each state, keyed by state. States the candidate never reached, or that a control plane released before this field never timed, are absent."},
		"measurement":          map[string]any{"oneOf": []any{ref("OptimizationCandidateMeasurement"), map[string]any{"type": "null"}}},
		"machine_replacements": map[string]any{"type": "integer", "minimum": 0, "description": "Machines of this setup that were lost mid-run and replaced. A run replaces at most two per setup, and only while the approved cap covers it. A control plane released before this field omits it."},
		"technique":            ref("OptimizationCandidateTechnique"),
	}}
}

// optimizationCandidateTechniqueSchema is the technique that made a setup
// (internal/optimizationreport.TechniqueView): the manifest's declaration,
// the campaign's measured result, and the claim the result supports.
func optimizationCandidateTechniqueSchema() map[string]any {
	words := map[string]any{"type": "array", "items": map[string]any{"type": "string"}}
	return map[string]any{"type": "object", "additionalProperties": false,
		"required":    []string{"id", "version", "label", "relieves", "costs", "required_evidence", "changes_answers", "claim", "unknown"},
		"description": "Set only for a setup a technique-contract technique made (docs/features/technique-contract.mdx). The claim is judged against the technique's manifest, so a result can never drop a requirement.",
		"properties": map[string]any{
			"id":                map[string]any{"type": "string", "description": "The technique's manifest ID, for example tuned-moe-kernels, trained-draft, adaptive-speculation, adaptive-speculation-one-engine."},
			"version":           map[string]any{"type": "string"},
			"label":             map[string]any{"type": "string"},
			"relieves":          words,
			"costs":             words,
			"required_evidence": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Evidence names every result of the technique must carry besides the five fields."},
			"changes_answers":   map[string]any{"type": "boolean"},
			"artifact": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"kind", "runs_in", "uses_customer_content"}, "properties": map[string]any{
				"kind": map[string]any{"type": "string"}, "digest": map[string]any{"type": "string", "pattern": "^sha256:[a-f0-9]{64}$"}, "runs_in": map[string]any{"type": "string", "enum": []string{"customer-account", "disposable-gpu-container"}}, "uses_customer_content": map[string]any{"type": "boolean"},
			}},
			"fallback": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"serves", "reason"}, "properties": map[string]any{
				"serves": map[string]any{"type": "string", "enum": []string{"starting-setup", "engine-default"}}, "reason": map[string]any{"type": "string"},
			}},
			"result":  map[string]any{"type": "object", "description": "The campaign's measurement as a technique result (schemas/technique-result-v1.schema.json). Absent until the setup is measured."},
			"claim":   map[string]any{"type": "string", "enum": []string{"shown", "not shown"}, "description": "shown only for a gain a fresh machine measured again (evidence.fresh-machine-confirmation), with every field and the technique's evidence present."},
			"unknown": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "What a shown claim still needs: result fields and evidence names (evidence.NAME), or measured when nothing was measured yet."},
		}}
}

// optimizationCandidateMeasurementSchema is a candidate's live interleaved
// measurement. Values are copied from AIPerf; absent means not reported.
func optimizationCandidateMeasurementSchema() map[string]any {
	text, timestamp, integer, number := map[string]any{"type": "string"}, map[string]any{"type": "string", "format": "date-time"}, map[string]any{"type": "integer", "minimum": 0}, map[string]any{"type": "number"}
	run := map[string]any{"type": "object", "additionalProperties": false, "required": []string{"kind", "arm", "started_at", "requests"}, "properties": map[string]any{
		"kind": map[string]any{"type": "string", "enum": []string{"warmup", "turn"}}, "arm": map[string]any{"type": "string", "enum": []string{"control", "candidate"}},
		"turn":       map[string]any{"type": "integer", "minimum": 1, "description": "1-based turn number; absent for warmups."},
		"started_at": timestamp, "ended_at": timestamp, "duration_seconds": number, "requests": integer, "failed": integer,
		"output_token_throughput": number, "ttft_p95_ms": number, "latency_p95_ms": number,
		"error": map[string]any{"type": "string", "description": "Bounded reason when the invocation failed."},
	}}
	return map[string]any{"type": "object", "additionalProperties": false, "required": []string{"method", "started_at", "updated_at", "turns_planned", "warmups_planned", "turns_done", "current", "runs"}, "description": "Each AIPerf invocation of the candidate's measurement so far. A turn is one measured run of either arm: with a live control, C X C X C X C after one warmup per arm. turns_planned shrinks when the control drops out.", "properties": map[string]any{
		"method": text, "started_at": timestamp, "updated_at": timestamp,
		"turns_planned": integer, "warmups_planned": integer, "turns_done": integer,
		"current": map[string]any{"oneOf": []any{run, map[string]any{"type": "null"}}, "description": "The invocation running now, or null."},
		"runs":    map[string]any{"type": "array", "items": run},
	}}
}

// optimizationRunProgressSchema is where a run is as a whole.
func optimizationRunProgressSchema() map[string]any {
	nullableTimestamp := map[string]any{"type": []string{"string", "null"}, "format": "date-time"}
	nullable := nullableNumberSchema()
	return map[string]any{"type": "object", "additionalProperties": false, "required": []string{"stage", "started_at", "ended_at", "elapsed_seconds", "setups_total", "setups_measured", "turns_done", "turns_total", "eta"}, "description": "Where the run is, derived from candidate states rather than the aggregate campaign state, which reads ranked as soon as one candidate is ranked.", "properties": map[string]any{
		"stage":           map[string]any{"type": "string", "enum": []string{"awaiting_approval", "running", "comparing", "decided", "cancelled"}},
		"started_at":      map[string]any{"type": []string{"string", "null"}, "format": "date-time", "description": "Approval time."},
		"ended_at":        map[string]any{"type": []string{"string", "null"}, "format": "date-time", "description": "When the last candidate reached its decision; null while running or when a decision time was never recorded."},
		"elapsed_seconds": nullable, "setups_total": map[string]any{"type": "integer"}, "setups_measured": map[string]any{"type": "integer"},
		"turns_done":  map[string]any{"type": "integer"},
		"turns_total": map[string]any{"type": []string{"integer", "null"}, "description": "Measured turns the run expects; null when a finished candidate's turns were never recorded."},
		"eta": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"state", "basis", "remaining_seconds", "completes_at", "observed"}, "description": "An estimate, built only from step durations this run already observed. Unknown until every remaining kind of step was timed once; never covers waiting for a person.", "properties": map[string]any{
			"state": map[string]any{"type": "string", "enum": []string{"estimated", "unknown"}}, "basis": map[string]any{"type": "string", "const": "observed_durations"},
			"remaining_seconds": nullable, "completes_at": nullableTimestamp,
			"observed": map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "integer"}, "description": "How many provisioning, warmup, turn, and answer-check durations the estimate uses."},
			"reason":   map[string]any{"type": "string"},
		}},
	}}
}

// optimizationRunSpendSchema is the run's spend so far.
func optimizationRunSpendSchema() map[string]any {
	nullable := nullableNumberSchema()
	return map[string]any{"type": "object", "additionalProperties": false, "required": []string{"state", "basis", "label", "estimated_usd", "replica_seconds", "cap_usd"}, "description": "Spend so far, estimated from each candidate's sourced hourly quote, divided by its quoted maximum replica count, times how long its replicas existed. It is not an invoice. Unknown when a setup held servers without a recorded quote or its servers cannot be attributed yet.", "properties": map[string]any{
		"state": map[string]any{"type": "string", "enum": []string{"estimated", "unknown"}}, "basis": map[string]any{"type": "string", "const": "quoted_rate_x_replica_seconds"},
		"label": map[string]any{"type": "string", "const": "estimated from quoted rate"}, "estimated_usd": nullable, "replica_seconds": nullable, "cap_usd": nullable,
		"reason": map[string]any{"type": "string"},
	}}
}

func reasonEvidenceSchema() map[string]any {
	return map[string]any{"type": "array", "items": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"signal", "observed", "unit"}, "properties": map[string]any{
		"signal": map[string]any{"type": "string"}, "observed": map[string]any{"type": "number"}, "comparison": map[string]any{"type": "string"},
		"threshold": map[string]any{"type": "number"}, "unit": map[string]any{"type": "string"},
	}}}
}

// optimizationCandidateReasonSchema documents why a diagnosis-ordered proposal
// includes a candidate. Priority and expected benefit are planning priors.
func optimizationCandidateReasonSchema() map[string]any {
	text, texts := map[string]any{"type": "string"}, map[string]any{"type": "array", "items": map[string]any{"type": "string"}}
	return map[string]any{"type": "object", "additionalProperties": false, "required": []string{"role", "label", "priority", "expected_benefit", "rules", "summary", "evidence"}, "description": "Why the proposal included this setup. Present only when the proposal was ordered by an endpoint diagnosis. Priority and expected_benefit order measurement; they are never a measured or predicted gain.", "properties": map[string]any{
		"role":             map[string]any{"type": "string", "enum": []string{"control", "diagnosis", "reference", "copy"}, "description": "control is the starting setup every other setup is measured against; diagnosis was chosen by a diagnosis rule; reference tests the diagnosis's own choice (the starting setup without its speculation, the neighbouring draft length, or a speculation and precision pair); copy is the starting setup with only a sampling seed added, which measures the machine difference and must not win. Only diagnosis names a technique."},
		"technique":        text,
		"label":            text,
		"priority":         map[string]any{"type": "integer", "minimum": 0, "maximum": 100},
		"expected_benefit": map[string]any{"type": "string", "enum": []string{"high", "medium", "low", "baseline", "check"}, "description": "A planning prior for a diagnosis setup; baseline for the control; check for a reference or the copy, which test the plan rather than promise a gain."},
		"rules":            texts,
		"summary":          text,
		"evidence":         reasonEvidenceSchema(),
	}}
}

// optimizationDiagnosisPlanSchema documents how a recorded diagnosis chose and
// ordered a campaign's setups.
func optimizationDiagnosisPlanSchema() map[string]any {
	text, texts := map[string]any{"type": "string"}, map[string]any{"type": "array", "items": map[string]any{"type": "string"}}
	return map[string]any{"type": "object", "additionalProperties": false, "required": []string{"rules_version", "endpoint", "state", "primary_bottleneck", "summary", "techniques", "needed_evidence", "window_start", "window_end"}, "description": "The endpoint diagnosis that ordered this campaign's setups. Absent when the proposal was not ordered by a diagnosis or cannot be read. It explains what was chosen and why, not how anything performed.", "properties": map[string]any{
		"rules_version":      text,
		"endpoint":           text,
		"state":              map[string]any{"type": "string", "enum": []string{"applied", "not_ready", "reliability_blocked", "no_actionable_findings", "no_starting_setup"}},
		"primary_bottleneck": text,
		"summary":            text,
		"needed_evidence":    map[string]any{"type": "array", "items": text, "description": "What to collect before a diagnosis can choose a change, such as serving-engine metrics. Set when the campaign measures only the starting setup."},
		"prior": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"algorithm", "inputs", "records", "added"},
			"description": "The measured results that changed the order of the rules' choices: the ranking's algorithm, the sha256 of every result it read, how many, and the techniques it added. Absent when measured results changed nothing, so the plan follows from its input alone.",
			"properties": map[string]any{"algorithm": text, "inputs": map[string]any{"type": "string", "pattern": "^sha256:[a-f0-9]{64}$"}, "records": map[string]any{"type": "integer", "minimum": 0},
				"added": map[string]any{"type": "array", "items": text}}},
		"cache_room": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"load", "running", "cache_use_percent", "current_drafts", "draft_lengths"}, "description": "How many requests fit at once per server with each draft length of the model's own prediction head, beside the load the server is asked to hold, from the engine's cache readings. A prediction, not a measured result. Absent when the engine did not report cache use and running requests.", "properties": map[string]any{
			"load": map[string]any{"type": "number", "description": "Requests running plus waiting per server."}, "running": map[string]any{"type": "number"}, "cache_use_percent": map[string]any{"type": "number"},
			"blocks": map[string]any{"type": "number", "description": "Cache blocks per server the engine reported."}, "current_drafts": map[string]any{"type": "integer", "minimum": 0},
			"draft_lengths": map[string]any{"type": "array", "items": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"drafts", "room", "basis", "fits"}, "properties": map[string]any{
				"drafts": map[string]any{"type": "integer", "minimum": 0}, "blocks_per_request": map[string]any{"type": "number"}, "room": map[string]any{"type": "number"},
				"basis": map[string]any{"type": "string", "enum": []string{"measured", "predicted", "upper_bound", "lower_bound"}, "description": "measured for the server's own draft length; predicted for another; upper_bound when predicted from a server without a prediction head loaded; lower_bound for no speculation predicted from a server with one."},
				"fits":  map[string]any{"type": "boolean", "description": "Room above the load."},
			}}},
			"bands": map[string]any{"type": "array", "description": "Predicted setup per load band: the most draft tokens that still fit. Predicted from one window, never measured per band.", "items": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"drafts"}, "properties": map[string]any{
				"up_to": map[string]any{"type": "number", "description": "Largest load of the band; absent for the band above every room."}, "drafts": map[string]any{"type": "integer", "minimum": 0},
			}}},
			"precision": map[string]any{"type": "array", "description": "Room predicted with each precision change: an FP8 KV cache from the engine's blocks alone, FP8 weights and both also from the model's memory as the model check read it. Absent when the engine did not report its cache layout or the model keeps recurrent state.", "items": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"technique", "blocks", "room", "basis", "fits"}, "properties": map[string]any{
				"technique": map[string]any{"type": "string", "enum": []string{"fp8-kv-cache", "fp8-weights", "fp8-weights-kv-cache"}},
				"blocks":    map[string]any{"type": "number", "description": "Cache blocks per server predicted with the change."},
				"room":      map[string]any{"type": "number"},
				"basis":     map[string]any{"type": "string", "enum": []string{"upper_bound"}, "description": "Always an upper bound: embeddings and some layers stay at 16 bits, and the engine sizes its own buffers anew."},
				"fits":      map[string]any{"type": "boolean", "description": "Room above the load."},
			}}},
		}},
		"window_start": map[string]any{"type": "string", "format": "date-time"},
		"window_end":   map[string]any{"type": "string", "format": "date-time"},
		"techniques": map[string]any{"type": "array", "items": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"technique", "label", "priority", "expected_benefit", "rules", "reason", "evidence", "candidate_ids"}, "properties": map[string]any{
			"technique": text, "label": text, "priority": map[string]any{"type": "integer", "minimum": 0, "maximum": 100},
			"expected_benefit": map[string]any{"type": "string", "enum": []string{"high", "medium", "low"}},
			"rules":            texts, "reason": text, "evidence": reasonEvidenceSchema(),
			"candidate_ids": map[string]any{"type": "array", "items": text, "description": "Proposal candidate IDs that apply this technique; match them to campaign candidates by proposal_candidate_id."},
			"skipped":       map[string]any{"type": "string", "description": "Why no candidate applies this technique."},
		}}},
	}}
}

func optimizationCandidateQualitySchema() map[string]any {
	text, number := map[string]any{"type": "string"}, map[string]any{"type": "number"}
	return map[string]any{"type": "object", "additionalProperties": false, "required": []string{"state", "check", "reason"}, "description": "The candidate's answer-quality step, derived from persisted state. Answers and prompts are never returned.", "properties": map[string]any{
		"state":                 map[string]any{"type": "string", "enum": []string{"pending", "checking", "waiting_for_eval_set", "waiting_for_evidence", "passed", "watch", "blocked", "inconclusive", "not_run"}},
		"check":                 map[string]any{"type": "string", "enum": []string{"builtin", "customer_evidence"}},
		"source":                map[string]any{"type": "string", "enum": []string{"infercrane", "customer"}, "description": "Who produced the deciding evidence: InferCrane's built-in check or the customer's signed evaluation."},
		"role":                  map[string]any{"type": "string", "enum": []string{"reference", "candidate"}, "description": "reference when this revision's own answers are what the other candidates are compared with."},
		"suite":                 text,
		"suite_version":         text,
		"evaluator":             map[string]any{"type": "string", "description": "What scored the deciding evidence: infercrane-builtin (answer agreement with the reference), infercrane-task (a task score, item by item), infercrane-graded, or the customer's own evaluator."},
		"eval_set":              map[string]any{"type": "string", "description": "Digest of the customer eval set the campaign named."},
		"prompt_count":          map[string]any{"type": "integer", "minimum": 1},
		"score":                 map[string]any{"type": "number", "minimum": 0, "maximum": 1, "description": "Built-in: mean answer agreement with the reference. Customer: the evaluator's score."},
		"regression_percent":    number,
		"watch_limit_percent":   number,
		"block_limit_percent":   number,
		"reference_revision_id": text,
		"evidence_id":           text,
		"tool_calls":            qualityToolCallScoresSchema(),
		"divergence":            qualityDivergenceSchema(),
		"reason":                text,
		"command":               map[string]any{"type": "string", "description": "The exact command that unblocks a waiting step."},
	}}
}

// optimizationBandStudySchema documents a band study: the verdict per load
// band read from finished campaigns, one per load.
func optimizationBandStudySchema() map[string]any {
	text, number := map[string]any{"type": "string"}, map[string]any{"type": "number"}
	texts := map[string]any{"type": "array", "items": text}
	setup := map[string]any{"type": "object", "additionalProperties": false, "required": []string{"id", "gain", "output_gain", "ahead"}, "properties": map[string]any{
		"id": text, "gain": map[string]any{"type": []any{"number", "null"}}, "output_gain": map[string]any{"type": []any{"number", "null"}}, "ahead": map[string]any{"type": "boolean"}, "held_back": text}}
	band := map[string]any{"type": "object", "additionalProperties": false, "required": []string{"key", "kind", "load", "current", "spread", "noise_floor", "repeats_steady", "decision", "setups", "reason"}, "properties": map[string]any{
		"key": text, "kind": text, "load": map[string]any{"type": "integer"}, "current": number, "spread": number, "copy_gain": number, "noise_floor": number,
		"repeats_steady": map[string]any{"type": "boolean"}, "copy_inside_noise": map[string]any{"type": "boolean"},
		"decision": map[string]any{"type": "string", "enum": []string{"winner", "keep_current", "no_decision", "unknown"}}, "winner": text,
		"setups": map[string]any{"type": "array", "items": setup}, "reason": text}}
	switchBand := map[string]any{"type": "object", "additionalProperties": false, "required": []string{"engine"}, "properties": map[string]any{
		"up_to": map[string]any{"type": "integer", "minimum": 1, "description": "The band's largest load in requests at once; absent for the last band, above every other."}, "engine": text}}
	verdict := map[string]any{"type": "object", "additionalProperties": false, "required": []string{"metric", "bands", "summary", "winners", "reason"}, "properties": map[string]any{
		"metric": text, "bands": map[string]any{"type": "array", "items": band}, "summary": map[string]any{"type": "string", "enum": []string{"one_setup", "setup_per_band", "incomplete"}},
		"winners": map[string]any{"type": "object", "additionalProperties": text}, "reason": text,
		"switch_bands": map[string]any{"type": "array", "items": switchBand, "description": "The band table a per-server switch serves from; present only when every band decided and the bands are one kind of traffic."}}}
	studySetup := map[string]any{"type": "object", "additionalProperties": false, "required": []string{"label", "engine", "engine_version", "args"}, "properties": map[string]any{
		"label": text, "engine": text, "engine_version": text, "args": texts, "env": map[string]any{"type": "object", "additionalProperties": text}}}
	campaign := map[string]any{"type": "object", "additionalProperties": false, "required": []string{"id", "band", "outcome"}, "properties": map[string]any{"id": text, "band": text, "outcome": text}}
	return map[string]any{"type": "object", "additionalProperties": false, "required": []string{"schema_version", "model", "current", "campaigns", "setups", "verdict"},
		"description": "Each finished campaign is its load band's verdict: its judge's winner, confirmed on fresh servers, or the current setup kept. Setups are keyed by what they serve (model, engine, flags, environment, GPUs), so one setup has one key across campaigns.",
		"properties": map[string]any{
			"schema_version": map[string]any{"type": "string", "enum": []string{"infercrane.dev/band-study/v1"}}, "model": text, "current": text,
			"campaigns": map[string]any{"type": "array", "items": campaign}, "setups": map[string]any{"type": "object", "additionalProperties": studySetup}, "verdict": verdict,
		}}
}

func qualityDivergenceSchema() map[string]any {
	count := map[string]any{"type": "integer", "minimum": 0}
	kl := map[string]any{"type": "number", "minimum": 0}
	return map[string]any{"type": "object", "additionalProperties": false, "required": []string{"method", "top_k", "prompts", "prefill_tokens", "prefill_mean_kl", "generation_tokens", "generation_mean_kl", "generation_max_kl"},
		"description": "InferCrane's built-in check, for a setup that changes numeric precision: both servers read the reference's prompt and its own greedy answer as one forced sequence, and each position's KL divergence of this setup from the reference is taken over the reference's top tokens plus one bucket for the rest. Prefill is the prompt's positions, generation the answer's. Evidence only; it passes or blocks nothing. Absent when not measured, including when a server does not return prompt log probabilities.",
		"properties": map[string]any{
			"method": map[string]any{"type": "string", "enum": []string{"forced-decoding-kl-top-k-v1"}}, "top_k": map[string]any{"type": "integer", "minimum": 1, "maximum": 64},
			"prompts": map[string]any{"type": "integer", "minimum": 1}, "prefill_tokens": count, "prefill_mean_kl": kl,
			"generation_tokens": map[string]any{"type": "integer", "minimum": 1, "description": "Answer positions read: the sample size of the generation values."}, "generation_mean_kl": kl, "generation_max_kl": kl,
			"prompt_set":         map[string]any{"type": "string", "maxLength": 128, "description": "The prompts read: the task set's own items when the campaign has a task set, else infercrane-divergence, built-in prompts with long open answers."},
			"prompt_set_version": map[string]any{"type": "string", "maxLength": 256, "description": "The prompt set's version@digest."},
			"max_answer_tokens":  map[string]any{"type": "integer", "minimum": 0, "maximum": 4096, "description": "The cap on each reference answer read."},
		}}
}

func qualityToolCallScoresSchema() map[string]any {
	count := map[string]any{"type": "integer", "minimum": 0}
	kinds := map[string]any{"type": "object", "additionalProperties": false, "required": []string{"missing_call", "malformed_arguments", "wrong_function", "schema_invalid", "extra_calls", "unexpected_call"}, "description": "Tool cases by how their calls failed; a case can count under several kinds.", "properties": map[string]any{
		"missing_call": count, "malformed_arguments": count, "wrong_function": count, "schema_invalid": count, "extra_calls": count, "unexpected_call": count,
	}}
	return map[string]any{"type": "object", "additionalProperties": false, "required": []string{"cases", "score", "broken", "reference_invalid", "candidate", "reference"}, "description": "Built-in check over eval-set cases that declare function tools. Present only when the eval set has such cases.", "properties": map[string]any{
		"cases":             map[string]any{"type": "integer", "minimum": 1},
		"score":             map[string]any{"type": "number", "minimum": 0, "maximum": 1, "description": "Mean over tool cases: 1 for a case when the candidate called the same functions with the same arguments as the reference."},
		"broken":            map[string]any{"type": "integer", "minimum": 0, "description": "Cases where the reference's calls validated against the declared schemas and the candidate's did not. One blocks the candidate."},
		"reference_invalid": map[string]any{"type": "integer", "minimum": 0, "description": "Cases where the reference's own calls did not validate; they measure agreement only."},
		"candidate":         kinds,
		"reference":         map[string]any{"allOf": []any{kinds}, "description": "The reference's own failures; missing, extra, and unexpected calls stay 0."},
	}}
}

// datasetManifestSchema is internal/dataset's manifest: names, counts,
// digests, a licence, and dates, never text.
func datasetManifestSchema() map[string]any {
	digest := map[string]any{"type": "string", "pattern": "^sha256:[a-f0-9]{64}$"}
	location := map[string]any{"type": "object", "additionalProperties": false, "required": []string{"kind", "uri"}, "properties": map[string]any{
		"kind":     map[string]any{"type": "string", "enum": []string{"customer-volume", "customer-bucket", "agent-local", "hugging-face"}},
		"uri":      map[string]any{"type": "string", "maxLength": 512, "description": "pvc://NAMESPACE/CLAIM/PATH, s3:// or gs://, local:NAME, or OWNER/NAME."},
		"revision": map[string]any{"type": "string", "pattern": "^[0-9a-f]{40}$", "description": "A Hugging Face location's commit."},
	}}
	return map[string]any{"type": "object", "additionalProperties": false, "description": "An evaluation or training set's manifest. The set itself stays where you keep it.",
		"required": []string{"schema", "name", "version", "kind", "source", "uses", "location", "content_digest", "records", "bytes", "license", "authorship", "created_at"},
		"properties": map[string]any{
			"schema":         map[string]any{"type": "string", "const": "infercrane.dev/dataset/v1"},
			"name":           map[string]any{"type": "string", "pattern": "^[a-z0-9](?:[a-z0-9._-]{0,62}[a-z0-9])?$"},
			"version":        map[string]any{"type": "string", "pattern": "^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$"},
			"kind":           map[string]any{"type": "string", "enum": []string{"capture", "prompt_set", "pairs_set", "graded_eval_set", "task_set"}},
			"source":         map[string]any{"type": "string", "enum": []string{"traffic_capture", "customer_file"}},
			"uses":           map[string]any{"type": "array", "minItems": 1, "maxItems": 2, "uniqueItems": true, "items": map[string]any{"type": "string", "enum": []string{"training", "evaluation"}}},
			"location":       location,
			"content_digest": digest,
			"records":        map[string]any{"type": "integer", "minimum": 1, "maximum": 10000000},
			"bytes":          map[string]any{"type": "integer", "minimum": 1},
			"license": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"spdx"}, "properties": map[string]any{
				"spdx": map[string]any{"type": "string", "const": "LicenseRef-Customer-Owned", "description": "Your own content. Open datasets are not registered yet."},
			}},
			"authorship": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"written_by"}, "properties": map[string]any{
				"written_by": map[string]any{"type": "string", "enum": []string{"people", "models", "mixed", "unknown"}},
				"generators": map[string]any{"type": "array", "maxItems": 16, "items": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"model", "terms"}, "properties": map[string]any{
					"model": map[string]any{"type": "string"}, "terms": map[string]any{"type": "string", "description": "An SPDX identifier, or closed-api."}, "training_allowed": map[string]any{"type": "boolean", "description": "Your record that your agreement allows training on a closed API's text."},
				}}},
			}},
			"consent": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"endpoint", "capture_id", "turned_on_at", "sample_rate"}, "properties": map[string]any{
				"endpoint": map[string]any{"type": "string"}, "capture_id": map[string]any{"type": "string"}, "turned_on_at": map[string]any{"type": "string", "format": "date-time"}, "sample_rate": map[string]any{"type": "number", "exclusiveMinimum": 0, "maximum": 1},
			}},
			"created_at":   map[string]any{"type": "string", "format": "date-time"},
			"expires_at":   map[string]any{"type": "string", "format": "date-time", "description": "Required for your own content: at most 30 days for a capture, 365 for any other set, from its creation. A creation time more than 5 minutes after the control plane's clock is refused."},
			"derived_from": map[string]any{"type": "array", "maxItems": 16, "items": digest},
		}}
}

func qualityEvalSetUploadSchema() map[string]any {
	toolCall := map[string]any{"type": "object", "additionalProperties": false, "required": []string{"id", "type", "function"}, "properties": map[string]any{
		"id":       map[string]any{"type": "string", "minLength": 1, "maxLength": 64},
		"type":     map[string]any{"type": "string", "const": "function"},
		"function": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"name", "arguments"}, "properties": map[string]any{"name": map[string]any{"type": "string"}, "arguments": map[string]any{"type": "string", "description": "JSON text."}}},
	}}
	message := map[string]any{"type": "object", "additionalProperties": false, "required": []string{"role"}, "properties": map[string]any{
		"role":         map[string]any{"type": "string", "enum": []string{"system", "user", "assistant", "tool"}},
		"content":      map[string]any{"type": "string", "maxLength": 8192},
		"tool_calls":   map[string]any{"type": "array", "items": toolCall, "description": "Earlier calls of an assistant turn, to declared functions."},
		"tool_call_id": map[string]any{"type": "string", "description": "The earlier call a tool turn answers."},
	}}
	tool := map[string]any{"type": "object", "additionalProperties": false, "required": []string{"type", "function"}, "properties": map[string]any{
		"type": map[string]any{"type": "string", "const": "function"},
		"function": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"name"}, "properties": map[string]any{
			"name":        map[string]any{"type": "string", "pattern": "^[A-Za-z0-9_-]{1,64}$"},
			"description": map[string]any{"type": "string", "maxLength": 8192},
			"parameters":  map[string]any{"type": "object", "additionalProperties": true, "description": "JSON Schema (draft-07 or 2020-12) the call's arguments must validate against. Remote $ref is refused."},
			"strict":      map[string]any{"type": "boolean"},
		}},
	}}
	toolChoice := map[string]any{"oneOf": []any{
		map[string]any{"type": "string", "enum": []string{"auto", "none", "required"}},
		map[string]any{"type": "object", "additionalProperties": false, "required": []string{"type", "function"}, "properties": map[string]any{"type": map[string]any{"type": "string", "const": "function"}, "function": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"name"}, "properties": map[string]any{"name": map[string]any{"type": "string"}}}}},
	}}
	return map[string]any{"type": "object", "additionalProperties": false, "required": []string{"schema", "name", "version", "prompts"}, "description": "At most 512 KiB, or 1 MiB for a task set (grading answer_line). Unknown fields are rejected. Expected answers are accepted only in a graded set, which names its grading. Schema v2 adds conversations and function tools to a case; a case that declares tools is scored on its tool calls, and a graded set may not declare tools.", "properties": map[string]any{
		"schema":     map[string]any{"type": "string", "enum": []string{"infercrane.dev/quality-eval-set/v1", "infercrane.dev/quality-eval-set/v2"}},
		"name":       map[string]any{"type": "string", "minLength": 1, "maxLength": 128},
		"version":    map[string]any{"type": "string", "minLength": 1, "maxLength": 128},
		"max_tokens": map[string]any{"type": "integer", "minimum": 1, "maximum": 2048, "default": 64, "description": "At most 512, or 2048 for a task set."},
		"grading":    map[string]any{"type": "string", "enum": []string{"exact_match", "token_f1", "answer_line"}, "description": "Makes the set graded: every prompt is scored against its expected answers. answer_line makes a task set: each prompt has one expected answer, a number or a letter A to D, read from the answer's last \"Answer:\" line, and two setups are compared item by item."},
		"prompts": map[string]any{"type": "array", "minItems": 1, "maxItems": 1000, "description": "At most 200, or 1000 for a task set.", "items": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"id"}, "description": "Either prompt (with an optional system) or, in v2, messages.", "properties": map[string]any{
			"id":          map[string]any{"type": "string", "pattern": "^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$"},
			"system":      map[string]any{"type": "string", "maxLength": 8192},
			"prompt":      map[string]any{"type": "string", "minLength": 1, "maxLength": 8192},
			"messages":    map[string]any{"type": "array", "minItems": 1, "maxItems": 64, "items": message, "description": "v2: a conversation that ends with a user or tool turn."},
			"tools":       map[string]any{"type": "array", "minItems": 1, "maxItems": 64, "items": tool, "description": "v2: OpenAI function tools the model may call."},
			"tool_choice": toolChoice,
			"expected":    map[string]any{"type": "array", "minItems": 1, "maxItems": 8, "items": map[string]any{"type": "string", "minLength": 1, "maxLength": 8192}, "description": "Accepted answers; only in a graded set, where every prompt needs them."},
		}}},
	}}
}

func qualityEvidenceListSchema() map[string]any {
	return map[string]any{"type": "object", "additionalProperties": false, "required": []string{"data", "verdicts", "content_recorded"}, "properties": map[string]any{
		"data": map[string]any{"type": "array", "items": map[string]any{"type": "object", "additionalProperties": true, "properties": map[string]any{
			"campaign_id":            map[string]any{"type": "string", "description": "A graded check row only: the migration run that recorded it, as signed in the verdict that names the row's payload digest. Absent when no verdict names it."},
			"candidate_run_id":       map[string]any{"type": "string", "description": "A graded check row only: the run's setup the row judged, as recorded with that verdict; the verdict does not sign it."},
			"migration_verdict_id":   map[string]any{"type": "string", "description": "A graded check row only: the verdict that decides that setup at the row's revision now, by the migration rule; a later BLOCK or UNKNOWN can decide over the PASS recorded with the row."},
			"migration_verdict":      map[string]any{"type": "string", "enum": []string{"PASS", "BLOCK", "UNKNOWN"}, "description": "That verdict's word. A graded row's passed flag never decides it."},
			"migration_verdict_read": map[string]any{"type": "boolean", "description": "A graded check row only: false when its verdicts could not be read, so the absent fields are not known rather than absent; true when they were read, with or without a verdict naming the row."},
		}}},
		"verdicts":         ref("QualityVerdicts"),
		"content_recorded": map[string]any{"type": "boolean", "const": false},
	}}
}

func qualityVerdictsSchema() map[string]any {
	verdicts := []string{"PASS", "WATCH", "BLOCK", "UNKNOWN"}
	return map[string]any{"type": "object", "additionalProperties": false, "required": []string{"state", "decision_authority"}, "description": "Verdicts for the current candidate against the active revision under persisted Release Guard policy. Only state compared carries verdict, comparison_mode, reference, candidate, and evals. The stored Release Guard evaluation remains the decision of record.", "properties": map[string]any{
		"state":                    map[string]any{"type": "string", "enum": []string{"compared", "no_candidate", "not_gated", "unavailable"}},
		"decision_authority":       map[string]any{"type": "string"},
		"verdict":                  map[string]any{"type": "string", "enum": verdicts, "description": "Per-model verdict: the most severe eval verdict. UNKNOWN when evidence is missing or not comparable."},
		"comparison_mode":          map[string]any{"type": "string", "enum": []string{"threshold", "bootstrap"}},
		"minimum_score":            map[string]any{"type": "number"},
		"watch_regression_percent": map[string]any{"type": "number"},
		"max_regression_percent":   map[string]any{"type": "number"},
		"reference":                ref("QualitySubject"),
		"candidate":                ref("QualitySubject"),
		"evals":                    map[string]any{"type": "array", "items": ref("QualityEvalVerdict")},
	}}
}

func qualityEvalVerdictSchema() map[string]any {
	text, number := map[string]any{"type": "string"}, map[string]any{"type": "number"}
	return map[string]any{"type": "object", "additionalProperties": false, "required": []string{"suite", "suite_version", "evaluator", "evaluator_version", "verdict", "code", "message", "candidate_evidence_id", "candidate_score", "candidate_passed"}, "properties": map[string]any{
		"suite": text, "suite_version": text, "evaluator": text, "evaluator_version": text,
		"verdict":               map[string]any{"type": "string", "enum": []string{"PASS", "WATCH", "BLOCK", "UNKNOWN"}},
		"code":                  text,
		"message":               text,
		"candidate_evidence_id": text, "candidate_score": number, "candidate_passed": map[string]any{"type": "boolean"},
		"reference_evidence_id": text, "reference_score": number,
		"delta":              map[string]any{"type": "number", "description": "Candidate score minus reference score; negative is a drop."},
		"regression_percent": map[string]any{"type": "number", "description": "Drop relative to the reference score."},
		"limit":              map[string]any{"type": "number", "description": "Persisted threshold that decided a WATCH or BLOCK verdict."},
		"bootstrap":          map[string]any{"type": "object", "additionalProperties": true},
		"follow_up":          map[string]any{"type": "string", "description": "Operator action recorded for a WATCH verdict."},
	}}
}

func nullableNumberSchema() map[string]any {
	return map[string]any{"type": []string{"number", "null"}}
}

func measurementEvidenceSchema() map[string]any {
	return map[string]any{
		"type": "object", "additionalProperties": false,
		"required": []string{"name", "value", "unit", "availability", "evidence_class", "source", "observed_at", "fresh_until", "sample_count"},
		"properties": map[string]any{
			"name": map[string]any{"type": "string"}, "value": nullableNumberSchema(), "unit": map[string]any{"type": "string"},
			"availability":   map[string]any{"type": "string", "enum": []string{"available", "unavailable", "stale", "not_observed", "unsupported"}},
			"evidence_class": map[string]any{"type": "string", "enum": []string{"measured", "provider_reported", "modeled", "estimated"}},
			"source":         map[string]any{"type": "string"}, "observed_at": map[string]any{"type": []string{"string", "null"}, "format": "date-time"},
			"fresh_until": map[string]any{"type": []string{"string", "null"}, "format": "date-time"}, "sample_count": map[string]any{"type": "integer", "minimum": 0},
			"reason": map[string]any{"type": "string"},
		},
	}
}

func monitoringMetricProperties() map[string]any {
	return map[string]any{
		"requests": map[string]any{"type": "integer", "minimum": 0}, "errors": map[string]any{"type": "integer", "minimum": 0},
		"fallbacks": map[string]any{"type": "integer", "minimum": 0}, "retried": map[string]any{"type": "integer", "minimum": 0},
		"streaming": map[string]any{"type": "integer", "minimum": 0}, "token_usage_samples": map[string]any{"type": "integer", "minimum": 0},
		"input_token_samples": map[string]any{"type": "integer", "minimum": 0}, "output_token_samples": map[string]any{"type": "integer", "minimum": 0},
		"input_tokens": map[string]any{"type": "integer", "minimum": 0}, "output_tokens": map[string]any{"type": "integer", "minimum": 0},
		"requests_per_second": map[string]any{"type": "number", "minimum": 0}, "input_tokens_per_second": nullableNumberSchema(),
		"output_tokens_per_second": nullableNumberSchema(), "error_rate": nullableNumberSchema(), "fallback_rate": nullableNumberSchema(),
		"p50_latency_ms": nullableNumberSchema(), "p95_latency_ms": nullableNumberSchema(), "p50_ttft_ms": nullableNumberSchema(),
		"p95_ttft_ms": nullableNumberSchema(), "p95_queue_ms": nullableNumberSchema(), "p95_generation_ms": nullableNumberSchema(),
	}
}

func monitoringSummarySchema() map[string]any {
	properties := monitoringMetricProperties()
	properties["retry_rate"] = nullableNumberSchema()
	return map[string]any{"type": "object", "additionalProperties": false, "properties": properties}
}

func monitoringBucketSchema() map[string]any {
	properties := monitoringMetricProperties()
	properties["started_at"] = map[string]any{"type": "string", "format": "date-time"}
	return map[string]any{"type": "object", "additionalProperties": false, "properties": properties}
}

func monitoringBreakdownSchema() map[string]any {
	return map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{
		"binding": map[string]any{"type": "string"}, "deployment": map[string]any{"type": "string"}, "revision": map[string]any{"type": "string"},
		"provider": map[string]any{"type": "string"}, "runtime": map[string]any{"type": "string"}, "requests": map[string]any{"type": "integer", "minimum": 0},
		"errors": map[string]any{"type": "integer", "minimum": 0}, "fallbacks": map[string]any{"type": "integer", "minimum": 0},
		"error_rate": nullableNumberSchema(), "p95_latency_ms": nullableNumberSchema(), "p95_ttft_ms": nullableNumberSchema(),
		"last_seen_at": map[string]any{"type": "string", "format": "date-time"},
	}}
}

func monitoringEventSchema() map[string]any {
	return map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{
		"kind": map[string]any{"type": "string"}, "type": map[string]any{"type": "string"}, "summary": map[string]any{"type": "string"},
		"details": map[string]any{"type": "object", "additionalProperties": true}, "occurred_at": map[string]any{"type": "string", "format": "date-time"},
	}}
}

func monitoringEvidenceSchema() map[string]any {
	return map[string]any{
		"type": "object", "additionalProperties": false,
		"required": []string{"source", "semantic_convention_schema", "sample_count", "latest_request_at", "fresh", "content_recorded", "available", "unavailable", "measurements"},
		"properties": map[string]any{
			"source": map[string]any{"type": "string"}, "semantic_convention_schema": map[string]any{"type": "string", "format": "uri"},
			"sample_count": map[string]any{"type": "integer", "minimum": 0}, "latest_request_at": map[string]any{"type": []string{"string", "null"}, "format": "date-time"},
			"fresh": map[string]any{"type": "boolean"}, "content_recorded": map[string]any{"type": "boolean", "const": false},
			"available":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"unavailable":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"measurements": map[string]any{"type": "array", "maxItems": 32, "items": ref("MeasurementEvidence")},
		},
	}
}

// withheldSchema marks an amount a report does not show: on a control plane
// that sells managed compute, a setup on InferCrane's compute is priced at
// InferCrane's rate, which no report states. what says what is empty then.
func withheldSchema(what string) map[string]any {
	return map[string]any{"type": "string", "enum": []string{"infercrane_rate"}, "description": what + " Set when the setup ran on InferCrane's managed compute, priced at InferCrane's rate, which reports do not show; absent otherwise."}
}
