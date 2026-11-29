package changereport

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/apibaseline"
	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/optimizationcampaign"
	"github.com/infercrane/infercrane/internal/optimizer"
)

const (
	testTenant = "tenant-a"
	testModel  = "Qwen/Qwen3-8B"
)

// readAt is the moment every test reads the report. The default window is
// the 24 hours before it.
var readAt = time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)

func hoursAgo(hours float64) time.Time {
	return readAt.Add(-time.Duration(hours * float64(time.Hour)))
}

func at(stamp time.Time) *time.Time { return &stamp }

// setup is one setup of a run.
type setup struct {
	id, state, failure string
	// entered maps each state the setup entered to how many hours before
	// readAt it entered it.
	entered map[string]float64
	gpu     string
	args    []string
	// measured, when set, is recorded with a measurement record. noBenchmark
	// keeps the record's ID on the setup and leaves the record out.
	measured    *optimizationcampaign.MeasuredEvidence
	noBenchmark bool
	revision    string
	quality     *domain.QualityEvidence
	// selected records that the run's persisted ranking selected the setup
	// and that Release Guard accepted it, which is what still says so after
	// cleanup rewrote its state.
	selected bool
}

// run is one optimization run on an endpoint.
type run struct {
	id, intent, state string
	deployment, agent string
	migration         *optimizer.MigrationBaseline
	upgrade           *optimizer.Upgrade
	origin            string
	cancelled         bool
	updated           float64
	setups            []setup
}

func comparison(delta, floor float64, decision string) map[string]optimizationcampaign.MetricComparison {
	return map[string]optimizationcampaign.MetricComparison{"output_token_throughput": {HigherIsBetter: true, ControlMean: 1000, CandidateMean: 1000 * (1 + delta), Delta: delta, NoiseFloor: floor, Decision: decision}}
}

// against is a setup measured in turns with the control.
func against(delta, floor float64, decision string) *optimizationcampaign.MeasuredEvidence {
	return &optimizationcampaign.MeasuredEvidence{
		Method:     optimizationcampaign.MeasurementMethod,
		Control:    optimizationcampaign.ControlEvidence{Role: optimizationcampaign.ControlRoleBracketed, CandidateID: "control", Runs: 4, MaxDrift: 0.01, DriftLimit: 0.05},
		Comparison: comparison(delta, floor, decision),
	}
}

// confirmed adds a second window on fresh servers.
func confirmed(measured *optimizationcampaign.MeasuredEvidence, delta, floor float64, decision string) *optimizationcampaign.MeasuredEvidence {
	measured.Confirmation = &optimizationcampaign.ConfirmationEvidence{
		Control:    optimizationcampaign.ControlEvidence{Role: optimizationcampaign.ControlRoleBracketed, CandidateID: "control", Runs: 4, MaxDrift: 0.01, DriftLimit: 0.05},
		Comparison: comparison(delta, floor, decision), FreshCandidate: true, FreshControl: true,
	}
	return measured
}

func control() setup {
	return setup{id: "control", state: optimizationcampaign.CandidateRejected, failure: "measured_candidate_superseded", entered: map[string]float64{"rejected": 3},
		measured: &optimizationcampaign.MeasuredEvidence{Method: optimizationcampaign.MeasurementMethod, Control: optimizationcampaign.ControlEvidence{Role: optimizationcampaign.ControlRoleCandidate, CandidateID: "control"}}}
}

