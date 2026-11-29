package changereport

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/optimizationcampaign"
	"github.com/infercrane/infercrane/internal/optimizer"
	"github.com/infercrane/infercrane/internal/pricewithheld"
)

const evolve = optimizationcampaign.IntentEvolveEndpoint

// overnight is one finished run on support-bot with a setup of every
// outcome, and one setup still measuring.
func overnight(t *testing.T) *fakeStore {
	store := newStore(t, run{id: "run-1", intent: evolve, state: optimizationcampaign.CampaignPromoted, deployment: "support-bot", updated: 2, setups: []setup{
		control(),
		{id: "winner", state: optimizationcampaign.CandidatePromoted, entered: map[string]float64{"guard_passed": 5, "promoted": 4}, revision: "rev-winner", args: []string{"--max-num-seqs", "256"},
			measured: confirmed(against(0.12, 0.02, optimizationcampaign.DecisionImproved), 0.11, 0.02, optimizationcampaign.DecisionImproved)},
		{id: "worse", state: optimizationcampaign.CandidateRejected, failure: optimizationcampaign.FailureRegressed, entered: map[string]float64{"rejected": 6}, args: []string{"--kv-cache-dtype", "fp8"},
			measured: against(-0.08, 0.02, optimizationcampaign.DecisionRegressed)},
		{id: "same", state: optimizationcampaign.CandidateCleaned, failure: optimizationcampaign.FailureNoMeasurableDifference, entered: map[string]float64{"rejected": 6, "cleaned": 5}, args: []string{"--enable-prefix-caching"},
			measured: against(0.01, 0.02, optimizationcampaign.DecisionNoMeasurableDifference)},
		{id: "lost", state: optimizationcampaign.CandidateFailed, failure: optimizationcampaign.FailureMachineLostRepeatedly, entered: map[string]float64{"failed": 7}, args: []string{"--max-num-batched-tokens", "8192"}},
		{id: "running", state: optimizationcampaign.CandidateMeasuring, entered: map[string]float64{"measuring": 1}, args: []string{"--gpu-memory-utilization", "0.95"}},
	}})
	rollout := store.revision("rev-winner", "active", 4, 4)
	rollout.Evaluation = accepted("rev-winner")
	rollout.Monitor = &domain.ReleaseGuardMonitor{ID: "monitor-1", PromotedRevisionID: "rev-winner", Status: "accepted", UpdatedAt: hoursAgo(3)}
	store.rollouts["rev-winner"] = rollout
	return store
}

func TestReportSplitsAWindowIntoKeptRefusedAndNotKnown(t *testing.T) {
	report := load(t, overnight(t), Request{})

	if report.SchemaVersion != SchemaVersion || !report.Window.Default || !report.StandingAsOf.Equal(readAt) {
		t.Fatalf("report header = %+v", report)
	}
	if !report.Window.Until.Equal(readAt) || !report.Window.Since.Equal(readAt.Add(-24*time.Hour)) {
		t.Fatalf("default window = %+v, want the 24 hours before the read", report.Window)
	}
	want := Summary{Tried: 4, Kept: 1, Refused: 2, NotKnown: 1, InProgress: 1, Headline: "4 tried: 1 kept, 2 refused, 1 not known. 1 still being measured."}
	if report.Summary != want {
		t.Fatalf("summary = %+v, want %+v", report.Summary, want)
	}

	kept := changeByID(t, report, "run:run-1/run-1-winner")
	if kept.Outcome != OutcomeKept || kept.OutcomeText != "Kept" || kept.Standing != StandingServing || kept.Kind != KindSetup {
		t.Fatalf("kept change = %+v", kept)
	}
	if kept.Endpoint != "support-bot" || kept.Model != testModel || kept.Label == "" || kept.Run.Purpose != "optimize" || kept.Run.Source != "person" {
		t.Fatalf("kept change identity = %+v run %+v", kept, kept.Run)
	}
	if kept.RolledOutAt == nil || !kept.RolledOutAt.Equal(hoursAgo(4)) || !kept.DecidedAt.Equal(hoursAgo(4)) || !kept.ProofDecidedAt.Equal(hoursAgo(5)) {
		t.Fatalf("kept moments = proof %v rollout %v decided %v", kept.ProofDecidedAt, kept.RolledOutAt, kept.DecidedAt)
	}
	if kept.Rollout == nil || kept.Rollout.RevisionID != "rev-winner" || kept.Rollout.ReleaseGuard != "ACCEPT" || kept.Rollout.Watch != "accepted" {
		t.Fatalf("kept rollout = %+v", kept.Rollout)
	}
	kinds := map[string]string{}
	for _, item := range kept.Evidence {
		kinds[item.Kind] = item.Href
	}
	if kinds["run_report"] != "/api/v1/optimization/campaigns/run-1/report" || kinds["deployment_revision"] == "" {
		t.Fatalf("kept evidence = %+v", kept.Evidence)
	}
	if _, found := kinds["release_guard_evaluation"]; !found {
		t.Fatalf("kept evidence lacks the Release Guard evaluation: %+v", kept.Evidence)
	}

	worse := changeByID(t, report, "run:run-1/run-1-worse")
	if worse.Outcome != OutcomeRefused || worse.Reason.Code != optimizationcampaign.FailureRegressed || worse.Reason.Text != "It measured worse than the current setup." || worse.Standing != "" {
		t.Fatalf("regressed setup = %+v", worse)
	}
	if worse.Measured == nil || worse.Measured.Decision != "regressed" || *worse.Measured.ChangePercent > -7.9 || *worse.Measured.ChangePercent < -8.1 {
		t.Fatalf("regressed setup's measured = %+v", worse.Measured)
	}

	// Cleanup rewrote this setup's state; its recorded rejection still reads.
	same := changeByID(t, report, "run:run-1/run-1-same")
	if same.Outcome != OutcomeRefused || same.Reason.Code != optimizationcampaign.FailureNoMeasurableDifference || !same.DecidedAt.Equal(hoursAgo(6)) {
		t.Fatalf("cleaned, rejected setup = %+v", same)
	}

	lost := changeByID(t, report, "run:run-1/run-1-lost")
	if lost.Outcome != OutcomeNotKnown || lost.OutcomeText != "Not known" || lost.Reason.Code != optimizationcampaign.FailureMachineLostRepeatedly || lost.Measured != nil {
		t.Fatalf("failed setup = %+v", lost)
	}

	if len(report.InProgress) != 1 || report.InProgress[0].ID != "run:run-1/run-1-running" || report.InProgress[0].State != "measuring" {
		t.Fatalf("in progress = %+v", report.InProgress)
	}
	for _, change := range report.Changes {
		if change.ID == "run:run-1/control" {
			t.Fatal("the current setup is not a change")
		}
	}
	// Newest decision first.
	for index := 1; index < len(report.Changes); index++ {
		if report.Changes[index-1].DecidedAt.Before(*report.Changes[index].DecidedAt) {
			t.Fatalf("changes are not newest first: %v before %v", report.Changes[index-1].DecidedAt, report.Changes[index].DecidedAt)
		}
	}
}

