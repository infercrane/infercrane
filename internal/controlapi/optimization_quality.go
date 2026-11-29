package controlapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"

	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/optimizationcampaign"
	"github.com/infercrane/infercrane/internal/optimizer"
	"github.com/infercrane/infercrane/internal/qualitycheck"
	"github.com/infercrane/infercrane/internal/qualityevidence"
	"github.com/infercrane/infercrane/internal/releaseguard"
)

type qualityEvalSetStore interface {
	RecordQualityEvalSet(context.Context, string, string, []byte) (domain.QualityEvalSet, bool, error)
	QualityEvalSet(context.Context, string, string) (domain.QualityEvalSet, error)
	DeleteQualityEvalSet(context.Context, string, string) error
}

type qualityEvidenceLookupStore interface {
	QualityEvidenceByIDs(context.Context, string, []string) (map[string]domain.QualityEvidence, error)
}

type migrationVerdictLookupStore interface {
	MigrationVerdictsForCampaign(context.Context, string, string) ([]domain.MigrationQualityVerdict, error)
}

// Quality step states for one candidate, as the run page and CLI show them.
const (
	qualityStatePending           = "pending"
	qualityStateChecking          = "checking"
	qualityStateWaitingForEvalSet = "waiting_for_eval_set"
	qualityStateWaitingEvidence   = "waiting_for_evidence"
	qualityStatePassed            = "passed"
	qualityStateWatch             = "watch"
	qualityStateBlocked           = "blocked"
	qualityStateInconclusive      = "inconclusive"
	qualityStateNotRun            = "not_run"
)

// candidateQualityView is the quality step of one candidate, derived from
// persisted state only: the candidate, the campaign's quality choice, the
// evidence row it selected, and whether the named eval set is uploaded.
type candidateQualityView struct {
	State string `json:"state"`
	// Check is builtin or customer_evidence, as the campaign asked.
	Check string `json:"check"`
	// Source names who produced the deciding evidence: infercrane or customer.
	Source       string `json:"source,omitempty"`
	Role         string `json:"role,omitempty"`
	Suite        string `json:"suite,omitempty"`
	SuiteVersion string `json:"suite_version,omitempty"`
	// Evaluator names what scored the deciding evidence: infercrane-builtin
	// (answer agreement with the reference), infercrane-task (a task score
	// item by item), infercrane-graded, or the customer's evaluator.
	Evaluator           string   `json:"evaluator,omitempty"`
	EvalSet             string   `json:"eval_set,omitempty"`
	PromptCount         int      `json:"prompt_count,omitempty"`
	Score               *float64 `json:"score,omitempty"`
	RegressionPercent   *float64 `json:"regression_percent,omitempty"`
	WatchLimitPercent   *float64 `json:"watch_limit_percent,omitempty"`
	BlockLimitPercent   *float64 `json:"block_limit_percent,omitempty"`
	ReferenceRevisionID string   `json:"reference_revision_id,omitempty"`
	EvidenceID          string   `json:"evidence_id,omitempty"`
	// ToolCalls is the built-in check's score over cases that declare tools.
	ToolCalls *qualityevidence.ToolCallScores `json:"tool_calls,omitempty"`
	// Divergence is the built-in check's KL divergence of a precision change
	// from the reference on forced decoding. Evidence only: it decides nothing.
	Divergence *qualityevidence.Divergence `json:"divergence,omitempty"`
	Reason     string                      `json:"reason"`
	Command    string                      `json:"command,omitempty"`
}

// campaignQualityInputs is what candidateQuality needs beyond the campaign.
// A nil evidence map means rows were not loaded, so verdict details are
// omitted rather than guessed.
type campaignQualityInputs struct {
	evidence        map[string]domain.QualityEvidence
	evalSetUploaded *bool
	// migration is set for a migration campaign, whose signed verdicts alone
	// decide a finished candidate's step. verdicts is nil when they were not
	// read: no verdict is then assumed, and the step reads as not known.
	migration bool
	verdicts  []domain.MigrationQualityVerdict
}