// fakeStore serves a workspace's recorded rows by tenant, as the PostgreSQL
// store does: another tenant reads nothing.
type fakeStore struct {
	mu         sync.Mutex
	campaigns  map[string]domain.OptimizationCampaign
	benchmarks map[string]domain.BenchmarkResult
	quality    map[string]domain.QualityEvidence
	events     []domain.RolloutEvent
	rollouts   map[string]domain.RevisionRollout
	endpoints  map[string]domain.ResolvedEndpoint
	verdicts   map[string][]domain.MigrationQualityVerdict
	labs       map[string]domain.LabEvaluation
	guards     map[string]domain.ReleaseGuardEvaluation
	activated  []domain.Operation
	// verdictErr makes the migration verdicts unreadable.
	verdictErr error
	// bound holds, by deployment name, the endpoints bound to it.
	bound map[string][]string
	// batchReads counts the reads of runs by ID.
	batchReads int
	// unreadable is how many recorded state times the store skipped.
	unreadable int
	tenants    []string
	err        error
}

func newStore(t *testing.T, runs ...run) *fakeStore {
	t.Helper()
	store := &fakeStore{campaigns: map[string]domain.OptimizationCampaign{}, benchmarks: map[string]domain.BenchmarkResult{}, quality: map[string]domain.QualityEvidence{}, rollouts: map[string]domain.RevisionRollout{}, endpoints: map[string]domain.ResolvedEndpoint{}, verdicts: map[string][]domain.MigrationQualityVerdict{}, labs: map[string]domain.LabEvaluation{}, guards: map[string]domain.ReleaseGuardEvaluation{}, bound: map[string][]string{}}
	for _, current := range runs {
		store.add(t, current)
	}
	return store
}

func (f *fakeStore) add(t *testing.T, current run) {
	t.Helper()
	proposal := optimizer.Proposal{SchemaVersion: optimizer.SchemaVersion, AlgorithmVersion: "catalog-v1", Input: optimizer.Request{ModelIdentity: testModel, Objective: "throughput", Migration: current.migration}, StartingPoint: &optimizer.StartingPoint{CandidateID: "proposal-control"}, Upgrade: current.upgrade}
	proposalJSON, err := json.Marshal(proposal)
	if err != nil {
		t.Fatal(err)
	}
	campaign := domain.OptimizationCampaign{ID: current.id, TenantID: testTenant, InputDigest: strings.Repeat("c", 64), ModelIdentity: testModel, Objective: "throughput", Intent: current.intent, State: current.state, ProposalJSON: string(proposalJSON), TargetDeployment: current.deployment, AgentID: current.agent, OriginJSON: current.origin, CancelRequested: current.cancelled, CreatedAt: hoursAgo(current.updated + 2), UpdatedAt: hoursAgo(current.updated)}
	if current.agent != "" {
		campaign.TargetDeployment, campaign.TargetEndpoint = "", current.deployment
	}
	if current.intent != optimizationcampaign.IntentEvolveEndpoint {
		campaign.TargetDeployment, campaign.TargetEndpoint = "", ""
	}
	for index, item := range current.setups {
		var draft optimizer.DeploymentDraft
		draft.Name, draft.Model.ID = "support-bot", testModel
		draft.Runtime.Engine, draft.Runtime.Version, draft.Runtime.Args = "vllm", "0.34.0", item.args
		draft.Resources.GPU, draft.Resources.GPUCount = item.gpu, 1
		if item.gpu == "" {
			draft.Resources.GPU = "NVIDIA-L4"
		}
		if item.gpu == "none" {
			draft.Resources.GPU = ""
		}
		spec, _ := json.Marshal(draft)
		history := map[string]string{}
		for state, hours := range item.entered {
			history[state] = hoursAgo(hours).Format(time.RFC3339Nano)
		}
		historyJSON, _ := json.Marshal(history)
		row := domain.OptimizationCandidateRun{ID: current.id + "-" + item.id, TenantID: testTenant, CampaignID: current.id, ProposalCandidateID: "proposal-" + item.id, State: item.state, FailureCode: item.failure, Rank: index + 1, DeploymentSpecJSON: string(spec), DeploymentName: "support-bot-" + item.id, RevisionID: item.revision, StateEnteredAtJSON: string(historyJSON), UpdatedAt: hoursAgo(current.updated)}
		if item.id == "control" {
			row.ID = "control"
		}
		if item.measured != nil {
			row.BenchmarkID = "bench-" + row.ID
			workload, _ := json.Marshal(map[string]any{"profile": "chat", "concurrency": 8, "request_count_per_run": 60, "workload_source": "synthetic_profile", "measured": item.measured})
			tps := 1000.0
			if !item.noBenchmark {
				f.benchmarks[row.BenchmarkID] = domain.BenchmarkResult{ID: row.BenchmarkID, TenantID: testTenant, DeploymentName: row.DeploymentName, RevisionID: row.RevisionID, GPU: draft.Resources.GPU, WorkloadJSON: string(workload), OutputTokenThroughput: &tps, CostMetadataJSON: `{"available":false}`}
			}
		}
		if item.quality != nil {
			row.QualityEvidenceID = item.quality.ID
			f.quality[item.quality.ID] = *item.quality
		}
		if item.selected {
			row.LabEvaluationID, row.ReleaseGuardEvaluationID = "optlab-"+row.ID, "guard-"+row.ID
			results, _ := json.Marshal([]map[string]any{{"candidate_id": row.ID, "campaign_decision": optimizationcampaign.RankSelect, "selected": true}})
			f.labs[row.LabEvaluationID] = domain.LabEvaluation{ID: row.LabEvaluationID, TenantID: testTenant, ResultsJSON: string(results)}
			f.guards[row.ReleaseGuardEvaluationID] = domain.ReleaseGuardEvaluation{ID: row.ReleaseGuardEvaluationID, Decision: "ACCEPT", ReasonCodesJSON: "[]", MetricsJSON: "{}"}
		}
		campaign.Candidates = append(campaign.Candidates, row)
	}
	f.campaigns[campaign.ID] = campaign
}