func TestEmptyWindowReportsNothingTried(t *testing.T) {
	report := load(t, newStore(t), Request{})
	if report.Summary != (Summary{Headline: "No change was tried in this window."}) {
		t.Fatalf("summary = %+v", report.Summary)
	}
	encoded, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	for _, list := range []string{`"changes":[]`, `"in_progress":[]`, `"truncated":false`} {
		if !strings.Contains(string(encoded), list) {
			t.Fatalf("an empty report must carry %s: %s", list, encoded)
		}
	}
	if len(report.NotCovered) == 0 {
		t.Fatal("an empty report still says what it does not read")
	}

	// A run that finished before the window is not in it.
	old := newStore(t, run{id: "run-old", intent: evolve, state: optimizationcampaign.CampaignRejected, deployment: "support-bot", updated: 40, setups: []setup{
		control(), {id: "worse", state: optimizationcampaign.CandidateRejected, failure: optimizationcampaign.FailureRegressed, entered: map[string]float64{"rejected": 41}, measured: against(-0.08, 0.02, optimizationcampaign.DecisionRegressed)},
	}})
	if report = load(t, old, Request{}); report.Summary.Tried != 0 {
		t.Fatalf("a run decided before the window was reported: %+v", report.Changes)
	}
	if report = load(t, old, Request{Since: hoursAgo(48)}); report.Summary.Refused != 1 || report.Window.Default {
		t.Fatalf("a longer window = %+v", report.Summary)
	}
}

// A run's setup stays promoted after Release Guard's watch rolls its
// revision back. The rollout records decide: it reads refused, rolled back,
// with the recorded reason, never kept.
func TestPromotedThenAutoRolledBackReadsRefused(t *testing.T) {
	store := overnight(t)
	rollout := store.rollouts["rev-winner"]
	rollout.Revision.Status = "superseded"
	rollout.Monitor = &domain.ReleaseGuardMonitor{ID: "monitor-1", PromotedRevisionID: "rev-winner", Status: "rolled_back", EvaluationID: "guard-after", UpdatedAt: hoursAgo(1),
		Reason: `[{"code":"ttft_regression","metric":"p95_ttft_ms","message":"p95 time to first token rose 31% against a 15% limit"}]`}
	rollout.Undone = &domain.RolloutEvent{ID: "event-1", DeploymentName: "support-bot", Type: domain.RolloutEventAutoRolledBack, RevisionID: "rev-winner", RestoredRevisionID: "rev-3", Reason: "automatic rollback after Release Guard rejection", CreatedAt: hoursAgo(1)}
	store.rollouts["rev-winner"] = rollout

	report := load(t, store, Request{})
	change := changeByID(t, report, "run:run-1/run-1-winner")
	if change.Outcome != OutcomeRefused || change.Standing != StandingRolledBack || change.Reason.Code != "release_guard_rolled_back" {
		t.Fatalf("rolled-back setup = %+v", change)
	}
	if change.UndoneAt == nil || !change.UndoneAt.Equal(hoursAgo(1)) || !change.DecidedAt.Equal(hoursAgo(1)) || !change.RolledOutAt.Equal(hoursAgo(4)) {
		t.Fatalf("rolled-back moments = rollout %v undone %v decided %v", change.RolledOutAt, change.UndoneAt, change.DecidedAt)
	}
	detail := strings.Join(change.Reason.Detail, " | ")
	if !strings.Contains(detail, "Recorded reason: Automatic rollback after Release Guard rejection.") || !strings.Contains(detail, "p95 time to first token rose 31% against a 15% limit") {
		t.Fatalf("rolled-back reason detail = %q", detail)
	}
	if report.Summary.Kept != 0 || report.Summary.Refused != 3 {
		t.Fatalf("summary = %+v", report.Summary)
	}

	// Standing is as of the read. A window that ends before the rollback
	// still reports the rollback, with its date.
	earlier := load(t, store, Request{Since: hoursAgo(24), Until: hoursAgo(2)})
	change = changeByID(t, earlier, "run:run-1/run-1-winner")
	if change.Outcome != OutcomeRefused || change.Standing != StandingRolledBack || !change.UndoneAt.Equal(hoursAgo(1)) || !earlier.StandingAsOf.Equal(readAt) {
		t.Fatalf("a window ending before the rollback = %+v as of %v", change, earlier.StandingAsOf)
	}

	// A window that holds only the rollback reports the change too, with the
	// run that proved it, though the run finished before the window.
	later := load(t, store, Request{Since: hoursAgo(1.5)})
	if len(later.Changes) != 0 {
		t.Fatalf("without the rollback event the run is outside the window: %+v", later.Changes)
	}
	store.events = []domain.RolloutEvent{*rollout.Undone}
	campaign := store.campaigns["run-1"]
	campaign.UpdatedAt = hoursAgo(3)
	store.campaigns["run-1"] = campaign
	later = load(t, store, Request{Since: hoursAgo(1.5)})
	if len(later.Changes) != 1 || later.Changes[0].ID != "run:run-1/run-1-winner" || later.Changes[0].Kind != KindSetup || later.Changes[0].Outcome != OutcomeRefused {
		t.Fatalf("a window holding only the rollback = %+v", later.Changes)
	}
}

