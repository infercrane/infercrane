package store

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/changereport"
	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/optimizationcampaign"
	"github.com/infercrane/infercrane/internal/optimizer"
)

var _ changereport.Store = (*Store)(nil)

// TestChangeReportReadsRecordedRolloutsAndRuns records a rollout that a
// person rolled back, a rollout rejected before it went live, and a run that
// rejected a setup, then reads them back the way the change report does: by
// tenant, inside a window, with the rollback joined to the revision it took
// out of service.
func TestChangeReportReadsRecordedRolloutsAndRuns(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	started := time.Now().UTC().Add(-time.Second)
	bot := recordEvidenceDeployment(t, ctx, s, "support-bot", 246, 315, "a")
	first := bot.deployment.ActiveRevisionID

	promoted, err := s.CreateCandidateRevision(ctx, "global", "support-bot", `{"model":"Qwen/Qwen3-0.6B","runtime_args":["--max-num-seqs","256"]}`)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.PromoteCandidateRevision(ctx, "global", "support-bot", promoted.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.RollbackRevision(ctx, "global", "support-bot", first, "customer reported truncated answers"); err != nil {
		t.Fatal(err)
	}
	rejected, err := s.CreateCandidateRevision(ctx, "global", "support-bot", `{"model":"Qwen/Qwen3-0.6B","runtime_args":["--kv-cache-dtype","fp8"]}`)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.RejectCandidateRevision(ctx, "global", "support-bot", rejected.ID, "readiness failed"); err != nil {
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
	campaign, _, err := s.CreateOptimizationCampaign(ctx, domain.OptimizationCampaign{TenantID: "global", IdempotencyKey: "change-report", InputDigest: strings.Repeat("e", 64), ModelIdentity: "Qwen/Qwen3-0.6B", Objective: "throughput", Source: "fixture", Intent: optimizationcampaign.IntentNewEndpoint, ProposalJSON: string(proposal), MaxCandidates: 2}, []domain.OptimizationCandidateRun{
		{ProposalCandidateID: controlProposalID, Rank: 1, EvidenceState: "unmeasured", DeploymentSpecJSON: spec(), PredictedEvidenceJSON: `{}`, ActualEvidenceJSON: `{}`},
		{ProposalCandidateID: challengerProposalID, Rank: 2, EvidenceState: "unmeasured", DeploymentSpecJSON: spec("--kv-cache-dtype", "fp8"), PredictedEvidenceJSON: `{}`, ActualEvidenceJSON: `{}`},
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
	challenger, challengerRevision := "", ""
	for _, candidate := range campaign.Candidates {
		failure, seed := "measured_candidate_superseded", "c"
		if candidate.ProposalCandidateID == challengerProposalID {
			failure, seed, challenger = optimizationcampaign.FailureRegressed, "d", candidate.ID
		}
		current := recordEvidenceDeployment(t, ctx, s, "qwen-opt-"+candidate.ID[:8], 200, 320, seed)
		if candidate.ID == challenger {
			challengerRevision = current.deployment.ActiveRevisionID
		}
		state := optimizationcampaign.CandidateProposed
		for _, step := range []struct {
			to      string
			updates domain.OptimizationCandidateRun
		}{
			{optimizationcampaign.CandidateProvisioning, domain.OptimizationCandidateRun{}},
			{optimizationcampaign.CandidateReady, domain.OptimizationCandidateRun{DeploymentName: current.deployment.Name, RevisionID: current.deployment.ActiveRevisionID}},
			{optimizationcampaign.CandidateMeasuring, domain.OptimizationCandidateRun{}},
			{optimizationcampaign.CandidateValidating, domain.OptimizationCandidateRun{BenchmarkID: current.benchmark.ID}},
			{optimizationcampaign.CandidateRanked, domain.OptimizationCandidateRun{BenchmarkID: current.benchmark.ID, QualityEvidenceID: current.quality.ID}},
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
	if len(events) != 3 {
		t.Fatalf("rollout events = %+v, want a promotion, a rollback and a rejection", events)
	}
	// Newest first.
	if events[0].Type != domain.RolloutEventRejected || events[0].RevisionID != rejected.ID || events[0].Reason != "readiness failed" || events[0].DeploymentName != "support-bot" {
		t.Fatalf("rejection event = %+v", events[0])
	}
	if events[1].Type != domain.RolloutEventRolledBack || events[1].RevisionID != promoted.ID || events[1].RestoredRevisionID != first || events[1].Reason != "customer reported truncated answers" {
		t.Fatalf("rollback event = %+v, want the revision it took out of service as its subject", events[1])
	}
	if events[2].Type != domain.RolloutEventPromoted || events[2].RevisionID != promoted.ID {
		t.Fatalf("promotion event = %+v", events[2])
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
	if undone := rollouts[promoted.ID]; undone.Revision.Status != "superseded" || undone.Undone == nil || undone.Undone.Type != domain.RolloutEventRolledBack || undone.DeploymentName != "support-bot" || undone.Revision.ActivatedAt == nil {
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

	ids, err := s.OptimizationCampaignIDsUpdatedBetween(ctx, "global", started, finished, 100)
	if err != nil || len(ids) != 1 || ids[0] != campaign.ID {
		t.Fatalf("runs changed in the window = %v, %v", ids, err)
	}
	if ids, err = s.OptimizationCampaignIDsUpdatedBetween(ctx, "global", finished, finished.Add(time.Hour), 100); err != nil || len(ids) != 0 {
		t.Fatalf("runs changed after the window = %v, %v", ids, err)
	}
	if ids, err = s.OptimizationCampaignIDsUpdatedBetween(ctx, "tenant-b", started, finished, 100); err != nil || len(ids) != 0 {
		t.Fatalf("another tenant read runs: %v, %v", ids, err)
	}
	if ids, err = s.OptimizationCampaignIDsByRevisionIDs(ctx, "global", []string{challengerRevision, "missing"}); err != nil || len(ids) != 1 || ids[0] != campaign.ID {
		t.Fatalf("runs by revision = %v, %v", ids, err)
	}
	if ids, err = s.OptimizationCampaignIDsByRevisionIDs(ctx, "tenant-b", []string{challengerRevision}); err != nil || len(ids) != 0 {
		t.Fatalf("another tenant read runs by revision: %v, %v", ids, err)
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

	report, err := changereport.Load(ctx, s, "global", changereport.Request{}, changereport.Options{})
	if err != nil {
		t.Fatal(err)
	}
	outcomes := map[string]changereport.Change{}
	for _, change := range report.Changes {
		outcomes[change.ID] = change
	}
	// The run starts a new endpoint, so its starting setup is a change too.
	if len(outcomes) != 4 || report.Summary.Refused != 4 || report.Summary.Kept != 0 {
		t.Fatalf("changes = %+v, summary = %+v", report.Changes, report.Summary)
	}
	undone := outcomes["rollout:support-bot/"+promoted.ID]
	if undone.Outcome != changereport.OutcomeRefused || undone.Standing != changereport.StandingRolledBack || len(undone.Reason.Detail) != 1 || undone.Reason.Detail[0] != "Recorded reason: Customer reported truncated answers." || undone.UndoneAt == nil {
		t.Fatalf("rolled-back rollout = %+v", undone)
	}
	if refused := outcomes["rollout:support-bot/"+rejected.ID]; refused.Outcome != changereport.OutcomeRefused || refused.Reason.Code != "rollout_rejected" {
		t.Fatalf("rejected rollout = %+v", refused)
	}
	if setup := outcomes["run:"+campaign.ID+"/"+challenger]; setup.Outcome != changereport.OutcomeRefused || setup.Reason.Code != optimizationcampaign.FailureRegressed || setup.DecidedAt == nil {
		t.Fatalf("rejected setup = %+v", setup)
	}
	other, err := changereport.Load(ctx, s, "tenant-b", changereport.Request{}, changereport.Options{})
	if err != nil || other.Summary.Tried != 0 {
		t.Fatalf("another tenant's report = %+v, %v", other.Summary, err)
	}

	// A deleted deployment's revision keeps its state; the read says the
	// deployment is gone.
	if err = s.DeleteDeploymentForTenant(ctx, "global", "support-bot"); err != nil {
		t.Fatal(err)
	}
	if rollouts, err = s.RevisionRollouts(ctx, "global", []string{first}); err != nil || !rollouts[first].DeploymentDeleted || rollouts[first].Revision.Status != "active" {
		t.Fatalf("revision of a deleted deployment = %+v, %v", rollouts[first], err)
	}
}
