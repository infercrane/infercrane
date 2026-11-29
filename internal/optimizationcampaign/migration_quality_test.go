package optimizationcampaign

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/operations"
	"github.com/infercrane/infercrane/internal/optimizer"
	"github.com/infercrane/infercrane/internal/passport"
	"github.com/infercrane/infercrane/internal/qualitycheck"
	"github.com/infercrane/infercrane/internal/qualityevidence"
	"github.com/infercrane/infercrane/internal/releaseguard"
)

// migrationStoreFixture adds the baseline (a closed API, or a deployment the
// endpoint serves), its evidence, and verdicts to the quality fixture.
type migrationStoreFixture struct {
	*qualityStoreFixture
	target     domain.Target
	binding    domain.BackendBinding
	deployment domain.Deployment
	spec       domain.DeploymentRevisionSpec
	residency  string
	closed     []domain.BindingQualityEvidence
	verdicts   []domain.MigrationQualityVerdict
}

func (f *migrationStoreFixture) MigrationBaseline(_ context.Context, _, endpoint, binding string) (domain.MigrationBaseline, error) {
	if endpoint != "support-bot" || binding != f.binding.Name {
		return domain.MigrationBaseline{}, domain.ErrNotFound
	}
	baseline := domain.MigrationBaseline{Endpoint: domain.ResolvedEndpoint{Endpoint: domain.Endpoint{ID: "endpoint-1", Name: "support-bot", Residency: f.residency}}, Binding: f.binding}
	if f.binding.Kind == "deployment" {
		baseline.Deployment, baseline.Spec = f.deployment, f.spec
	} else {
		baseline.Target = f.target
	}
	return baseline, nil
}

func (f *migrationStoreFixture) RecordBindingQualityEvidence(_ context.Context, _, _, _ string, row domain.BindingQualityEvidence) (domain.BindingQualityEvidence, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	row.ID, row.BindingID = fmt.Sprintf("closed-%d", len(f.closed)+1), f.binding.ID
	f.closed = append([]domain.BindingQualityEvidence{row}, f.closed...)
	return row, true, nil
}

func (f *migrationStoreFixture) BindingQualityEvidence(context.Context, string, string, int) ([]domain.BindingQualityEvidence, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]domain.BindingQualityEvidence(nil), f.closed...), nil
}

func (f *migrationStoreFixture) RecordMigrationVerdict(_ context.Context, _, _ string, row domain.MigrationQualityVerdict) (domain.MigrationQualityVerdict, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	row.ID = fmt.Sprintf("verdict-%d", len(f.verdicts)+1)
	f.verdicts = append([]domain.MigrationQualityVerdict{row}, f.verdicts...)
	return row, nil
}

func (f *migrationStoreFixture) MigrationVerdictsForCampaign(context.Context, string, string) ([]domain.MigrationQualityVerdict, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]domain.MigrationQualityVerdict(nil), f.verdicts...), nil
}

type sealedCredential struct {
	token string
	err   error
}

func (c sealedCredential) Resolve(context.Context, string, string) (string, error) {
	return c.token, c.err
}
func (sealedCredential) Unreadable(err error) bool { return errors.Is(err, errUnreadableFixture) }

var errUnreadableFixture = errors.New("unreadable")

// keyedCompleter answers by subject and records the API key and dialect each
// subject was asked with, and the time the check had left when first asked.
// The graded check asks many items at once.
type keyedCompleter struct {
	mu       sync.Mutex
	answers  map[string]func(qualitycheck.Prompt) string
	keys     map[string]string
	dialects map[string]qualitycheck.Dialect
	calls    int
	fail     string
	failWith error
	limit    time.Duration
	atOnce   map[string]int
}