func TestRollbackByAPersonAndARejectionAfterRolloutReadRefused(t *testing.T) {
	store := overnight(t)
	rollout := store.rollouts["rev-winner"]
	rollout.Revision.Status, rollout.Monitor = "superseded", nil
	rollout.Undone = &domain.RolloutEvent{ID: "event-2", DeploymentName: "support-bot", Type: domain.RolloutEventRolledBack, RevisionID: "rev-winner", RestoredRevisionID: "rev-3", Reason: "customer reported truncated answers", CreatedAt: hoursAgo(2)}
	store.rollouts["rev-winner"] = rollout
	change := changeByID(t, load(t, store, Request{}), "run:run-1/run-1-winner")
	if change.Outcome != OutcomeRefused || change.Standing != StandingRolledBack || change.Reason.Code != "rolled_back" || len(change.Reason.Detail) != 1 || change.Reason.Detail[0] != "Recorded reason: Customer reported truncated answers." {
		t.Fatalf("a person's rollback = %+v", change)
	}

	// Release Guard rejected it during the watch and no rollback is recorded.
	rollout.Revision.Status, rollout.Undone = "active", nil
	rollout.Monitor = &domain.ReleaseGuardMonitor{ID: "monitor-1", PromotedRevisionID: "rev-winner", Status: "failed", UpdatedAt: hoursAgo(2), Reason: `[{"code":"error_rate_increase","message":"error rate rose"}]`}
	store.rollouts["rev-winner"] = rollout
	change = changeByID(t, load(t, store, Request{}), "run:run-1/run-1-winner")
	if change.Outcome != OutcomeRefused || change.Standing != StandingRollbackPending || change.Reason.Code != "release_guard_rejected_after_rollout" {
		t.Fatalf("rejected after rollout = %+v", change)
	}

	// Replaced by a later rollout: it served until then, so it stays kept.
	rollout.Revision.Status, rollout.Monitor = "superseded", &domain.ReleaseGuardMonitor{Status: "accepted"}
	store.rollouts["rev-winner"] = rollout
	change = changeByID(t, load(t, store, Request{}), "run:run-1/run-1-winner")
	if change.Outcome != OutcomeKept || change.Standing != StandingReplaced {
		t.Fatalf("replaced by a later rollout = %+v", change)
	}

	// Still watched.
	rollout.Revision.Status, rollout.Monitor = "active", &domain.ReleaseGuardMonitor{Status: "observing"}
	store.rollouts["rev-winner"] = rollout
	change = changeByID(t, load(t, store, Request{}), "run:run-1/run-1-winner")
	if change.Outcome != OutcomeKept || change.Standing != StandingWatching {
		t.Fatalf("watched rollout = %+v", change)
	}
}

func TestASetupThatPassedAndWasNotRolledOutHasItsOwnBucket(t *testing.T) {
	improved := func() *optimizationcampaign.MeasuredEvidence {
		return confirmed(against(0.12, 0.02, optimizationcampaign.DecisionImproved), 0.1, 0.02, optimizationcampaign.DecisionImproved)
	}
	answered := func(id string) *domain.QualityEvidence {
		return &domain.QualityEvidence{ID: "quality-" + id, TenantID: testTenant, Suite: "gsm8k", Evaluator: "lm-eval", Score: 0.9, Passed: true}
	}
	store := newStore(t,
		run{id: "run-wait", intent: evolve, state: optimizationcampaign.CampaignGuardPassed, deployment: "support-bot", updated: 2, setups: []setup{
			control(), {id: "winner", state: optimizationcampaign.CandidateGuardPassed, entered: map[string]float64{"guard_passed": 3}, revision: "rev-wait", measured: improved()},
		}},
		run{id: "run-expired", intent: evolve, state: optimizationcampaign.CampaignFailed, deployment: "support-bot", updated: 2, setups: []setup{
			control(), {id: "winner", state: optimizationcampaign.CandidateFailed, failure: "approval_expired_before_activation", entered: map[string]float64{"guard_passed": 9, "failed": 3}, revision: "rev-expired", measured: improved()},
		}},
		// The same after cleanup, where the run's persisted ranking and
		// Release Guard's acceptance still say the run chose the setup.
		run{id: "run-ended", intent: evolve, state: optimizationcampaign.CampaignCleaned, deployment: "support-bot", updated: 2, setups: []setup{
			{id: "control", state: optimizationcampaign.CandidateCleaned, failure: "measured_candidate_superseded", entered: map[string]float64{"rejected": 9, "cleaned": 2}, measured: control().measured},
			{id: "winner", state: optimizationcampaign.CandidateCleaned, failure: "approval_expired_before_activation", entered: map[string]float64{"guard_passed": 9, "failed": 3, "cleaned": 2}, revision: "rev-ended", measured: improved(), quality: answered("ended"), selected: true},
		}},
		run{id: "run-stopped", intent: evolve, state: optimizationcampaign.CampaignCleaned, deployment: "support-bot", updated: 2, cancelled: true, setups: []setup{
			{id: "control", state: optimizationcampaign.CandidateCleaned, failure: "measured_candidate_superseded", entered: map[string]float64{"rejected": 9, "cleaned": 2}, measured: control().measured},
			{id: "winner", state: optimizationcampaign.CandidateCleaned, entered: map[string]float64{"guard_passed": 30, "cancelled": 26, "cleaned": 2}, revision: "rev-stopped", measured: improved(), quality: answered("stopped"), selected: true},
		}},
	)
	report := load(t, store, Request{})
	waiting := changeByID(t, report, "run:run-wait/run-wait-winner")
	if waiting.Outcome != OutcomeProvenNotRolledOut || waiting.OutcomeText != "Passed its Proof, not rolled out" || waiting.Standing != StandingWaiting || waiting.RolledOutAt != nil {
		t.Fatalf("waiting setup = %+v", waiting)
	}
	// A setup that passed and then lost its approval was never chosen by the
	// run's records as they stand (no ranking is recorded here), so it reads
	// not known with its recorded reason, not passed.
	expired := changeByID(t, report, "run:run-expired/run-expired-winner")
	if expired.Outcome != OutcomeNotKnown || expired.Reason.Code != "approval_expired_before_activation" {
		t.Fatalf("expired setup = %+v", expired)
	}
	ended := changeByID(t, report, "run:run-ended/run-ended-winner")
	if ended.Outcome != OutcomeProvenNotRolledOut || ended.Standing != StandingApprovalEnded || ended.StandingText != "The run's approval ended before a rollout" || !ended.ProofDecidedAt.Equal(hoursAgo(9)) {
		t.Fatalf("setup whose approval ended = %+v", ended)
	}
	if report.Summary.Kept != 0 || report.Summary.ProvenNotRolledOut != 2 || report.Summary.Headline != "3 tried: 2 passed its Proof and not rolled out, 1 not known." {
		t.Fatalf("summary = %+v", report.Summary)
	}
	// A setup that passed before the window, and whose server was only
	// removed inside it, has no decision in the window. A window that holds
	// its decision has it.
	longer := load(t, store, Request{Since: hoursAgo(36)})
	stopped := changeByID(t, longer, "run:run-stopped/run-stopped-winner")
	if stopped.Outcome != OutcomeProvenNotRolledOut || stopped.Standing != StandingRunCancelled || longer.Summary.ProvenNotRolledOut != 3 {
		t.Fatalf("setup whose run was cancelled = %+v, summary %+v", stopped, longer.Summary)
	}
}

