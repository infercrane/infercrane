package changereport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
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
	OptimizationCampaignActivityBetween(context.Context, string, time.Time, time.Time, int) ([]domain.CampaignActivity, int, error)
	OptimizationCampaignsByIDs(context.Context, string, []string) (map[string]domain.OptimizationCampaign, error)
	OptimizationCampaignsOfRevisions(context.Context, string, []string, []string) (map[string]string, error)
	RolloutEventsBetween(context.Context, string, time.Time, time.Time, int) ([]domain.RolloutEvent, error)
	RevisionRollouts(context.Context, string, []string) (map[string]domain.RevisionRollout, error)
	ResolveEndpointForTenant(context.Context, string, string) (domain.ResolvedEndpoint, error)
	DeploymentEndpoints(context.Context, string, []string) (map[string][]string, error)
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
		return Window{}, fmt.Errorf("%w: endpoint must be one endpoint name", ErrInvalidRequest)
	}
	return window, nil
}

// Load reads what was recorded about the changes of the window and assembles
// the report. A record that is missing is not an error: the change that
// needs it reads not known. A read that fails is an error: the report is
// never assembled from part of the records. ErrEndpointNotFound means the
// request names an endpoint the tenant does not have.
func Load(ctx context.Context, store Store, tenant string, request Request, options Options) (Report, error) {
	now := options.Now
	if now.IsZero() {
		now = time.Now()
	}
	window, err := request.Window(now)
	if err != nil {
		return Report{}, err
	}
	exists := false
	if window.Endpoint != "" {
		switch _, err = store.ResolveEndpointForTenant(ctx, tenant, window.Endpoint); {
		case err == nil:
			exists = true
		case !errors.Is(err, domain.ErrNotFound):
			return Report{}, fmt.Errorf("read the endpoint: %w", err)
		}
	}
	records := Records{EndpointExists: exists, Window: window, Now: now.UTC(), ManagedCompute: options.ManagedCompute, Rollouts: map[string]domain.RevisionRollout{}, Endpoints: map[string]EndpointRecord{}, Activations: map[string]Activation{}, DeploymentEndpoints: map[string][]string{}}

	activity, unreadable, err := store.OptimizationCampaignActivityBetween(ctx, tenant, window.Since, window.Until, MaxRuns+1)
	if err != nil {
		return Report{}, fmt.Errorf("read the window's optimization runs: %w", err)
	}
	records.UnreadableTimes = unreadable
	events, err := store.RolloutEventsBetween(ctx, tenant, window.Since, window.Until, MaxEvents+1)
	if err != nil {
		return Report{}, fmt.Errorf("read the window's rollout decisions: %w", err)
	}
	// A rollout decision on a revision that a run measured belongs to that
	// run, even when the run itself finished before the window.
	var eventDeployments, eventRevisions []string
	for _, event := range events {
		eventDeployments, eventRevisions = append(eventDeployments, event.DeploymentName), append(eventRevisions, event.RevisionID)
	}
	owners := map[string]string{}
	for _, batch := range batches(eventRevisions, 500) {
		found, readErr := store.OptimizationCampaignsOfRevisions(ctx, tenant, unique(eventDeployments), batch)
		if readErr != nil {
			return Report{}, fmt.Errorf("read the runs behind the window's rollouts: %w", readErr)
		}
		for revision, campaign := range found {
			owners[revision] = campaign
		}
	}
	runIDs, taken, covered := cut(activity, events, owners)
	records.Events = taken
	if !covered.IsZero() {
		records.Truncated, records.CoveredFrom = true, covered.UTC()
	}

	campaigns, err := store.OptimizationCampaignsByIDs(ctx, tenant, runIDs)
	if err != nil {
		return Report{}, fmt.Errorf("read the window's optimization runs: %w", err)
	}
	var started []domain.OptimizationCampaign
	for _, id := range runIDs {
		// Nothing was tried in a run that has not been approved.
		if campaign, found := campaigns[id]; found && campaign.State != optimizationcampaign.CampaignAwaitingApproval {
			started = append(started, campaign)
		}
	}
	rows, err := evidenceRows(ctx, store, tenant, started)
	if err != nil {
		return Report{}, err
	}
	revisionIDs := append([]string(nil), eventRevisions...)
	deployments := append([]string(nil), eventDeployments...)
	endpoints := map[string]bool{}
	var loaded []string
	for _, campaign := range started {
		run := RunRecords{Campaign: campaign, Benchmarks: map[string]bool{}}
		if run.Report, err = optimizationreport.LoadCampaign(ctx, store, tenant, campaign, rows, optimizationreport.Options{ManagedCompute: options.ManagedCompute}); err != nil {
			return Report{}, fmt.Errorf("read the report of optimization run %s: %w", campaign.ID, err)
		}
		if optimizationcampaign.IsMigration(campaign) {
			// Verdicts that cannot be read are not an error: the setups they
			// judge read not known, as every reader of them does.
			run.Verdicts = optimizationreport.LoadMigrationVerdicts(ctx, store, tenant, campaign)
		}
		var proposal optimizer.Proposal
		_ = json.Unmarshal([]byte(campaign.ProposalJSON), &proposal)
		onDeployment := campaign.Intent == optimizationcampaign.IntentEvolveEndpoint && campaign.TargetDeployment != ""
		if onDeployment {
			deployments = append(deployments, campaign.TargetDeployment)
		}
		for _, candidate := range campaign.Candidates {
			if _, found := rows.Benchmarks[candidate.BenchmarkID]; found {
				run.Benchmarks[candidate.BenchmarkID] = true
			}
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
			if campaign.AgentID != "" {
				continue
			}
			name := runEndpoint(campaign, proposal)
			if name == "" {
				name = draftName(candidate)
			}
			endpoints[name] = true
		}
		loaded = append(loaded, campaign.ID)
		records.Runs = append(records.Runs, run)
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
	for _, batch := range batches(deployments, 500) {
		found, readErr := store.DeploymentEndpoints(ctx, tenant, batch)
		if readErr != nil {
			return Report{}, fmt.Errorf("read the endpoints of the window's deployments: %w", readErr)
		}
		for deployment, names := range found {
			records.DeploymentEndpoints[deployment] = names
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
			var activate optimizationcampaign.ActivateRequest
			if json.Unmarshal([]byte(operation.RequestJSON), &activate) != nil || activate.CandidateID == "" {
				continue
			}
			if _, seen := records.Activations[activate.CandidateID]; !seen {
				records.Activations[activate.CandidateID] = Activation{Status: operation.Status, ErrorCode: operation.ErrorCode}
			}
		}
	}
	report, carried := assemble(records)
	// A name that neither an endpoint nor any row of the window carries must
	// not read as a quiet window. A name the rows carry is found though no
	// endpoint has it: a run names the endpoint it would start before
	// anything publishes it, and a deleted endpoint's changes stay recorded.
	if window.Endpoint != "" && !exists && !carried {
		return Report{}, ErrEndpointNotFound
	}
	return report, nil
}

// cut applies the one bound on what a report loads, and the one rule for
// what is left out when the window holds more. Runs and rollout decisions
// are walked together, newest first, each by the time that places its rows
// in the window: a run by the latest moment one of its setups entered a
// state, a rollout decision by its own time. The walk stops at the first
// item that does not fit MaxRuns runs (a run behind a rollout decision
// counts as one) or MaxEvents decisions. The time of the last item taken is
// then where the report's cover begins: it holds the changes decided at or
// after that moment, whichever kind they are. Both times lie inside the
// window, so the cover never begins after the window ends. covered is zero
// when everything fit.
func cut(activity []domain.CampaignActivity, events []domain.RolloutEvent, owners map[string]string) (runIDs []string, taken []domain.RolloutEvent, covered time.Time) {
	type item struct {
		at    time.Time
		run   string
		event *domain.RolloutEvent
		// beyond marks the first run or decision past what was read: older
		// ones exist and were not read.
		beyond bool
	}
	var items []item
	for index, run := range activity {
		items = append(items, item{at: run.At, run: run.CampaignID, beyond: index >= MaxRuns})
	}
	for index := range events {
		items = append(items, item{at: events[index].CreatedAt, event: &events[index], beyond: index >= MaxEvents})
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].at.After(items[j].at) })
	have := map[string]bool{}
	fits := func(run string) bool { return run == "" || have[run] || len(have) < MaxRuns }
	add := func(run string) {
		if run != "" && !have[run] {
			have[run] = true
			runIDs = append(runIDs, run)
		}
	}
	var last time.Time
	for _, current := range items {
		owner := current.run
		if current.event != nil {
			owner = owners[current.event.RevisionID]
		}
		if current.beyond || !fits(owner) || (current.event != nil && len(taken) >= MaxEvents) {
			return runIDs, taken, last
		}
		add(owner)
		if current.event != nil {
			taken = append(taken, *current.event)
		}
		last = current.at
	}
	return runIDs, taken, time.Time{}
}