func (c *keyedCompleter) Complete(ctx context.Context, target qualitycheck.Target, _ qualitycheck.EvalSet, prompt qualitycheck.Prompt) (qualitycheck.Answer, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	if deadline, bounded := ctx.Deadline(); bounded && c.limit == 0 {
		c.limit = time.Until(deadline)
	}
	c.keys[target.SubjectID], c.dialects[target.SubjectID] = target.APIKey, target.Dialect
	if c.atOnce == nil {
		c.atOnce = map[string]int{}
	}
	c.atOnce[target.SubjectID] = target.AtOnce
	if c.fail == target.SubjectID {
		if c.failWith != nil {
			return qualitycheck.Answer{}, fmt.Errorf("prompt %s: %w", prompt.ID, c.failWith)
		}
		return qualitycheck.Answer{}, errors.New("429 rate limited")
	}
	return qualitycheck.Answer{Content: c.answers[target.SubjectID](prompt)}, nil
}

type migrationCampaign struct {
	qualityCampaign
	store     *migrationStoreFixture
	completer *keyedCompleter
	set       qualitycheck.EvalSet
}

func gradedEvalSet(t *testing.T, prompts int, grading string) (qualitycheck.EvalSet, domain.QualityEvalSet) {
	t.Helper()
	rows := make([]map[string]any, 0, prompts)
	for i := range prompts {
		rows = append(rows, map[string]any{"id": fmt.Sprintf("p%02d", i), "prompt": fmt.Sprintf("Say %d", i), "expected": []string{fmt.Sprint(i)}})
	}
	body, _ := json.Marshal(map[string]any{"schema": qualitycheck.EvalSetSchemaV1, "name": "support-graded", "version": "1", "grading": grading, "prompts": rows})
	set, err := qualitycheck.DecodeEvalSet(body)
	if err != nil {
		t.Fatal(err)
	}
	return set, domain.QualityEvalSet{Digest: set.Digest, Body: string(body)}
}

func newMigrationCampaign(t *testing.T, check string, candidateAnswer func(qualitycheck.Prompt) string) migrationCampaign {
	t.Helper()
	return newMigrationCampaignGraded(t, check, qualitycheck.GradingExactMatch, candidateAnswer)
}

func newMigrationCampaignGraded(t *testing.T, check, grading string, candidateAnswer func(qualitycheck.Prompt) string) migrationCampaign {
	t.Helper()
	set, stored := gradedEvalSet(t, 40, grading)
	input := optimizer.Request{WorkloadSource: optimizer.WorkloadSourceCustomerObserved, WorkloadFingerprint: "sha256:" + strings.Repeat("a", 64), QualityCheck: check, Migration: &optimizer.MigrationBaseline{Endpoint: "support-bot", Binding: "primary", Dialect: optimizer.MigrationDialectOpenAI, MaxQualityRegressionPercent: 5}}
	if check == "" {
		input.QualityEvalSet = set.Digest
	}
	base := newQualityCampaign(t, input)
	base.store.evalSets = map[string]domain.QualityEvalSet{set.Digest: stored}
	store := &migrationStoreFixture{qualityStoreFixture: base.store, target: domain.Target{ID: "target-1", URL: "https://api.openai.invalid/v1", UpstreamModel: "gpt-4.1-mini"}, binding: domain.BackendBinding{ID: "binding-1", Name: "primary", Kind: "external", TargetID: "target-1", OwnershipMode: "traffic-managed"}}
	closedAPI := qualitycheck.BindingSubject("binding-1")
	completer := &keyedCompleter{keys: map[string]string{}, dialects: map[string]qualitycheck.Dialect{}, answers: map[string]func(qualitycheck.Prompt) string{
		closedAPI:     func(p qualitycheck.Prompt) string { return p.Expected[0] },
		"rev-fast":    candidateAnswer,
		"rev-control": candidateAnswer,
	}}
	_, key, err := passport.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	base.driver.Migration = MigrationQualityCheck{Store: store, Backends: map[string]BenchmarkBackend{"kubernetes": {APIKey: "worker-key"}}, Completer: completer, Credentials: sealedCredential{token: "sk-sealed"}, Signer: key}
	base.driver.Store = qualityCompositeStore{base.composite, base.store}
	return migrationCampaign{qualityCampaign: base, store: store, completer: completer, set: set}
}

