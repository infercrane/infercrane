package changereport

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/infercrane/infercrane/internal/continualoptimizer"
	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/lab"
	"github.com/infercrane/infercrane/internal/optimizationcampaign"
	"github.com/infercrane/infercrane/internal/optimizationreport"
	"github.com/infercrane/infercrane/internal/optimizer"
	"github.com/infercrane/infercrane/internal/pricewithheld"
	"github.com/infercrane/infercrane/internal/releaseguard"
)

// Records is everything a report is assembled from: what was recorded, as it
// was read at Now.
type Records struct {
	Window Window
	Now    time.Time
	Runs   []RunRecords
	// Events are the rollout decisions recorded inside the window.
	Events []domain.RolloutEvent
	// Rollouts holds what is recorded about each revision a run's setup or
	// an event names, keyed by revision ID. A revision that is absent could
	// not be read.
	Rollouts map[string]domain.RevisionRollout
	// Endpoints holds, by endpoint name, how its active plan routes now.
	Endpoints map[string]EndpointRecord
	// Activations holds, by setup ID, the latest rollout started for a run's
	// setup. A run records its setup as rolled out only once that rollout
	// finished, so until then this is what says one is under way.
	Activations map[string]Activation
	// DeploymentEndpoints holds, by deployment name, the endpoints bound to
	// that deployment.
	DeploymentEndpoints map[string][]string
	// ManagedCompute says the control plane sells managed compute, so a
	// Release Guard reason that would state InferCrane's rate is withheld
	// (pricewithheld.GuardEvaluation).
	ManagedCompute bool
	// Truncated says the window held more than one report reads. The
	// report then covers only the changes decided at or after CoveredFrom.
	Truncated   bool
	CoveredFrom time.Time
	// UnreadableTimes counts recorded state times that could not be read
	// while finding the window's runs. They are skipped, and the report says
	// so: a setup placed only by such a time may be missing from it.
	UnreadableTimes int
	// EndpointExists says the endpoint the report is narrowed to exists.
	// One that does not is still a name the window's rows may carry: a run
	// that starts an endpoint names it before anything publishes it.
	EndpointExists bool
}

// RunRecords is one optimization run: its rows, its run report, and which of
// the records its setups name could be read.
type RunRecords struct {
	Campaign domain.OptimizationCampaign
	Report   optimizationreport.Report
	// Benchmarks holds the IDs of the run's measurement records that exist.
	Benchmarks map[string]bool
	// Verdicts are a migration run's signed verdicts, read or not. A setup
	// they judge reads as they say (optimizationcampaign.ReadMigrationVerdict),
	// and as not known when they could not be read.
	Verdicts optimizationcampaign.MigrationVerdicts
}

// verdictsUnread reports a migration run whose verdicts could not be read,
// here or by its run report. No setup they judge then has an outcome.
func (r RunRecords) verdictsUnread() bool {
	return !r.Verdicts.Read || r.Report.VerdictsUnread() || r.Report.Outcome.Kind == optimizationreport.OutcomeUnknown
}

// Shares of an endpoint's traffic a deployment takes in the active plan.
const (
	// ShareNone: no weight, or a fallback that only takes traffic when the
	// primary fails.
	ShareNone = "none"
	// SharePart: some of the weight of a weighted plan.
	SharePart = "part"
	// SharePrimary: the primary of a plan that keeps a fallback.
	SharePrimary = "primary"
	// ShareAll: all of the traffic.
	ShareAll = "all"
)

// Route is how an endpoint's active plan routes to one deployment. Weight
// and Total are the plan's recorded weights for a weighted plan.
// BesideDeployment is true when the plan also holds another deployment, such
// as the open model a migration replaces.
type Route struct {
	Share            string
	Weight, Total    int
	BesideDeployment bool
}

// EndpointRecord is what an endpoint serves when the report is read: how
// its active plan routes to each deployment bound in it, by deployment ID,
// and the kind of each of its bindings. Found is false when the endpoint no
// longer exists.
type EndpointRecord struct {
	Found        bool
	Routes       map[string]Route
	BindingKinds map[string]string
}

// Activation is a rollout started for one setup of a run: the operation's
// recorded status and, when it failed, its error code.
type Activation struct {
	Status, ErrorCode string
}

// finished reports whether the rollout's operation ended, and whether it
// ended without success.
func (a Activation) finished() (ended, failed bool) {
	switch a.Status {
	case "succeeded":
		return true, false
	case "failed", "cancelled":
		return true, true
	}
	return false, false
}

// assemble builds the report from what was recorded. It does no I/O. It also
// reports whether any row of the window is on the endpoint the report is
// narrowed to, so a name no row carries and no endpoint has can be told from
// an endpoint with a quiet window.
func assemble(records Records) (Report, bool) {
	report := Report{
		SchemaVersion: SchemaVersion, Window: records.Window, StandingAsOf: records.Now.UTC(),
		Changes: []Change{}, InProgress: []Pending{}, Truncated: records.Truncated,
		NotCovered: append([]string(nil), NotCovered...),
	}
	if records.Truncated {
		covered := records.CoveredFrom.UTC()
		report.Window.CoveredSince = &covered
	}
	if records.UnreadableTimes > 0 {
		report.NotCovered = append(report.NotCovered, fmt.Sprintf("%d recorded state %s of the window's runs could not be read and %s skipped; a setup placed only by such a time may be missing here.", records.UnreadableTimes, plural(records.UnreadableTimes, "time", "times"), plural(records.UnreadableTimes, "was", "were")))
	}
	// claimed are the revisions a run measured: a rollout decision on one
	// belongs to that run, not to a row of its own.
	claimed := map[string]bool{}
	for _, run := range records.Runs {
		changes, pending := runChanges(run, records, claimed)
		for _, change := range changes {
			if inWindow(records, change) && onEndpoint(records.Window.Endpoint, change.Endpoint, change.endpoints) {
				report.Changes = append(report.Changes, change)
			}
		}
		for _, setup := range pending {
			if onEndpoint(records.Window.Endpoint, setup.Endpoint, setup.endpoints) {
				report.InProgress = append(report.InProgress, setup)
			}
		}
	}
	for _, change := range rolloutChanges(records, claimed) {
		if inWindow(records, change) && onEndpoint(records.Window.Endpoint, change.Endpoint, change.endpoints) {
			report.Changes = append(report.Changes, change)
		}
	}
	sort.SliceStable(report.Changes, func(i, j int) bool {
		left, right := report.Changes[i], report.Changes[j]
		switch {
		case left.DecidedAt != nil && right.DecidedAt != nil && !left.DecidedAt.Equal(*right.DecidedAt):
			return left.DecidedAt.After(*right.DecidedAt)
		case (left.DecidedAt == nil) != (right.DecidedAt == nil):
			return left.DecidedAt != nil
		}
		return left.ID < right.ID
	})
	sort.SliceStable(report.InProgress, func(i, j int) bool { return report.InProgress[i].ID < report.InProgress[j].ID })
	report.Summary = summarize(report.Changes, len(report.InProgress), report.Window.CoveredSince)
	return report, len(report.Changes)+len(report.InProgress) > 0
}

