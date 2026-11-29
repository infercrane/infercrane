package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/changereport"
	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/optimizationcampaign"
	"github.com/infercrane/infercrane/internal/optimizer"
)

var _ changereport.Store = (*Store)(nil)

// TestChangeReportReadsRecordedRolloutsAndRuns records, on a deployment
// behind an endpoint of another name, a run whose setup was rolled out and
// then rolled back by a person, the run's own cleanup of another revision,
// and a rollout outside any run that was rejected. It reads them back the
// way the change report does: by tenant, inside a window, with the rollback
// joined to the revision it took out of service and that revision joined to
// the run that measured it.
func TestChangeReportReadsRecordedRolloutsAndRuns(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	started := time.Now().UTC().Add(-time.Second)
	bot := recordEvidenceDeployment(t, ctx, s, "support-bot-opt-1a2b3c4d", 246, 315, "a")
	const deployment = "support-bot-opt-1a2b3c4d"
	first := bot.deployment.ActiveRevisionID
	if _, err := s.PublishDeploymentEndpoint(ctx, "global", "support-bot", deployment); err != nil {
		t.Fatal(err)
	}

	// The run's setup: rolled out, then rolled back by a person.
	promoted, err := s.CreateCandidateRevision(ctx, "global", deployment, `{"model":"Qwen/Qwen3-0.6B","runtime_args":["--max-num-seqs","256"]}`)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.PromoteCandidateRevision(ctx, "global", deployment, promoted.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.RollbackRevision(ctx, "global", deployment, first, "customer reported truncated answers"); err != nil {
		t.Fatal(err)
	}
	// The run's current setup, measured as a revision too and removed at cleanup.
	cleaned, err := s.CreateCandidateRevision(ctx, "global", deployment, `{"model":"Qwen/Qwen3-0.6B","runtime_args":["--enable-prefix-caching"]}`)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.RejectCandidateRevision(ctx, "global", deployment, cleaned.ID, "optimization campaign cleanup"); err != nil {
		t.Fatal(err)
	}
	// A rollout outside any run, rejected before it went live.
	rejected, err := s.CreateCandidateRevision(ctx, "global", deployment, `{"model":"Qwen/Qwen3-0.6B","runtime_args":["--kv-cache-dtype","fp8"]}`)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.RejectCandidateRevision(ctx, "global", deployment, rejected.ID, "readiness failed"); err != nil {
		t.Fatal(err)
	}

	controlProposalID, challengerProposalID := strings.Repeat("1", 64), strings.Repeat("2", 64)
	proposal, err := json.Marshal(optimizer.Proposal{SchemaVersion: "infercrane.optimizer.proposal/v1", Input: optimizer.Request{ModelIdentity: "Qwen/Qwen3-0.6B", Objective: "throughput"}, StartingPoint: &optimizer.StartingPoint{CandidateID: controlProposalID}})
	if err != nil {
		t.Fatal(err)
	}
	spec := func(args ...string) string {
		var draft optimizer.DeploymentDraft
		draft.Name, draft.Model.ID, draft.Runtime.Engine, draft.Runtime.Args = "qwen", "Qwen/Qwen3-0.6B", "vllm", args
		draft.Resources.GPU, draft.Resources.GPUCount, draft.Scaling.MaxReplicas = "RTX4090", 1, 1
		encoded, _ := json.Marshal(draft)
		return string(encoded)
	}
	campaign, _, err := s.CreateOptimizationCampaign(ctx, domain.OptimizationCampaign{TenantID: "global", IdempotencyKey: "change-report", InputDigest: strings.Repeat("e", 64), ModelIdentity: "Qwen/Qwen3-0.6B", Objective: "throughput", Source: "fixture", Intent: optimizationcampaign.IntentEvolveEndpoint, TargetDeployment: deployment, ProposalJSON: string(proposal), MaxCandidates: 2}, []domain.OptimizationCandidateRun{
		{ProposalCandidateID: controlProposalID, Rank: 1, EvidenceState: "unmeasured", DeploymentSpecJSON: spec(), PredictedEvidenceJSON: `{}`, ActualEvidenceJSON: `{}`},
		{ProposalCandidateID: challengerProposalID, Rank: 2, EvidenceState: "unmeasured", DeploymentSpecJSON: spec("--max-num-seqs", "256"), PredictedEvidenceJSON: `{}`, ActualEvidenceJSON: `{}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if campaign, err = s.ApproveOptimizationCampaign(ctx, "global", campaign.ID, "operator", 5, time.Now().Add(4*time.Hour)); err != nil {
		t.Fatal(err)
	}
	lab, err := s.RecordLabEvaluation(ctx, "global", domain.LabEvaluation{ModelIdentity: "Qwen/Qwen3-0.6B", AlgorithmVersion: "inference-lab-v3", InputJSON: `{"objective":"throughput"}`, ResultsJSON: `[]`, InputDigest: strings.Repeat("5", 64)})
	if err != nil {
		t.Fatal(err)
	}
	// The run's state is not what decides here: the report reads the
	// rollout of a setup from its revision's records. Both setups end
	// rejected by the ranking, which is all these rows need to exist.
	challenger := ""
	for _, candidate := range campaign.Candidates {
		revision, failure := cleaned.ID, "measured_candidate_superseded"
		if candidate.ProposalCandidateID == challengerProposalID {
			revision, failure, challenger = promoted.ID, optimizationcampaign.FailureNoMeasurableDifference, candidate.ID
		}
		state := optimizationcampaign.CandidateProposed
		for _, step := range []struct {
			to      string
			updates domain.OptimizationCandidateRun
		}{
			{optimizationcampaign.CandidateProvisioning, domain.OptimizationCandidateRun{}},
			{optimizationcampaign.CandidateReady, domain.OptimizationCandidateRun{DeploymentName: deployment, RevisionID: revision}},
			{optimizationcampaign.CandidateMeasuring, domain.OptimizationCandidateRun{}},
			{optimizationcampaign.CandidateValidating, domain.OptimizationCandidateRun{BenchmarkID: bot.benchmark.ID}},
			{optimizationcampaign.CandidateRanked, domain.OptimizationCandidateRun{BenchmarkID: bot.benchmark.ID, QualityEvidenceID: bot.quality.ID}},
			{optimizationcampaign.CandidateRejected, domain.OptimizationCandidateRun{LabEvaluationID: lab.ID, FailureCode: failure}},
		} {
			if _, err = s.TransitionOptimizationCandidate(ctx, "global", campaign.ID, candidate.ID, state, step.to, step.updates); err != nil {
				t.Fatalf("transition %s -> %s: %v", state, step.to, err)
			}
			state = step.to
		}
	}
	finished := time.Now().UTC().Add(time.Second)

	events, err := s.RolloutEventsBetween(ctx, "global", started, finished, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 4 {
		t.Fatalf("rollout events = %+v, want a promotion, a rollback and two rejections", events)
	}
	// Newest first.
	if events[0].Type != domain.RolloutEventRejected || events[0].RevisionID != rejected.ID || events[0].Reason != "readiness failed" || events[0].DeploymentName != deployment {
		t.Fatalf("rejection event = %+v", events[0])
	}
	if events[2].Type != domain.RolloutEventRolledBack || events[2].RevisionID != promoted.ID || events[2].RestoredRevisionID != first || events[2].Reason != "customer reported truncated answers" {
		t.Fatalf("rollback event = %+v, want the revision it took out of service as its subject", events[2])
	}
	if events[3].Type != domain.RolloutEventPromoted || events[3].RevisionID != promoted.ID {
		t.Fatalf("promotion event = %+v", events[3])
	}
	if earlier, readErr := s.RolloutEventsBetween(ctx, "global", started.Add(-time.Hour), started, 100); readErr != nil || len(earlier) != 0 {
		t.Fatalf("events before the window = %+v, %v", earlier, readErr)
	}
	if other, readErr := s.RolloutEventsBetween(ctx, "tenant-b", started, finished, 100); readErr != nil || len(other) != 0 {
		t.Fatalf("another tenant read rollout events: %+v, %v", other, readErr)
	}

	rollouts, err := s.RevisionRollouts(ctx, "global", []string{promoted.ID, first, rejected.ID, "missing"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rollouts) != 3 {
		t.Fatalf("rollouts = %+v", rollouts)
	}
	if undone := rollouts[promoted.ID]; undone.Revision.Status != "superseded" || undone.Undone == nil || undone.Undone.Type != domain.RolloutEventRolledBack || undone.Undone.RevisionID != promoted.ID || undone.DeploymentName != deployment || undone.Revision.ActivatedAt == nil {
		t.Fatalf("rolled-back revision = %+v", undone)
	}
	if restored := rollouts[first]; restored.Revision.Status != "active" || restored.Undone != nil || restored.DeploymentDeleted {
		t.Fatalf("restored revision = %+v", restored)
	}
	if refused := rollouts[rejected.ID]; refused.Revision.Status != "rejected" || refused.Revision.Reason != "readiness failed" || refused.Undone != nil {
		t.Fatalf("rejected revision = %+v", refused)
	}
	if other, readErr := s.RevisionRollouts(ctx, "tenant-b", []string{promoted.ID}); readErr != nil || len(other) != 0 {
		t.Fatalf("another tenant read a rollout: %+v, %v", other, readErr)
	}

	// Release Guard's latest evaluation of a revision, and its watch.
	if _, err = s.db.ExecContext(ctx, `INSERT INTO release_guard_evaluations(id,deployment_id,active_revision_id,candidate_revision_id,decision,reason_codes_json,metrics_json,policy_json,created_at) VALUES('guard-old',$1,$2,$3,'WAIT','[]','{}','{}',NOW() + INTERVAL '1 second'),('guard-new',$1,$2,$3,'REJECT','[{"code":"error_rate_increase","message":"error rate rose"}]','{}','{}',NOW() + INTERVAL '2 seconds')`, bot.deployment.ID, first, promoted.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.ExecContext(ctx, `INSERT INTO release_guard_monitors(id,tenant_id,deployment_id,promoted_revision_id,rollback_revision_id,status,deadline,evaluation_id,policy_json,reason,created_at,updated_at) VALUES('monitor-1','global',$1,$2,$3,'failed',NOW(),'guard-new','{}','[]',NOW(),NOW())`, bot.deployment.ID, promoted.ID, first); err != nil {
		t.Fatal(err)
	}
	failed, _ := json.Marshal(map[string]string{"name": deployment, "candidate_id": promoted.ID, "tenant_id": "global"})
	if _, err = s.db.ExecContext(ctx, `INSERT INTO operations(id,tenant_id,kind,resource_type,resource_name,status,request_json,error_code,created_at,updated_at) VALUES('op-promote','global','rollout.promote','deployment',$1,'failed',$2::jsonb,'automatic_rollback_failed',NOW(),NOW())`, deployment, string(failed)); err != nil {
		t.Fatal(err)
	}
	if rollouts, err = s.RevisionRollouts(ctx, "global", []string{promoted.ID}); err != nil {
		t.Fatal(err)
	}
	if watched := rollouts[promoted.ID]; watched.Evaluation == nil || watched.Evaluation.ID != "guard-new" || watched.Evaluation.Decision != "REJECT" || watched.Monitor == nil || watched.Monitor.Status != "failed" || watched.PromoteErrorCode != "automatic_rollback_failed" {
		t.Fatalf("watched revision = %+v evaluation %+v monitor %+v", watched, watched.Evaluation, watched.Monitor)
	}

	// The run is found by when its setups entered a state, newest first.
	activity, unreadable, err := s.OptimizationCampaignActivityBetween(ctx, "global", started, finished, 100)
	if err != nil || unreadable != 0 || len(activity) != 1 || activity[0].CampaignID != campaign.ID || activity[0].At.Before(started) || activity[0].At.After(finished) {
		t.Fatalf("runs decided in the window = %+v, %v", activity, err)
	}
	if activity, _, err = s.OptimizationCampaignActivityBetween(ctx, "global", finished, finished.Add(time.Hour), 100); err != nil || len(activity) != 0 {
		t.Fatalf("runs decided after the window = %+v, %v", activity, err)
	}
	if activity, _, err = s.OptimizationCampaignActivityBetween(ctx, "tenant-b", started, finished, 100); err != nil || len(activity) != 0 {
		t.Fatalf("another tenant read runs: %+v, %v", activity, err)
	}
	byID, err := s.OptimizationCampaignsByIDs(ctx, "global", []string{campaign.ID, "missing"})
	if err != nil || len(byID) != 1 || len(byID[campaign.ID].Candidates) != 2 || byID[campaign.ID].Candidates[0].Rank != 1 || byID[campaign.ID].TargetDeployment != deployment {
		t.Fatalf("runs by ID = %+v, %v", byID, err)
	}
	single, err := s.OptimizationCampaign(ctx, "global", campaign.ID)
	if err != nil || single.State != byID[campaign.ID].State || len(single.Candidates) != 2 || single.Candidates[1].StateEnteredAtJSON != byID[campaign.ID].Candidates[1].StateEnteredAtJSON {
		t.Fatalf("the batch read differs from the single read: %+v, %v", single, err)
	}
	if byID, err = s.OptimizationCampaignsByIDs(ctx, "tenant-b", []string{campaign.ID}); err != nil || len(byID) != 0 {
		t.Fatalf("another tenant read runs by ID: %+v, %v", byID, err)
	}
	owners, err := s.OptimizationCampaignsOfRevisions(ctx, "global", []string{deployment}, []string{promoted.ID, cleaned.ID, rejected.ID, "missing"})
	if err != nil || len(owners) != 2 || owners[promoted.ID] != campaign.ID || owners[cleaned.ID] != campaign.ID {
		t.Fatalf("runs behind revisions = %v, %v", owners, err)
	}
	if owners, err = s.OptimizationCampaignsOfRevisions(ctx, "tenant-b", []string{deployment}, []string{promoted.ID}); err != nil || len(owners) != 0 {
		t.Fatalf("another tenant read runs behind revisions: %v, %v", owners, err)
	}
	bound, err := s.DeploymentEndpoints(ctx, "global", []string{deployment, "missing"})
	// The deployment's own endpoint, and the one published on it.
	if err != nil || len(bound) != 1 || len(bound[deployment]) != 2 || bound[deployment][0] != "support-bot" || bound[deployment][1] != deployment {
		t.Fatalf("endpoints of the deployment = %v, %v", bound, err)
	}
	if bound, err = s.DeploymentEndpoints(ctx, "tenant-b", []string{deployment}); err != nil || len(bound) != 0 {
		t.Fatalf("another tenant read endpoints: %v, %v", bound, err)
	}

	// A rollout started for a setup is read with its status, by tenant.
	activate, _ := json.Marshal(optimizationcampaign.ActivateRequest{TenantID: "global", CampaignID: campaign.ID, CandidateID: challenger, Actor: "operator"})
	if _, _, err = s.EnqueueOperation(ctx, domain.Operation{TenantID: "global", Kind: optimizationcampaign.ActivateKind, ResourceType: "optimization_campaign", ResourceName: campaign.ID, IdempotencyKey: "optimization-activate:" + campaign.ID + ":" + challenger, RequestJSON: string(activate), MaxAttempts: 3}); err != nil {
		t.Fatal(err)
	}
	activations, err := s.OptimizationActivations(ctx, "global", []string{campaign.ID, "missing"})
	if err != nil || len(activations) != 1 || activations[0].ResourceName != campaign.ID || activations[0].Status == "" || !strings.Contains(activations[0].RequestJSON, challenger) {
		t.Fatalf("activations = %+v, %v", activations, err)
	}
	if activations, err = s.OptimizationActivations(ctx, "tenant-b", []string{campaign.ID}); err != nil || len(activations) != 0 {
		t.Fatalf("another tenant read activations: %+v, %v", activations, err)
	}

	// The report: the run's setup reads refused because Release Guard
	// rejected it during the watch, with the failed automatic rollback and
	// the person's rollback that followed; the rollout outside the run reads
	// refused; the run's cleanup of its other revision is no change. Both
	// are shown and found under the endpoint, not the deployment's name.
	for _, name := range []string{"", "support-bot"} {
		report, loadErr := changereport.Load(ctx, s, "global", changereport.Request{Endpoint: name}, changereport.Options{})
		if loadErr != nil {
			t.Fatal(loadErr)
		}
		outcomes := map[string]changereport.Change{}
		for _, change := range report.Changes {
			outcomes[change.ID] = change
		}
		if len(outcomes) != 2 || report.Summary.Refused != 2 || report.Summary.Kept != 0 {
			t.Fatalf("endpoint %q: changes = %+v, summary = %+v", name, report.Changes, report.Summary)
		}
		setup := outcomes["run:"+campaign.ID+"/"+challenger]
		detail := strings.Join(setup.Reason.Detail, " | ")
		if setup.Outcome != changereport.OutcomeRefused || setup.Standing != changereport.StandingRolledBack || setup.Reason.Code != "release_guard_rejected_after_rollout" || setup.UndoneAt == nil || setup.Endpoint != "support-bot" || setup.Deployment != deployment {
			t.Fatalf("endpoint %q: the run's setup = %+v", name, setup)
		}
		if !strings.Contains(detail, "The automatic rollback failed.") || !strings.Contains(detail, "Customer reported truncated answers.") {
			t.Fatalf("endpoint %q: the run's setup detail = %q", name, detail)
		}
		if refused := outcomes["rollout:"+deployment+"/"+rejected.ID]; refused.Outcome != changereport.OutcomeRefused || refused.Reason.Code != "rollout_rejected" || refused.Endpoint != "support-bot" {
			t.Fatalf("endpoint %q: rejected rollout = %+v", name, refused)
		}
	}
	if _, err = changereport.Load(ctx, s, "global", changereport.Request{Endpoint: "suport-bot"}, changereport.Options{}); !errors.Is(err, changereport.ErrEndpointNotFound) {
		t.Fatalf("a mistyped endpoint: err = %v, want ErrEndpointNotFound", err)
	}
	other, err := changereport.Load(ctx, s, "tenant-b", changereport.Request{}, changereport.Options{})
	if err != nil || other.Summary.Tried != 0 {
		t.Fatalf("another tenant's report = %+v, %v", other.Summary, err)
	}

	// Cleaning a run up changes the run and decides nothing: a window that
	// holds only the cleanup does not find the run.
	decided := time.Now().UTC().Add(time.Second)
	for _, candidate := range campaign.Candidates {
		if _, err = s.TransitionOptimizationCandidate(ctx, "global", campaign.ID, candidate.ID, optimizationcampaign.CandidateRejected, optimizationcampaign.CandidateCleaned, domain.OptimizationCandidateRun{}); err != nil {
			t.Fatalf("clean up: %v", err)
		}
	}
	if activity, _, err = s.OptimizationCampaignActivityBetween(ctx, "global", decided, decided.Add(time.Hour), 100); err != nil || len(activity) != 0 {
		t.Fatalf("a window that holds only the cleanup found %+v, %v", activity, err)
	}
	if activity, _, err = s.OptimizationCampaignActivityBetween(ctx, "global", started, decided.Add(time.Hour), 100); err != nil || len(activity) != 1 || !activity[0].At.Before(decided) {
		t.Fatalf("after cleanup the run is placed by its decisions: %+v, %v", activity, err)
	}

	// One malformed state time must not take the read down: it is skipped
	// and counted, and the run is still placed by its readable times. A
	// history that is not an object is skipped whole.
	if _, err = s.db.ExecContext(ctx, `UPDATE optimization_candidate_runs SET state_entered_at=state_entered_at || '{"measuring":"not a time","validating":"2026-13-45 10:00"}'::jsonb WHERE id=$1`, challenger); err != nil {
		t.Fatal(err)
	}
	activity, unreadable, err = s.OptimizationCampaignActivityBetween(ctx, "global", started, decided.Add(time.Hour), 100)
	if err != nil || unreadable != 2 || len(activity) != 1 || activity[0].CampaignID != campaign.ID || !activity[0].At.Before(decided) {
		t.Fatalf("with two malformed state times: activity=%+v unreadable=%d err=%v", activity, unreadable, err)
	}
	damaged, err := changereport.Load(ctx, s, "global", changereport.Request{}, changereport.Options{})
	if err != nil || damaged.Summary.Tried == 0 || !strings.Contains(damaged.NotCovered[len(damaged.NotCovered)-1], "2 recorded state times of the window's runs could not be read") {
		t.Fatalf("report over a malformed state time: %+v not covered %v err %v", damaged.Summary, damaged.NotCovered, err)
	}

	// A run that was approved and has not started is found by its approval,
	// and its setups are in progress with words that say so. A run nobody
	// approved is not found.
	waiting, _, err := s.CreateOptimizationCampaign(ctx, domain.OptimizationCampaign{TenantID: "global", IdempotencyKey: "change-report-approved", InputDigest: strings.Repeat("f", 64), ModelIdentity: "Qwen/Qwen3-0.6B", Objective: "throughput", Source: "fixture", Intent: optimizationcampaign.IntentEvolveEndpoint, TargetDeployment: deployment, ProposalJSON: string(proposal), MaxCandidates: 2}, []domain.OptimizationCandidateRun{
		{ProposalCandidateID: controlProposalID, Rank: 1, EvidenceState: "unmeasured", DeploymentSpecJSON: spec(), PredictedEvidenceJSON: `{}`, ActualEvidenceJSON: `{}`},
		{ProposalCandidateID: challengerProposalID, Rank: 2, EvidenceState: "unmeasured", DeploymentSpecJSON: spec("--max-num-seqs", "512"), PredictedEvidenceJSON: `{}`, ActualEvidenceJSON: `{}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	found := func() bool {
		rows, _, readErr := s.OptimizationCampaignActivityBetween(ctx, "global", started, time.Now().UTC().Add(time.Hour), 100)
		if readErr != nil {
			t.Fatal(readErr)
		}
		for _, row := range rows {
			if row.CampaignID == waiting.ID {
				return true
			}
		}
		return false
	}
	if found() {
		t.Fatal("a run nobody approved was found")
	}
	if _, err = s.ApproveOptimizationCampaign(ctx, "global", waiting.ID, "operator", 5, time.Now().Add(4*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if !found() {
		t.Fatal("an approved run that has not started was not found")
	}
	pending, err := changereport.Load(ctx, s, "global", changereport.Request{}, changereport.Options{})
	if err != nil || len(pending.InProgress) != 1 || pending.InProgress[0].StateText != "approved; the run has not started" || pending.InProgress[0].Endpoint != "support-bot" {
		t.Fatalf("in progress = %+v, %v", pending.InProgress, err)
	}

	// A deleted deployment's revision keeps its state; the read says the
	// deployment is gone.
	if err = s.DeleteDeploymentForTenant(ctx, "global", deployment); err != nil {
		t.Fatal(err)
	}
	if rollouts, err = s.RevisionRollouts(ctx, "global", []string{first}); err != nil || !rollouts[first].DeploymentDeleted || rollouts[first].Revision.Status != "active" {
		t.Fatalf("revision of a deleted deployment = %+v, %v", rollouts[first], err)
	}
}