func TestMigrationCheckPassesACandidateThatAnswersLikeTheClosedAPI(t *testing.T) {
	run := newMigrationCampaign(t, "", func(p qualitycheck.Prompt) string { return p.Expected[0] + "." })
	validated, err := run.driver.Validate(t.Context(), run.candidate.ID, run.candidate)
	if err != nil || !validated.Passed || validated.QualityEvidenceID == "" {
		t.Fatalf("validation = %+v err=%v", validated, err)
	}
	closedAPI := qualitycheck.BindingSubject("binding-1")
	if run.completer.keys[closedAPI] != "sk-sealed" || run.completer.dialects[closedAPI] != qualitycheck.DialectOpenAI || run.completer.keys["rev-fast"] != "worker-key" || run.completer.dialects["rev-fast"] != qualitycheck.DialectModelServer {
		t.Fatalf("keys=%v dialects=%v", run.completer.keys, run.completer.dialects)
	}
	candidate := run.store.evidence["qwen-opt-fast"][0]
	if candidate.Evaluator != qualitycheck.GradedEvaluator || candidate.ReferenceRevisionID != closedAPI || !candidate.Passed || candidate.Score != 1 {
		t.Fatalf("candidate evidence = %+v", candidate)
	}
	if len(run.store.closed) != 1 || run.store.closed[0].Source != domain.QualityEvidenceSourceInferCrane || run.store.closed[0].Score != 1 {
		t.Fatalf("closed API evidence = %+v", run.store.closed)
	}
	verdict := run.store.verdicts[0]
	if verdict.Verdict != releaseguard.QualityPass || verdict.RevisionID != "rev-fast" || verdict.BindingID != "binding-1" || verdict.CandidateRunID != run.candidate.ID {
		t.Fatalf("verdict = %+v", verdict)
	}
	payload, err := qualityevidence.DecodeMigrationVerdict(passport.Envelope{PayloadJSON: verdict.PayloadJSON, Digest: verdict.PayloadDigest, Signature: verdict.Signature, PublicKey: verdict.PublicKey, Algorithm: verdict.Algorithm, KeyID: verdict.KeyID})
	if err != nil || payload.CandidateEvidenceDigest != candidate.PayloadDigest || payload.ReferenceEvidenceDigest != run.store.closed[0].PayloadDigest || payload.Bootstrap == nil {
		t.Fatalf("signed verdict = %+v err=%v", payload, err)
	}
	// A closed API is named by its binding alone, as before.
	if payload.BaselineDeploymentID != "" || strings.Contains(verdict.PayloadJSON, "baseline_") {
		t.Fatalf("a closed-API verdict names a baseline deployment: %s", verdict.PayloadJSON)
	}

	// A retry adopts the signed verdict instead of asking again.
	calls := run.completer.calls
	again, err := run.driver.Validate(t.Context(), run.candidate.ID, run.candidate)
	if err != nil || again.QualityEvidenceID != validated.QualityEvidenceID || run.completer.calls != calls {
		t.Fatalf("retry = %+v err=%v calls %d -> %d", again, err, calls, run.completer.calls)
	}
}

// The graded check on a task set gets the built-in check's task-set limit:
// worked answers to 500 items on each side need more than the 30 minutes a
// set of short answers gets.
func TestMigrationCheckOnATaskSetGetsTheTaskSetLimit(t *testing.T) {
	for name, test := range map[string]struct {
		grading     string
		answer      func(qualitycheck.Prompt) string
		expiresIn   time.Duration
		above, upTo time.Duration
	}{
		"short answers": {grading: qualitycheck.GradingExactMatch, answer: func(p qualitycheck.Prompt) string { return p.Expected[0] }, upTo: maxQualityCheckDuration},
		"a task set": {grading: qualitycheck.GradingAnswerLine, answer: func(p qualitycheck.Prompt) string { return "Some working.\nAnswer: " + p.Expected[0] },
			above: maxQualityCheckDuration, upTo: maxTaskQualityCheckDuration},
		// Nothing runs past the approval, whichever limit is shorter.
		"a task set whose approval expires first": {grading: qualitycheck.GradingAnswerLine, answer: func(p qualitycheck.Prompt) string { return "Some working.\nAnswer: " + p.Expected[0] },
			expiresIn: 10 * time.Minute, above: 9 * time.Minute, upTo: 10 * time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			answer := test.answer
			run := newMigrationCampaignGraded(t, "", test.grading, answer)
			run.completer.answers[qualitycheck.BindingSubject("binding-1")] = answer
			if test.expiresIn > 0 {
				expiry := time.Now().Add(test.expiresIn)
				run.composite.campaign.ApprovalExpiresAt = &expiry
			}
			validated, err := run.driver.Validate(t.Context(), run.candidate.ID, run.candidate)
			if err != nil || !validated.Passed {
				t.Fatalf("validation = %+v err=%v", validated, err)
			}
			if run.completer.limit <= test.above || run.completer.limit > test.upTo {
				t.Fatalf("the check had %v, want more than %v and at most %v", run.completer.limit, test.above, test.upTo)
			}
		})
	}
}