// verdictFor is the newest signed verdict for the candidate's run and
// revision.
func (inputs campaignQualityInputs) verdictFor(candidate domain.OptimizationCandidateRun) (domain.MigrationQualityVerdict, bool) {
	for _, verdict := range inputs.verdicts {
		if verdict.CandidateRunID == candidate.ID && verdict.RevisionID == candidate.RevisionID {
			return verdict, true
		}
	}
	return domain.MigrationQualityVerdict{}, false
}

// campaignQualityInputs reads, in one query, the evidence every listed
// candidate selected, and checks each named eval set once. A failed read
// leaves those details out of the response instead of failing it.
func (a API) campaignQualityInputs(ctx context.Context, tenant string, campaigns ...domain.OptimizationCampaign) map[string]campaignQualityInputs {
	out := make(map[string]campaignQualityInputs, len(campaigns))
	var evidence map[string]domain.QualityEvidence
	if store, ok := a.Store.(qualityEvidenceLookupStore); ok {
		ids := make([]string, 0)
		for _, campaign := range campaigns {
			for _, candidate := range campaign.Candidates {
				ids = append(ids, candidate.QualityEvidenceID)
			}
		}
		if rows, err := store.QualityEvidenceByIDs(ctx, tenant, ids); err == nil {
			evidence = rows
		}
	}
	uploaded := map[string]*bool{}
	for _, campaign := range campaigns {
		inputs := campaignQualityInputs{evidence: evidence}
		digest := optimizationcampaign.QualityEvalSetDigest(campaign)
		if store, ok := a.Store.(qualityEvalSetStore); ok && digest != "" && campaignValidating(campaign) {
			if _, known := uploaded[digest]; !known {
				_, err := store.QualityEvalSet(ctx, tenant, digest)
				if err == nil || errors.Is(err, domain.ErrNotFound) {
					present := err == nil
					uploaded[digest] = &present
				} else {
					uploaded[digest] = nil
				}
			}
			inputs.evalSetUploaded = uploaded[digest]
		}
		if inputs.migration = migrationCampaign(campaign); inputs.migration && campaignJudged(campaign) {
			if store, ok := a.Store.(migrationVerdictLookupStore); ok {
				if rows, err := store.MigrationVerdictsForCampaign(ctx, tenant, campaign.ID); err == nil {
					inputs.verdicts = append([]domain.MigrationQualityVerdict{}, rows...)
				}
			}
		}
		out[campaign.ID] = inputs
	}
	return out
}

func migrationCampaign(campaign domain.OptimizationCampaign) bool {
	var proposal optimizer.Proposal
	return json.Unmarshal([]byte(campaign.ProposalJSON), &proposal) == nil && proposal.Input.Migration != nil
}

// campaignJudged reports whether any candidate's check ended with evidence,
// the only steps a verdict can decide.
func campaignJudged(campaign domain.OptimizationCampaign) bool {
	for _, candidate := range campaign.Candidates {
		if candidate.QualityEvidenceID != "" {
			return true
		}
	}
	return false
}

func campaignValidating(campaign domain.OptimizationCampaign) bool {
	for _, candidate := range campaign.Candidates {
		if candidate.State == optimizationcampaign.CandidateValidating {
			return true
		}
	}
	return false
}