func summarize(changes []Change, pending int, coveredSince *time.Time) Summary {
	summary := Summary{Tried: len(changes), InProgress: pending}
	for _, change := range changes {
		switch change.Outcome {
		case OutcomeKept:
			summary.Kept++
			if change.Rollout != nil && change.Rollout.WithoutAcceptance {
				summary.KeptWithoutAcceptance++
			}
		case OutcomeRollingOut:
			summary.RollingOut++
		case OutcomeProvenNotRolledOut:
			summary.ProvenNotRolledOut++
		case OutcomeRefused:
			summary.Refused++
		default:
			summary.NotKnown++
		}
	}
	summary.Headline = headline(summary, coveredSince)
	return summary
}

// inWindow reports whether any recorded moment of the change falls inside
// the window, or, on a truncated report, at or after the one cutoff every
// kind of change shares. A change with no recorded moment is kept: its run or its
// rollout decision was read because it changed inside the window.
func inWindow(records Records, change Change) bool {
	moments := 0
	for _, moment := range []*time.Time{change.ProofDecidedAt, change.RolledOutAt, change.UndoneAt, change.DecidedAt} {
		if moment == nil {
			continue
		}
		moments++
		if moment.After(records.Window.Until) {
			continue
		}
		if records.Truncated {
			if !moment.Before(records.CoveredFrom) {
				return true
			}
		} else if !moment.Before(records.Window.Since) {
			return true
		}
	}
	return moments == 0
}

// onEndpoint reports whether a change is on the endpoint a report is
// narrowed to: its own endpoint, or any endpoint bound to its deployment.
func onEndpoint(want, endpoint string, bound []string) bool {
	if want == "" || want == endpoint {
		return true
	}
	for _, name := range bound {
		if name == want {
			return true
		}
	}
	return false
}

// place names where a change recorded on a deployment is. A deployment has
// an endpoint under its own name, and a run-published endpoint is bound to
// it under the name its users call. The change is shown under that other
// endpoint when there is exactly one, and under the deployment's own name
// otherwise. deployment is returned only when it differs from the endpoint
// shown; bound is every endpoint the deployment is bound to.
func place(records Records, deploymentName string) (endpoint, deployment string, bound []string) {
	bound = records.DeploymentEndpoints[deploymentName]
	var published []string
	for _, name := range bound {
		if name != deploymentName {
			published = append(published, name)
		}
	}
	if len(published) == 1 {
		return published[0], deploymentName, bound
	}
	return deploymentName, "", bound
}

// inFlight are the states of a setup the run has not decided.
var inFlight = map[string]bool{
	optimizationcampaign.CandidateProposed: true, optimizationcampaign.CandidateProvisioning: true, optimizationcampaign.CandidateReady: true,
	optimizationcampaign.CandidateMeasuring: true, optimizationcampaign.CandidateValidating: true, optimizationcampaign.CandidateRanked: true,
	optimizationcampaign.CandidateGuarding: true,
}

// decisions are the states that record a decision, later in a setup's life
// last. Cleanup rewrites a setup's state to cleaned; the first time it
// entered each of these states stays recorded.
var decisions = []string{
	optimizationcampaign.CandidateQualified, optimizationcampaign.CandidateGuardPassed, optimizationcampaign.CandidateRejected,
	optimizationcampaign.CandidateInconclusive, optimizationcampaign.CandidateCancelled, optimizationcampaign.CandidateFailed,
	optimizationcampaign.CandidatePromoted, optimizationcampaign.CandidateObserved,
}

// stateTimes reads the first time a setup entered each state. A value that
// cannot be read is left out.
func stateTimes(raw string) map[string]time.Time {
	var entered map[string]string
	out := map[string]time.Time{}
	if json.Unmarshal([]byte(raw), &entered) != nil {
		return out
	}
	for state, value := range entered {
		if stamp, err := time.Parse(time.RFC3339Nano, value); err == nil {
			out[state] = stamp.UTC()
		}
	}
	return out
}

// settledState is the state that records a setup's decision. A cleaned
// setup's is the latest decision state it entered, or empty when none is
// recorded.
func settledState(state string, history map[string]time.Time) string {
	if state != optimizationcampaign.CandidateCleaned {
		return state
	}
	settled := ""
	var latest time.Time
	for _, decision := range decisions {
		if stamp, found := history[decision]; found && !stamp.Before(latest) {
			settled, latest = decision, stamp
		}
	}
	return settled
}

// neverStarted is a setup of a run that was cancelled before anything was
// started for it: nothing was tried, so it is not a change. A setup with no
// recorded history is kept, because its history cannot say.
func neverStarted(state string, candidate domain.OptimizationCandidateRun) bool {
	if state != optimizationcampaign.CandidateCancelled && state != optimizationcampaign.CandidateCleaned {
		return false
	}
	history := stateTimes(candidate.StateEnteredAtJSON)
	if _, cancelled := history[optimizationcampaign.CandidateCancelled]; !cancelled || candidate.BenchmarkID != "" {
		return false
	}
	for entered := range history {
		switch entered {
		case optimizationcampaign.CandidateProposed, optimizationcampaign.CandidateCancelled, optimizationcampaign.CandidateCleaned:
		default:
			return false
		}
	}
	return true
}

