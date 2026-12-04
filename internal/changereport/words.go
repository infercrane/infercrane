package changereport

import (
	"fmt"
	"strings"
	"time"

	"github.com/infercrane/infercrane/internal/continualoptimizer"
	"github.com/infercrane/infercrane/internal/optimizationcampaign"
	"github.com/infercrane/infercrane/internal/optimizationreport"
)

var outcomeWords = map[string]string{
	OutcomeKept:               "Kept",
	OutcomeRollingOut:         "Passed its Proof, rolling out",
	OutcomeProvenNotRolledOut: "Passed its Proof, not rolled out",
	OutcomeRefused:            "Refused",
	OutcomeNotKnown:           "Not known",
}

var standingWords = map[string]string{
	StandingServing:           "Serving",
	StandingWatching:          "Serving; Release Guard's watch window is open",
	StandingReplaced:          "Served until a later rollout replaced it",
	StandingRolledOut:         "Rolled out; what serves now is not read by this report",
	StandingDeploymentDeleted: "Served until its deployment was deleted",
	StandingRolloutStarted:    "A rollout was started and has not finished",
	StandingPrimary:           "The endpoint's primary; the model it replaces is still the fallback",
	StandingCanary:            "Canary: it takes part of the endpoint's traffic",
	StandingWaiting:           "Waiting for you to roll it out",
	StandingApprovalEnded:     "The run's approval ended before a rollout",
	StandingRunCancelled:      "The run was cancelled before a rollout",
	StandingReleased:          "Its server was removed without a rollout",
	StandingRolledBack:        "Rolled back",
	StandingRollbackPending:   "Rejected after rollout; no rollback recorded yet",
	StandingNotServing:        "The endpoint sends it no traffic now",
}

// stateWords say the state of a setup still in progress.
var stateWords = map[string]string{
	optimizationcampaign.CandidateProposed:     "waiting for its turn in the run",
	optimizationcampaign.CandidateProvisioning: "its server is starting",
	optimizationcampaign.CandidateReady:        "its server is ready; measuring starts next",
	optimizationcampaign.CandidateMeasuring:    "being measured",
	optimizationcampaign.CandidateValidating:   "its answers are being checked",
	optimizationcampaign.CandidateRanked:       "being compared with the other setups",
	optimizationcampaign.CandidateGuarding:     "Release Guard is checking it",
}

// notStartedWords say the state of a setup whose run was approved and has
// not started.
const notStartedWords = "approved; the run has not started"

func plural(count int, one, many string) string {
	if count == 1 {
		return one
	}
	return many
}

// answerWords say an answer check's verdict.
var answerWords = map[string]string{
	"PASS":    "held",
	"WATCH":   "moved a little; in the watch band",
	"BLOCK":   "did not hold",
	"UNKNOWN": "not known",
}

var triggerWords = map[string]string{
	continualoptimizer.TriggerSchedule:      "a scheduled check",
	continualoptimizer.TriggerManual:        "a check someone started",
	continualoptimizer.TriggerEngineRelease: "a new engine release",
	continualoptimizer.TriggerModelRevision: "a new model revision",
	continualoptimizer.TriggerPriceChange:   "a price change",
	continualoptimizer.TriggerTrafficDrift:  "your traffic changed",
	continualoptimizer.TriggerServiceLevel:  "a limit was missed",
	continualoptimizer.TriggerFirstTraffic:  "first traffic of your own",
}

// failureWords say a recorded failure code in plain words. A code that is
// not listed is shown as recorded (codeWords), never dropped.
var failureWords = map[string]string{
	optimizationcampaign.FailureRegressed:                         "It measured worse than the current setup.",
	optimizationcampaign.FailureNoMeasurableDifference:            "It showed no measurable difference from the current setup.",
	optimizationcampaign.FailureNotConfirmed:                      "It measured better once, and the gain did not repeat on fresh servers.",
	optimizationcampaign.FailureConfirmationNotCovered:            "It measured better once, and the cost cap did not cover measuring it again on fresh servers.",
	optimizationcampaign.FailureComparisonUnavailable:             "It could not be compared reliably with the current setup.",
	optimizationcampaign.FailureErrorRateRegression:               "It failed more requests than the current setup.",
	optimizationcampaign.FailureOutputLengthRegression:            "It answered shorter than the current setup.",
	"measured_candidate_superseded":                               "Another setup in the same run measured better.",
	"measured_candidate_outside_constraints":                      "It missed a limit the run required.",
	"measured_ranking_inconclusive":                               "The measurements could not rank it.",
	"measured_ranking_unknown_decision":                           "The ranking recorded a decision this report does not know.",
	optimizationcampaign.FailureQualityRejected:                   "Its answers changed too much.",
	optimizationcampaign.FailureQualityAnswersNotShownHeld:        "Its answers were not shown to hold.",
	"quality_inconclusive":                                        "The answer check could not decide.",
	optimizationcampaign.FailureMigrationQualityInconclusive:      "The answer check against the baseline could not decide.",
	optimizationcampaign.FailureQualityReferenceUnavailable:       "There were no reference answers to compare its answers with.",
	optimizationcampaign.FailureQualityReferenceUnanswered:        "The reference gave no answer text to compare its answers with.",
	optimizationcampaign.FailureQualityReferenceRateLimited:       "The closed API rate-limited the answer check, so its answers were not checked.",
	optimizationcampaign.FailureQualityReferenceRateLimitWait:     "The closed API asked the answer check to wait longer than it waits, so its answers were not checked.",
	optimizationcampaign.FailureQualityReferenceCredentialRefused: "The closed API refused the stored key, so its answers were not checked.",
	optimizationcampaign.FailureQualityModelChangeNeedsTaskSet:    "A model change needs a task set to check answers, and the run had none.",
	optimizationcampaign.FailureQualityModelChangeTaskSetTooSmall: "The task set was too small to check a model change.",
	"release_guard_rejected":                                      "Release Guard rejected it.",
	"release_guard_inconclusive":                                  "Release Guard had too little evidence to decide.",
	"release_guard_unknown_decision":                              "Release Guard recorded a decision this report does not know.",
	optimizationcampaign.FailureAgentRolloutRolledBack:            "It was rolled out, and Release Guard rolled it back during the watch window.",
	"approval_expired":                                            "The run's approval ended before it was decided.",
	"optimization_approval_expired":                               "The run's approval ended before it was decided.",
	"approval_expired_before_activation":                          "The run's approval ended before it was rolled out.",
	"execution_cancelled":                                         "The run was cancelled before it was decided.",
	optimizationcampaign.FailureMachineLostRepeatedly:             "Its server was lost too often to finish measuring.",
	optimizationcampaign.FailureReplacementNotCovered:             "Its server was lost, and the cost cap did not cover a replacement.",
	optimizationcampaign.FailureMachineReplacementFailed:          "Its server was lost, and the replacement did not start.",
	optimizationcampaign.FailureMeasurementInterrupted:            "Measuring stopped too often to finish.",
	optimizationcampaign.FailureControlLost:                       "The current setup's server was lost, so nothing could be compared.",
	optimizationcampaign.FailureAgentSetupNotPlainServer:          "The agent starts plain servers only, and this setup is another kind of server.",
	optimizationcampaign.FailureAgentSetupUnsupported:             "The agent cannot start this setup yet.",
	optimizationcampaign.FailureAgentReplayUnsupported:            "The agent cannot replay captured traffic yet.",
	optimizationcampaign.FailureAgentWindowFailed:                 "The agent's measurement window failed.",
	optimizationcampaign.FailureAgentAnswerCheck:                  "The agent's answer check failed to run.",
}