// The candidate's graded row reads passed only for a PASS verdict, so the raw
// evidence never reads like a PASS for an UNKNOWN or a BLOCK.
func TestMigrationGradedRowReadsPassedOnlyForAPass(t *testing.T) {
	for name, test := range map[string]struct {
		answer  func(qualitycheck.Prompt) string
		verdict string
	}{
		"PASS": {func(p qualitycheck.Prompt) string { return p.Expected[0] }, releaseguard.QualityPass},
		"BLOCK": {func(p qualitycheck.Prompt) string {
			if strings.HasSuffix(p.ID, "0") || strings.HasSuffix(p.ID, "5") || strings.HasSuffix(p.ID, "7") {
				return "I don't know"
			}
			return p.Expected[0]
		}, releaseguard.QualityBlock},
		"UNKNOWN": {func(p qualitycheck.Prompt) string {
			if strings.HasSuffix(p.ID, "3") {
				return "I don't know"
			}
			return p.Expected[0]
		}, releaseguard.QualityUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			run := newMigrationCampaign(t, "", test.answer)
			if _, err := run.driver.Validate(t.Context(), run.candidate.ID, run.candidate); err != nil {
				t.Fatal(err)
			}
			if verdict := run.store.verdicts[0].Verdict; verdict != test.verdict {
				t.Fatalf("verdict %s, want %s", verdict, test.verdict)
			}
			if row := run.store.evidence["qwen-opt-fast"][0]; row.Passed != (test.verdict == releaseguard.QualityPass) {
				t.Fatalf("%s verdict: the candidate's row reads passed=%v", test.verdict, row.Passed)
			}
		})
	}
}

func TestMigrationCheckBlocksWorseAnswersAndLeavesCloseCallsInconclusive(t *testing.T) {
	worse := newMigrationCampaign(t, "", func(p qualitycheck.Prompt) string {
		if strings.HasSuffix(p.ID, "0") || strings.HasSuffix(p.ID, "5") || strings.HasSuffix(p.ID, "7") {
			return "I don't know"
		}
		return p.Expected[0]
	})
	validated, err := worse.driver.Validate(t.Context(), worse.candidate.ID, worse.candidate)
	if err != nil || validated.Passed || validated.FailureCode != FailureQualityRejected {
		t.Fatalf("worse validation = %+v err=%v", validated, err)
	}
	if worse.store.evidence["qwen-opt-fast"][0].Passed || worse.store.verdicts[0].Verdict != releaseguard.QualityBlock {
		t.Fatalf("worse evidence/verdict = %+v %+v", worse.store.evidence["qwen-opt-fast"][0], worse.store.verdicts[0])
	}
	close := newMigrationCampaign(t, "", func(p qualitycheck.Prompt) string {
		if p.ID == "p03" {
			return ""
		}
		return p.Expected[0]
	})
	validated, err = close.driver.Validate(t.Context(), close.candidate.ID, close.candidate)
	if err != nil || validated.Passed || !validated.Inconclusive || validated.FailureCode != FailureMigrationQualityInconclusive {
		t.Fatalf("close-call validation = %+v err=%v", validated, err)
	}
}