// evidenceRows reads, in one batch per kind, the evidence rows the setups of
// the given runs name, for the run reports to look up by ID.
func evidenceRows(ctx context.Context, store Store, tenant string, campaigns []domain.OptimizationCampaign) (optimizationreport.Records, error) {
	rows := optimizationreport.Records{Benchmarks: map[string]domain.BenchmarkResult{}, Quality: map[string]domain.QualityEvidence{}, ReleaseGuard: map[string]domain.ReleaseGuardEvaluation{}, Rankings: map[string]domain.LabEvaluation{}}
	var benchmarkIDs, qualityIDs, guardIDs, rankingIDs []string
	for _, campaign := range campaigns {
		for _, candidate := range campaign.Candidates {
			benchmarkIDs = append(benchmarkIDs, candidate.BenchmarkID)
			qualityIDs = append(qualityIDs, candidate.QualityEvidenceID)
			guardIDs = append(guardIDs, candidate.ReleaseGuardEvaluationID)
			rankingIDs = append(rankingIDs, candidate.LabEvaluationID)
		}
	}
	for _, batch := range batches(benchmarkIDs, 500) {
		found, err := store.BenchmarksByIDs(ctx, tenant, batch)
		if err != nil {
			return rows, fmt.Errorf("read the runs' measurements: %w", err)
		}
		for id, row := range found {
			rows.Benchmarks[id] = row
		}
	}
	for _, batch := range batches(qualityIDs, 500) {
		found, err := store.QualityEvidenceByIDs(ctx, tenant, batch)
		if err != nil {
			return rows, fmt.Errorf("read the runs' answer checks: %w", err)
		}
		for id, row := range found {
			rows.Quality[id] = row
		}
	}
	for _, batch := range batches(guardIDs, 500) {
		found, err := store.ReleaseGuardEvaluationsByIDs(ctx, tenant, batch)
		if err != nil {
			return rows, fmt.Errorf("read the runs' Release Guard evaluations: %w", err)
		}
		for id, row := range found {
			rows.ReleaseGuard[id] = row
		}
	}
	for _, batch := range batches(rankingIDs, 500) {
		found, err := store.LabEvaluationsByIDs(ctx, tenant, batch)
		if err != nil {
			return rows, fmt.Errorf("read the runs' rankings: %w", err)
		}
		for id, row := range found {
			rows.Rankings[id] = row
		}
	}
	return rows, nil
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

// servingRecord reads how an endpoint's active plan routes to each
// deployment bound in it.
func servingRecord(resolved domain.ResolvedEndpoint) EndpointRecord {
	record := EndpointRecord{Found: true, Routes: map[string]Route{}, BindingKinds: map[string]string{}}
	plan := resolved.ActivePlan
	deploymentOf := map[string]string{}
	for _, binding := range resolved.Bindings {
		record.BindingKinds[binding.ID] = binding.Kind
		deploymentOf[binding.ID] = binding.DeploymentID
	}
	first, total := -1, 0
	for _, binding := range plan.Bindings {
		if first < 0 || binding.Priority < first {
			first = binding.Priority
		}
		total += binding.Weight
	}
	for _, binding := range plan.Bindings {
		deployment := deploymentOf[binding.BindingID]
		if deployment == "" {
			continue
		}
		route := Route{Share: ShareAll}
		switch plan.RoutingPolicy {
		case "weighted":
			route.Weight, route.Total = binding.Weight, total
			switch {
			case binding.Weight <= 0:
				route.Share = ShareNone
			case binding.Weight < total:
				route.Share = SharePart
			}
		case "primary-fallback":
			if binding.Priority != first {
				// A fallback takes traffic only when the primary fails.
				route.Share = ShareNone
			} else if len(plan.Bindings) > 1 {
				route.Share = SharePrimary
			}
		}
		for _, other := range plan.Bindings {
			if other.BindingID != binding.BindingID && record.BindingKinds[other.BindingID] == "deployment" {
				route.BesideDeployment = true
			}
		}
		record.Routes[deployment] = route
	}
	return record
}

func unique(values []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, value := range values {
		if value != "" && !seen[value] {
			seen[value] = true
			out = append(out, value)
		}
	}
	return out
}

func batches(ids []string, size int) [][]string {
	rest := unique(ids)
	var out [][]string
	for len(rest) > size {
		out, rest = append(out, rest[:size]), rest[size:]
	}
	if len(rest) > 0 {
		out = append(out, rest)
	}
	return out
}