func candidateQuality(campaign domain.OptimizationCampaign, candidate domain.OptimizationCandidateRun, inputs campaignQualityInputs) candidateQualityView {
	view := candidateQualityView{Check: "builtin", EvalSet: optimizationcampaign.QualityEvalSetDigest(campaign)}
	if optimizationcampaign.QualityWaitsForCustomer(campaign) {
		view.Check = "customer_evidence"
	}
	if view.Check == "builtin" && view.EvalSet == "" {
		set := qualitycheck.Default()
		view.Suite, view.SuiteVersion, view.PromptCount = set.Name, set.SuiteVersion(), len(set.Prompts)
	}
	if candidate.QualityEvidenceID != "" {
		row, loaded := inputs.evidence[candidate.QualityEvidenceID]
		if inputs.migration || (loaded && row.Evaluator == qualitycheck.GradedEvaluator) {
			return migrationQuality(view, candidate, inputs)
		}
		if loaded {
			return evidenceQuality(view, candidate, row)
		}
		// The deciding evidence was not read for this response, so only the
		// candidate's own record says how the step ended.
		view.EvidenceID = candidate.QualityEvidenceID
		switch candidate.FailureCode {
		case optimizationcampaign.FailureQualityRejected:
			view.State, view.Reason = qualityStateBlocked, "The answer check blocked this setup."
		case optimizationcampaign.FailureQualityAnswersNotShownHeld:
			view.State, view.Reason = qualityStateInconclusive, "The answer check could not show this setup's answers held, so it is not promoted."
		default:
			view.State, view.Reason = qualityStatePassed, "The answer check passed."
		}
		return view
	}
	switch {
	case candidate.FailureCode == optimizationcampaign.FailureQualityReferenceUnavailable:
		view.State = qualityStateInconclusive
		view.Reason = "No serving reference to compare answers with, so this setup's answers could not be checked."
	case candidate.FailureCode == optimizationcampaign.FailureQualityReferenceUnanswered:
		view.State = qualityStateInconclusive
		view.Reason = "The reference gave no answer text to some prompts within the token limit, so this setup's answers could not be checked. Reasoning does not count as an answer. Use an eval set with a larger max_tokens."
	case candidate.FailureCode == optimizationcampaign.FailureQualityReferenceRateLimited:
		view.State = qualityStateInconclusive
		view.Reason = fmt.Sprintf("The closed API still answered HTTP 429 (rate limited) after each refused prompt was sent %d times, waiting its Retry-After or 5, 20 and 60 seconds between tries, so this setup's answers could not be checked. Raise the rate limit of the key you connected the endpoint with to allow %d requests at once, then start a new run.", qualitycheck.RateLimitTries, qualitycheck.ClosedAPIAtOnce)
	case candidate.FailureCode == optimizationcampaign.FailureQualityReferenceRateLimitWait:
		view.State = qualityStateInconclusive
		view.Reason = "The closed API answered HTTP 429 (rate limited) asking for a wait longer than the 60 seconds the check waits, so that prompt was not sent again and this setup's answers could not be checked. Start a new run once the key's rate limit has reset."
	case candidate.FailureCode == optimizationcampaign.FailureQualityReferenceCredentialRefused:
		view.State = qualityStateInconclusive
		view.Reason = "The closed API refused the stored key (HTTP 401 or 403), so this setup's answers could not be checked. Connect the endpoint again with a key it accepts (--token-env), then start a new run."
	case candidate.State == optimizationcampaign.CandidateValidating && view.Check == "customer_evidence":
		view.State = qualityStateWaitingEvidence
		view.Reason = "Waiting for your signed evaluation of this setup."
		view.Command = customerEvidenceCommand(candidate)
	case candidate.State == optimizationcampaign.CandidateValidating && inputs.evalSetUploaded != nil && !*inputs.evalSetUploaded:
		view.State = qualityStateWaitingForEvalSet
		view.Reason = "Waiting for your eval set " + view.EvalSet + ". Upload the file whose digest matches it."
		view.Command = "infercrane evaluation set upload ./eval-set.json"
	case candidate.State == optimizationcampaign.CandidateValidating:
		view.State = qualityStateChecking
		view.Reason = "Asking this setup and the reference the same prompts and comparing the answers."
		if view.PromptCount > 0 {
			view.Reason = fmt.Sprintf("Asking this setup and the reference the same %d prompts and comparing the answers.", view.PromptCount)
		}
	case qualityStepAhead(candidate.State):
		view.State, view.Reason = qualityStatePending, "Runs after this setup is measured."
	default:
		view.State, view.Reason = qualityStateNotRun, "The answer check did not run for this setup."
	}
	return view
}