func (f *fakeStore) saw(tenant string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tenants = append(f.tenants, tenant)
	return tenant == testTenant
}

func owned[T any](rows map[string]T, ids []string) map[string]T {
	out := map[string]T{}
	for _, id := range ids {
		if row, found := rows[id]; found {
			out[id] = row
		}
	}
	return out
}

func (f *fakeStore) OptimizationCampaign(_ context.Context, tenant, id string) (domain.OptimizationCampaign, error) {
	campaign, found := f.campaigns[id]
	if !f.saw(tenant) || !found {
		return domain.OptimizationCampaign{}, domain.ErrNotFound
	}
	return campaign, nil
}

func (f *fakeStore) BenchmarksByIDs(_ context.Context, tenant string, ids []string) (map[string]domain.BenchmarkResult, error) {
	if !f.saw(tenant) {
		return map[string]domain.BenchmarkResult{}, nil
	}
	return owned(f.benchmarks, ids), f.err
}

func (f *fakeStore) QualityEvidenceByIDs(_ context.Context, tenant string, ids []string) (map[string]domain.QualityEvidence, error) {
	if !f.saw(tenant) {
		return map[string]domain.QualityEvidence{}, nil
	}
	return owned(f.quality, ids), nil
}

func (f *fakeStore) ReleaseGuardEvaluationsByIDs(_ context.Context, tenant string, ids []string) (map[string]domain.ReleaseGuardEvaluation, error) {
	if !f.saw(tenant) {
		return map[string]domain.ReleaseGuardEvaluation{}, nil
	}
	return owned(f.guards, ids), nil
}

func (f *fakeStore) LabEvaluationsByIDs(_ context.Context, tenant string, ids []string) (map[string]domain.LabEvaluation, error) {
	if !f.saw(tenant) {
		return map[string]domain.LabEvaluation{}, nil
	}
	return owned(f.labs, ids), nil
}

func (f *fakeStore) ReplayTraceByDigest(_ context.Context, tenant, _ string) (domain.ReplayTrace, error) {
	f.saw(tenant)
	return domain.ReplayTrace{}, domain.ErrNotFound
}