func moment(history map[string]time.Time, states ...string) *time.Time {
	for _, state := range states {
		if stamp, found := history[state]; found {
			return &stamp
		}
	}
	return nil
}

// runChanges turns one run's setups into changes and setups still in
// progress.
func runChanges(run RunRecords, records Records, claimed map[string]bool) ([]Change, []Pending) {
	campaign := run.Campaign
	var proposal optimizer.Proposal
	_ = json.Unmarshal([]byte(campaign.ProposalJSON), &proposal)
	migration := proposal.Input.Migration != nil
	endpoint := runEndpoint(campaign, proposal)
	deployment := ""
	var bound []string
	onDeployment := campaign.Intent == optimizationcampaign.IntentEvolveEndpoint && campaign.TargetDeployment != "" && campaign.AgentID == ""
	if onDeployment {
		endpoint, deployment, bound = place(records, campaign.TargetDeployment)
	}
	// A run for cost efficiency ranks on throughput per hourly cost; the
	// comparison a row carries is raw throughput.
	rankedOn := ""
	if metric, known := lab.ObjectiveMetric(campaign.Objective, proposal.Input.WorkloadProfile); known && metric.CostScaled {
		rankedOn = metric.Label
	}
	rows := map[string]domain.OptimizationCandidateRun{}
	for _, candidate := range campaign.Candidates {
		rows[candidate.ID] = candidate
	}
	var changes []Change
	var pending []Pending
	evolves := campaign.Intent == optimizationcampaign.IntentEvolveEndpoint
	for _, result := range run.Report.Candidates {
		candidate, found := rows[result.ID]
		if !found {
			continue
		}
		// Every setup of a run that improves a deployment, the current setup
		// too, is measured as a revision of that deployment. A rollout
		// decision on one, such as its removal at cleanup, belongs to the run
		// and is never a rollout of its own.
		if onDeployment && candidate.RevisionID != "" {
			claimed[candidate.RevisionID] = true
		}
		// The current setup of an endpoint is not a change to it. A run that
		// starts a new endpoint, or moves one to another model, has no
		// current setup among its own: each of its setups is one.
		baseline := result.Role == "baseline" || result.Role == "baseline_kept"
		if baseline && evolves {
			continue
		}
		if neverStarted(result.State, candidate) {
			continue
		}
		if result.Label == "" {
			result.Label = fmt.Sprintf("Setup %d", candidate.Rank)
		}
		meta := runMeta(campaign, proposal, candidate.ID)
		setupEndpoint := endpoint
		if setupEndpoint == "" {
			setupEndpoint = draftName(candidate)
		}
		id := "run:" + campaign.ID + "/" + candidate.ID
		if inFlight[result.State] {
			words := stateWords[result.State]
			if campaign.State == optimizationcampaign.CampaignApproved {
				// Approved, and nothing was started for any of its setups.
				words = notStartedWords
			}
			pending = append(pending, Pending{ID: id, Label: result.Label, State: result.State, StateText: words, Model: campaign.ModelIdentity, Endpoint: setupEndpoint, Run: meta, endpoints: bound})
			continue
		}
		change := Change{
			ID: id, Kind: KindSetup, Model: campaign.ModelIdentity, Endpoint: setupEndpoint, Deployment: deployment, Label: result.Label, Run: &meta, endpoints: bound,
			Measured: measured(result, run.Report, candidate, baseline, rankedOn), Answers: answers(result), Evidence: runEvidence(campaign, candidate, run),
		}
		decideSetup(&change, run, result, candidate, migration, setupEndpoint, records)
		change.OutcomeText, change.StandingText = outcomeWords[change.Outcome], standingWords[change.Standing]
		changes = append(changes, change)
	}
	return changes, pending
}

