package changereport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/lab"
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
	want := Summary{Tried: 4, Kept: 1, Refused: 2, NotKnown: 1, InProgress: 1, Headline: "4 tried: 1 kept, 2 refused, 1 not known. 1 in progress."}
	if report.Summary != want {
		t.Fatalf("summary = %+v, want %+v", report.Summary, want)
	}

	kept := changeByID(t, report, "run:run-1/run-1-winner")
	if kept.Outcome != OutcomeKept || kept.OutcomeText != "Kept" || kept.Standing != StandingServing || kept.StandingBasis != BasisRolloutRecords || kept.Kind != KindSetup {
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
	if worse.Outcome != OutcomeRefused || worse.Reason.Code != optimizationcampaign.FailureRegressed || worse.Reason.Text != "It measured worse than the current setup." || worse.Standing != "" || worse.StandingBasis != "" {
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
	if waiting.Outcome != OutcomeProvenNotRolledOut || waiting.OutcomeText != "Passed its Proof, not rolled out" || waiting.Standing != StandingWaiting || waiting.StandingBasis != BasisRunRecord || waiting.RolledOutAt != nil {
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

	// Verdicts that could not be read say nothing: a setup they judge reads
	// neither kept, nor passed, nor refused, whatever its state.
	for _, state := range []string{optimizationcampaign.CandidateQualified, optimizationcampaign.CandidatePromoted, optimizationcampaign.CandidateRejected} {
		unread := build(state, promoted)
		unread.verdicts["run-m"] = verdict("PASS")
		unread.verdictErr = errors.New("database unavailable")
		campaign := unread.campaigns["run-m"]
		campaign.Candidates[1].FailureCode = map[string]string{optimizationcampaign.CandidateRejected: "quality_gate_rejected"}[state]
		unread.campaigns["run-m"] = campaign
		report := load(t, unread, Request{})
		change := changeByID(t, report, id)
		if change.Outcome != OutcomeNotKnown || change.Reason.Code != "migration_verdicts_unread" || change.Standing != "" || report.Summary.Kept != 0 || report.Summary.ProvenNotRolledOut != 0 {
			t.Fatalf("%s migration setup with unread verdicts = %+v, summary %+v", state, change, report.Summary)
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
	store.endpoint("old-bot")
	narrowed := load(t, store, Request{Endpoint: "old-bot"})
	if len(narrowed.Changes) != 1 || narrowed.Changes[0].ID != "rollout:old-bot/rev-gone" || narrowed.Window.Endpoint != "old-bot" {
		t.Fatalf("narrowed report = %+v", narrowed.Changes)
	}
}

// A rollout decision on a revision that a run measured is part of the run:
// the rollout of its chosen setup is that setup's row, and the removal of its
// other revisions at cleanup, the current setup's among them, is no change.
func TestARunsRolloutIsOneChange(t *testing.T) {
	store := overnight(t)
	baseline := store.revision("rev-control", "rejected", 3, -1)
	baseline.Revision.Reason, baseline.Revision.CompletedAt = "optimization campaign cleanup", at(hoursAgo(3))
	store.rollouts["rev-control"] = baseline
	campaign := store.campaigns["run-1"]
	campaign.Candidates[0].RevisionID = "rev-control"
	store.campaigns["run-1"] = campaign
	store.events = []domain.RolloutEvent{
		{ID: "e-3", DeploymentName: "support-bot", Type: domain.RolloutEventRejected, RevisionID: "rev-control", Reason: "optimization campaign cleanup", CreatedAt: hoursAgo(3)},
		{ID: "e-4", DeploymentName: "support-bot", Type: domain.RolloutEventPromoted, RevisionID: "rev-winner", CreatedAt: hoursAgo(4)},
	}
	report := load(t, store, Request{})
	if report.Summary.Tried != 4 || report.Summary.Kept != 1 || report.Summary.Refused != 2 {
		t.Fatalf("summary = %+v", report.Summary)
	}
	for _, change := range report.Changes {
		if change.Kind == KindRollout {
			t.Fatalf("a revision the run measured is reported as a rollout of its own: %+v", change)
		}
	}
}

// A run records its setup as rolled out only after Release Guard's watch
// ended, whichever way it ended. Until then, and when the rollout's
// operation failed after the cutover, the revision's own records decide.
func TestARolloutIsReadFromItsRevisionWhileTheRunLags(t *testing.T) {
	build := func() *fakeStore {
		store := newStore(t, run{id: "run-w", intent: evolve, state: optimizationcampaign.CampaignGuardPassed, deployment: "support-bot", updated: 2, setups: []setup{
			control(), {id: "winner", state: optimizationcampaign.CandidateGuardPassed, entered: map[string]float64{"guard_passed": 5}, revision: "rev-w",
				measured: confirmed(against(0.12, 0.02, optimizationcampaign.DecisionImproved), 0.11, 0.02, optimizationcampaign.DecisionImproved)},
		}})
		store.activation("run-w", "run-w-winner", "waiting", "")
		return store
	}
	const id = "run:run-w/run-w-winner"

	// Started, and the revision is still a candidate.
	store := build()
	store.revision("rev-w", "candidate", 4, -1)
	change := changeByID(t, load(t, store, Request{}), id)
	if change.Outcome != OutcomeProvenNotRolledOut || change.Standing != StandingRolloutStarted || change.StandingBasis != BasisRolloutOperation || change.Reason.Code != "rollout_started" {
		t.Fatalf("a rollout that was started = %+v", change)
	}

	// Cut over and watched: it serves, though the run still says it waits.
	store = build()
	rollout := store.revision("rev-w", "active", 4, 1)
	rollout.Evaluation, rollout.Monitor = accepted("rev-w"), &domain.ReleaseGuardMonitor{Status: "observing", UpdatedAt: hoursAgo(0.5)}
	store.rollouts["rev-w"] = rollout
	report := load(t, store, Request{})
	change = changeByID(t, report, id)
	if change.Outcome != OutcomeKept || change.Standing != StandingWatching || change.RolledOutAt == nil || !change.RolledOutAt.Equal(hoursAgo(1)) || report.Summary.ProvenNotRolledOut != 0 {
		t.Fatalf("a watched rollout the run has not recorded = %+v", change)
	}

	// Rolled back by the watch. The run records the setup as rolled out
	// afterwards, or, when the operation failed, lets its approval end.
	for _, state := range []string{optimizationcampaign.CandidateGuardPassed, optimizationcampaign.CandidatePromoted, optimizationcampaign.CandidateFailed} {
		store = build()
		campaign := store.campaigns["run-w"]
		campaign.Candidates[1].State = state
		if state == optimizationcampaign.CandidateFailed {
			campaign.Candidates[1].FailureCode = "approval_expired_before_activation"
			store.activated = nil
			store.activation("run-w", "run-w-winner", "failed", "automatic_rollback_failed")
		}
		store.campaigns["run-w"] = campaign
		rollout = store.revision("rev-w", "superseded", 4, 1)
		rollout.Evaluation, rollout.Monitor = accepted("rev-w"), &domain.ReleaseGuardMonitor{Status: "rolled_back", UpdatedAt: hoursAgo(0.5), Reason: `[{"code":"error_rate_increase","message":"error rate rose"}]`}
		rollout.Undone = &domain.RolloutEvent{Type: domain.RolloutEventAutoRolledBack, RevisionID: "rev-w", Reason: "automatic rollback after Release Guard rejection", CreatedAt: hoursAgo(0.5)}
		store.rollouts["rev-w"] = rollout
		change = changeByID(t, load(t, store, Request{}), id)
		if change.Outcome != OutcomeRefused || change.Standing != StandingRolledBack || !change.UndoneAt.Equal(hoursAgo(0.5)) || !change.RolledOutAt.Equal(hoursAgo(1)) || !change.DecidedAt.Equal(hoursAgo(0.5)) {
			t.Fatalf("setup in state %s whose revision was rolled back = %+v", state, change)
		}
	}

	// The operation failed before any cutover: the Proof stands and the
	// setup still waits.
	store = build()
	store.activated = nil
	store.activation("run-w", "run-w-winner", "failed", "release_guard_not_accepted")
	store.revision("rev-w", "candidate", 4, -1)
	if change = changeByID(t, load(t, store, Request{}), id); change.Outcome != OutcomeProvenNotRolledOut || change.Standing != StandingWaiting {
		t.Fatalf("a rollout that failed before the cutover = %+v", change)
	}

	// On an agent's endpoint the rollout is not read from a revision: a
	// started one says so, and a failed one leaves the outcome not known.
	agent := func(status, code string) Change {
		store := newStore(t, run{id: "run-a", intent: evolve, state: optimizationcampaign.CampaignGuardPassed, deployment: "support-bot", agent: "agent-1", updated: 2, setups: []setup{
			control(), {id: "winner", state: optimizationcampaign.CandidateGuardPassed, entered: map[string]float64{"guard_passed": 5}, measured: against(0.12, 0.02, optimizationcampaign.DecisionImproved)},
		}})
		if status != "" {
			store.activation("run-a", "run-a-winner", status, code)
		}
		return changeByID(t, load(t, store, Request{}), "run:run-a/run-a-winner")
	}
	if change = agent("", ""); change.Outcome != OutcomeProvenNotRolledOut || change.Standing != StandingWaiting {
		t.Fatalf("agent setup nobody rolled out = %+v", change)
	}
	// Its server is still starting: nothing serves yet.
	if change = agent("waiting", "optimization_agent_rollout_registering"); change.Outcome != OutcomeProvenNotRolledOut || change.Standing != StandingRolloutStarted {
		t.Fatalf("agent setup whose server is starting = %+v", change)
	}
	// The traffic is switched and Release Guard watches it: it serves, and
	// the row says the fact is the rollout's operation.
	change = agent("waiting", optimizationcampaign.ActivationWatching)
	if change.Outcome != OutcomeRollingOut || change.Standing != StandingWatching || change.StandingBasis != BasisRolloutOperation || change.Reason.Code != "rollout_watched" || len(change.Reason.Detail) != 1 || !strings.Contains(change.Reason.Detail[0], "rollout's operation") {
		t.Fatalf("agent setup being watched = %+v", change)
	}
	// A rollout the run recorded on an agent's endpoint reads kept, and the
	// row itself says the fact is the run's record, not a read of what the
	// endpoint serves now.
	recorded := newStore(t, run{id: "run-a", intent: evolve, state: optimizationcampaign.CampaignPromoted, deployment: "support-bot", agent: "agent-1", updated: 2, setups: []setup{
		control(), {id: "winner", state: optimizationcampaign.CandidatePromoted, entered: map[string]float64{"guard_passed": 5, "promoted": 3}, measured: against(0.12, 0.02, optimizationcampaign.DecisionImproved)},
	}})
	change = changeByID(t, load(t, recorded, Request{}), "run:run-a/run-a-winner")
	if change.Outcome != OutcomeKept || change.Standing != StandingRolledOut || change.StandingBasis != BasisRunRecord || len(change.Reason.Detail) != 1 || !strings.Contains(change.Reason.Detail[0], "run's own record") || !strings.Contains(change.Reason.Detail[0], "not a read of what the endpoint serves now") {
		t.Fatalf("agent setup the run recorded as rolled out = %+v", change)
	}
	if text := Text(load(t, recorded, Request{})); !strings.Contains(text, "This comes from the run's own record of the rollout. It is not a read of what the endpoint serves now.") {
		t.Fatalf("the text does not say where the fact comes from:\n%s", text)
	}
	if change = agent("failed", "optimization_agent_rollout_switch_failed"); change.Outcome != OutcomeNotKnown || change.Reason.Code != "rollout_failed" || len(change.Reason.Detail) != 1 || change.Reason.Detail[0] != "Recorded reason: optimization agent rollout switch failed." {
		t.Fatalf("agent setup whose rollout failed = %+v", change)
	}
}

func TestRestoredAndDeletedRevisions(t *testing.T) {
	// Release Guard rolled it back, and someone put it back into service
	// later: it serves.
	store := overnight(t)
	rollout := store.rollouts["rev-winner"]
	rollout.Revision.ActivatedAt = at(hoursAgo(1))
	rollout.Monitor = &domain.ReleaseGuardMonitor{Status: "rolled_back", UpdatedAt: hoursAgo(3)}
	store.rollouts["rev-winner"] = rollout
	change := changeByID(t, load(t, store, Request{}), "run:run-1/run-1-winner")
	if change.Outcome != OutcomeKept || change.Standing != StandingServing || len(change.Reason.Detail) == 0 || !strings.Contains(change.Reason.Detail[0], "put back into service") {
		t.Fatalf("restored revision = %+v", change)
	}
	// Restored, then replaced by a later rollout.
	rollout.Revision.Status = "superseded"
	store.rollouts["rev-winner"] = rollout
	if change = changeByID(t, load(t, store, Request{}), "run:run-1/run-1-winner"); change.Outcome != OutcomeKept || change.Standing != StandingReplaced {
		t.Fatalf("restored, then replaced = %+v", change)
	}
	// The watch rolled it back and the rollback's event cannot be read.
	rollout.Revision.ActivatedAt = at(hoursAgo(4))
	store.rollouts["rev-winner"] = rollout
	if change = changeByID(t, load(t, store, Request{}), "run:run-1/run-1-winner"); change.Outcome != OutcomeRefused || change.Standing != StandingRolledBack || !change.UndoneAt.Equal(hoursAgo(3)) {
		t.Fatalf("rolled back by the watch, without its event = %+v", change)
	}

	// Its deployment was deleted: the revision row still says active.
	store = overnight(t)
	rollout = store.rollouts["rev-winner"]
	rollout.DeploymentDeleted = true
	store.rollouts["rev-winner"] = rollout
	if change = changeByID(t, load(t, store, Request{}), "run:run-1/run-1-winner"); change.Outcome != OutcomeKept || change.Standing != StandingDeploymentDeleted {
		t.Fatalf("revision of a deleted deployment = %+v", change)
	}

	// No Release Guard evaluation of a run's rollout can be read.
	store = overnight(t)
	rollout = store.rollouts["rev-winner"]
	rollout.Evaluation = nil
	store.rollouts["rev-winner"] = rollout
	if change = changeByID(t, load(t, store, Request{}), "run:run-1/run-1-winner"); change.Outcome != OutcomeNotKnown || change.Reason.Code != "release_guard_evaluation_missing" {
		t.Fatalf("run rollout without an evaluation = %+v", change)
	}
}

// A run that starts a new endpoint has no current setup: each of its setups
// is a change, the one the others were compared with too.
func TestEverySetupOfANewEndpointRunIsAChange(t *testing.T) {
	starting := control()
	starting.state, starting.failure, starting.entered, starting.revision = optimizationcampaign.CandidatePromoted, "", map[string]float64{"qualified": 4, "promoted": 3}, "rev-start"
	store := newStore(t, run{id: "run-n", intent: optimizationcampaign.IntentNewEndpoint, state: optimizationcampaign.CampaignPromoted, updated: 2, setups: []setup{
		starting, {id: "same", state: optimizationcampaign.CandidateRejected, failure: optimizationcampaign.FailureNoMeasurableDifference, entered: map[string]float64{"rejected": 4}, measured: against(0.01, 0.02, optimizationcampaign.DecisionNoMeasurableDifference)},
	}})
	rollout := store.revision("rev-start", "active", 1, 3)
	rollout.Revision.DeploymentID = "deployment-start"
	store.rollouts["rev-start"] = rollout
	plan := func(policy string, weight, priority int) {
		store.endpoints["support-bot"] = domain.ResolvedEndpoint{
			ActivePlan: domain.ServingPlan{RoutingPolicy: policy, Bindings: []domain.ServingPlanBinding{{BindingID: "binding-start", Weight: weight, Priority: priority}, {BindingID: "binding-other", Weight: 1, Priority: 0}}},
			Bindings:   []domain.BackendBinding{{ID: "binding-start", DeploymentID: "deployment-start"}, {ID: "binding-other", DeploymentID: "deployment-other"}},
		}
	}
	plan("weighted", 1, 0)
	report := load(t, store, Request{})
	change := changeByID(t, report, "run:run-n/control")
	if change.Outcome != OutcomeKept || change.Standing != StandingServing || change.StandingBasis != BasisEndpointPlan || change.Endpoint != "support-bot" || change.Measured == nil || change.Measured.NotComparable != "It is the setup the run's other setups were compared with." {
		t.Fatalf("the starting setup that was rolled out = %+v measured %+v", change, change.Measured)
	}
	if report.Summary.Tried != 2 || report.Summary.Kept != 1 || report.Summary.Refused != 1 {
		t.Fatalf("summary = %+v", report.Summary)
	}
	// Bound in the plan is not serving: no weight, or only the fallback.
	for name, set := range map[string]func(){"no weight": func() { plan("weighted", 0, 0) }, "fallback only": func() { plan("primary-fallback", 0, 1) }} {
		set()
		if change = changeByID(t, load(t, store, Request{}), "run:run-n/control"); change.Outcome != OutcomeNotKnown || change.Standing != StandingNotServing {
			t.Fatalf("%s: %+v", name, change)
		}
	}
	plan("primary-fallback", 0, 0)
	rollout.DeploymentDeleted = true
	store.rollouts["rev-start"] = rollout
	if change = changeByID(t, load(t, store, Request{}), "run:run-n/control"); change.Outcome != OutcomeNotKnown || change.Standing != StandingNotServing {
		t.Fatalf("deleted deployment still bound = %+v", change)
	}
}

func TestManagedComputeWithholdsACostReason(t *testing.T) {
	store := newStore(t)
	rejected := store.revision("rev-8", "rejected", 8, -1)
	rejected.Revision.CompletedAt = at(hoursAgo(2))
	rejected.Evaluation = &domain.ReleaseGuardEvaluation{ID: "guard-rev-8", CandidateRevisionID: "rev-8", Decision: "REJECT",
		ReasonCodesJSON: `[{"code":"cost_regression","metric":"sourced_hourly_cost","active":6007.2903,"candidate":7919.4137,"message":"hourly cost rose from $6007.29 to $7919.41 (31.83%)"}]`,
		MetricsJSON:     `{"active":{"sourced_hourly_cost":6007.2903},"candidate":{"sourced_hourly_cost":7919.4137}}`}
	store.rollouts["rev-8"] = rejected
	store.events = []domain.RolloutEvent{{ID: "e-8", DeploymentName: "support-bot", Type: domain.RolloutEventRejected, RevisionID: "rev-8", CreatedAt: hoursAgo(2)}}

	own, err := Load(context.Background(), store, testTenant, Request{}, Options{Now: readAt})
	if err != nil {
		t.Fatal(err)
	}
	if detail := strings.Join(own.Changes[0].Reason.Detail, " "); !strings.Contains(detail, "$7919.41") {
		t.Fatalf("a self-hosted control plane shows its own recorded reason: %q", detail)
	}
	managed, err := Load(context.Background(), store, testTenant, Request{}, Options{Now: readAt, ManagedCompute: true})
	if err != nil {
		t.Fatal(err)
	}
	// The prices are figures that cannot occur by chance, and every leaf of
	// the response is checked for each form they could take. Time fields are
	// the only leaves skipped: a timestamp's digits are not a price.
	encoded, _ := json.Marshal(managed)
	assertNoPrice(t, encoded, "7919.4137", "7919.41", "7,919", "7919", "6007.2903", "6007.29", "6,007", "6007", "31.83", "$")
	// The check itself finds the price where it is shown.
	shown, _ := json.Marshal(own)
	if leak := findPrice(shown, "7919.41"); leak == "" {
		t.Fatal("the price check does not find a price a self-hosted report shows")
	}
	if detail := strings.Join(managed.Changes[0].Reason.Detail, " "); !strings.Contains(detail, pricewithheld.GuardCostText) || managed.Changes[0].Outcome != OutcomeRefused {
		t.Fatalf("managed cost reason = %q", detail)
	}
}

// timeFields are the report's RFC 3339 time fields.
var timeFields = map[string]bool{"since": true, "until": true, "covered_since": true, "standing_as_of": true, "decided_at": true, "proof_decided_at": true, "rolled_out_at": true, "undone_at": true}

// findPrice walks a decoded report and returns where a string or number
// leaf, other than a time field, holds one of the forms; "" when none does.
func findPrice(body []byte, forms ...string) string {
	decoder := json.NewDecoder(strings.NewReader(string(body)))
	decoder.UseNumber()
	var document any
	if decoder.Decode(&document) != nil {
		return "the report is not JSON"
	}
	found := ""
	var walk func(path string, value any)
	walk = func(path string, value any) {
		switch typed := value.(type) {
		case map[string]any:
			for key, child := range typed {
				if _, isText := child.(string); timeFields[key] && (isText || child == nil) {
					continue
				}
				walk(path+"."+key, child)
			}
		case []any:
			for index, child := range typed {
				walk(fmt.Sprintf("%s[%d]", path, index), child)
			}
		case string, json.Number:
			text := fmt.Sprint(typed)
			for _, form := range forms {
				if found == "" && strings.Contains(text, form) {
					found = fmt.Sprintf("%q at %s: %q", form, path, text)
				}
			}
		}
	}
	walk("$", document)
	return found
}

func assertNoPrice(t *testing.T, body []byte, forms ...string) {
	t.Helper()
	if leak := findPrice(body, forms...); leak != "" {
		t.Fatalf("a managed control plane leaked the price: %s", leak)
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
		// Approved, and not started: in progress, and it says so.
		run{id: "run-ok", intent: evolve, state: optimizationcampaign.CampaignApproved, deployment: "support-bot", updated: 2, setups: []setup{
			{id: "control", state: optimizationcampaign.CandidateProposed, entered: map[string]float64{"proposed": 3}},
			{id: "next", state: optimizationcampaign.CandidateProposed, entered: map[string]float64{"proposed": 3}},
		}},
	)
	report := load(t, store, Request{})
	if len(report.Changes) != 1 || len(report.InProgress) != 1 {
		t.Fatalf("changes = %+v, in progress = %+v", report.Changes, report.InProgress)
	}
	if waiting := report.InProgress[0]; waiting.ID != "run:run-ok/run-ok-next" || waiting.State != "proposed" || waiting.StateText != "approved; the run has not started" || !strings.Contains(Text(report), "approved; the run has not started") || report.Summary.InProgress != 1 || report.Summary.Tried != 1 {
		t.Fatalf("approved run that has not started = %+v summary %+v", waiting, report.Summary)
	}
	tried := report.Changes[0].Run
	if tried.Purpose != "upgrade" || tried.Upgrade != "engine: vllm 0.22.1 → vllm 0.34.0" || tried.Source != "stay_optimized" || len(tried.Triggers) != 2 || tried.Triggers[0].Text != "a new engine release" {
		t.Fatalf("why it was tried = %+v", tried)
	}
	if text := Text(report); !strings.Contains(text, "Why it was tried: upgrade Proof (engine: vllm 0.22.1 → vllm 0.34.0) · Stay optimized proposed the run: a new engine release, a scheduled check") {
		t.Fatalf("text = %s", text)
	}
}

// A recorded state time that cannot be read is skipped, never an error, and
// the report says how many were.
func TestUnreadableStateTimesAreSkippedAndCounted(t *testing.T) {
	store := overnight(t)
	if report := load(t, store, Request{}); strings.Contains(strings.Join(report.NotCovered, " "), "could not be read and") {
		t.Fatalf("a report with every time readable says otherwise: %v", report.NotCovered)
	}
	store.unreadable = 2
	report := load(t, store, Request{})
	if last := report.NotCovered[len(report.NotCovered)-1]; last != "2 recorded state times of the window's runs could not be read and were skipped; a setup placed only by such a time may be missing here." {
		t.Fatalf("not covered = %q", last)
	}
	if report.Summary.Tried != 4 {
		t.Fatalf("the report was not assembled: %+v", report.Summary)
	}
	store.unreadable = 1
	if last := load(t, store, Request{}).NotCovered; !strings.HasPrefix(last[len(last)-1], "1 recorded state time of the window's runs could not be read and was skipped;") {
		t.Fatalf("not covered = %q", last[len(last)-1])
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

// A window that holds more than one report reads is cut at one moment for
// every kind of change, and the report says so first.
func TestTruncatedWindowSaysSoAndCutsEveryKindAtOneMoment(t *testing.T) {
	var runs []run
	for index := 0; index < MaxRuns+50; index++ {
		updated := 1 + float64(index)*0.01
		runs = append(runs, run{id: fmt.Sprintf("run-%03d", index), intent: evolve, state: optimizationcampaign.CampaignRejected, deployment: "support-bot", updated: updated, setups: []setup{
			control(), {id: "worse", state: optimizationcampaign.CandidateRejected, failure: optimizationcampaign.FailureRegressed, entered: map[string]float64{"rejected": updated + 0.001}, measured: against(-0.08, 0.02, optimizationcampaign.DecisionRegressed)},
		}})
	}
	// An older run whose setup was rolled out and still serves. Its rollout
	// decision is in the window, so it would come back through that
	// decision if the cut applied to runs only.
	runs = append(runs, run{id: "run-old", intent: evolve, state: optimizationcampaign.CampaignPromoted, deployment: "support-bot", updated: 20, setups: []setup{
		control(), {id: "winner", state: optimizationcampaign.CandidatePromoted, entered: map[string]float64{"guard_passed": 21, "promoted": 20}, revision: "rev-old", measured: against(0.12, 0.02, optimizationcampaign.DecisionImproved)},
	}})
	store := newStore(t, runs...)
	rollout := store.revision("rev-old", "active", 9, 20)
	rollout.Evaluation = accepted("rev-old")
	store.rollouts["rev-old"] = rollout
	store.events = []domain.RolloutEvent{{ID: "e-old", DeploymentName: "support-bot", Type: domain.RolloutEventPromoted, RevisionID: "rev-old", CreatedAt: hoursAgo(20)}}

	report := load(t, store, Request{})
	if !report.Truncated || report.Window.CoveredSince == nil {
		t.Fatalf("truncated = %v, covered since = %v", report.Truncated, report.Window.CoveredSince)
	}
	// The cover begins at the decision of the oldest run that fit.
	if covered := hoursAgo(1 + float64(MaxRuns-1)*0.01 + 0.001); !report.Window.CoveredSince.Equal(covered) {
		t.Fatalf("covered since = %v, want %v", report.Window.CoveredSince, covered)
	}
	if report.Summary.Tried != MaxRuns || report.Summary.Refused != MaxRuns || report.Summary.Kept != 0 {
		t.Fatalf("summary = %+v, want the newest %d and nothing older, whatever its kind", report.Summary, MaxRuns)
	}
	for _, change := range report.Changes {
		if change.DecidedAt.Before(*report.Window.CoveredSince) {
			t.Fatalf("%s was decided at %v, before the cut", change.ID, change.DecidedAt)
		}
	}
	// The headline, and so the CLI's first lines, say the counts are of a part.
	if !strings.HasPrefix(report.Summary.Headline, "Only the newest part of this window, since ") || !strings.Contains(report.Summary.Headline, "200 tried: 200 refused.") || !strings.HasSuffix(report.Summary.Headline, "Narrow the window to see the rest.") {
		t.Fatalf("headline = %q", report.Summary.Headline)
	}
	if text := Text(report); !strings.Contains(strings.SplitN(text, "\n\n", 3)[1], "Only the newest part of this window") {
		t.Fatalf("the text does not say so first:\n%.400s", text)
	}
	// The runs are read in one batch, not one read each.
	if store.batchReads != 1 {
		t.Fatalf("runs were read in %d reads, want one batch", store.batchReads)
	}

	// A narrower window that holds less than the bound is complete.
	narrow := load(t, store, Request{Since: hoursAgo(1.5)})
	if narrow.Truncated || narrow.Window.CoveredSince != nil || narrow.Summary.Tried != 50 || strings.Contains(narrow.Summary.Headline, "newest part") {
		t.Fatalf("narrow window: truncated=%v summary=%+v", narrow.Truncated, narrow.Summary)
	}

	// More rollout decisions than one report reads cut the window too.
	many := newStore(t)
	for index := 0; index <= MaxEvents; index++ {
		many.events = append(many.events, domain.RolloutEvent{ID: fmt.Sprintf("e-%d", index), DeploymentName: "support-bot", Type: domain.RolloutEventPromoted, RevisionID: fmt.Sprintf("rev-%d", index), CreatedAt: hoursAgo(1 + float64(index)*0.01)})
	}
	report = load(t, many, Request{})
	if !report.Truncated || report.Summary.Tried != MaxEvents || !report.Window.CoveredSince.Equal(hoursAgo(1+float64(MaxEvents-1)*0.01)) {
		t.Fatalf("event cut: truncated=%v tried=%d since=%v", report.Truncated, report.Summary.Tried, report.Window.CoveredSince)
	}
}

// The cut goes by when setups were decided, not by when their run last
// changed: cleaning a run up changes the run and decides nothing.
func TestTheCutGoesByDecisionTimeNotByCleanup(t *testing.T) {
	var runs []run
	for index := 0; index < MaxRuns+50; index++ {
		// Decided 3.9 hours ago, cleaned up about 2 hours ago.
		runs = append(runs, run{id: fmt.Sprintf("run-%03d", index), intent: evolve, state: optimizationcampaign.CampaignCleaned, deployment: "support-bot", updated: 2 + float64(index)*0.001, setups: []setup{
			{id: "control", state: optimizationcampaign.CandidateCleaned, failure: "measured_candidate_superseded", entered: map[string]float64{"rejected": 3.9, "cleaned": 2}, measured: control().measured},
			{id: "worse", state: optimizationcampaign.CandidateCleaned, failure: optimizationcampaign.FailureRegressed, entered: map[string]float64{"rejected": 3.9, "cleaned": 2}, measured: against(-0.08, 0.02, optimizationcampaign.DecisionRegressed)},
		}})
	}
	store := newStore(t, runs...)
	for name, request := range map[string]Request{"until now": {}, "until before the cleanup": {Since: hoursAgo(24), Until: hoursAgo(3.5)}} {
		report := load(t, store, request)
		if !report.Truncated || report.Summary.Tried != MaxRuns || report.Summary.Refused != MaxRuns {
			t.Fatalf("%s: truncated=%v summary=%+v, want the %d setups of the runs that fit", name, report.Truncated, report.Summary, MaxRuns)
		}
		if report.Window.CoveredSince == nil || !report.Window.CoveredSince.Equal(hoursAgo(3.9)) || report.Window.CoveredSince.After(report.Window.Until) {
			t.Fatalf("%s: covered since = %v with until %v", name, report.Window.CoveredSince, report.Window.Until)
		}
	}
	// A window that ends before anything was decided holds nothing, and says
	// so plainly.
	if report := load(t, store, Request{Since: hoursAgo(24), Until: hoursAgo(5)}); report.Truncated || report.Summary.Tried != 0 || report.Summary.Headline != "No change was tried in this window." {
		t.Fatalf("window before the decisions: %+v", report.Summary)
	}
}

// Release Guard's rejection during the watch is the decision, whatever
// happened to the revision afterwards.
func TestARejectionByTheWatchIsRefusedWhateverFollowed(t *testing.T) {
	store := overnight(t)
	rollout := store.rollouts["rev-winner"]
	rollout.Evaluation = &domain.ReleaseGuardEvaluation{ID: "guard-after", CandidateRevisionID: "rev-winner", Decision: "REJECT", ReasonCodesJSON: `[{"code":"error_rate_increase","message":"error rate rose"}]`, MetricsJSON: `{"active":{},"candidate":{}}`}
	rollout.Monitor = &domain.ReleaseGuardMonitor{ID: "m", PromotedRevisionID: "rev-winner", Status: "failed", EvaluationID: "guard-after", UpdatedAt: hoursAgo(3), Reason: `[{"code":"error_rate_increase","message":"error rate rose"}]`}
	rollout.PromoteErrorCode = "automatic_rollback_failed"
	const id = "run:run-1/run-1-winner"
	for standing, set := range map[string]func(){
		StandingRollbackPending:   func() { rollout.Revision.Status, rollout.DeploymentDeleted = "active", false },
		StandingReplaced:          func() { rollout.Revision.Status, rollout.DeploymentDeleted = "superseded", false },
		StandingDeploymentDeleted: func() { rollout.Revision.Status, rollout.DeploymentDeleted = "active", true },
	} {
		set()
		store.rollouts["rev-winner"] = rollout
		report := load(t, store, Request{})
		change := changeByID(t, report, id)
		detail := strings.Join(change.Reason.Detail, " | ")
		if change.Outcome != OutcomeRefused || change.Standing != standing || change.Reason.Code != "release_guard_rejected_after_rollout" || report.Summary.Kept != 0 {
			t.Fatalf("rejected by the watch, then %s = %+v", standing, change)
		}
		if !strings.Contains(detail, "Release Guard: Error rate rose.") || !strings.Contains(detail, "The automatic rollback failed.") || !change.DecidedAt.Equal(hoursAgo(3)) {
			t.Fatalf("rejected by the watch, then %s: detail %q decided %v", standing, detail, change.DecidedAt)
		}
	}
	// Someone rolled it back afterwards: still Release Guard's rejection.
	rollout.Revision.Status, rollout.DeploymentDeleted = "superseded", false
	rollout.Undone = &domain.RolloutEvent{Type: domain.RolloutEventRolledBack, RevisionID: "rev-winner", Reason: "rolled back by hand", CreatedAt: hoursAgo(2)}
	store.rollouts["rev-winner"] = rollout
	if change := changeByID(t, load(t, store, Request{}), id); change.Outcome != OutcomeRefused || change.Standing != StandingRolledBack || change.Reason.Code != "release_guard_rejected_after_rollout" || !change.UndoneAt.Equal(hoursAgo(2)) {
		t.Fatalf("rejected by the watch, then rolled back by hand = %+v", change)
	}
}

// A watch only moves while the rollout's operation runs. One past its
// deadline with no result says nothing about whether the revision held.
func TestAWatchPastItsDeadlineReadsNotKnown(t *testing.T) {
	store := overnight(t)
	rollout := store.rollouts["rev-winner"]
	rollout.Monitor = &domain.ReleaseGuardMonitor{ID: "m", PromotedRevisionID: "rev-winner", Status: "observing", Deadline: hoursAgo(3.5), UpdatedAt: hoursAgo(3.9)}
	store.rollouts["rev-winner"] = rollout
	report := load(t, store, Request{})
	change := changeByID(t, report, "run:run-1/run-1-winner")
	if change.Outcome != OutcomeNotKnown || change.Reason.Code != "release_guard_watch_overdue" || change.Standing != StandingServing || report.Summary.Kept != 0 {
		t.Fatalf("stale watch = %+v", change)
	}
	if !strings.Contains(change.Reason.Text, "passed its deadline with no recorded result") {
		t.Fatalf("stale watch reason = %q", change.Reason.Text)
	}
	// Stalled, and replaced only after its deadline had passed: still not
	// known, never plain kept.
	rollout.Evaluation = &domain.ReleaseGuardEvaluation{ID: "guard-wait", CandidateRevisionID: "rev-winner", Decision: "WAIT", ReasonCodesJSON: `[{"code":"insufficient_requests","message":"too few requests"}]`, MetricsJSON: `{"active":{},"candidate":{}}`}
	rollout.Revision.Status, rollout.Revision.CompletedAt = "superseded", at(hoursAgo(2))
	store.rollouts["rev-winner"] = rollout
	report = load(t, store, Request{})
	if change = changeByID(t, report, "run:run-1/run-1-winner"); change.Outcome != OutcomeNotKnown || change.Reason.Code != "release_guard_watch_overdue" || change.Standing != StandingReplaced || report.Summary.Kept != 0 {
		t.Fatalf("stale watch, then replaced = %+v", change)
	}
	// Replaced before the deadline: the watch never concluded, so it served
	// without Release Guard's acceptance, and the row and the summary say so.
	rollout.Revision.CompletedAt = at(hoursAgo(3.7))
	store.rollouts["rev-winner"] = rollout
	report = load(t, store, Request{})
	if change = changeByID(t, report, "run:run-1/run-1-winner"); change.Outcome != OutcomeKept || change.Standing != StandingReplaced || !change.Rollout.WithoutAcceptance || report.Summary.KeptWithoutAcceptance != 1 {
		t.Fatalf("replaced while the watch was open = %+v rollout %+v summary %+v", change, change.Rollout, report.Summary)
	}
	rollout.Revision.Status, rollout.Revision.CompletedAt = "active", nil
	rollout.Evaluation = accepted("rev-winner")
	// Before its deadline the watch is open.
	rollout.Monitor.Deadline = readAt.Add(time.Hour)
	store.rollouts["rev-winner"] = rollout
	if change = changeByID(t, load(t, store, Request{}), "run:run-1/run-1-winner"); change.Outcome != OutcomeKept || change.Standing != StandingWatching {
		t.Fatalf("open watch = %+v", change)
	}
}

// A revision that serves on an evaluation that rejected it is kept, because
// it serves, and the row and the summary say so.
func TestAKeptRevisionWithoutAcceptanceSaysSo(t *testing.T) {
	store := newStore(t)
	rollout := store.revision("rev-7", "active", 7, 3)
	rollout.Evaluation = &domain.ReleaseGuardEvaluation{ID: "guard-rev-7", CandidateRevisionID: "rev-7", Decision: "REJECT", ReasonCodesJSON: `[{"code":"ttft_regression","message":"p95 time to first token rose"}]`, MetricsJSON: `{"active":{},"candidate":{}}`}
	store.rollouts["rev-7"] = rollout
	accepted7 := store.revision("rev-6", "superseded", 6, 9)
	accepted7.Evaluation = accepted("rev-6")
	store.rollouts["rev-6"] = accepted7
	store.events = []domain.RolloutEvent{
		{ID: "e-7", DeploymentName: "support-bot", Type: domain.RolloutEventPromoted, RevisionID: "rev-7", CreatedAt: hoursAgo(3)},
		{ID: "e-6", DeploymentName: "support-bot", Type: domain.RolloutEventPromoted, RevisionID: "rev-6", CreatedAt: hoursAgo(9)},
	}
	report := load(t, store, Request{})
	change := changeByID(t, report, "rollout:support-bot/rev-7")
	if change.Outcome != OutcomeKept || change.Standing != StandingServing || !change.Rollout.WithoutAcceptance || change.Rollout.ReleaseGuard != "REJECT" {
		t.Fatalf("serving on a rejecting evaluation = %+v rollout %+v", change, change.Rollout)
	}
	if len(change.Reason.Detail) == 0 || change.Reason.Detail[0] != "Release Guard's latest evaluation rejected it; it serves without Release Guard's acceptance." {
		t.Fatalf("detail = %v", change.Reason.Detail)
	}
	if other := changeByID(t, report, "rollout:support-bot/rev-6"); other.Rollout.WithoutAcceptance {
		t.Fatalf("an accepted revision is flagged: %+v", other.Rollout)
	}
	if report.Summary.Kept != 2 || report.Summary.KeptWithoutAcceptance != 1 || report.Summary.Headline != "2 tried: 2 kept (1 without Release Guard's acceptance)." {
		t.Fatalf("summary = %+v", report.Summary)
	}
	encoded, _ := json.Marshal(report)
	if !strings.Contains(string(encoded), `"without_acceptance":true`) || !strings.Contains(string(encoded), `"kept_without_acceptance":1`) {
		t.Fatalf("the response does not carry the fact: %s", encoded)
	}
}

// A report narrowed to an endpoint finds the changes recorded on the
// deployments behind it, and an endpoint that does not exist is an error,
// never an empty report.
func TestNarrowingToAnEndpointResolvesItsDeployments(t *testing.T) {
	store := newStore(t, run{id: "run-e", intent: evolve, state: optimizationcampaign.CampaignRejected, deployment: "support-bot-opt-1a2b3c4d", updated: 2, setups: []setup{
		control(), {id: "worse", state: optimizationcampaign.CandidateRejected, failure: optimizationcampaign.FailureRegressed, entered: map[string]float64{"rejected": 3}, measured: against(-0.08, 0.02, optimizationcampaign.DecisionRegressed)},
		{id: "running", state: optimizationcampaign.CandidateMeasuring, entered: map[string]float64{"measuring": 1}},
	}})
	// A deployment has an endpoint under its own name beside the one
	// published on it.
	store.endpoint("support-bot", "support-bot-opt-1a2b3c4d")
	store.endpoint("support-bot-opt-1a2b3c4d", "support-bot-opt-1a2b3c4d")
	store.endpoint("other-bot", "other-bot")
	rejected := store.revision("rev-8", "rejected", 8, -1)
	rejected.DeploymentName, rejected.Revision.CompletedAt = "support-bot-opt-1a2b3c4d", at(hoursAgo(2))
	store.rollouts["rev-8"] = rejected
	store.events = []domain.RolloutEvent{{ID: "e-8", DeploymentName: "support-bot-opt-1a2b3c4d", Type: domain.RolloutEventRejected, RevisionID: "rev-8", CreatedAt: hoursAgo(2)}}

	for _, name := range []string{"", "support-bot", "support-bot-opt-1a2b3c4d"} {
		report := load(t, store, Request{Endpoint: name})
		if report.Summary.Tried != 2 || report.Summary.Refused != 2 || len(report.InProgress) != 1 {
			t.Fatalf("endpoint %q: summary = %+v, in progress = %d", name, report.Summary, len(report.InProgress))
		}
		// The rows show the endpoint, and the deployment they were recorded on.
		for _, change := range report.Changes {
			if change.Endpoint != "support-bot" || change.Deployment != "support-bot-opt-1a2b3c4d" {
				t.Fatalf("endpoint %q: %s is on %q / %q", name, change.ID, change.Endpoint, change.Deployment)
			}
		}
	}
	if report := load(t, store, Request{Endpoint: "other-bot"}); report.Summary.Tried != 0 || len(report.InProgress) != 0 {
		t.Fatalf("another endpoint's report = %+v", report.Summary)
	}
	for _, name := range []string{"no-such-endpoint", "suport-bot"} {
		if _, err := Load(context.Background(), store, testTenant, Request{Endpoint: name}, Options{Now: readAt}); !errors.Is(err, ErrEndpointNotFound) {
			t.Fatalf("endpoint %q: err = %v, want ErrEndpointNotFound", name, err)
		}
	}

	// A run that starts an endpoint names it before anything publishes it,
	// and for good if nothing wins. The report shows that name on its rows,
	// so narrowing to it finds them though no such endpoint exists.
	starting := newStore(t, run{id: "run-n", intent: optimizationcampaign.IntentNewEndpoint, state: optimizationcampaign.CampaignQualified, updated: 2, setups: []setup{
		{id: "control", state: optimizationcampaign.CandidateRejected, failure: "measured_candidate_superseded", entered: map[string]float64{"rejected": 3}, measured: control().measured},
		{id: "winner", state: optimizationcampaign.CandidateQualified, entered: map[string]float64{"qualified": 3}, measured: against(0.12, 0.02, optimizationcampaign.DecisionImproved)},
	}})
	all := load(t, starting, Request{})
	if len(all.Changes) != 2 || all.Changes[0].Endpoint != "support-bot" {
		t.Fatalf("unfiltered rows = %+v", all.Changes)
	}
	narrowed, err := Load(context.Background(), starting, testTenant, Request{Endpoint: "support-bot"}, Options{Now: readAt})
	if err != nil || narrowed.Summary.Tried != 2 || narrowed.Summary.ProvenNotRolledOut != 1 || narrowed.Summary.Refused != 1 {
		t.Fatalf("an endpoint only the rows name: %+v, %v", narrowed.Summary, err)
	}
	if _, err = Load(context.Background(), starting, testTenant, Request{Endpoint: "suport-bot"}, Options{Now: readAt}); !errors.Is(err, ErrEndpointNotFound) {
		t.Fatalf("a name neither an endpoint nor a row carries: err = %v", err)
	}
	// An endpoint that exists and had a quiet window is an empty report.
	starting.endpoint("quiet-bot")
	if quiet, quietErr := Load(context.Background(), starting, testTenant, Request{Endpoint: "quiet-bot"}, Options{Now: readAt}); quietErr != nil || quiet.Summary.Tried != 0 {
		t.Fatalf("an existing endpoint with a quiet window: %+v, %v", quiet.Summary, quietErr)
	}
}

// A migration moves in steps: a canary is a rollout in progress, and kept
// starts where the migration ends.
func TestAMigrationCanaryIsNotKept(t *testing.T) {
	build := func(baselineKind string) *fakeStore {
		store := newStore(t, run{id: "run-m", intent: optimizationcampaign.IntentNewEndpoint, state: optimizationcampaign.CampaignPromoted, updated: 2,
			migration: &optimizer.MigrationBaseline{Endpoint: "support-bot", Binding: "baseline"},
			setups: []setup{
				control(), {id: "open", state: optimizationcampaign.CandidatePromoted, entered: map[string]float64{"qualified": 3, "promoted": 2}, revision: "rev-open", measured: against(0.01, 0.02, optimizationcampaign.DecisionNoMeasurableDifference),
					quality: &domain.QualityEvidence{ID: "quality-open", TenantID: testTenant, RevisionID: "rev-open", Suite: "graded", Evaluator: "infercrane-graded", Score: 0.97, Passed: true, SampleCount: 200, Source: domain.QualityEvidenceSourceInferCrane}},
			}})
		store.verdicts["run-m"] = []domain.MigrationQualityVerdict{{ID: "verdict-1", CampaignID: "run-m", CandidateRunID: "run-m-open", RevisionID: "rev-open", BindingID: "binding-baseline", Verdict: "PASS", MarginPercent: 2}}
		rollout := store.revision("rev-open", "active", 1, 2)
		rollout.Revision.DeploymentID = "deployment-open"
		store.rollouts["rev-open"] = rollout
		store.endpoints["support-bot"] = domain.ResolvedEndpoint{Bindings: []domain.BackendBinding{{ID: "binding-open", Kind: "deployment", DeploymentID: "deployment-open"}, {ID: "binding-baseline", Kind: baselineKind, DeploymentID: map[string]string{"deployment": "deployment-old"}[baselineKind]}}}
		return store
	}
	plan := func(store *fakeStore, policy string, bindings ...domain.ServingPlanBinding) Change {
		resolved := store.endpoints["support-bot"]
		resolved.ActivePlan = domain.ServingPlan{RoutingPolicy: policy, Bindings: bindings}
		store.endpoints["support-bot"] = resolved
		return changeByID(t, load(t, store, Request{}), "run:run-m/run-m-open")
	}
	open, baseline := "binding-open", "binding-baseline"
	for _, kind := range []string{"external", "deployment"} {
		store := build(kind)
		// The canary: 1 part in 20.
		change := plan(store, "weighted", domain.ServingPlanBinding{BindingID: open, Weight: 1}, domain.ServingPlanBinding{BindingID: baseline, Weight: 19})
		if change.Outcome != OutcomeRollingOut || change.OutcomeText != "Passed its Proof, rolling out" || change.Standing != StandingCanary || change.Canary == nil || change.Canary.Weight != 1 || change.Canary.Total != 20 || change.StandingBasis != BasisEndpointPlan {
			t.Fatalf("%s baseline, canary = %+v canary %+v", kind, change, change.Canary)
		}
		// A canary takes traffic: nothing calls it "not rolled out".
		canary := load(t, store, Request{})
		if canary.Summary.RollingOut != 1 || canary.Summary.ProvenNotRolledOut != 0 || !strings.Contains(canary.Summary.Headline, "1 rolling out") || strings.Contains(Text(canary), "not rolled out") || !strings.Contains(Text(canary), "Passed its Proof, rolling out (1)") {
			t.Fatalf("%s baseline, canary summary = %+v\n%s", kind, canary.Summary, Text(canary))
		}
		if !strings.Contains(change.Reason.Text, "1 of every 20 parts") {
			t.Fatalf("canary reason = %q", change.Reason.Text)
		}
		// Primary, with the baseline as fallback.
		change = plan(store, "primary-fallback", domain.ServingPlanBinding{BindingID: open, Priority: 0}, domain.ServingPlanBinding{BindingID: baseline, Priority: 1})
		if kind == "external" && (change.Outcome != OutcomeKept || change.Standing != StandingServing) {
			t.Fatalf("primary beside a closed API = %+v", change)
		}
		if kind == "deployment" && (change.Outcome != OutcomeRollingOut || change.Standing != StandingPrimary || change.Reason.Code != "migration_not_finished") {
			t.Fatalf("primary beside the open model it replaces = %+v", change)
		}
		// Finished: it takes all of the traffic.
		if change = plan(store, "manual", domain.ServingPlanBinding{BindingID: open}); change.Outcome != OutcomeKept || change.Standing != StandingServing {
			t.Fatalf("%s baseline, finished = %+v", kind, change)
		}
		// Rolled back to the baseline.
		if change = plan(store, "manual", domain.ServingPlanBinding{BindingID: baseline}); change.Outcome != OutcomeNotKnown || change.Standing != StandingNotServing {
			t.Fatalf("%s baseline, rolled back = %+v", kind, change)
		}
	}
}

// A migration setup the run rejected for its answers is refused only on a
// recorded BLOCK verdict.
func TestAMigrationQualityRejectionNeedsABlockVerdict(t *testing.T) {
	store := newStore(t, run{id: "run-m", intent: optimizationcampaign.IntentNewEndpoint, state: optimizationcampaign.CampaignRejected, updated: 2,
		migration: &optimizer.MigrationBaseline{Endpoint: "support-bot", Binding: "openai"},
		setups: []setup{
			control(), {id: "open", state: optimizationcampaign.CandidateRejected, failure: optimizationcampaign.FailureQualityRejected, entered: map[string]float64{"rejected": 3}, revision: "rev-open", measured: against(0.01, 0.02, optimizationcampaign.DecisionNoMeasurableDifference),
				quality: &domain.QualityEvidence{ID: "quality-open", TenantID: testTenant, RevisionID: "rev-open", Suite: "graded", Evaluator: "infercrane-graded", Score: 0.97, Passed: true, SampleCount: 200, Source: domain.QualityEvidenceSourceInferCrane}},
		}})
	for verdict, want := range map[string]string{"": OutcomeNotKnown, "UNKNOWN": OutcomeNotKnown, "PASS": OutcomeNotKnown, "BLOCK": OutcomeRefused} {
		store.verdicts["run-m"] = nil
		if verdict != "" {
			store.verdicts["run-m"] = []domain.MigrationQualityVerdict{{ID: "v", CampaignID: "run-m", CandidateRunID: "run-m-open", RevisionID: "rev-open", Verdict: verdict, Code: "quality_bootstrap_regression", MarginPercent: 2}}
		}
		change := changeByID(t, load(t, store, Request{}), "run:run-m/run-m-open")
		if change.Outcome != want {
			t.Fatalf("verdict %q: outcome = %s (%s), want %s", verdict, change.Outcome, change.Reason.Text, want)
		}
		if want == OutcomeNotKnown && (change.Reason.Code != "migration_verdict_unknown" || strings.Contains(change.Reason.Text, "changed too much")) {
			t.Fatalf("verdict %q: reason = %+v", verdict, change.Reason)
		}
		if want == OutcomeRefused && change.Reason.Code != optimizationcampaign.FailureQualityRejected {
			t.Fatalf("verdict %q: reason = %+v", verdict, change.Reason)
		}
	}
}

// A run for cost efficiency ranks on throughput per hourly cost. The row's
// number is raw throughput, so it says what it is and never "worse".
func TestTheComparisonNamesWhatTheRunRankedOn(t *testing.T) {
	store := overnight(t)
	campaign := store.campaigns["run-1"]
	campaign.Objective = lab.ObjectiveCostEfficiency
	var proposal optimizer.Proposal
	_ = json.Unmarshal([]byte(campaign.ProposalJSON), &proposal)
	proposal.Input.Objective = lab.ObjectiveCostEfficiency
	encoded, _ := json.Marshal(proposal)
	campaign.ProposalJSON = string(encoded)
	store.campaigns["run-1"] = campaign
	report := load(t, store, Request{})
	worse := changeByID(t, report, "run:run-1/run-1-worse").Measured
	if worse.ComparesRankingMetric || worse.RankedOn == "" || !strings.Contains(strings.Join(worse.Caveats, " "), "The run ranked its setups on "+worse.RankedOn) {
		t.Fatalf("cost-efficiency measured = %+v", worse)
	}
	if text := MeasuredText(*worse); strings.Contains(text, "(worse)") || strings.Contains(text, "(better)") || !strings.Contains(text, "throughput changed -8.0% against a 2.0% noise floor.") {
		t.Fatalf("cost-efficiency text = %s", text)
	}
	// A run that ranks on the compared metric says better or worse.
	plain := changeByID(t, load(t, overnight(t), Request{}), "run:run-1/run-1-worse").Measured
	if !plain.ComparesRankingMetric || plain.RankedOn != "" || !strings.Contains(MeasuredText(*plain), "(worse)") {
		t.Fatalf("throughput measured = %+v", plain)
	}
}

func TestTextListsEveryOutcomeWithItsEvidence(t *testing.T) {
	text := Text(load(t, overnight(t), Request{}))
	for _, want := range []string{
		"Changes tried, 28 Nov 2026 09:00 UTC to 29 Nov 2026 09:00 UTC",
		"Read at 29 Nov 2026 09:00 UTC. Every outcome is what the records said then.",
		"4 tried: 1 kept, 2 refused, 1 not known. 1 in progress.",
		"Kept (1)", "Refused (2)", "Not known (1)", "In progress (1)",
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
		if found := banned.FindString(text); found != "" && !strings.Contains(text, "Cost and savings: this report computes none") {
			t.Fatalf("%q uses %q", text, found)
		}
	}
	// The headline is counts in words: no percentage and no amount.
	for _, summary := range []Summary{{Tried: 3, Kept: 1, Refused: 1, NotKnown: 1}, {Tried: 1, ProvenNotRolledOut: 1, InProgress: 2}, {}} {
		if text := headline(summary, nil); strings.ContainsAny(text, "%$") {
			t.Fatalf("headline %q", text)
		}
	}
	if got := headline(Summary{Tried: 3, Kept: 1, Refused: 1, NotKnown: 1}, nil); got != "3 tried: 1 kept, 1 refused, 1 not known." {
		t.Fatalf("headline = %q", got)
	}
}