func (f *fakeStore) MigrationBaseline(_ context.Context, tenant, _, _ string) (domain.MigrationBaseline, error) {
	f.saw(tenant)
	return domain.MigrationBaseline{}, domain.ErrNotFound
}

func (f *fakeStore) BindingRateCard(_ context.Context, tenant, _ string) (*apibaseline.RateCard, error) {
	f.saw(tenant)
	return nil, nil
}

func (f *fakeStore) MigrationVerdictsForCampaign(_ context.Context, tenant, id string) ([]domain.MigrationQualityVerdict, error) {
	if !f.saw(tenant) {
		return nil, nil
	}
	return f.verdicts[id], f.verdictErr
}

// OptimizationCampaignActivityBetween returns the runs in which a setup
// entered a state inside the window, by the latest such moment, newest
// first and cut at the limit, as the PostgreSQL store does. Cleanup is not
// such a moment.
func (f *fakeStore) OptimizationCampaignActivityBetween(_ context.Context, tenant string, since, until time.Time, limit int) ([]domain.CampaignActivity, int, error) {
	if !f.saw(tenant) {
		return nil, 0, nil
	}
	if f.err != nil {
		return nil, 0, f.err
	}
	var out []domain.CampaignActivity
	for id, campaign := range f.campaigns {
		if campaign.UpdatedAt.Before(since) || campaign.CreatedAt.After(until) {
			continue
		}
		var latest time.Time
		for _, candidate := range campaign.Candidates {
			history := stateTimes(candidate.StateEnteredAtJSON)
			if len(history) == 0 {
				history = map[string]time.Time{"updated": candidate.UpdatedAt}
			}
			for state, at := range history {
				if state != "proposed" && state != "cleaned" && !at.Before(since) && !at.After(until) && at.After(latest) {
					latest = at
				}
			}
		}
		// A run that was approved and has not started counts by its approval.
		if approved := campaign.UpdatedAt; campaign.State == optimizationcampaign.CampaignApproved && !approved.Before(since) && !approved.After(until) && approved.After(latest) {
			latest = approved
		}
		if !latest.IsZero() {
			out = append(out, domain.CampaignActivity{CampaignID: id, At: latest})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].At.Equal(out[j].At) {
			return out[i].At.After(out[j].At)
		}
		return out[i].CampaignID < out[j].CampaignID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, f.unreadable, nil
}

func (f *fakeStore) OptimizationCampaignsByIDs(_ context.Context, tenant string, ids []string) (map[string]domain.OptimizationCampaign, error) {
	f.mu.Lock()
	f.batchReads++
	f.mu.Unlock()
	if !f.saw(tenant) {
		return map[string]domain.OptimizationCampaign{}, nil
	}
	return owned(f.campaigns, ids), nil
}

func (f *fakeStore) OptimizationCampaignsOfRevisions(_ context.Context, tenant string, deployments, revisionIDs []string) (map[string]string, error) {
	out := map[string]string{}
	if !f.saw(tenant) {
		return out, nil
	}
	wanted, named := map[string]bool{}, map[string]bool{}
	for _, id := range revisionIDs {
		wanted[id] = true
	}
	for _, name := range deployments {
		named[name] = true
	}
	for id, campaign := range f.campaigns {
		if !named[campaign.TargetDeployment] {
			continue
		}
		for _, candidate := range campaign.Candidates {
			if candidate.RevisionID != "" && wanted[candidate.RevisionID] {
				out[candidate.RevisionID] = id
			}
		}
	}
	return out, nil
}

func (f *fakeStore) DeploymentEndpoints(_ context.Context, tenant string, names []string) (map[string][]string, error) {
	if !f.saw(tenant) {
		return map[string][]string{}, nil
	}
	return owned(f.bound, names), nil
}

func (f *fakeStore) RolloutEventsBetween(_ context.Context, tenant string, since, until time.Time, limit int) ([]domain.RolloutEvent, error) {
	if !f.saw(tenant) {
		return nil, nil
	}
	var out []domain.RolloutEvent
	for _, event := range f.events {
		if !event.CreatedAt.Before(since) && !event.CreatedAt.After(until) {
			out = append(out, event)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (f *fakeStore) RevisionRollouts(_ context.Context, tenant string, ids []string) (map[string]domain.RevisionRollout, error) {
	if !f.saw(tenant) {
		return map[string]domain.RevisionRollout{}, nil
	}
	return owned(f.rollouts, ids), nil
}

func (f *fakeStore) ResolveEndpointForTenant(_ context.Context, tenant, name string) (domain.ResolvedEndpoint, error) {
	resolved, found := f.endpoints[name]
	if !f.saw(tenant) || !found {
		return domain.ResolvedEndpoint{}, domain.ErrNotFound
	}
	return resolved, nil
}

// endpoint declares an endpoint bound to the given deployments.
func (f *fakeStore) endpoint(name string, deployments ...string) {
	f.endpoints[name] = domain.ResolvedEndpoint{}
	for _, deployment := range deployments {
		f.bound[deployment] = append(f.bound[deployment], name)
	}
}

func (f *fakeStore) OptimizationActivations(_ context.Context, tenant string, campaignIDs []string) ([]domain.Operation, error) {
	if !f.saw(tenant) {
		return nil, nil
	}
	var out []domain.Operation
	for _, operation := range f.activated {
		for _, id := range campaignIDs {
			if operation.ResourceName == id {
				out = append(out, operation)
			}
		}
	}
	return out, nil
}

// activation records a rollout started for one setup of a run.
func (f *fakeStore) activation(runID, setupID, status, errorCode string) {
	request, _ := json.Marshal(optimizationcampaign.ActivateRequest{TenantID: testTenant, CampaignID: runID, CandidateID: setupID, Actor: "operator"})
	f.activated = append([]domain.Operation{{ID: "op-" + setupID + "-" + status, Kind: optimizationcampaign.ActivateKind, ResourceName: runID, Status: status, ErrorCode: errorCode, RequestJSON: string(request)}}, f.activated...)
}

// revision records a deployment revision of support-bot and what happened to
// it.
func (f *fakeStore) revision(id, status string, number int, activatedHoursAgo float64) domain.RevisionRollout {
	rollout := domain.RevisionRollout{DeploymentName: "support-bot", Revision: domain.DeploymentRevision{ID: id, DeploymentID: "deployment-support-bot", Number: number, Status: status, SpecJSON: `{"model":"` + testModel + `"}`, CreatedAt: hoursAgo(activatedHoursAgo + 1)}}
	if activatedHoursAgo >= 0 {
		rollout.Revision.ActivatedAt = at(hoursAgo(activatedHoursAgo))
	}
	f.rollouts[id] = rollout
	return rollout
}

func accepted(revisionID string) *domain.ReleaseGuardEvaluation {
	return &domain.ReleaseGuardEvaluation{ID: "guard-" + revisionID, CandidateRevisionID: revisionID, Decision: "ACCEPT", ReasonCodesJSON: `[{"code":"within_policy","message":"Candidate is within policy"}]`, MetricsJSON: `{"active":{},"candidate":{}}`}
}

func load(t *testing.T, store Store, request Request) Report {
	t.Helper()
	report, err := Load(context.Background(), store, testTenant, request, Options{Now: readAt})
	if err != nil {
		t.Fatal(err)
	}
	return report
}

func changeByID(t *testing.T, report Report, id string) Change {
	t.Helper()
	for _, change := range report.Changes {
		if change.ID == id {
			return change
		}
	}
	ids := make([]string, 0, len(report.Changes))
	for _, change := range report.Changes {
		ids = append(ids, change.ID)
	}
	t.Fatalf("no change %s in %v", id, ids)
	return Change{}
}