// decideSetup sets a setup's outcome, standing, reason, and moments from its
// recorded decision and from what is recorded about its rollout.
func decideSetup(change *Change, run RunRecords, result optimizationreport.CandidateResult, candidate domain.OptimizationCandidateRun, migration bool, endpoint string, records Records) {
	campaign := run.Campaign
	history := stateTimes(candidate.StateEnteredAtJSON)
	state := settledState(result.State, history)
	// A run that improves a deployment rolls its setup out as a revision of
	// that deployment, and records the setup as rolled out only after
	// Release Guard's watch ended, whichever way it ended. The revision's
	// own records say sooner, and say more: that it serves, that it is being
	// watched, that it was rolled back.
	onDeployment := campaign.Intent == optimizationcampaign.IntentEvolveEndpoint && campaign.TargetDeployment != "" && campaign.AgentID == ""
	facts, haveFacts := records.Rollouts[candidate.RevisionID]
	haveFacts = haveFacts && candidate.RevisionID != ""
	wentLive := onDeployment && haveFacts && promoted(facts)
	chosen := result.Role == "winner" || result.Role == "baseline_kept" || wentLive
	switch state {
	case optimizationcampaign.CandidateQualified, optimizationcampaign.CandidateGuardPassed, optimizationcampaign.CandidatePromoted, optimizationcampaign.CandidateObserved:
		chosen = true
	}
	change.ProofDecidedAt = moment(history, optimizationcampaign.CandidateGuardPassed, optimizationcampaign.CandidateQualified)
	fallback := candidate.UpdatedAt.UTC()
	decided := moment(history, state)
	if decided == nil && !candidate.UpdatedAt.IsZero() {
		decided = &fallback
	}
	// A migration setup whose answer check ended is judged by the run's
	// signed verdicts. When they could not be read, nothing is known about
	// it: it reads neither kept, nor passed, nor refused.
	reading := optimizationcampaign.MigrationReadingFor(migration, candidate, nil, run.Verdicts)
	if migration && reading != nil && run.verdictsUnread() {
		change.DecidedAt = decided
		change.Outcome, change.Reason = OutcomeNotKnown, Reason{Code: "migration_verdicts_unread", Text: "The run's signed verdicts could not be read, so what became of this setup is not known. Read the report again later."}
		return
	}
	if !chosen {
		change.ProofDecidedAt, change.DecidedAt = decided, decided
		switch state {
		case optimizationcampaign.CandidateRejected:
			change.Outcome, change.Reason = OutcomeRefused, failureReason(result, refusedWithoutCode)
			// A migration setup the run rejected for its answers is refused
			// only on a recorded BLOCK. The run's own rejection without one
			// does not say its answers failed against the baseline.
			if migration && strings.HasPrefix(result.FailureCode, "quality_") {
				blocked := reading != nil && reading.Known && reading.Verdict == releaseguard.QualityBlock
				if !blocked {
					change.Outcome = OutcomeNotKnown
					change.Reason = Reason{Code: "migration_verdict_unknown", Text: "The run rejected it for its answers, and no signed BLOCK verdict against the baseline is recorded, so whether its answers held is not known.", Detail: []string{"Recorded reason: " + codeWords(result.FailureCode) + "."}}
				}
				if reading != nil {
					change.Reason.Detail = append(change.Reason.Detail, sentence(reading.Words))
				}
			}
		case optimizationcampaign.CandidateInconclusive, optimizationcampaign.CandidateFailed, optimizationcampaign.CandidateCancelled:
			change.Outcome, change.Reason = OutcomeNotKnown, failureReason(result, undecidedWithoutCode[state])
		default:
			change.Outcome, change.Reason = OutcomeNotKnown, Reason{Code: "no_recorded_decision", Text: "Its server was removed, and no decision about it is recorded."}
		}
		return
	}
	if change.ProofDecidedAt == nil {
		change.ProofDecidedAt = moment(history, optimizationcampaign.CandidatePromoted, optimizationcampaign.CandidateObserved)
	}
	change.DecidedAt = change.ProofDecidedAt
	// The Proof must be readable before the setup reads as passed.
	if candidate.BenchmarkID == "" || !run.Benchmarks[candidate.BenchmarkID] {
		change.Outcome, change.Reason = OutcomeNotKnown, Reason{Code: "measurement_record_missing", Text: "The run chose this setup, and its measurement record could not be read, so whether it passed is not known."}
		return
	}
	if migration {
		if outcome, reason, held := migrationVerdict(reading); !held {
			change.Outcome, change.Reason = outcome, reason
			return
		}
	}
	recordedRollout := false
	for _, entered := range []string{optimizationcampaign.CandidatePromoted, optimizationcampaign.CandidateObserved} {
		if _, found := history[entered]; found || result.State == entered {
			recordedRollout = true
		}
	}
	switch {
	case wentLive:
		applyRevision(change, facts, records.ManagedCompute, records.Now)
		if change.RolledOutAt = facts.Revision.ActivatedAt; change.RolledOutAt == nil {
			change.RolledOutAt = moment(history, optimizationcampaign.CandidatePromoted, optimizationcampaign.CandidateObserved)
		}
		if change.UndoneAt == nil {
			change.DecidedAt = change.RolledOutAt
		}
		return
	case recordedRollout && onDeployment:
		change.Outcome, change.Reason = OutcomeNotKnown, Reason{Code: "rollout_record_missing", Text: "The run recorded a rollout, and no record shows the revision was rolled out, so whether it serves is not known."}
		return
	case recordedRollout:
		change.RolledOutAt = moment(history, optimizationcampaign.CandidatePromoted, optimizationcampaign.CandidateObserved)
		change.DecidedAt = change.RolledOutAt
		if campaign.AgentID != "" {
			change.Outcome, change.Standing, change.StandingBasis = OutcomeKept, StandingRolledOut, BasisRunRecord
			change.Reason = Reason{Code: "rolled_out", Text: "It passed its Proof and was rolled out; Release Guard's watch window passed.",
				Detail: []string{"This comes from the run's own record of the rollout. It is not a read of what the endpoint serves now."}}
			return
		}
		onEndpointPlan(change, facts, haveFacts, endpoint, migration, reading, records)
		return
	}
	// Not rolled out, by every record. A rollout may still have been started.
	if activation, started := records.Activations[candidate.ID]; started {
		ended, failed := activation.finished()
		switch {
		case !ended && campaign.AgentID != "" && activation.ErrorCode == optimizationcampaign.ActivationWatching:
			// An agent's rollout switches the endpoint's traffic to the setup
			// and then watches it. The run records the rollout only once the
			// watch has passed; until then the rollout's operation says the
			// setup already serves.
			change.Outcome, change.Standing, change.StandingBasis = OutcomeRollingOut, StandingWatching, BasisRolloutOperation
			change.Reason = Reason{Code: "rollout_watched", Text: "It passed its Proof, and its rollout switched the endpoint's traffic to it. Release Guard's watch window is still open.",
				Detail: []string{"This comes from the rollout's operation. It is not a read of what the endpoint serves now."}}
			return
		case !ended, !failed:
			// Started, or finished a moment ago with the run's own record
			// still to follow.
			change.Outcome, change.Standing, change.StandingBasis = OutcomeProvenNotRolledOut, StandingRolloutStarted, BasisRolloutOperation
			change.Reason = Reason{Code: "rollout_started", Text: "It passed its Proof. A rollout was started and has not finished."}
			return
		case !onDeployment:
			// What a failed rollout left behind on an endpoint is not read here.
			change.Outcome = OutcomeNotKnown
			change.Reason = Reason{Code: "rollout_failed", Text: "It passed its Proof. A rollout was started and did not finish, so whether it serves is not known."}
			if activation.ErrorCode != "" {
				change.Reason.Detail = []string{"Recorded reason: " + codeWords(activation.ErrorCode) + "."}
			}
			return
		}
	}
	change.Outcome, change.Reason = OutcomeProvenNotRolledOut, Reason{Code: "proof_passed", Text: "It passed its Proof and was not rolled out."}
	change.StandingBasis = BasisRunRecord
	switch {
	case result.State == optimizationcampaign.CandidateQualified || result.State == optimizationcampaign.CandidateGuardPassed:
		change.Standing = StandingWaiting
	case result.FailureCode == "approval_expired_before_activation":
		change.Standing = StandingApprovalEnded
	case campaign.CancelRequested || result.FailureCode == "execution_cancelled":
		change.Standing = StandingRunCancelled
	default:
		change.Standing = StandingReleased
	}
}