func TestMigrationCheckNeverScoresAFailedOrUnauthenticatedClosedAPIRequest(t *testing.T) {
	run := newMigrationCampaign(t, "", func(p qualitycheck.Prompt) string { return p.Expected[0] })
	run.completer.fail = qualitycheck.BindingSubject("binding-1")
	if _, err := run.driver.Validate(t.Context(), run.candidate.ID, run.candidate); err == nil || len(run.store.verdicts) != 0 {
		t.Fatalf("a rate-limited closed API produced a verdict: err=%v verdicts=%v", err, run.store.verdicts)
	}
	unreadable := newMigrationCampaign(t, "", func(p qualitycheck.Prompt) string { return p.Expected[0] })
	check := unreadable.driver.Migration.(MigrationQualityCheck)
	check.Credentials = sealedCredential{err: errUnreadableFixture}
	unreadable.driver.Migration = check
	validated, err := unreadable.driver.Validate(t.Context(), unreadable.candidate.ID, unreadable.candidate)
	if err != nil || !validated.Inconclusive || validated.FailureCode != FailureQualityReferenceUnavailable || unreadable.completer.calls != 0 {
		t.Fatalf("unreadable credential = %+v err=%v calls=%d", validated, err, unreadable.completer.calls)
	}
}

// A closed API is asked ClosedAPIAtOnce prompts at a time, so a burst stays
// inside common rate limits; the candidate, a server InferCrane runs, is
// asked 32 at a time. Each side's evidence row records its own concurrency.
func TestMigrationCheckAsksAClosedAPIEightAtATime(t *testing.T) {
	run := newMigrationCampaign(t, "", func(p qualitycheck.Prompt) string { return p.Expected[0] })
	if validated, err := run.driver.Validate(t.Context(), run.candidate.ID, run.candidate); err != nil || !validated.Passed {
		t.Fatalf("validation = %+v err=%v", validated, err)
	}
	closedAPI := qualitycheck.BindingSubject("binding-1")
	if run.completer.atOnce[closedAPI] != qualitycheck.ClosedAPIAtOnce || run.completer.atOnce["rev-fast"] != 0 {
		t.Fatalf("asked at once: %v, want the closed API at %d and the candidate at the default", run.completer.atOnce, qualitycheck.ClosedAPIAtOnce)
	}
	var closed qualityevidence.Payload
	if err := json.Unmarshal([]byte(run.store.closed[0].PayloadJSON), &closed); err != nil || closed.Distribution == nil || closed.Distribution.ItemsAtOnce != qualitycheck.ClosedAPIAtOnce || closed.EvaluatorVersion != qualitycheck.GradedEvaluatorVersion {
		t.Fatalf("the closed API's row does not record %d at once: %+v (err %v)", qualitycheck.ClosedAPIAtOnce, closed, err)
	}
	var candidate qualityevidence.Distribution
	if err := json.Unmarshal([]byte(run.store.evidence["qwen-opt-fast"][0].DistributionJSON), &candidate); err != nil || candidate.ItemsAtOnce != 32 {
		t.Fatalf("the candidate's row does not record 32 at once: %+v (err %v)", candidate, err)
	}
}

