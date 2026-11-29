package optimizationreport

import (
	"encoding/json"
	"fmt"
	"math"

	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/optimizationcampaign"
	"github.com/infercrane/infercrane/internal/qualitycheck"
	"github.com/infercrane/infercrane/internal/qualityevidence"
	"github.com/infercrane/infercrane/internal/releaseguard"
)

// answerCheck is one setup's own answer check, read from the evidence row it
// recorded with the same rules the run applied when it gated the setup. It is
// nil while the setup has not reached its check. current is set for a
// migration campaign, whose signed verdicts decide a finished setup's check.
func answerCheck(run domain.OptimizationCandidateRun, quality map[string]domain.QualityEvidence, current *CurrentAPIEvidence) *AnswerCheck {
	if run.QualityEvidenceID != "" {
		if row, found := quality[run.QualityEvidenceID]; current != nil || (found && row.Evaluator == qualitycheck.GradedEvaluator) {
			return migrationAnswerCheck(run, row, found, current)
		}
	}
	check := &AnswerCheck{Verdict: releaseguard.QualityUnknown}
	if run.QualityEvidenceID == "" {
		switch {
		case run.FailureCode == optimizationcampaign.FailureQualityRejected:
			check.Verdict, check.Reason = releaseguard.QualityBlock, "the answer check blocked this setup"
		case run.FailureCode == optimizationcampaign.FailureQualityReferenceUnavailable:
			check.Reason = "no serving reference to compare answers with, so this setup's answers were not checked"
		case run.FailureCode == optimizationcampaign.FailureQualityReferenceUnanswered:
			check.Reason = "the reference gave no answer text to some prompts, so this setup's answers were not checked"
		case run.FailureCode == optimizationcampaign.FailureQualityReferenceRateLimited:
			check.Reason = "the closed API still answered HTTP 429 (rate limited) after the check's retries, so this setup's answers were not checked; raise the key's rate limit and start a new run"
		case run.FailureCode == optimizationcampaign.FailureQualityReferenceRateLimitWait:
			check.Reason = "the closed API answered HTTP 429 asking for a longer wait than the check waits, so that prompt was not sent again and this setup's answers were not checked; start a new run once the key's rate limit has reset"
		case run.FailureCode == optimizationcampaign.FailureQualityReferenceCredentialRefused:
			check.Reason = "the closed API refused the stored key (HTTP 401 or 403), so this setup's answers were not checked; connect the endpoint again with a key it accepts and start a new run"
		case answerCheckAhead(run.State):
			return nil
		case run.State == optimizationcampaign.CandidateValidating:
			check.Reason = "the answer check is still running"
		default:
			check.Reason = "the answer check did not run for this setup"
		}
		return check
	}
	check.EvidenceID = run.QualityEvidenceID
	row, found := quality[run.QualityEvidenceID]
	if !found {
		check.Reason = "its answer check record could not be found"
		if run.FailureCode == optimizationcampaign.FailureQualityRejected {
			check.Verdict, check.Reason = releaseguard.QualityBlock, "the answer check blocked this setup"
		}
		return check
	}
	score := row.Score
	check.Score, check.Suite, check.Prompts = &score, row.Suite, row.SampleCount
	check.Source = row.Source
	if check.Source == "" {
		check.Source = domain.QualityEvidenceSourceCustomer
	}
	if check.Source == domain.QualityEvidenceSourceCustomer {
		check.Verdict, check.Reason = releaseguard.QualityPass, fmt.Sprintf("the signed eval %s passed with score %.2f", row.Suite, row.Score)
		if !row.Passed {
			check.Verdict, check.Reason = releaseguard.QualityBlock, fmt.Sprintf("the signed eval %s failed with score %.2f", row.Suite, row.Score)
		}
		return check
	}
	watch, block := qualitycheck.WatchRegressionPercent, qualitycheck.BlockRegressionPercent
	check.WatchThresholdPercent, check.BlockThresholdPercent = &watch, &block
	if row.ReferenceRevisionID != "" && row.ReferenceRevisionID == run.RevisionID {
		check.Verdict, check.Reference = releaseguard.QualityPass, true
		check.Reason = fmt.Sprintf("its answers to the %d prompts are the reference the other setups are compared with", row.SampleCount)
		return check
	}
	eval := qualitycheck.VerdictForScore(row.Score)
	if eval.RegressionPercent != nil {
		drop := math.Round(*eval.RegressionPercent*10) / 10
		check.RegressionPercent = &drop
	}
	var distribution qualityevidence.Distribution
	if json.Unmarshal([]byte(row.DistributionJSON), &distribution) == nil && distribution.ToolCalls != nil {
		check.ToolCallCases, check.ToolCallsBroken = distribution.ToolCalls.Cases, distribution.ToolCalls.Broken
	}
	matched := fmt.Sprintf("answers matched the reference %.0f%% across %d prompts", row.Score*100, row.SampleCount)
	switch {
	case check.ToolCallsBroken > 0:
		check.Verdict = releaseguard.QualityBlock
		check.Reason = fmt.Sprintf("%s; it broke %d of %d tool calls the reference made correctly", matched, check.ToolCallsBroken, check.ToolCallCases)
	case !row.Passed || eval.Verdict == releaseguard.QualityBlock:
		check.Verdict = releaseguard.QualityBlock
		check.Reason = fmt.Sprintf("%s; more than %.0f%% different blocks a setup", matched, block)
	case eval.Verdict == releaseguard.QualityWatch:
		check.Verdict = releaseguard.QualityWatch
		check.Reason = fmt.Sprintf("%s, inside the %.0f%% to %.0f%% watch band", matched, watch, block)
	default:
		check.Verdict, check.Reason = releaseguard.QualityPass, matched
	}
	return check
}