// onEndpointPlan sets the outcome of a setup the run recorded as rolled out
// on a new or migrated endpoint, from how the endpoint's active plan routes
// to the setup's deployment when the report is read.
//
// A migration moves in steps. Its canary takes part of the traffic and is
// rolling out, never kept and never "not rolled out". As the endpoint's primary beside a closed
// API it is kept: the API stays as the fallback for good. As the primary
// beside the open model it replaces, the migration is still to be finished,
// so it is kept only once it takes all of the traffic.
func onEndpointPlan(change *Change, facts domain.RevisionRollout, haveFacts bool, endpoint string, migration bool, reading *optimizationcampaign.MigrationVerdictReading, records Records) {
	record := records.Endpoints[endpoint]
	if !haveFacts || endpoint == "" {
		change.Outcome, change.Reason = OutcomeNotKnown, Reason{Code: "rollout_record_missing", Text: "The run recorded a rollout, and the setup's deployment record could not be read, so whether it still serves is not known."}
		return
	}
	change.StandingBasis = BasisEndpointPlan
	route, routed := record.Routes[facts.Revision.DeploymentID]
	if !record.Found || !routed || route.Share == ShareNone || facts.DeploymentDeleted {
		change.Outcome, change.Standing = OutcomeNotKnown, StandingNotServing
		change.Reason = Reason{Code: "not_serving", Text: "It passed its Proof and was rolled out, and the endpoint sends it no traffic now. This report does not read why."}
		return
	}
	if migration {
		// The baseline's kind is read from the binding the verdict judged
		// the setup against; when that binding is gone, from what else the
		// plan still holds.
		openBaseline := route.BesideDeployment
		if reading != nil && reading.Known {
			if kind, known := record.BindingKinds[reading.Row.BindingID]; known {
				openBaseline = kind == "deployment"
			}
		}
		switch {
		case route.Share == SharePart:
			change.Outcome, change.Standing = OutcomeRollingOut, StandingCanary
			change.Canary = &Canary{Weight: route.Weight, Total: route.Total}
			change.Reason = Reason{Code: "canary", Text: fmt.Sprintf("It passed its Proof and is a canary: the endpoint sends it %d of every %d parts of its traffic, and the rest to what it replaces.", route.Weight, route.Total)}
			return
		case route.Share == SharePrimary && openBaseline:
			change.Outcome, change.Standing = OutcomeRollingOut, StandingPrimary
			change.Reason = Reason{Code: "migration_not_finished", Text: "It passed its Proof and is the endpoint's primary. The model it replaces is still its fallback, so the migration is not finished."}
			return
		}
	}
	if facts.Revision.Status != "active" {
		change.Outcome, change.Standing = OutcomeKept, StandingReplaced
		change.Reason = Reason{Code: "rolled_out_then_replaced", Text: "It passed its Proof and was rolled out, and served until a later rollout replaced it."}
		return
	}
	change.Outcome, change.Standing = OutcomeKept, StandingServing
	change.Reason = Reason{Code: "rolled_out", Text: "It passed its Proof and was rolled out; the endpoint sends it traffic."}
}

// promoted reports whether a revision's records show it was rolled out: it
// serves or served, or Release Guard watched it, or a rollback took it out
// of service.
func promoted(facts domain.RevisionRollout) bool {
	switch facts.Revision.Status {
	case "active", "superseded":
		return true
	}
	return facts.Revision.ActivatedAt != nil || facts.Monitor != nil || facts.Undone != nil
}

// migrationVerdict applies the migration rule to a setup the run chose: only
// a recorded PASS verdict for its run and revision says its answers hold
// against the baseline (optimizationcampaign.ReadMigrationVerdict). held is
// false otherwise, with the outcome and reason the setup gets instead.
// reading is nil for a setup whose answer check never ended.
func migrationVerdict(reading *optimizationcampaign.MigrationVerdictReading) (string, Reason, bool) {
	switch {
	case reading == nil:
		return OutcomeNotKnown, Reason{Code: "migration_verdict_unknown", Text: "Its answer check did not end, so no signed verdict says its answers hold against the baseline."}, false
	case reading.Passed():
		return "", Reason{}, true
	case reading.Known && reading.Verdict == releaseguard.QualityBlock:
		return OutcomeRefused, Reason{Code: "migration_verdict_block", Text: "Its signed verdict against the baseline is BLOCK: its answers did not hold.", Detail: []string{sentence(reading.Words)}}, false
	}
	return OutcomeNotKnown, Reason{Code: "migration_verdict_unknown", Text: "No signed verdict says its answers hold against the baseline, so whether it passed is not known.", Detail: []string{sentence(reading.Words)}}, false
}