func TestMissingEvidenceReadsNotKnownNeverKept(t *testing.T) {
	store := overnight(t)
	// The chosen setup's measurement record is gone.
	delete(store.benchmarks, "bench-run-1-winner")
	change := changeByID(t, load(t, store, Request{}), "run:run-1/run-1-winner")
	if change.Outcome != OutcomeNotKnown || change.Reason.Code != "measurement_record_missing" || change.Standing != "" {
		t.Fatalf("setup without its measurement record = %+v", change)
	}

	// The rollout record of a promoted setup cannot be read.
	store = overnight(t)
	delete(store.rollouts, "rev-winner")
	report := load(t, store, Request{})
	change = changeByID(t, report, "run:run-1/run-1-winner")
	if change.Outcome != OutcomeNotKnown || change.Reason.Code != "rollout_record_missing" || report.Summary.Kept != 0 {
		t.Fatalf("promoted setup without a rollout record = %+v", change)
	}

	// The revision the run says it promoted is still a candidate.
	store = overnight(t)
	rollout := store.rollouts["rev-winner"]
	rollout.Revision.Status, rollout.Monitor = "candidate", nil
	store.rollouts["rev-winner"] = rollout
	if change = changeByID(t, load(t, store, Request{}), "run:run-1/run-1-winner"); change.Outcome != OutcomeNotKnown {
		t.Fatalf("promoted setup whose revision is a candidate = %+v", change)
	}

	// A cleaned setup with no recorded decision.
	store = newStore(t, run{id: "run-2", intent: evolve, state: optimizationcampaign.CampaignCleaned, deployment: "support-bot", updated: 2, setups: []setup{
		control(), {id: "gone", state: optimizationcampaign.CandidateCleaned, entered: map[string]float64{"provisioning": 5, "cleaned": 3}},
	}})
	if change = changeByID(t, load(t, store, Request{}), "run:run-2/run-2-gone"); change.Outcome != OutcomeNotKnown || change.Reason.Code != "no_recorded_decision" {
		t.Fatalf("cleaned setup without a decision = %+v", change)
	}

	// A read that fails is an error, never a partial report.
	store = overnight(t)
	store.err = errors.New("database unavailable")
	if _, err := Load(context.Background(), store, testTenant, Request{}, Options{Now: readAt}); err == nil {
		t.Fatal("a failed read must fail the report")
	}
}