const refusedWithoutCode = "The run rejected it, and no reason code is recorded."

var undecidedWithoutCode = map[string]string{
	optimizationcampaign.CandidateInconclusive: "The run could not decide, and no reason code is recorded.",
	optimizationcampaign.CandidateFailed:       "It failed before the run could decide, and no reason code is recorded.",
	optimizationcampaign.CandidateCancelled:    "The run was cancelled before it was decided.",
}

// failureReason states a setup's recorded failure code in plain words and
// adds what the run report recorded with it: its own reason, the guards that
// held the setup back, and the answer check when it decided.
func failureReason(result optimizationreport.CandidateResult, withoutCode string) Reason {
	reason := Reason{Code: result.FailureCode, Text: failureWords[result.FailureCode]}
	switch {
	case result.FailureCode == "":
		reason.Code, reason.Text = "no_reason_recorded", withoutCode
	case reason.Text == "":
		reason.Text = "Recorded reason: " + codeWords(result.FailureCode) + "."
	}
	if recorded := strings.TrimSpace(result.Reason); recorded != "" {
		reason.Detail = append(reason.Detail, sentence(recorded))
	}
	for _, guard := range result.Guards {
		if recorded := strings.TrimSpace(guard.Reason); recorded != "" {
			reason.Detail = append(reason.Detail, sentence(recorded))
		}
	}
	if strings.HasPrefix(result.FailureCode, "quality_") && result.AnswerCheck != nil && strings.TrimSpace(result.AnswerCheck.Reason) != "" {
		reason.Detail = append(reason.Detail, "Answer check: "+sentence(result.AnswerCheck.Reason))
	}
	return reason
}

// codeWords shows a recorded code as words.
func codeWords(code string) string {
	return strings.TrimSpace(strings.ReplaceAll(code, "_", " "))
}

// sentence starts recorded text with a capital and ends it with a full stop.
func sentence(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	runes := []rune(text)
	// A leading word such as p95 or vLLM keeps its own spelling.
	if first := runes[0]; first >= 'a' && first <= 'z' && (len(runes) == 1 || runes[1] == ' ' || runes[1] >= 'a' && runes[1] <= 'z') {
		runes[0] = first - 'a' + 'A'
	}
	text = string(runes)
	if last := text[len(text)-1]; last != '.' && last != '!' && last != '?' {
		text += "."
	}
	return text
}

// headline states the counts in words: no adjective, no percentage, no
// saving. On a truncated report it says first that the counts cover only
// the newest part of the window, and from when.
func headline(summary Summary, coveredSince *time.Time) string {
	text := "No change was tried in this window."
	if summary.Tried > 0 {
		kept := "kept"
		if summary.KeptWithoutAcceptance > 0 {
			kept = fmt.Sprintf("kept (%d without Release Guard's acceptance)", summary.KeptWithoutAcceptance)
		}
		var parts []string
		for _, part := range []struct {
			count int
			words string
		}{
			{summary.Kept, kept},
			{summary.RollingOut, "rolling out"},
			{summary.ProvenNotRolledOut, "passed its Proof and not rolled out"},
			{summary.Refused, "refused"},
			{summary.NotKnown, "not known"},
		} {
			if part.count > 0 {
				parts = append(parts, fmt.Sprintf("%d %s", part.count, part.words))
			}
		}
		text = fmt.Sprintf("%d tried: %s.", summary.Tried, strings.Join(parts, ", "))
	}
	if summary.InProgress > 0 {
		text += fmt.Sprintf(" %d in progress.", summary.InProgress)
	}
	if coveredSince != nil {
		if summary.Tried == 0 {
			text = "No change is in the part of the window this report read."
		}
		text = "Only the newest part of this window, since " + coveredSince.UTC().Format(stampLayout) + ": the window holds more than one report reads. " + text + " Narrow the window to see the rest."
	}
	return text
}