// applyRevision sets a change's outcome, standing, reason, and moments from
// what is recorded about the revision it was rolled out as. It is called
// only for a revision whose records show a rollout.
func applyRevision(change *Change, facts domain.RevisionRollout, managed bool, now time.Time) {
	revision := facts.Revision
	rollout := &Rollout{Deployment: facts.DeploymentName, RevisionID: revision.ID, RevisionNumber: revision.Number}
	change.Rollout = rollout
	var guardReasons []string
	decision := ""
	if facts.Evaluation != nil {
		decision = strings.ToUpper(strings.TrimSpace(facts.Evaluation.Decision))
		rollout.ReleaseGuard = facts.Evaluation.Decision
		guardReasons = guardMessages(managed, facts.Evaluation.MetricsJSON, facts.Evaluation.ReasonCodesJSON)
		change.Evidence = appendEvidence(change.Evidence, Evidence{Kind: "release_guard_evaluation", ID: facts.Evaluation.ID})
	}
	watch := ""
	var watchReasons []string
	var watched *time.Time
	if monitor := facts.Monitor; monitor != nil {
		watch, rollout.Watch = monitor.Status, monitor.Status
		metrics := ""
		if facts.Evaluation != nil && facts.Evaluation.ID == monitor.EvaluationID {
			metrics = facts.Evaluation.MetricsJSON
		}
		watchReasons = guardMessages(managed, metrics, monitor.Reason)
		if !monitor.UpdatedAt.IsZero() {
			stamp := monitor.UpdatedAt.UTC()
			watched = &stamp
		}
	}
	change.Evidence = appendEvidence(change.Evidence, Evidence{Kind: "deployment_revision", ID: revision.ID, Href: "/api/v1/deployments/" + facts.DeploymentName + "/revisions"})
	// A watch that rolled the revision back, or rejected it, before it was
	// last put into service is history: someone restored the revision
	// afterwards.
	current := revision.ActivatedAt == nil || watched == nil || !watched.Before(*revision.ActivatedAt)
	serves := revision.Status == "active" && !facts.DeploymentDeleted
	// A watch only moves while the rollout's operation runs. It is open
	// while the revision serves inside the deadline. Past the deadline with
	// no result it is overdue: for a revision that still serves, and for one
	// that was replaced only after the deadline had passed.
	observing := watch == "observing"
	overdue := false
	if observing && !facts.Monitor.Deadline.IsZero() {
		switch {
		case serves, revision.CompletedAt == nil:
			overdue = now.After(facts.Monitor.Deadline)
		default:
			overdue = revision.CompletedAt.After(facts.Monitor.Deadline)
		}
	}
	watchOpen := observing && serves && !overdue
	// followed says where a revision that no longer serves went.
	followed := func() string {
		switch {
		case serves:
			return ""
		case revision.Status == "active":
			return StandingDeploymentDeleted
		case revision.Status == "superseded":
			return StandingReplaced
		}
		return ""
	}
	switch {
	case facts.Undone != nil && facts.Undone.Type == domain.RolloutEventAutoRolledBack, facts.Undone == nil && revision.Status != "active" && watch == "rolled_back" && current:
		change.Outcome, change.Standing = OutcomeRefused, StandingRolledBack
		change.Reason = Reason{Code: "release_guard_rolled_back", Text: "It was rolled out, and Release Guard rolled it back.", Detail: watchReasons}
		change.UndoneAt = watched
		if facts.Undone != nil {
			stamp := facts.Undone.CreatedAt.UTC()
			change.UndoneAt = &stamp
			if recorded := strings.TrimSpace(facts.Undone.Reason); recorded != "" {
				change.Reason.Detail = append([]string{"Recorded reason: " + sentence(recorded)}, change.Reason.Detail...)
			}
		}
		change.DecidedAt = change.UndoneAt
	case watch == "failed" && current:
		// Release Guard's rejection during the watch is the decision,
		// whatever happened to the revision afterwards.
		change.Outcome = OutcomeRefused
		change.Reason = Reason{Code: "release_guard_rejected_after_rollout", Text: "It was rolled out, and Release Guard rejected it during the watch window.", Detail: watchReasons}
		change.UndoneAt, change.DecidedAt = watched, watched
		switch {
		case facts.Undone != nil:
			stamp := facts.Undone.CreatedAt.UTC()
			change.Standing, change.UndoneAt, change.DecidedAt = StandingRolledBack, &stamp, &stamp
			change.Reason.Text += " Someone rolled it back afterwards."
			if recorded := strings.TrimSpace(facts.Undone.Reason); recorded != "" {
				change.Reason.Detail = append(change.Reason.Detail, "Recorded reason of the rollback: "+sentence(recorded))
			}
		case serves:
			change.Standing = StandingRollbackPending
			change.Reason.Text += " No rollback is recorded, and it still serves."
		case followed() == StandingDeploymentDeleted:
			change.Standing = StandingDeploymentDeleted
			change.Reason.Text += " No rollback is recorded; its deployment was deleted afterwards."
		case followed() == StandingReplaced:
			change.Standing = StandingReplaced
			change.Reason.Text += " No rollback is recorded; a later rollout replaced it."
		}
		switch facts.PromoteErrorCode {
		case "":
		case "automatic_rollback_failed":
			change.Reason.Detail = append(change.Reason.Detail, "The automatic rollback failed.")
		default:
			change.Reason.Detail = append(change.Reason.Detail, "The rollout's operation ended with: "+codeWords(facts.PromoteErrorCode)+".")
		}
	case facts.Undone != nil:
		stamp := facts.Undone.CreatedAt.UTC()
		change.Outcome, change.Standing, change.UndoneAt, change.DecidedAt = OutcomeRefused, StandingRolledBack, &stamp, &stamp
		change.Reason = Reason{Code: "rolled_back", Text: "It was rolled out, and then someone rolled it back."}
		if recorded := strings.TrimSpace(facts.Undone.Reason); recorded != "" {
			change.Reason.Detail = []string{"Recorded reason: " + sentence(recorded)}
		}
	case facts.Evaluation == nil:
		// Release Guard judges every revision before a guarded rollout.
		// Without any evaluation, nothing it found can be read.
		change.Outcome = OutcomeNotKnown
		change.Reason = Reason{Code: "release_guard_evaluation_missing", Text: "It was rolled out, and no Release Guard evaluation of it could be read."}
	case overdue:
		// Past its deadline with no result, nothing says whether the
		// revision held, whether it still serves or was replaced since.
		change.Outcome, change.Standing = OutcomeNotKnown, StandingServing
		change.Reason = Reason{Code: "release_guard_watch_overdue", Text: "It was rolled out and serves. Release Guard's watch passed its deadline with no recorded result, so whether it held is not known."}
		if !serves {
			change.Standing = followed()
			change.Reason.Text = "It was rolled out. Release Guard's watch passed its deadline with no recorded result, so whether it held is not known. It no longer serves."
		}
	case watchOpen:
		change.Outcome, change.Standing = OutcomeKept, StandingWatching
		change.Reason = Reason{Code: "rolled_out", Text: "It was rolled out and serves. Release Guard's watch window is still open.", Detail: guardReasons}
	case serves:
		change.Outcome, change.Standing = OutcomeKept, StandingServing
		change.Reason = Reason{Code: "rolled_out", Text: "It was rolled out and serves.", Detail: guardReasons}
		if watch == "rolled_back" || watch == "failed" {
			change.Reason.Detail = append([]string{"Release Guard took it out of service once, and it was put back into service afterwards."}, change.Reason.Detail...)
		}
	case revision.Status == "active":
		change.Outcome, change.Standing = OutcomeKept, StandingDeploymentDeleted
		change.Reason = Reason{Code: "rolled_out_then_deployment_deleted", Text: "It was rolled out and served until its deployment was deleted.", Detail: guardReasons}
	case revision.Status == "superseded":
		change.Outcome, change.Standing = OutcomeKept, StandingReplaced
		change.Reason = Reason{Code: "rolled_out_then_replaced", Text: "It was rolled out and served until a later rollout replaced it.", Detail: guardReasons}
	default:
		change.Outcome = OutcomeNotKnown
		change.Reason = Reason{Code: "revision_state_" + revision.Status, Text: "A rollout of this revision was recorded, and its recorded state is “" + revision.Status + "”, so whether it serves is not known."}
	}
	// A kept revision whose latest evaluation did not accept it says so. A
	// rollback restores a revision without asking Release Guard again, so a
	// revision can serve on an evaluation that rejected it.
	// An open watch is the one exemption: its ticks are evaluations that
	// wait, and it has not decided yet. A watch that never concluded before
	// the revision was replaced leaves the revision without acceptance.
	if change.Outcome == OutcomeKept && decision != "ACCEPT" && !watchOpen {
		rollout.WithoutAcceptance = true
		verb := "serves"
		if change.Standing != StandingServing {
			verb = "served"
		}
		words := "Release Guard's latest evaluation rejected it; it " + verb + " without Release Guard's acceptance."
		if decision != "REJECT" {
			words = "Release Guard's latest evaluation did not accept it (it had too little evidence to decide); it " + verb + " without Release Guard's acceptance."
		}
		change.Reason.Detail = append([]string{words}, change.Reason.Detail...)
	}
	if change.Standing != "" {
		change.StandingBasis = BasisRolloutRecords
	}
}