// A migration setup reads kept or passed only when the signed verdict
// recorded for its run and revision says PASS.
func TestMigrationSetupFollowsItsRecordedVerdict(t *testing.T) {
	build := func(state string, entered map[string]float64) *fakeStore {
		return newStore(t, run{id: "run-m", intent: optimizationcampaign.IntentNewEndpoint, state: optimizationcampaign.CampaignQualified, updated: 2,
			migration: &optimizer.MigrationBaseline{Endpoint: "support-bot", Binding: "openai"},
			setups: []setup{
				control(), {id: "open", state: state, entered: entered, revision: "rev-open", measured: against(0.01, 0.02, optimizationcampaign.DecisionNoMeasurableDifference),
					quality: &domain.QualityEvidence{ID: "quality-open", TenantID: testTenant, RevisionID: "rev-open", Suite: "graded", Evaluator: "infercrane-graded", Score: 0.97, Passed: true, SampleCount: 200, Source: domain.QualityEvidenceSourceInferCrane}},
			}})
	}
	verdict := func(value string) []domain.MigrationQualityVerdict {
		return []domain.MigrationQualityVerdict{{ID: "verdict-1", CampaignID: "run-m", CandidateRunID: "run-m-open", RevisionID: "rev-open", Verdict: value, Code: "interval_straddles_margin", MarginPercent: 2}}
	}
	const id = "run:run-m/run-m-open"
	qualified := map[string]float64{"qualified": 3}
	promoted := map[string]float64{"qualified": 3, "promoted": 2}

	for _, state := range []string{optimizationcampaign.CandidateQualified, optimizationcampaign.CandidatePromoted} {
		entered := qualified
		if state == optimizationcampaign.CandidatePromoted {
			entered = promoted
		}
		for value, want := range map[string]string{"": OutcomeNotKnown, "UNKNOWN": OutcomeNotKnown, "WATCH": OutcomeNotKnown, "BLOCK": OutcomeRefused} {
			store := build(state, entered)
			if value != "" {
				store.verdicts["run-m"] = verdict(value)
			}
			change := changeByID(t, load(t, store, Request{}), id)
			if change.Outcome != want || change.Standing != "" || !strings.HasPrefix(change.Reason.Code, "migration_verdict_") {
				t.Fatalf("%s migration setup with verdict %q = %s (%s), want %s", state, value, change.Outcome, change.Reason.Code, want)
			}
			if change.Run.Purpose != "migration" || change.Endpoint != "support-bot" {
				t.Fatalf("migration setup identity = %+v", change)
			}
		}
		// A verdict for another revision of the setup is not its verdict.
		store := build(state, entered)
		store.verdicts["run-m"] = verdict("PASS")
		store.verdicts["run-m"][0].RevisionID = "rev-earlier"
		if change := changeByID(t, load(t, store, Request{}), id); change.Outcome != OutcomeNotKnown {
			t.Fatalf("a verdict for another revision passed the setup: %+v", change)
		}
	}

	store := build(optimizationcampaign.CandidateQualified, qualified)
	store.verdicts["run-m"] = verdict("PASS")
	change := changeByID(t, load(t, store, Request{}), id)
	if change.Outcome != OutcomeProvenNotRolledOut || change.Standing != StandingWaiting {
		t.Fatalf("migration setup with a PASS verdict = %+v", change)
	}
	found := false
	for _, item := range change.Evidence {
		found = found || item.Kind == "migration_verdict" && item.ID == "verdict-1"
	}
	if !found {
		t.Fatalf("the verdict is not among the evidence: %+v", change.Evidence)
	}

	// Rolled out: kept only while the setup takes traffic on the endpoint.
	store = build(optimizationcampaign.CandidatePromoted, promoted)
	store.verdicts["run-m"] = verdict("PASS")
	rollout := store.revision("rev-open", "active", 1, 2)
	rollout.Revision.DeploymentID = "deployment-open"
	store.rollouts["rev-open"] = rollout
	if change = changeByID(t, load(t, store, Request{}), id); change.Outcome != OutcomeNotKnown || change.Standing != StandingNotServing {
		t.Fatalf("rolled-out migration setup on an endpoint that is gone = %+v", change)
	}
	store.endpoints["support-bot"] = domain.ResolvedEndpoint{
		ActivePlan: domain.ServingPlan{Bindings: []domain.ServingPlanBinding{{BindingID: "binding-open", Weight: 1}}},
		Bindings:   []domain.BackendBinding{{ID: "binding-open", DeploymentID: "deployment-open"}, {ID: "binding-api", TargetID: "target-openai"}},
	}
	if change = changeByID(t, load(t, store, Request{}), id); change.Outcome != OutcomeKept || change.Standing != StandingServing {
		t.Fatalf("rolled-out migration setup that takes traffic = %+v", change)
	}
	store.endpoints["support-bot"] = domain.ResolvedEndpoint{
		ActivePlan: domain.ServingPlan{Bindings: []domain.ServingPlanBinding{{BindingID: "binding-api", Weight: 1}}},
		Bindings:   []domain.BackendBinding{{ID: "binding-open", DeploymentID: "deployment-open"}, {ID: "binding-api", TargetID: "target-openai"}},
	}
	if change = changeByID(t, load(t, store, Request{}), id); change.Outcome != OutcomeNotKnown || change.Standing != StandingNotServing {
		t.Fatalf("rolled-out migration setup that no longer takes traffic = %+v", change)
	}
}

