package changereport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/optimizationcampaign"
	"github.com/infercrane/infercrane/internal/optimizationreport"
	"github.com/infercrane/infercrane/internal/optimizer"
)

// Store is the tenant-scoped, read-only boundary of a change report. Every
// method filters by tenant, and none writes.
type Store interface {
	optimizationreport.Store
	OptimizationCampaignIDsUpdatedBetween(context.Context, string, time.Time, time.Time, int) ([]string, error)
	OptimizationCampaignIDsByRevisionIDs(context.Context, string, []string) ([]string, error)
	RolloutEventsBetween(context.Context, string, time.Time, time.Time, int) ([]domain.RolloutEvent, error)
	RevisionRollouts(context.Context, string, []string) (map[string]domain.RevisionRollout, error)
	ResolveEndpointForTenant(context.Context, string, string) (domain.ResolvedEndpoint, error)
	OptimizationActivations(context.Context, string, []string) ([]domain.Operation, error)
}

// Request is what a caller asks for. A zero Until is the moment of the read;
// a zero Since is DefaultWindow before Until.
type Request struct {
	Since, Until time.Time
	Endpoint     string
}

// Options are what the report needs to know about the control plane that
// serves it. Now is the moment of the read; zero uses the clock.
type Options struct {
	ManagedCompute bool
	Now            time.Time
}

// ParseSince reads a window start: an RFC 3339 time, or how long before
// until it begins, as a duration such as 24h or 90m, or a number of days
// such as 7d.
func ParseSince(value string, until time.Time) (time.Time, error) {
	value = strings.TrimSpace(value)
	if stamp, err := time.Parse(time.RFC3339, value); err == nil {
		return stamp.UTC(), nil
	}
	if days, found := strings.CutSuffix(value, "d"); found {
		var count int
		if _, err := fmt.Sscanf(days, "%d", &count); err == nil && count > 0 && fmt.Sprint(count) == days {
			return until.Add(-time.Duration(count) * 24 * time.Hour), nil
		}
	}
	if length, err := time.ParseDuration(value); err == nil && length > 0 {
		return until.Add(-length), nil
	}
	return time.Time{}, fmt.Errorf("%w: since must be an RFC 3339 time or a length of time such as 24h or 7d", ErrInvalidRequest)
}

// Window checks the request and returns the window it asks for. An Until
// after now is read as now: nothing is recorded about the future.
func (r Request) Window(now time.Time) (Window, error) {
	now = now.UTC()
	window := Window{Since: r.Since.UTC(), Until: r.Until.UTC(), Endpoint: strings.TrimSpace(r.Endpoint), Default: r.Since.IsZero() && r.Until.IsZero()}
	if r.Until.IsZero() || window.Until.After(now) {
		window.Until = now
	}
	if r.Since.IsZero() {
		window.Since = window.Until.Add(-DefaultWindow)
	}
	switch {
	case !window.Since.Before(window.Until):
		return Window{}, fmt.Errorf("%w: since must be before until", ErrInvalidRequest)
	case window.Until.Sub(window.Since) > MaxWindow:
		return Window{}, fmt.Errorf("%w: the window can be at most 31 days", ErrInvalidRequest)
	case len(window.Endpoint) > 253 || strings.ContainsAny(window.Endpoint, "\x00\r\n\t /"):
		return Window{}, fmt.Errorf("%w: endpoint must be one endpoint or deployment name", ErrInvalidRequest)
	}
	return window, nil
}