// rolloutChanges turns the rollout decisions of the window that no run owns
// into changes, one per revision.
func rolloutChanges(records Records, claimed map[string]bool) []Change {
	var order []string
	latest := map[string]domain.RolloutEvent{}
	for _, event := range records.Events {
		if event.RevisionID == "" || claimed[event.RevisionID] {
			continue
		}
		if _, seen := latest[event.RevisionID]; !seen {
			order = append(order, event.RevisionID)
			latest[event.RevisionID] = event
		}
	}
	var changes []Change
	for _, id := range order {
		event := latest[id]
		stamp := event.CreatedAt.UTC()
		endpoint, deployment, bound := place(records, event.DeploymentName)
		change := Change{ID: "rollout:" + event.DeploymentName + "/" + id, Kind: KindRollout, Endpoint: endpoint, Deployment: deployment, endpoints: bound, Label: event.DeploymentName + " revision", Evidence: []Evidence{}}
		facts, found := records.Rollouts[id]
		if !found {
			change.Outcome, change.DecidedAt = OutcomeNotKnown, &stamp
			change.Rollout = &Rollout{Deployment: event.DeploymentName, RevisionID: id}
			change.Reason = Reason{Code: "rollout_record_missing", Text: "A rollout decision was recorded for this revision, and the revision's record could not be read."}
			change.OutcomeText = outcomeWords[change.Outcome]
			changes = append(changes, change)
			continue
		}
		revision := facts.Revision
		change.Label = fmt.Sprintf("%s revision %d", facts.DeploymentName, revision.Number)
		change.Model = revisionModel(revision)
		if revision.Status == "rejected" {
			change.Rollout = &Rollout{Deployment: facts.DeploymentName, RevisionID: revision.ID, RevisionNumber: revision.Number}
			change.Outcome, change.DecidedAt = OutcomeRefused, revision.CompletedAt
			if change.DecidedAt == nil {
				change.DecidedAt = &stamp
			}
			change.Reason = Reason{Code: "rollout_rejected", Text: "It was rejected before it was rolled out."}
			if recorded := strings.TrimSpace(revision.Reason); recorded != "" {
				change.Reason.Detail = append(change.Reason.Detail, "Recorded reason: "+sentence(recorded))
			}
			if facts.Evaluation != nil {
				change.Rollout.ReleaseGuard = facts.Evaluation.Decision
				change.Reason.Detail = append(change.Reason.Detail, guardMessages(records.ManagedCompute, facts.Evaluation.MetricsJSON, facts.Evaluation.ReasonCodesJSON)...)
				change.Evidence = appendEvidence(change.Evidence, Evidence{Kind: "release_guard_evaluation", ID: facts.Evaluation.ID})
			}
			change.Evidence = appendEvidence(change.Evidence, Evidence{Kind: "deployment_revision", ID: revision.ID, Href: "/api/v1/deployments/" + facts.DeploymentName + "/revisions"})
		} else {
			change.RolledOutAt = revision.ActivatedAt
			if event.Type == domain.RolloutEventPromoted {
				change.RolledOutAt = &stamp
			}
			change.DecidedAt = change.RolledOutAt
			applyRevision(&change, facts, records.ManagedCompute, records.Now)
		}
		change.OutcomeText, change.StandingText = outcomeWords[change.Outcome], standingWords[change.Standing]
		changes = append(changes, change)
	}
	return changes
}

func revisionModel(revision domain.DeploymentRevision) string {
	var spec struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal([]byte(revision.SpecJSON), &spec)
	return spec.Model
}

// guardMessages are a Release Guard evaluation's recorded reasons in its own
// words, after the managed-compute price rule has been applied to them. An
// accepted evaluation's "within policy" reason adds nothing and is left out.
func guardMessages(managed bool, metrics, reasons string) []string {
	_, served := pricewithheld.GuardEvaluation(managed, metrics, reasons)
	var list []struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if json.Unmarshal([]byte(served), &list) != nil {
		return nil
	}
	var out []string
	for _, reason := range list {
		if reason.Code == "within_policy" {
			continue
		}
		text := strings.TrimSpace(reason.Message)
		if text == "" {
			text = codeWords(reason.Code)
		}
		if text != "" {
			out = append(out, "Release Guard: "+sentence(text))
		}
	}
	return out
}