func TestMeasuredNumbersCarryTheirCaveats(t *testing.T) {
	store := newStore(t, run{id: "run-c", intent: evolve, state: optimizationcampaign.CampaignGuardPassed, deployment: "support-bot", updated: 2, setups: []setup{
		control(),
		{id: "cpu", state: optimizationcampaign.CandidateGuardPassed, entered: map[string]float64{"guard_passed": 3}, gpu: "SIMULATED-CPU", measured: against(0.3, 0.02, optimizationcampaign.DecisionImproved)},
		{id: "once", state: optimizationcampaign.CandidateRejected, failure: optimizationcampaign.FailureNotConfirmed, entered: map[string]float64{"rejected": 3},
			measured: confirmed(against(0.09, 0.02, optimizationcampaign.DecisionImproved), 0.004, 0.02, optimizationcampaign.DecisionNoMeasurableDifference)},
		{id: "alone", state: optimizationcampaign.CandidateInconclusive, failure: optimizationcampaign.FailureComparisonUnavailable, entered: map[string]float64{"inconclusive": 3}, gpu: "none",
			measured: &optimizationcampaign.MeasuredEvidence{Method: optimizationcampaign.MeasurementMethod, Control: optimizationcampaign.ControlEvidence{Role: optimizationcampaign.ControlRoleInvalid, CandidateID: "control", Reason: "the control drifted 9% between its own runs"}}},
	}})
	report := load(t, store, Request{})

	cpu := changeByID(t, report, "run:run-c/run-c-cpu").Measured
	if cpu == nil || !cpu.StandIn || cpu.HardwareClass != "simulated_cpu" || cpu.Hardware != "SIMULATED-CPU" || cpu.Confirmation != "not_measured" || cpu.Basis != "interleaved_control" {
		t.Fatalf("stand-in measured = %+v", cpu)
	}
	text := MeasuredText(*cpu)
	for _, caveat := range []string{"CPU run: proves the pipeline, not GPU speed.", "Each setup ran on its own server, in the same window.", "not measured again on fresh servers"} {
		if !strings.Contains(text, caveat) {
			t.Fatalf("stand-in measured text lacks %q: %s", caveat, text)
		}
	}
	// One stand-in setup marks every setup of the run.
	once := changeByID(t, report, "run:run-c/run-c-once").Measured
	if !once.StandIn || once.Confirmation != "did_not_hold" || once.ConfirmationWindow == nil || once.ConfirmationWindow.Decision != "no_measurable_difference" {
		t.Fatalf("unconfirmed measured = %+v", once)
	}
	if !strings.Contains(strings.Join(once.Caveats, " "), "The gain did not repeat on fresh servers.") {
		t.Fatalf("unconfirmed caveats = %v", once.Caveats)
	}

	alone := changeByID(t, report, "run:run-c/run-c-alone").Measured
	if alone.ChangePercent != nil || alone.NoiseFloorPercent != nil || alone.Decision != "unknown" || alone.Basis != "unknown" || alone.HardwareClass != "unknown" {
		t.Fatalf("incomparable measured = %+v", alone)
	}
	if !strings.Contains(alone.NotComparable, "the control drifted 9% between its own runs") || !strings.Contains(MeasuredText(*alone), "no comparison with the current setup") {
		t.Fatalf("incomparable reason = %q", alone.NotComparable)
	}

	// Every rendered number sits on a line with its caveats.
	percent := regexp.MustCompile(`[0-9]%`)
	for _, line := range strings.Split(Text(report), "\n") {
		if percent.MatchString(line) && strings.Contains(line, "Measured:") && !strings.Contains(line, "CPU run: proves the pipeline, not GPU speed.") {
			t.Fatalf("a stand-in number is rendered without its caveat: %s", line)
		}
	}
}

func TestRolloutsOutsideARun(t *testing.T) {
	store := newStore(t)
	kept := store.revision("rev-7", "active", 7, 3)
	kept.Evaluation = accepted("rev-7")
	store.rollouts["rev-7"] = kept
	rejected := store.revision("rev-8", "rejected", 8, -1)
	rejected.Revision.Reason, rejected.Revision.CompletedAt = "readiness failed", at(hoursAgo(2))
	rejected.Evaluation = &domain.ReleaseGuardEvaluation{ID: "guard-rev-8", CandidateRevisionID: "rev-8", Decision: "REJECT", ReasonCodesJSON: `[{"code":"candidate_not_ready","message":"Candidate has no ready replica"}]`, MetricsJSON: `{"active":{},"candidate":{}}`}
	store.rollouts["rev-8"] = rejected
	unjudged := store.revision("rev-9", "active", 9, 1)
	store.rollouts["rev-9"] = unjudged
	store.events = []domain.RolloutEvent{
		{ID: "e-9", DeploymentName: "support-bot", Type: domain.RolloutEventPromoted, RevisionID: "rev-9", CreatedAt: hoursAgo(1)},
		{ID: "e-8", DeploymentName: "support-bot", Type: domain.RolloutEventRejected, RevisionID: "rev-8", Reason: "readiness failed", CreatedAt: hoursAgo(2)},
		{ID: "e-7", DeploymentName: "support-bot", Type: domain.RolloutEventPromoted, RevisionID: "rev-7", CreatedAt: hoursAgo(3)},
		{ID: "e-gone", DeploymentName: "old-bot", Type: domain.RolloutEventPromoted, RevisionID: "rev-gone", CreatedAt: hoursAgo(4)},
	}
	report := load(t, store, Request{})

	change := changeByID(t, report, "rollout:support-bot/rev-7")
	if change.Kind != KindRollout || change.Outcome != OutcomeKept || change.Standing != StandingServing || change.Label != "support-bot revision 7" || change.Model != testModel || change.Run != nil || change.Measured != nil {
		t.Fatalf("promoted rollout = %+v", change)
	}
	change = changeByID(t, report, "rollout:support-bot/rev-8")
	detail := strings.Join(change.Reason.Detail, " | ")
	if change.Outcome != OutcomeRefused || change.Reason.Code != "rollout_rejected" || !strings.Contains(detail, "Recorded reason: Readiness failed.") || !strings.Contains(detail, "Release Guard: Candidate has no ready replica.") {
		t.Fatalf("rejected rollout = %+v", change)
	}
	// Promotion needs Release Guard's acceptance; without the evaluation the
	// rollout does not read kept.
	if change = changeByID(t, report, "rollout:support-bot/rev-9"); change.Outcome != OutcomeNotKnown || change.Reason.Code != "release_guard_evaluation_missing" {
		t.Fatalf("promoted rollout without an evaluation = %+v", change)
	}
	if change = changeByID(t, report, "rollout:old-bot/rev-gone"); change.Outcome != OutcomeNotKnown || change.Reason.Code != "rollout_record_missing" {
		t.Fatalf("rollout whose revision is gone = %+v", change)
	}
	if report.Summary.Tried != 4 || report.Summary.Kept != 1 || report.Summary.Refused != 1 || report.Summary.NotKnown != 2 {
		t.Fatalf("summary = %+v", report.Summary)
	}

	// Narrowed to one endpoint.
	narrowed := load(t, store, Request{Endpoint: "old-bot"})
	if len(narrowed.Changes) != 1 || narrowed.Changes[0].ID != "rollout:old-bot/rev-gone" || narrowed.Window.Endpoint != "old-bot" {
		t.Fatalf("narrowed report = %+v", narrowed.Changes)
	}
}