// Load reads what was recorded about the changes of the window and assembles
// the report. A record that is missing is not an error: the change that
// needs it reads not known. A read that fails is an error: the report is
// never assembled from part of the records.
func Load(ctx context.Context, store Store, tenant string, request Request, options Options) (Report, error) {
	now := options.Now
	if now.IsZero() {
		now = time.Now()
	}
	window, err := request.Window(now)
	if err != nil {
		return Report{}, err
	}
	records := Records{Window: window, Now: now.UTC(), ManagedCompute: options.ManagedCompute, Rollouts: map[string]domain.RevisionRollout{}, Endpoints: map[string]EndpointRecord{}, Activations: map[string]Activation{}}

	runIDs, err := store.OptimizationCampaignIDsUpdatedBetween(ctx, tenant, window.Since, window.Until, MaxRuns+1)
	if err != nil {
		return Report{}, fmt.Errorf("read the window's optimization runs: %w", err)
	}
	if len(runIDs) > MaxRuns {
		runIDs, records.Truncated = runIDs[:MaxRuns], true
	}
	if records.Events, err = store.RolloutEventsBetween(ctx, tenant, window.Since, window.Until, MaxEvents+1); err != nil {
		return Report{}, fmt.Errorf("read the window's rollout decisions: %w", err)
	}
	if len(records.Events) > MaxEvents {
		records.Events, records.Truncated = records.Events[:MaxEvents], true
	}
	// A rollout decision on a revision that a run's setup was rolled out as
	// belongs to that setup, even when the run itself finished before the
	// window.
	var revisionIDs []string
	for _, event := range records.Events {
		revisionIDs = append(revisionIDs, event.RevisionID)
	}
	owners, err := store.OptimizationCampaignIDsByRevisionIDs(ctx, tenant, revisionIDs)
	if err != nil {
		return Report{}, fmt.Errorf("read the runs behind the window's rollouts: %w", err)
	}
	seen := map[string]bool{}
	for _, id := range append(runIDs, owners...) {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		run, found, runErr := loadRun(ctx, store, tenant, id, options)
		if runErr != nil {
			return Report{}, runErr
		}
		if found {
			records.Runs = append(records.Runs, run)
		}
	}

	endpoints := map[string]bool{}
	var loaded []string
	for _, run := range records.Runs {
		loaded = append(loaded, run.Campaign.ID)
		var proposal optimizer.Proposal
		_ = json.Unmarshal([]byte(run.Campaign.ProposalJSON), &proposal)
		onDeployment := run.Campaign.Intent == optimizationcampaign.IntentEvolveEndpoint && run.Campaign.TargetDeployment != ""
		for _, candidate := range run.Campaign.Candidates {
			// A setup measured as a revision of the deployment it improves is
			// read from that revision's records whatever the run says of it:
			// the run records a rollout only after Release Guard's watch.
			if onDeployment {
				revisionIDs = append(revisionIDs, candidate.RevisionID)
				continue
			}
			if !rolledOut(candidate) {
				continue
			}
			revisionIDs = append(revisionIDs, candidate.RevisionID)
			if run.Campaign.AgentID != "" {
				continue
			}
			name := runEndpoint(run.Campaign, proposal)
			if name == "" {
				name = draftName(candidate)
			}
			endpoints[name] = true
		}
	}
	for _, batch := range batches(revisionIDs, 500) {
		rollouts, readErr := store.RevisionRollouts(ctx, tenant, batch)
		if readErr != nil {
			return Report{}, fmt.Errorf("read rollout records: %w", readErr)
		}
		for id, rollout := range rollouts {
			records.Rollouts[id] = rollout
		}
	}
	for name := range endpoints {
		if name == "" {
			continue
		}
		resolved, readErr := store.ResolveEndpointForTenant(ctx, tenant, name)
		switch {
		case errors.Is(readErr, domain.ErrNotFound):
			records.Endpoints[name] = EndpointRecord{}
		case readErr != nil:
			return Report{}, fmt.Errorf("read what an endpoint serves: %w", readErr)
		default:
			records.Endpoints[name] = servingRecord(resolved)
		}
	}
	for _, batch := range batches(loaded, 500) {
		operations, readErr := store.OptimizationActivations(ctx, tenant, batch)
		if readErr != nil {
			return Report{}, fmt.Errorf("read the rollouts started for the window's runs: %w", readErr)
		}
		// Newest first: the first operation seen for a setup is its latest.
		for _, operation := range operations {
			var request optimizationcampaign.ActivateRequest
			if json.Unmarshal([]byte(operation.RequestJSON), &request) != nil || request.CandidateID == "" {
				continue
			}
			if _, seen := records.Activations[request.CandidateID]; !seen {
				records.Activations[request.CandidateID] = Activation{Status: operation.Status, ErrorCode: operation.ErrorCode}
			}
		}
	}
	return Assemble(records), nil
}