// measured carries the run report's comparison of one setup with the current
// setup, with its caveats. It is nil for a setup that was never measured.
// rankedOn names what the run ranked on when that is not the compared
// metric.
func measured(result optimizationreport.CandidateResult, report optimizationreport.Report, candidate domain.OptimizationCandidateRun, baseline bool, rankedOn string) *Measured {
	if candidate.BenchmarkID == "" {
		return nil
	}
	out := &Measured{Metric: report.ObjectiveMetric, Decision: optimizationreport.DecisionUnknown, Basis: optimizationreport.BasisUnknown, Confirmation: "not_applicable", Caveats: []string{}, RankedOn: rankedOn, ComparesRankingMetric: rankedOn == ""}
	out.Hardware, out.HardwareClass = optimizationreport.DeclaredAccelerator(candidate)
	out.StandIn = report.SimulatedAccelerator || out.HardwareClass == optimizationreport.AcceleratorSimulated
	if out.StandIn {
		out.Caveats = append(out.Caveats, optimizationreport.CPUBanner+".")
	} else if out.HardwareClass == optimizationreport.AcceleratorUnknown {
		out.Caveats = append(out.Caveats, "The hardware it ran on is not recorded.")
	}
	comparison := result.VersusBaseline
	if comparison == nil {
		out.NotComparable = "It was not compared with the current setup."
		if baseline {
			out.NotComparable = "It is the setup the run's other setups were compared with."
		} else if reason := strings.TrimSpace(result.Reason); reason != "" {
			out.NotComparable = sentence(reason)
		} else if report.Outcome.BaselineCandidateID == "" {
			out.NotComparable = "The run had no current setup to compare with."
		}
		out.Caveats = append(out.Caveats, out.NotComparable)
		return out
	}
	change, floor := comparison.ChangePercent, comparison.NoiseFloorPercent
	out.Metric, out.ChangePercent, out.NoiseFloorPercent, out.Decision = comparison.Metric, &change, &floor, comparison.Decision
	out.Basis = optimizationreport.BasisInterleaved
	out.Caveats = append(out.Caveats, "Each setup ran on its own server, in the same window.")
	if rankedOn != "" {
		out.Caveats = append(out.Caveats, "The run ranked its setups on "+rankedOn+", not on this number alone, so this comparison does not by itself say why the run chose or refused the setup.")
	}
	if comparison.Decision != optimizationreport.DecisionImproved {
		return out
	}
	switch confirmation := result.Confirmation; {
	case confirmation == nil:
		out.Confirmation = "not_measured"
		out.Caveats = append(out.Caveats, "The gain was not measured again on fresh servers, so it is not a shown gain.")
	case confirmation.Decision == optimizationreport.DecisionImproved:
		out.Confirmation = "held"
		out.ConfirmationWindow = &Confirmation{ChangePercent: confirmation.ChangePercent, NoiseFloorPercent: confirmation.NoiseFloorPercent, Decision: confirmation.Decision}
		out.Caveats = append(out.Caveats, "The gain repeated on fresh servers.")
	default:
		out.Confirmation = "did_not_hold"
		out.ConfirmationWindow = &Confirmation{ChangePercent: confirmation.ChangePercent, NoiseFloorPercent: confirmation.NoiseFloorPercent, Decision: confirmation.Decision}
		out.Caveats = append(out.Caveats, "The gain did not repeat on fresh servers.")
	}
	return out
}

func answers(result optimizationreport.CandidateResult) *Answers {
	check := result.AnswerCheck
	if check == nil {
		return nil
	}
	return &Answers{Verdict: check.Verdict, VerdictText: answerWords[check.Verdict], Source: check.Source, Reason: check.Reason}
}

func appendEvidence(list []Evidence, item Evidence) []Evidence {
	if item.ID == "" {
		return list
	}
	for _, existing := range list {
		if existing.Kind == item.Kind && existing.ID == item.ID {
			return list
		}
	}
	return append(list, item)
}

// runEvidence names the records a setup's row rests on.
func runEvidence(campaign domain.OptimizationCampaign, candidate domain.OptimizationCandidateRun, run RunRecords) []Evidence {
	list := []Evidence{{Kind: "run_report", ID: campaign.ID, Href: "/api/v1/optimization/campaigns/" + campaign.ID + "/report"}}
	list = appendEvidence(list, Evidence{Kind: "benchmark", ID: candidate.BenchmarkID})
	list = appendEvidence(list, Evidence{Kind: "quality_evidence", ID: candidate.QualityEvidenceID})
	list = appendEvidence(list, Evidence{Kind: "release_guard_evaluation", ID: candidate.ReleaseGuardEvaluationID})
	for _, verdict := range run.Verdicts.Rows {
		if verdict.CandidateRunID == candidate.ID {
			list = appendEvidence(list, Evidence{Kind: "migration_verdict", ID: verdict.ID, Href: "/api/v1/optimization/campaigns/" + campaign.ID + "/migration-verdicts"})
		}
	}
	return list
}

func draftName(candidate domain.OptimizationCandidateRun) string {
	var draft optimizer.DeploymentDraft
	_ = json.Unmarshal([]byte(candidate.DeploymentSpecJSON), &draft)
	return draft.Name
}

// runEndpoint is the endpoint a run's setups would serve: the endpoint or
// deployment the run improves, or a migration's endpoint. It is empty for a
// run that starts a new endpoint, whose name each setup's own spec holds.
func runEndpoint(campaign domain.OptimizationCampaign, proposal optimizer.Proposal) string {
	switch {
	case campaign.TargetEndpoint != "":
		return campaign.TargetEndpoint
	case campaign.TargetDeployment != "":
		return campaign.TargetDeployment
	case proposal.Input.Migration != nil:
		return proposal.Input.Migration.Endpoint
	}
	return ""
}

func runMeta(campaign domain.OptimizationCampaign, proposal optimizer.Proposal, candidateID string) Run {
	meta := Run{ID: campaign.ID, CandidateID: candidateID, Purpose: "optimize", Source: "person"}
	switch {
	case proposal.Upgrade != nil:
		meta.Purpose = "upgrade"
		meta.Upgrade = strings.TrimSpace(proposal.Upgrade.Kind + ": " + proposal.Upgrade.From + " → " + proposal.Upgrade.To)
	case proposal.Input.Migration != nil:
		meta.Purpose = "migration"
	}
	if origin, found := continualoptimizer.DecodeOrigin(campaign.OriginJSON); found {
		meta.Source = continualoptimizer.OriginStayOptimized
		for _, trigger := range origin.Triggers {
			text := triggerWords[trigger.Kind]
			if text == "" {
				text = codeWords(trigger.Kind)
			}
			meta.Triggers = append(meta.Triggers, Trigger{Kind: trigger.Kind, Text: text})
		}
	}
	return meta
}