func evidenceQuality(view candidateQualityView, candidate domain.OptimizationCandidateRun, row domain.QualityEvidence) candidateQualityView {
	score := row.Score
	view.EvidenceID, view.Source, view.Score = row.ID, row.Source, &score
	view.Suite, view.SuiteVersion, view.PromptCount, view.Evaluator = row.Suite, row.SuiteVersion, row.SampleCount, row.Evaluator
	if view.Source == "" {
		view.Source = domain.QualityEvidenceSourceCustomer
	}
	if view.Source == domain.QualityEvidenceSourceCustomer {
		view.Role = "candidate"
		if row.Passed {
			view.State, view.Reason = qualityStatePassed, fmt.Sprintf("Your signed evaluation %s passed with score %.2f.", row.Suite, row.Score)
		} else {
			view.State, view.Reason = qualityStateBlocked, fmt.Sprintf("Your signed evaluation %s failed with score %.2f.", row.Suite, row.Score)
		}
		return view
	}
	view.ReferenceRevisionID = row.ReferenceRevisionID
	var distribution qualityevidence.Distribution
	if json.Unmarshal([]byte(row.DistributionJSON), &distribution) == nil {
		view.ToolCalls, view.Divergence = distribution.ToolCalls, distribution.Divergence
	}
	watch, block := qualitycheck.WatchRegressionPercent, qualitycheck.BlockRegressionPercent
	view.WatchLimitPercent, view.BlockLimitPercent = &watch, &block
	if row.ReferenceRevisionID != "" && row.ReferenceRevisionID == candidate.RevisionID {
		view.Role, view.State = "reference", qualityStatePassed
		view.Reason = fmt.Sprintf("This setup's answers to the %d prompts are the reference the other setups are compared with.", row.SampleCount)
		return view
	}
	view.Role = "candidate"
	if row.Evaluator == qualitycheck.TaskEvaluator {
		// A task set's score is the share of items right, judged against the
		// reference's own share item by item; the check's verdict is Passed.
		view.WatchLimitPercent, view.BlockLimitPercent = nil, nil
		right := fmt.Sprintf("%.1f%% of %d task items right", row.Score*100, row.SampleCount)
		servers := "one server each"
		if distribution.TaskServers > 1 {
			servers = fmt.Sprintf("%d servers each", distribution.TaskServers)
		}
		// A setup that changes answers is read by the stricter rule
		// (qualitycheck.RequireHeld), and its row says which rule it was.
		held := distribution.TaskRule == qualitycheck.RuleHeld
		switch {
		case row.Passed && held:
			view.State, view.Reason = qualityStatePassed, right+", answers held within 1 point of the reference (the 95% interval of the paired difference starts above −1 point, or the setup did better), as a setup that changes answers must show."
		case row.Passed:
			view.State, view.Reason = qualityStatePassed, right+", not measurably worse than the reference (95% interval of the paired difference within 3 points, or better)."
		case distribution.TaskVerdict == qualitycheck.CodeTaskNotShownHeld:
			view.State, view.Reason = qualityStateInconclusive, right+": answers not shown to hold within 1 point of the reference on "+servers+". A setup that changes answers is not promoted until they are, whatever its speed."
		case held:
			view.State, view.Reason = qualityStateBlocked, right+": worse than the reference (the whole 95% interval of the paired difference is below zero)."
		default:
			view.State, view.Reason = qualityStateBlocked, right+": worse than the reference, or the 95% interval of the paired difference reaches past 3 points. Either blocks a setup that can change answers."
		}
		return view
	}
	eval := qualitycheck.VerdictForScore(row.Score)
	if eval.RegressionPercent != nil {
		drop := math.Round(*eval.RegressionPercent*10) / 10
		view.RegressionPercent = &drop
	}
	matched := fmt.Sprintf("Answers matched the reference %.0f%% across %d prompts", row.Score*100, row.SampleCount)
	if calls := view.ToolCalls; calls != nil {
		matched += fmt.Sprintf("; tool calls matched %.0f%% across %d", calls.Score*100, calls.Cases)
	}
	switch {
	case view.ToolCalls != nil && view.ToolCalls.Broken > 0:
		view.State = qualityStateBlocked
		view.Reason = fmt.Sprintf("%s. This setup broke %d of %d tool calls the reference made correctly (%s). A broken tool call blocks a setup.", matched, view.ToolCalls.Broken, view.ToolCalls.Cases, toolCallFailureWords(view.ToolCalls.Candidate))
	case !row.Passed || eval.Verdict == releaseguard.QualityBlock:
		view.State, view.Reason = qualityStateBlocked, fmt.Sprintf("%s. More than %.0f%% different blocks a setup.", matched, block)
	case eval.Verdict == releaseguard.QualityWatch:
		view.State, view.Reason = qualityStateWatch, fmt.Sprintf("%s, inside the %.0f%% to %.0f%% watch band. Review the answers before rolling out.", matched, watch, block)
	default:
		view.State, view.Reason = qualityStatePassed, matched+"."
	}
	return view
}