// A rollout decision on the revision a run's setup was rolled out as is that
// setup's row, not a second change. One on the run's current setup is its
// own row.
func TestARunsRolloutIsOneChange(t *testing.T) {
	store := overnight(t)
	baseline := store.revision("rev-3", "superseded", 3, 30)
	baseline.Evaluation = accepted("rev-3")
	store.rollouts["rev-3"] = baseline
	campaign := store.campaigns["run-1"]
	campaign.Candidates[0].RevisionID = "rev-3"
	store.campaigns["run-1"] = campaign
	store.events = []domain.RolloutEvent{
		{ID: "e-4", DeploymentName: "support-bot", Type: domain.RolloutEventPromoted, RevisionID: "rev-winner", CreatedAt: hoursAgo(4)},
		{ID: "e-3", DeploymentName: "support-bot", Type: domain.RolloutEventPromoted, RevisionID: "rev-3", CreatedAt: hoursAgo(20)},
	}
	report := load(t, store, Request{})
	if report.Summary.Tried != 5 || report.Summary.Kept != 2 {
		t.Fatalf("summary = %+v", report.Summary)
	}
	if change := changeByID(t, report, "rollout:support-bot/rev-3"); change.Outcome != OutcomeKept || change.Standing != StandingReplaced {
		t.Fatalf("the earlier rollout the run replaced = %+v", change)
	}
	for _, change := range report.Changes {
		if change.ID == "rollout:support-bot/rev-winner" {
			t.Fatal("the run's rollout is reported twice")
		}
	}
}

func TestManagedComputeWithholdsACostReason(t *testing.T) {
	store := newStore(t)
	rejected := store.revision("rev-8", "rejected", 8, -1)
	rejected.Revision.CompletedAt = at(hoursAgo(2))
	rejected.Evaluation = &domain.ReleaseGuardEvaluation{ID: "guard-rev-8", CandidateRevisionID: "rev-8", Decision: "REJECT",
		ReasonCodesJSON: `[{"code":"cost_regression","metric":"sourced_hourly_cost","active":4.1,"candidate":6.3,"message":"hourly cost rose from $4.10 to $6.30 (53.7%)"}]`,
		MetricsJSON:     `{"active":{"sourced_hourly_cost":4.1},"candidate":{"sourced_hourly_cost":6.3}}`}
	store.rollouts["rev-8"] = rejected
	store.events = []domain.RolloutEvent{{ID: "e-8", DeploymentName: "support-bot", Type: domain.RolloutEventRejected, RevisionID: "rev-8", CreatedAt: hoursAgo(2)}}

	own, err := Load(context.Background(), store, testTenant, Request{}, Options{Now: readAt})
	if err != nil {
		t.Fatal(err)
	}
	if detail := strings.Join(own.Changes[0].Reason.Detail, " "); !strings.Contains(detail, "$6.30") {
		t.Fatalf("a self-hosted control plane shows its own recorded reason: %q", detail)
	}
	managed, err := Load(context.Background(), store, testTenant, Request{}, Options{Now: readAt, ManagedCompute: true})
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(managed)
	for _, leak := range []string{"6.3", "4.1", "53.7"} {
		if strings.Contains(string(encoded), leak) {
			t.Fatalf("a managed control plane leaked %s: %s", leak, encoded)
		}
	}
	if detail := strings.Join(managed.Changes[0].Reason.Detail, " "); !strings.Contains(detail, pricewithheld.GuardCostText) || managed.Changes[0].Outcome != OutcomeRefused {
		t.Fatalf("managed cost reason = %q", detail)
	}
}

func TestWhyARunWasTried(t *testing.T) {
	origin := `{"kind":"stay_optimized","deployment":"support-bot","decision_id":"d-1","triggers":[{"kind":"engine_release","key":"vllm/0.34.0","detail":"vllm 0.34.0 is available"},{"kind":"schedule","detail":"weekly"}],"reason":"x"}`
	store := newStore(t,
		run{id: "run-u", intent: evolve, state: optimizationcampaign.CampaignRejected, deployment: "support-bot", updated: 2, origin: origin, upgrade: &optimizer.Upgrade{Kind: "engine", From: "vllm 0.22.1", To: "vllm 0.34.0"}, setups: []setup{
			control(), {id: "upgraded", state: optimizationcampaign.CandidateRejected, failure: optimizationcampaign.FailureRegressed, entered: map[string]float64{"rejected": 3}, measured: against(-0.1, 0.02, optimizationcampaign.DecisionRegressed)},
		}},
		// Cancelled before anything was started: nothing was tried.
		run{id: "run-x", intent: evolve, state: optimizationcampaign.CampaignCancelled, deployment: "support-bot", updated: 2, cancelled: true, setups: []setup{
			{id: "control", state: optimizationcampaign.CandidateCancelled, entered: map[string]float64{"proposed": 5, "cancelled": 2}},
			{id: "never", state: optimizationcampaign.CandidateCancelled, entered: map[string]float64{"proposed": 5, "cancelled": 2}},
		}},
		// Not approved yet: nothing is in progress.
		run{id: "run-p", intent: evolve, state: optimizationcampaign.CampaignAwaitingApproval, deployment: "support-bot", updated: 2, setups: []setup{
			control(), {id: "proposed", state: optimizationcampaign.CandidateProposed, entered: map[string]float64{"proposed": 2}},
		}},
	)
	report := load(t, store, Request{})
	if len(report.Changes) != 1 || len(report.InProgress) != 0 {
		t.Fatalf("changes = %+v, in progress = %+v", report.Changes, report.InProgress)
	}
	tried := report.Changes[0].Run
	if tried.Purpose != "upgrade" || tried.Upgrade != "engine: vllm 0.22.1 → vllm 0.34.0" || tried.Source != "stay_optimized" || len(tried.Triggers) != 2 || tried.Triggers[0].Text != "a new engine release" {
		t.Fatalf("why it was tried = %+v", tried)
	}
	if text := Text(report); !strings.Contains(text, "Why it was tried: upgrade Proof (engine: vllm 0.22.1 → vllm 0.34.0) · Stay optimized proposed the run: a new engine release, a scheduled check") {
		t.Fatalf("text = %s", text)
	}
}