// A closed API that still rate-limits after the completer's retries, asks for
// a longer wait than the check waits, or refuses the stored key ends the
// candidate with a code saying what to change: retrying from the first
// prompt would send the same burst again. The same errors from the
// candidate's own server or from an open-model baseline's own replica, a 429
// the check has no time left to wait out, and any other failure stay
// retryable.
func TestMigrationCheckEndsTheCandidateWhenTheBaselineKeepsRefusing(t *testing.T) {
	closedAPI, openModel := qualitycheck.BindingSubject("binding-1"), qualitycheck.BindingSubject("binding-2")
	for name, test := range map[string]struct {
		subject   string
		err       error
		permanent string
	}{
		"closed API still rate limited":     {closedAPI, qualitycheck.ErrRateLimited, FailureQualityReferenceRateLimited},
		"closed API asks a longer wait":     {closedAPI, qualitycheck.ErrRetryAfterTooLong, FailureQualityReferenceRateLimitWait},
		"closed API refuses the key":        {closedAPI, qualitycheck.ErrCredentialRefused, FailureQualityReferenceCredentialRefused},
		"closed API 429, no time left":      {closedAPI, errors.New("server returned HTTP 429 asking for a wait of 50s, more than the check has left"), ""},
		"closed API unreachable":            {closedAPI, errors.New("connection refused"), ""},
		"candidate rate limited":            {"rev-fast", qualitycheck.ErrRateLimited, ""},
		"candidate refuses the key":         {"rev-fast", qualitycheck.ErrCredentialRefused, ""},
		"open model's replica rate limited": {openModel, qualitycheck.ErrRateLimited, ""},
		"open model's replica refuses":      {openModel, qualitycheck.ErrCredentialRefused, ""},
	} {
		t.Run(name, func(t *testing.T) {
			run := newMigrationCampaign(t, "", func(p qualitycheck.Prompt) string { return p.Expected[0] })
			if test.subject == openModel {
				run.store.binding = domain.BackendBinding{ID: "binding-2", Name: "primary", Kind: "deployment", DeploymentID: "dep-big", OwnershipMode: "lifecycle-managed"}
				run.store.deployment = domain.Deployment{ID: "dep-big", Name: "qwen-32b", ActiveRevisionID: "rev-big"}
				run.store.spec = domain.DeploymentRevisionSpec{Model: "Qwen/Qwen3-32B"}
				run.store.replicas["dep-big"] = []domain.Replica{{ID: "big-0", RevisionID: "rev-big", Endpoint: "http://big:8000", Provider: "kubernetes", Health: "healthy", LifecycleState: "ready"}}
				run.completer.answers[openModel] = func(p qualitycheck.Prompt) string { return p.Expected[0] }
			}
			run.completer.fail, run.completer.failWith = test.subject, test.err
			_, err := run.driver.Validate(t.Context(), run.candidate.ID, run.candidate)
			var failure operations.Failure
			if !errors.As(err, &failure) || len(run.store.verdicts) != 0 {
				t.Fatalf("err = %v verdicts = %v", err, run.store.verdicts)
			}
			code, permanent := permanentCandidateFailure(err)
			if test.permanent == "" {
				if permanent || !failure.Retryable {
					t.Fatalf("a failure another try can fix ended the candidate: %+v", failure)
				}
				return
			}
			if !permanent || code != test.permanent {
				t.Fatalf("failure %+v ends the candidate with %q (permanent %v), want %q", failure, code, permanent, test.permanent)
			}
		})
	}
}

func signedPayload(t *testing.T, key []byte, payload qualityevidence.Payload) passport.Envelope {
	t.Helper()
	envelope, err := passport.Sign(payload, key)
	if err != nil {
		t.Fatal(err)
	}
	return envelope
}

func TestMigrationCustomerEvidenceComparesBothSignedEvaluations(t *testing.T) {
	run := newMigrationCampaign(t, optimizer.QualityCheckCustomer, nil)
	// The candidate's own passing evaluation is not enough on its own.
	scores := make([]float64, 40)
	for i := range scores {
		scores[i] = 1
	}
	pairing := "sha256:" + strings.Repeat("d", 64)
	_, key, _ := passport.GenerateKey()
	candidatePayload := qualityevidence.Payload{Schema: qualityevidence.Schema, Deployment: "qwen-opt-fast", RevisionID: "rev-fast", Suite: "support", SuiteVersion: "7", Evaluator: "acme-eval", EvaluatorVersion: "3", Score: 1, Passed: true, SampleCount: 40, ArtifactDigest: "sha256:" + strings.Repeat("e", 64), EvaluatedAt: time.Now().UTC().Truncate(time.Second), Distribution: &qualityevidence.Distribution{Schema: qualityevidence.DistributionSchema, Kind: "paired_scores", PairingDigest: pairing, Scores: scores}}
	envelope := signedPayload(t, key, candidatePayload)
	row, _ := qualityevidence.Record(candidatePayload, envelope)
	row.ID, row.Source = "customer-1", domain.QualityEvidenceSourceCustomer
	run.store.evidence = map[string][]domain.QualityEvidence{"qwen-opt-fast": {row}}
	if _, err := run.driver.Validate(t.Context(), run.candidate.ID, run.candidate); err == nil || !strings.Contains(err.Error(), "binding:") {
		t.Fatalf("validation without the closed API's evidence: %v", err)
	}
	referencePayload := candidatePayload
	referencePayload.Deployment, referencePayload.RevisionID = "support-bot", qualitycheck.BindingSubject("binding-1")
	referenceEnvelope := signedPayload(t, key, referencePayload)
	run.store.closed = []domain.BindingQualityEvidence{bindingEvidence(referencePayload, referenceEnvelope, domain.QualityEvidenceSourceCustomer)}
	validated, err := run.driver.Validate(t.Context(), run.candidate.ID, run.candidate)
	if err != nil || !validated.Passed || validated.QualityEvidenceID != "customer-1" || run.completer.calls != 0 {
		t.Fatalf("customer migration validation = %+v err=%v calls=%d", validated, err, run.completer.calls)
	}
	if run.store.verdicts[0].Verdict != releaseguard.QualityPass {
		t.Fatalf("verdict = %+v", run.store.verdicts[0])
	}
}