// migrationQuality is a migration candidate's step once its check ended.
// Only the signed verdict recorded for its run and revision says PASS, BLOCK
// or UNKNOWN; the evidence row's score and passed flag never do. Without a
// recorded verdict, or when the verdicts were not read, the step is not
// known. The row, when read, adds what was measured: a graded row's share of
// graded prompts right (not agreement with a reference, so the agreement
// limits do not apply), or your own evaluator's score.
func migrationQuality(view candidateQualityView, candidate domain.OptimizationCandidateRun, inputs campaignQualityInputs) candidateQualityView {
	view.EvidenceID, view.Role = candidate.QualityEvidenceID, "candidate"
	measured := ""
	if row, loaded := inputs.evidence[candidate.QualityEvidenceID]; loaded {
		score := row.Score
		view.Source, view.Score, view.ReferenceRevisionID = row.Source, &score, row.ReferenceRevisionID
		view.Suite, view.SuiteVersion, view.PromptCount, view.Evaluator = row.Suite, row.SuiteVersion, row.SampleCount, row.Evaluator
		if view.Source == "" {
			view.Source = domain.QualityEvidenceSourceCustomer
		}
		if row.Evaluator == qualitycheck.GradedEvaluator {
			measured = fmt.Sprintf("%.1f%% of %d graded prompts right. ", row.Score*100, row.SampleCount)
		} else {
			measured = fmt.Sprintf("Your signed evaluation %s scored %.2f. ", row.Suite, row.Score)
		}
	}
	verdict, recorded := inputs.verdictFor(candidate)
	switch {
	case inputs.verdicts == nil:
		view.State, view.Reason = qualityStateInconclusive, measured+"The run's signed verdicts were not read for this response, so whether this setup's answers hold against the baseline is not known here. infercrane migrate verdicts "+candidate.CampaignID+" lists them."
	case !recorded:
		view.State, view.Reason = qualityStateInconclusive, measured+"No signed verdict is recorded for this setup's revision, so whether its answers hold against the baseline is not known."
	case verdict.Verdict == releaseguard.QualityPass:
		view.State, view.Reason = qualityStatePassed, measured+fmt.Sprintf("PASS against the baseline: the upper bound of the drop is within the %g%% margin.", verdict.MarginPercent)
	case verdict.Verdict == releaseguard.QualityBlock:
		view.State, view.Reason = qualityStateBlocked, measured+fmt.Sprintf("BLOCK against the baseline: the lower bound of the drop is above the %g%% margin, or the setup failed its suite.", verdict.MarginPercent)
	default:
		view.State, view.Reason = qualityStateInconclusive, measured+fmt.Sprintf("UNKNOWN against the baseline (%s): too few prompts, or the interval of the drop straddles the %g%% margin. A setup without a PASS verdict cannot be switched to.", verdict.Code, verdict.MarginPercent)
	}
	return view
}

// toolCallFailureWords names the kinds of failed calls with their case
// counts, for example "missing call 1, arguments that break the schema 2".
func toolCallFailureWords(failures qualityevidence.ToolCallFailures) string {
	var parts []string
	for _, kind := range []struct {
		count int
		words string
	}{
		{failures.MissingCall, "missing call"}, {failures.WrongFunction, "wrong or undeclared function"},
		{failures.MalformedArguments, "arguments that are not JSON"}, {failures.SchemaInvalid, "arguments that break the schema"},
		{failures.ExtraCalls, "extra call"}, {failures.UnexpectedCall, "call where the reference made none"},
	} {
		if kind.count > 0 {
			parts = append(parts, fmt.Sprintf("%s %d", kind.words, kind.count))
		}
	}
	return strings.Join(parts, ", ")
}

func qualityStepAhead(state string) bool {
	switch state {
	case optimizationcampaign.CandidateProposed, optimizationcampaign.CandidateProvisioning, optimizationcampaign.CandidateReady, optimizationcampaign.CandidateMeasuring:
		return true
	}
	return false
}