func TestAnotherWorkspaceReadsNothing(t *testing.T) {
	store := overnight(t)
	store.events = []domain.RolloutEvent{{ID: "e-4", DeploymentName: "support-bot", Type: domain.RolloutEventPromoted, RevisionID: "rev-winner", CreatedAt: hoursAgo(4)}}
	report, err := Load(context.Background(), store, "tenant-b", Request{}, Options{Now: readAt})
	if err != nil {
		t.Fatal(err)
	}
	if report.Summary.Tried != 0 || len(report.InProgress) != 0 {
		t.Fatalf("another workspace read %+v", report)
	}
	for _, tenant := range store.tenants {
		if tenant != "tenant-b" {
			t.Fatalf("a read used tenant %q", tenant)
		}
	}
}

func TestRequestWindow(t *testing.T) {
	for name, request := range map[string]Request{
		"since after until":    {Since: hoursAgo(1), Until: hoursAgo(2)},
		"longer than a month":  {Since: readAt.Add(-32 * 24 * time.Hour)},
		"endpoint with a path": {Endpoint: "a/b"},
		"since in the future":  {Since: readAt.Add(time.Hour)},
	} {
		if _, err := request.Window(readAt); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("%s: err = %v, want ErrInvalidRequest", name, err)
		}
	}
	// An until after the read is the read: nothing is recorded later.
	window, err := Request{Since: hoursAgo(2), Until: readAt.Add(time.Hour)}.Window(readAt)
	if err != nil || !window.Until.Equal(readAt) || window.Default {
		t.Fatalf("window = %+v, %v", window, err)
	}
	for value, want := range map[string]time.Time{"24h": hoursAgo(24), "7d": hoursAgo(168), "90m": hoursAgo(1.5), "2026-11-28T09:00:00Z": hoursAgo(24)} {
		if got, err := ParseSince(value, readAt); err != nil || !got.Equal(want) {
			t.Fatalf("ParseSince(%q) = %v, %v; want %v", value, got, err, want)
		}
	}
	for _, value := range []string{"", "yesterday", "-3h", "0d", "1.5d"} {
		if _, err := ParseSince(value, readAt); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("ParseSince(%q) err = %v", value, err)
		}
	}
}

func TestTruncatedWindowSaysSo(t *testing.T) {
	store := newStore(t)
	for index := 0; index <= MaxEvents; index++ {
		store.events = append(store.events, domain.RolloutEvent{ID: "e", DeploymentName: "support-bot", Type: domain.RolloutEventPromoted, RevisionID: "rev-same", CreatedAt: hoursAgo(2)})
	}
	report := load(t, store, Request{})
	if !report.Truncated || !strings.Contains(Text(report), "Ask for a shorter window") {
		t.Fatalf("truncated = %v", report.Truncated)
	}
}

func TestTextListsEveryOutcomeWithItsEvidence(t *testing.T) {
	text := Text(load(t, overnight(t), Request{}))
	for _, want := range []string{
		"Changes tried, 28 Nov 2026 09:00 UTC to 29 Nov 2026 09:00 UTC",
		"Read at 29 Nov 2026 09:00 UTC. Every outcome is what the records said then.",
		"4 tried: 1 kept, 2 refused, 1 not known. 1 still being measured.",
		"Kept (1)", "Refused (2)", "Not known (1)", "Still being measured (1)",
		"Serving. It was rolled out and serves. (29 Nov 2026 05:00 UTC)",
		"It measured worse than the current setup.",
		"Its server was lost too often to finish measuring.",
		"Evidence: infercrane optimize report run-1",
		"infercrane optimize watch run-1",
		"On fresh servers: +11.0% against a 2.0% noise floor.",
		"Not in this report",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("text lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "Passed its Proof, not rolled out (") {
		t.Fatalf("an empty outcome is listed:\n%s", text)
	}
}

// The words a reader sees never use the wording the product rules out, and
// address the reader, never "we".
func TestWordingRules(t *testing.T) {
	var words []string
	for _, table := range []map[string]string{outcomeWords, standingWords, triggerWords, failureWords, undecidedWithoutCode} {
		for _, text := range table {
			words = append(words, text)
		}
	}
	words = append(words, NotCovered...)
	words = append(words, refusedWithoutCode, Text(load(t, overnight(t), Request{})))
	banned := regexp.MustCompile(`(?i)recipe search|best setup|cheapest|beats|\bwe\b|\bour\b|one machine|take turns|saving`)
	for _, text := range words {
		if found := banned.FindString(text); found != "" && !strings.Contains(text, "Cost and savings: open a change's run report") {
			t.Fatalf("%q uses %q", text, found)
		}
	}
	// The headline is counts in words: no percentage and no amount.
	for _, summary := range []Summary{{Tried: 3, Kept: 1, Refused: 1, NotKnown: 1}, {Tried: 1, ProvenNotRolledOut: 1, InProgress: 2}, {}} {
		if text := headline(summary); strings.ContainsAny(text, "%$") {
			t.Fatalf("headline %q", text)
		}
	}
	if got := headline(Summary{Tried: 3, Kept: 1, Refused: 1, NotKnown: 1}); got != "3 tried: 1 kept, 1 refused, 1 not known." {
		t.Fatalf("headline = %q", got)
	}
}