// An open model the endpoint already serves is the baseline like a closed
// API: the graded check asks its own live replica of its active revision,
// as a model server, with the credential the replica was started with.
func TestMigrationCheckAsksAnOpenModelYouServeAsTheBaseline(t *testing.T) {
	run := newMigrationCampaign(t, "", func(p qualitycheck.Prompt) string { return p.Expected[0] })
	run.store.binding = domain.BackendBinding{ID: "binding-2", Name: "primary", Kind: "deployment", DeploymentID: "dep-big", OwnershipMode: "lifecycle-managed"}
	run.store.deployment = domain.Deployment{ID: "dep-big", Name: "qwen-32b", ActiveRevisionID: "rev-big"}
	run.store.spec = domain.DeploymentRevisionSpec{Model: "Qwen/Qwen3-32B"}
	run.store.replicas["dep-big"] = []domain.Replica{
		{ID: "old", RevisionID: "rev-old", Endpoint: "http://old:8000", Provider: "kubernetes", Health: "healthy", LifecycleState: "ready"},
		{ID: "big-0", RevisionID: "rev-big", Endpoint: "http://big:8000", Provider: "kubernetes", Health: "healthy", LifecycleState: "ready"},
	}
	baselineSubject := qualitycheck.BindingSubject("binding-2")
	run.completer.answers[baselineSubject] = func(p qualitycheck.Prompt) string { return p.Expected[0] }
	validated, err := run.driver.Validate(t.Context(), run.candidate.ID, run.candidate)
	if err != nil || !validated.Passed {
		t.Fatalf("validation = %+v err=%v", validated, err)
	}
	if run.completer.atOnce[baselineSubject] != 0 {
		t.Fatalf("an open model you serve is a server InferCrane runs, asked at the default concurrency, not %d", run.completer.atOnce[baselineSubject])
	}
	if run.completer.keys[baselineSubject] != "worker-key" || run.completer.dialects[baselineSubject] != qualitycheck.DialectModelServer {
		t.Fatalf("the baseline must be asked as a model server with its replica's credential: keys=%v dialects=%v", run.completer.keys, run.completer.dialects)
	}
	verdict := run.store.verdicts[0]
	if verdict.Verdict != releaseguard.QualityPass || verdict.BindingID != "binding-2" {
		t.Fatalf("verdict = %+v", verdict)
	}
	// The verdict names the revision of the current model that answered.
	payload, err := qualityevidence.DecodeMigrationVerdict(passport.Envelope{PayloadJSON: verdict.PayloadJSON, Digest: verdict.PayloadDigest, Signature: verdict.Signature, PublicKey: verdict.PublicKey, Algorithm: verdict.Algorithm, KeyID: verdict.KeyID})
	if err != nil || payload.BaselineDeploymentID != "dep-big" || payload.BaselineRevisionID != "rev-big" {
		t.Fatalf("signed verdict = %+v err=%v", payload, err)
	}
	if len(run.store.closed) != 1 || run.store.closed[0].Source != domain.QualityEvidenceSourceInferCrane {
		t.Fatalf("baseline evidence = %+v", run.store.closed)
	}
}