// customerEvidenceCommand is the exact command that signs and attaches an
// evaluator result for this candidate's revision.
func customerEvidenceCommand(candidate domain.OptimizationCandidateRun) string {
	deployment, revision := candidate.DeploymentName, candidate.RevisionID
	if deployment == "" {
		deployment = "DEPLOYMENT"
	}
	if revision == "" {
		revision = "REVISION_ID"
	}
	return "infercrane evaluation ingest " + deployment + " " + revision + " --result ./evaluator-result.json --key ./quality-evidence.key --file ./quality-evidence.json --attach"
}

func qualityEvalSetResponse(set domain.QualityEvalSet) map[string]any {
	return map[string]any{"digest": set.Digest, "name": set.Name, "version": set.Version, "prompt_count": set.PromptCount, "created_at": set.CreatedAt}
}

func (a API) uploadQualityEvalSet(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(qualityEvalSetStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "eval set storage is not configured")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, qualitycheck.MaxEvalSetBytes))
	if err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, "eval_set_too_large", fmt.Sprintf("eval set must be at most %d KiB", qualitycheck.MaxEvalSetBytes>>10))
		return
	}
	if _, err = qualitycheck.DecodeEvalSet(body); err != nil {
		writeError(w, http.StatusUnprocessableEntity, "invalid_eval_set", err.Error())
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	set, created, err := store.RecordQualityEvalSet(r.Context(), actor.TenantID, actor.Name, body)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "eval set could not be stored")
		return
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "quality_eval_set.upload", ResourceType: "quality_eval_set", ResourceName: set.Digest, Outcome: "succeeded"})
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, map[string]any{"eval_set": qualityEvalSetResponse(set), "created": created})
}

func (a API) qualityEvalSet(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(qualityEvalSetStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "eval set storage is not configured")
		return
	}
	digest := strings.TrimSpace(r.PathValue("digest"))
	if !qualitycheck.ValidDigest(digest) {
		writeError(w, http.StatusBadRequest, "invalid_digest", "eval set digest must be sha256:<64 lowercase hex characters>")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	set, err := store.QualityEvalSet(r.Context(), actor.TenantID, digest)
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "eval set was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "eval set could not be loaded")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"eval_set": qualityEvalSetResponse(set)})
}

func (a API) deleteQualityEvalSet(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(qualityEvalSetStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "eval set storage is not configured")
		return
	}
	digest := strings.TrimSpace(r.PathValue("digest"))
	if !qualitycheck.ValidDigest(digest) {
		writeError(w, http.StatusBadRequest, "invalid_digest", "eval set digest must be sha256:<64 lowercase hex characters>")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	err := store.DeleteQualityEvalSet(r.Context(), actor.TenantID, digest)
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "eval set was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "eval set could not be deleted")
		return
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "quality_eval_set.delete", ResourceType: "quality_eval_set", ResourceName: digest, Outcome: "succeeded"})
	w.WriteHeader(http.StatusNoContent)
}

// validModelChangeTaskSet checks that a model-change upgrade Proof names an
// uploaded task set large enough to resolve its rule: the replacement model's
// answers are judged on it, by the rule for a setup that changes answers.
func (a API) validModelChangeTaskSet(w http.ResponseWriter, r *http.Request, tenant, digest string) bool {
	store, ok := a.Store.(qualityEvalSetStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "eval set storage is not configured")
		return false
	}
	stored, err := store.QualityEvalSet(r.Context(), tenant, digest)
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusUnprocessableEntity, "quality_eval_set_not_found", "upload the task set before proving a model change: infercrane evaluation set upload FILE")
		return false
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "quality eval set could not be read")
		return false
	}
	set, decodeErr := qualitycheck.DecodeEvalSet([]byte(stored.Body))
	if decodeErr != nil || !set.Task() {
		writeError(w, http.StatusUnprocessableEntity, "quality_eval_set_not_task_set", "a model change is proved on a task set: an eval set with grading answer_line and one expected answer per item")
		return false
	}
	if sizeErr := optimizer.ModelChangeTaskSetSize(len(set.Prompts)); sizeErr != nil {
		writeError(w, http.StatusUnprocessableEntity, "quality_eval_set_too_small", sizeErr.Error())
		return false
	}
	return true
}