// loadRun reads one run, its report, and which of its evidence records
// exist. found is false when the run no longer exists.
func loadRun(ctx context.Context, store Store, tenant, id string, options Options) (RunRecords, bool, error) {
	campaign, err := store.OptimizationCampaign(ctx, tenant, id)
	if errors.Is(err, domain.ErrNotFound) {
		return RunRecords{}, false, nil
	}
	if err != nil {
		return RunRecords{}, false, fmt.Errorf("read optimization run %s: %w", id, err)
	}
	run := RunRecords{Campaign: campaign, Benchmarks: map[string]bool{}}
	if campaign.State == optimizationcampaign.CampaignAwaitingApproval {
		// Nothing was tried: the run has not been approved.
		return run, false, nil
	}
	if run.Report, err = optimizationreport.Load(ctx, store, tenant, id, optimizationreport.Options{ManagedCompute: options.ManagedCompute}); errors.Is(err, domain.ErrNotFound) {
		return RunRecords{}, false, nil
	} else if err != nil {
		return RunRecords{}, false, fmt.Errorf("read the report of optimization run %s: %w", id, err)
	}
	var benchmarkIDs []string
	for _, candidate := range campaign.Candidates {
		benchmarkIDs = append(benchmarkIDs, candidate.BenchmarkID)
	}
	benchmarks, err := store.BenchmarksByIDs(ctx, tenant, benchmarkIDs)
	if err != nil {
		return RunRecords{}, false, fmt.Errorf("read the measurements of optimization run %s: %w", id, err)
	}
	for benchmarkID := range benchmarks {
		run.Benchmarks[benchmarkID] = true
	}
	var proposal optimizer.Proposal
	if json.Unmarshal([]byte(campaign.ProposalJSON), &proposal) == nil && proposal.Input.Migration != nil {
		if reader, ok := store.(optimizationreport.CurrentAPIStore); ok {
			if run.Verdicts, err = reader.MigrationVerdictsForCampaign(ctx, tenant, id); err != nil {
				return RunRecords{}, false, fmt.Errorf("read the migration verdicts of optimization run %s: %w", id, err)
			}
			run.VerdictsRead = true
		}
	}
	return run, true, nil
}

// rolledOut reports whether a setup's rows record a rollout.
func rolledOut(candidate domain.OptimizationCandidateRun) bool {
	history := stateTimes(candidate.StateEnteredAtJSON)
	for _, state := range []string{optimizationcampaign.CandidatePromoted, optimizationcampaign.CandidateObserved} {
		if _, found := history[state]; found || candidate.State == state {
			return true
		}
	}
	return false
}

// servingRecord is the deployments an endpoint's active plan sends traffic
// to: a binding with weight in a weighted plan, the first-priority binding
// of a primary-fallback plan, and any binding of another plan. A fallback
// that only takes traffic when the primary fails is not serving.
func servingRecord(resolved domain.ResolvedEndpoint) EndpointRecord {
	record := EndpointRecord{Found: true, Serving: map[string]bool{}}
	plan := resolved.ActivePlan
	first := -1
	for _, binding := range plan.Bindings {
		if first < 0 || binding.Priority < first {
			first = binding.Priority
		}
	}
	active := map[string]bool{}
	for _, binding := range plan.Bindings {
		switch plan.RoutingPolicy {
		case "weighted":
			active[binding.BindingID] = binding.Weight > 0
		case "primary-fallback":
			active[binding.BindingID] = binding.Priority == first
		default:
			active[binding.BindingID] = true
		}
	}
	for _, binding := range resolved.Bindings {
		if active[binding.ID] && binding.DeploymentID != "" {
			record.Serving[binding.DeploymentID] = true
		}
	}
	return record
}

func batches(ids []string, size int) [][]string {
	seen := map[string]bool{}
	var unique []string
	for _, id := range ids {
		if id != "" && !seen[id] {
			seen[id] = true
			unique = append(unique, id)
		}
	}
	var out [][]string
	for len(unique) > size {
		out, unique = append(out, unique[:size]), unique[size:]
	}
	if len(unique) > 0 {
		out = append(out, unique)
	}
	return out
}