// migrationAnswerCheck is a migration setup's answer check, read as the run's
// quality step reads it. Only the signed verdict recorded for its run and
// revision says PASS, BLOCK or UNKNOWN; the row's score and passed flag never
// do, and without a recorded verdict the check is unknown. The row, when
// found, adds what was measured: a graded row's share of graded prompts right
// (not agreement with a reference, so no agreement thresholds), or the
// customer's evaluator score.
func migrationAnswerCheck(run domain.OptimizationCandidateRun, row domain.QualityEvidence, found bool, current *CurrentAPIEvidence) *AnswerCheck {
	check := &AnswerCheck{Verdict: releaseguard.QualityUnknown, EvidenceID: run.QualityEvidenceID}
	measured := ""
	if found {
		score := row.Score
		check.Score, check.Suite, check.Prompts, check.Source = &score, row.Suite, row.SampleCount, row.Source
		if check.Source == "" {
			check.Source = domain.QualityEvidenceSourceCustomer
		}
		if row.Evaluator == qualitycheck.GradedEvaluator {
			measured = fmt.Sprintf("%.1f%% of %d graded prompts right; ", row.Score*100, row.SampleCount)
		} else {
			measured = fmt.Sprintf("the signed eval %s scored %.2f; ", row.Suite, row.Score)
		}
	}
	var verdict *domain.MigrationQualityVerdict
	if current != nil {
		for index := range current.Verdicts {
			if candidate := current.Verdicts[index]; candidate.CandidateRunID == run.ID && candidate.RevisionID == run.RevisionID {
				verdict = &candidate
				break
			}
		}
	}
	if verdict == nil {
		check.Reason = measured + "no signed verdict is recorded for this setup's revision, so whether its answers hold against the baseline is not known"
		return check
	}
	margin := "the margin"
	if verdict.MarginPercent > 0 {
		margin = fmt.Sprintf("the %g%% margin", verdict.MarginPercent)
	}
	switch verdict.Verdict {
	case releaseguard.QualityPass:
		check.Verdict, check.Reason = releaseguard.QualityPass, measured+"PASS against the baseline: the upper bound of the drop is within "+margin
	case releaseguard.QualityBlock:
		check.Verdict, check.Reason = releaseguard.QualityBlock, measured+"BLOCK against the baseline: the lower bound of the drop is above "+margin+", or the setup failed its suite"
	default:
		check.Reason = measured + fmt.Sprintf("UNKNOWN against the baseline (%s): too few prompts, or the interval of the drop straddles %s", verdict.Code, margin)
	}
	return check
}

// answerCheckAhead is a setup that has not been measured yet, so its answer
// check has not started.
func answerCheckAhead(state string) bool {
	switch state {
	case optimizationcampaign.CandidateProposed, optimizationcampaign.CandidateProvisioning, optimizationcampaign.CandidateReady, optimizationcampaign.CandidateMeasuring:
		return true
	}
	return false
}

// confirmation is the objective comparison of the second window, measured on
// fresh servers, or nil when the setup has none or it was not valid.
func confirmation(measured *optimizationcampaign.MeasuredEvidence, metric string) *Comparison {
	if measured == nil || measured.Confirmation == nil || measured.Confirmation.Control.Role != optimizationcampaign.ControlRoleBracketed {
		return nil
	}
	comparison, found := measured.Confirmation.Comparison[metric]
	if !found {
		return nil
	}
	return &Comparison{Metric: metric, ChangePercent: comparison.Delta * 100, NoiseFloorPercent: comparison.NoiseFloor * 100, Decision: comparison.Decision}
}