// An open-model baseline is judged by the graded check only. Your own signed
// evaluation of the candidate revision cannot be compared with it, so the
// check ends with a code that says so instead of waiting for evidence the
// baseline never accepts.
func TestMigrationFromAnOpenModelRefusesCustomerEvidenceInsteadOfWaiting(t *testing.T) {
	run := newMigrationCampaign(t, "", func(p qualitycheck.Prompt) string { return p.Expected[0] })
	run.store.binding = domain.BackendBinding{ID: "binding-2", Name: "primary", Kind: "deployment", DeploymentID: "dep-big", OwnershipMode: "lifecycle-managed"}
	run.store.deployment = domain.Deployment{ID: "dep-big", Name: "qwen-32b", ActiveRevisionID: "rev-big"}
	run.store.spec = domain.DeploymentRevisionSpec{Model: "Qwen/Qwen3-32B"}
	scores := make([]float64, 40)
	for i := range scores {
		scores[i] = 1
	}
	_, key, _ := passport.GenerateKey()
	payload := qualityevidence.Payload{Schema: qualityevidence.Schema, Deployment: "qwen-opt-fast", RevisionID: "rev-fast", Suite: "support", SuiteVersion: "7", Evaluator: "acme-eval", EvaluatorVersion: "3", Score: 1, Passed: true, SampleCount: 40, ArtifactDigest: "sha256:" + strings.Repeat("e", 64), EvaluatedAt: time.Now().UTC().Truncate(time.Second), Distribution: &qualityevidence.Distribution{Schema: qualityevidence.DistributionSchema, Kind: "paired_scores", PairingDigest: "sha256:" + strings.Repeat("d", 64), Scores: scores}}
	row, _ := qualityevidence.Record(payload, signedPayload(t, key, payload))
	row.ID, row.Source = "customer-1", domain.QualityEvidenceSourceCustomer
	run.store.evidence = map[string][]domain.QualityEvidence{"qwen-opt-fast": {row}}
	validated, err := run.driver.Validate(t.Context(), run.candidate.ID, run.candidate)
	var failure operations.Failure
	if !errors.As(err, &failure) || failure.Code != "migration_baseline_customer_evidence" || failure.Retryable || errors.Is(err, ErrMigrationEvidencePending) || validated.Passed || len(run.store.verdicts) != 0 {
		t.Fatalf("validation = %+v err=%v", validated, err)
	}
}

// The control plane never dials a server only an agent reaches, so a
// baseline in a customer-cloud endpoint, or served by an agent, is refused.
func TestMigrationCheckRefusesABaselineAnAgentServes(t *testing.T) {
	for name, edit := range map[string]func(*migrationStoreFixture){
		"open model, customer-cloud endpoint": func(f *migrationStoreFixture) {
			f.residency = "customer-cloud"
			f.binding = domain.BackendBinding{ID: "binding-2", Name: "primary", Kind: "deployment", DeploymentID: "dep-big", OwnershipMode: "lifecycle-managed"}
			f.deployment = domain.Deployment{ID: "dep-big", Name: "qwen-32b", ActiveRevisionID: "rev-big"}
		},
		"agent-managed binding": func(f *migrationStoreFixture) {
			f.binding = domain.BackendBinding{ID: "binding-2", Name: "primary", Kind: "deployment", DeploymentID: "dep-big", OwnershipMode: "agent-managed"}
		},
		"agent target": func(f *migrationStoreFixture) { f.target.AgentID = "agent-1" },
		"no live replica": func(f *migrationStoreFixture) {
			f.binding = domain.BackendBinding{ID: "binding-2", Name: "primary", Kind: "deployment", DeploymentID: "dep-big", OwnershipMode: "lifecycle-managed"}
			f.deployment = domain.Deployment{ID: "dep-big", Name: "qwen-32b", ActiveRevisionID: "rev-big"}
		},
	} {
		run := newMigrationCampaign(t, "", func(p qualitycheck.Prompt) string { return p.Expected[0] })
		edit(run.store)
		validated, err := run.driver.Validate(t.Context(), run.candidate.ID, run.candidate)
		if err != nil || validated.Passed || !validated.Inconclusive || validated.FailureCode != FailureQualityReferenceUnavailable || len(run.store.verdicts) != 0 {
			t.Errorf("%s: validation = %+v err=%v, want the reference unavailable and no verdict", name, validated, err)
		}
	}
}
