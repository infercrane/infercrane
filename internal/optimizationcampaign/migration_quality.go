package optimizationcampaign

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/operations"
	"github.com/infercrane/infercrane/internal/optimizer"
	"github.com/infercrane/infercrane/internal/passport"
	"github.com/infercrane/infercrane/internal/qualitycheck"
	"github.com/infercrane/infercrane/internal/qualityevidence"
	"github.com/infercrane/infercrane/internal/releaseguard"
)

// FailureMigrationQualityInconclusive means the paired comparison with the
// closed API could not decide: too few pairs, or an interval that straddles
// the margin. The candidate is not rejected and cannot be switched to.
const FailureMigrationQualityInconclusive = "quality_migration_inconclusive"

// A closed API that keeps refusing the graded check ends the candidate failed
// with one of these codes instead of a retry from the first prompt, which
// would send the same burst again. The customer changes the key's rate limit
// or the key, or waits for the limit to reset, and starts a new run. An
// open-model baseline's own replica refusing stays retryable.
const (
	// FailureQualityReferenceRateLimited: the closed API still answered HTTP
	// 429 after the completer's retries were spent.
	FailureQualityReferenceRateLimited = "quality_reference_rate_limited"
	// FailureQualityReferenceRateLimitWait: the closed API answered HTTP 429
	// asking for a longer wait than the check waits; that prompt was not sent
	// again.
	FailureQualityReferenceRateLimitWait = "quality_reference_rate_limit_wait"
	// FailureQualityReferenceCredentialRefused: the closed API answered HTTP
	// 401 or 403 to the stored key.
	FailureQualityReferenceCredentialRefused = "quality_reference_credential_refused"
)

// ErrClosedAPICredentialUnreadable means the closed API's sealed credential
// is stored but cannot be opened. The check never asks unauthenticated.
var ErrClosedAPICredentialUnreadable = errors.New("the closed API's stored credential cannot be opened")

// MigrationQualityStore is the persistence of the migration check.
type MigrationQualityStore interface {
	QualityCheckStore
	MigrationBaseline(context.Context, string, string, string) (domain.MigrationBaseline, error)
	RecordBindingQualityEvidence(context.Context, string, string, string, domain.BindingQualityEvidence) (domain.BindingQualityEvidence, bool, error)
	BindingQualityEvidence(context.Context, string, string, int) ([]domain.BindingQualityEvidence, error)
	RecordMigrationVerdict(context.Context, string, string, domain.MigrationQualityVerdict) (domain.MigrationQualityVerdict, error)
	MigrationVerdictsForCampaign(context.Context, string, string) ([]domain.MigrationQualityVerdict, error)
}

// ClosedAPICredentials opens the bearer credential sealed for a closed API's
// target. It returns domain.ErrNotFound when the target has none.
type ClosedAPICredentials interface {
	Resolve(context.Context, string, string) (string, error)
	Unreadable(error) bool
}

// MigrationResult is a decided migration check: the signed verdict and the
// candidate's evidence row it rests on.
type MigrationResult struct {
	Verdict  domain.MigrationQualityVerdict
	Evidence domain.QualityEvidence
}

// MigrationChecker decides whether a candidate answers as well as the closed
// API a migration campaign replaces. customer is the customer's signed
// evidence for the candidate revision, or nil.
type MigrationChecker interface {
	CheckMigration(context.Context, domain.OptimizationCampaign, domain.OptimizationCandidateRun, *domain.QualityEvidence) (MigrationResult, error)
}

// MigrationQualityCheck compares a candidate with a closed API on a graded
// suite, or on the customer's own signed evaluations of both, and signs the
// verdict. The paired bootstrap decides; the 19 Nov guards stay in force: a
// failed request on either side stops the check instead of scoring zero, and
// an answer without text scores zero.
type MigrationQualityCheck struct {
	Store       MigrationQualityStore
	Backends    map[string]BenchmarkBackend
	Completer   qualitycheck.Completer
	Credentials ClosedAPICredentials
	Signer      ed25519.PrivateKey
	Now         func() time.Time
}

func (c MigrationQualityCheck) now() time.Time {
	if c.Now != nil {
		return c.Now().UTC()
	}
	return time.Now().UTC()
}

func (c MigrationQualityCheck) CheckMigration(ctx context.Context, campaign domain.OptimizationCampaign, candidate domain.OptimizationCandidateRun, customer *domain.QualityEvidence) (MigrationResult, error) {
	migration := campaignRequest(campaign).Migration
	if migration == nil || c.Store == nil || len(c.Signer) != ed25519.PrivateKeySize {
		return MigrationResult{}, errors.New("migration quality check requires a migration campaign, a store, and a signing key")
	}
	baseline, err := c.Store.MigrationBaseline(ctx, campaign.TenantID, migration.Endpoint, migration.Binding)
	if errors.Is(err, domain.ErrNotFound) {
		return MigrationResult{}, fmt.Errorf("%w: the baseline binding %s/%s no longer exists", ErrQualityReferenceUnavailable, migration.Endpoint, migration.Binding)
	}
	if err != nil {
		return MigrationResult{}, fmt.Errorf("resolve the migration baseline: %w", err)
	}
	resolved, binding := baseline.Endpoint, baseline.Binding
	if binding.Kind == "deployment" && customer != nil {
		// An open-model baseline is judged only by the graded check: no
		// customer evidence for it is accepted, so this would wait forever.
		return MigrationResult{}, operations.Permanent("migration_baseline_customer_evidence", errors.New("this candidate revision has your own signed evaluation, which cannot be compared with an open-model baseline: InferCrane's graded check judges that migration; start the run on a revision without your evaluation attached, or migrate from a closed API"))
	}
	if verdict, found, verdictErr := c.recordedVerdict(ctx, campaign, candidate, binding.ID, customer); verdictErr != nil || found {
		return verdict, verdictErr
	}
	if customer != nil || QualityWaitsForCustomer(campaign) {
		return c.customerVerdict(ctx, campaign, candidate, *migration, resolved, binding, customer)
	}
	return c.gradedVerdict(ctx, campaign, candidate, *migration, baseline)
}

// recordedVerdict adopts a verdict already signed for this candidate
// revision, so a retry after a lost response does not ask again. A verdict
// from InferCrane's graded check is not adopted once customer evidence for
// the revision exists: the customer's evidence wins.
func (c MigrationQualityCheck) recordedVerdict(ctx context.Context, campaign domain.OptimizationCampaign, candidate domain.OptimizationCandidateRun, bindingID string, customer *domain.QualityEvidence) (MigrationResult, bool, error) {
	verdicts, err := c.Store.MigrationVerdictsForCampaign(ctx, campaign.TenantID, campaign.ID)
	if err != nil {
		return MigrationResult{}, false, fmt.Errorf("list migration verdicts: %w", err)
	}
	for _, verdict := range verdicts {
		if verdict.CandidateRunID != candidate.ID || verdict.RevisionID != candidate.RevisionID || verdict.BindingID != bindingID {
			continue
		}
		var payload qualityevidence.MigrationVerdict
		if json.Unmarshal([]byte(verdict.PayloadJSON), &payload) != nil {
			continue
		}
		if customer != nil && payload.CandidateEvidenceDigest != customer.PayloadDigest {
			continue
		}
		rows, err := c.Store.QualityEvidenceForDeployment(ctx, candidate.TenantID, candidate.DeploymentName, 100)
		if err != nil {
			return MigrationResult{}, false, fmt.Errorf("list candidate quality evidence: %w", err)
		}
		for _, row := range rows {
			if row.PayloadDigest == payload.CandidateEvidenceDigest {
				return MigrationResult{Verdict: verdict, Evidence: row}, true, nil
			}
		}
	}
	return MigrationResult{}, false, nil
}

// baselineReference is the reference the graded check asks: the closed API
// behind an external binding, or the open model a baseline deployment
// serves, on a live replica of its active revision with the credential that
// replica was started with.
func (c MigrationQualityCheck) baselineReference(ctx context.Context, campaign domain.OptimizationCampaign, migration optimizer.MigrationBaseline, baseline domain.MigrationBaseline) (qualitycheck.Target, error) {
	binding := baseline.Binding
	// The control plane never dials a server only an agent reaches.
	if binding.Kind == "deployment" && (baseline.Endpoint.Endpoint.Residency == "customer-cloud" || binding.OwnershipMode == "agent-managed") {
		return qualitycheck.Target{}, fmt.Errorf("%w: the baseline is reached through an agent", ErrQualityReferenceUnavailable)
	}
	if binding.Kind != "deployment" && baseline.Target.AgentID != "" {
		return qualitycheck.Target{}, fmt.Errorf("%w: the closed API is reached through an agent", ErrQualityReferenceUnavailable)
	}
	if binding.Kind == "deployment" {
		replica, _, apiKey, err := liveReplica(ctx, c.Store, c.Backends, campaign.TenantID, baseline.Deployment, baseline.Deployment.ActiveRevisionID)
		if err != nil {
			return qualitycheck.Target{}, fmt.Errorf("%w: the baseline deployment %s: %w", ErrQualityReferenceUnavailable, baseline.Deployment.Name, err)
		}
		model := baseline.Spec.Model
		if len(baseline.Spec.ModelAdapters) > 0 {
			model = baseline.Spec.ModelAdapters[0].Name
		}
		return qualitycheck.Target{Endpoint: replica.Endpoint, APIKey: apiKey, Model: model, SubjectID: qualitycheck.BindingSubject(binding.ID), Dialect: qualitycheck.DialectModelServer}, nil
	}
	target, credential := baseline.Target, ""
	if c.Credentials != nil {
		var err error
		credential, err = c.Credentials.Resolve(ctx, campaign.TenantID, target.ID)
		switch {
		case err == nil:
		case errors.Is(err, domain.ErrNotFound):
			credential = ""
		case c.Credentials.Unreadable(err):
			return qualitycheck.Target{}, fmt.Errorf("%w: %w", ErrQualityReferenceUnavailable, ErrClosedAPICredentialUnreadable)
		default:
			return qualitycheck.Target{}, fmt.Errorf("open the closed API credential: %w", err)
		}
	}
	return qualitycheck.Target{Endpoint: target.URL, APIKey: credential, Model: target.UpstreamModel, SubjectID: qualitycheck.BindingSubject(binding.ID), Dialect: qualitycheck.Dialect(migration.Dialect),
		AtOnce: qualitycheck.ClosedAPIAtOnce}, nil
}

func (c MigrationQualityCheck) gradedVerdict(ctx context.Context, campaign domain.OptimizationCampaign, candidate domain.OptimizationCandidateRun, migration optimizer.MigrationBaseline, baseline domain.MigrationBaseline) (MigrationResult, error) {
	resolved, binding := baseline.Endpoint, baseline.Binding
	set, err := (BuiltinQualityCheck{Store: c.Store}).evalSet(ctx, campaign)
	if err != nil {
		return MigrationResult{}, err
	}
	if !set.Graded() {
		return MigrationResult{}, operations.Permanent("optimization_quality_eval_set_not_graded", errors.New("a migration needs a graded eval set with expected answers"))
	}
	reference, err := c.baselineReference(ctx, campaign, migration, baseline)
	if err != nil {
		return MigrationResult{}, err
	}
	draft, err := candidateDraft(candidate)
	if err != nil {
		return MigrationResult{}, err
	}
	deployment, err := c.Store.ResolveForTenant(ctx, candidate.TenantID, candidate.DeploymentName)
	if err != nil {
		return MigrationResult{}, fmt.Errorf("resolve candidate deployment: %w", err)
	}
	candidateArm, _, err := directReplica(ctx, c.Store, c.Backends, candidate, deployment.Deployment, draft)
	if err != nil {
		return MigrationResult{}, fmt.Errorf("candidate: %w", err)
	}
	// The built-in check's limits: a task set's worked answers get longer.
	checkCtx, cancel := (BuiltinQualityCheck{Now: c.Now}).checkContext(ctx, campaign, set)
	defer cancel()
	comparison, err := qualitycheck.CompareGraded(checkCtx, c.Completer, set, reference, candidateArm.qualityTarget(), c.Now)
	if err != nil {
		return MigrationResult{}, baselineRefusal(err, binding)
	}
	referencePayload := comparison.Payload(resolved.Endpoint.Name, true, true)
	candidatePayload := comparison.Payload(candidate.DeploymentName, false, true)
	verdict := qualitycheck.MigrationVerdict(referencePayload, candidatePayload, migration.MaxQualityRegressionPercent)
	// The candidate's row reads passed only for a PASS, so the raw evidence
	// never reads like a PASS for an UNKNOWN. Rows from evaluator version 2
	// and earlier read passed for anything but BLOCK; every reader decides a
	// migration setup by its verdict, not this flag (ReadMigrationVerdict,
	// and Release Guard reads an older graded row as unknown).
	candidatePayload.Passed = verdict.Verdict == releaseguard.QualityPass
	referenceEnvelope, err := c.sign(referencePayload)
	if err != nil {
		return MigrationResult{}, err
	}
	if _, _, err = c.Store.RecordBindingQualityEvidence(ctx, campaign.TenantID, resolved.Endpoint.Name, binding.ID, bindingEvidence(referencePayload, referenceEnvelope, domain.QualityEvidenceSourceInferCrane)); err != nil {
		if binding.Kind != "deployment" {
			return MigrationResult{}, fmt.Errorf("record the closed API's quality evidence: %w", err)
		}
		return MigrationResult{}, fmt.Errorf("record the baseline's quality evidence: %w", err)
	}
	evidence, err := (BuiltinQualityCheck{Store: c.Store, Signer: c.Signer}).record(ctx, candidate.TenantID, candidate.DeploymentName, candidatePayload, qualitycheck.BindingSubject(binding.ID))
	if err != nil {
		return MigrationResult{}, err
	}
	pinned := domain.MigrationBaseline{Endpoint: resolved, Binding: binding}
	if binding.Kind == "deployment" {
		// The verdict names the revision that answered, so a later revision
		// on the baseline needs a new Proof.
		pinned.Deployment = domain.Deployment{ID: baseline.Deployment.ID, ActiveRevisionID: baseline.Deployment.ActiveRevisionID}
	}
	return c.recordVerdict(ctx, campaign, candidate, migration, pinned, referenceEnvelope.Digest, evidence, verdict)
}

// baselineRefusal ends the candidate when a closed API refused the check's
// own requests for a reason another try from the first prompt cannot change:
// still rate limited after the completer's retries, a longer wait asked than
// the check waits, or a refused key. Every other failure stays retryable, and
// so does any refusal from an open-model baseline's own replica, which the
// customer fixes in neither of those ways.
func baselineRefusal(err error, binding domain.BackendBinding) error {
	if binding.Kind == "deployment" || !errors.Is(err, qualitycheck.ErrGradedReference) {
		return err
	}
	switch {
	case errors.Is(err, qualitycheck.ErrRateLimited):
		return operations.Permanent(FailureQualityReferenceRateLimited, err)
	case errors.Is(err, qualitycheck.ErrRetryAfterTooLong):
		return operations.Permanent(FailureQualityReferenceRateLimitWait, err)
	case errors.Is(err, qualitycheck.ErrCredentialRefused):
		return operations.Permanent(FailureQualityReferenceCredentialRefused, err)
	}
	return err
}

// customerVerdict compares the customer's signed evidence for the candidate
// revision with the customer's signed evidence for the closed API, from the
// same suite and evaluator.
func (c MigrationQualityCheck) customerVerdict(ctx context.Context, campaign domain.OptimizationCampaign, candidate domain.OptimizationCandidateRun, migration optimizer.MigrationBaseline, resolved domain.ResolvedEndpoint, binding domain.BackendBinding, customer *domain.QualityEvidence) (MigrationResult, error) {
	if customer == nil {
		return MigrationResult{}, ErrMigrationEvidencePending
	}
	candidatePayload, err := payloadFromEvidence(*customer)
	if err != nil {
		return MigrationResult{}, err
	}
	rows, err := c.Store.BindingQualityEvidence(ctx, campaign.TenantID, binding.ID, 100)
	if err != nil {
		return MigrationResult{}, fmt.Errorf("list the closed API's quality evidence: %w", err)
	}
	for _, row := range rows {
		if row.Source != domain.QualityEvidenceSourceCustomer || row.Suite != candidatePayload.Suite || row.SuiteVersion != candidatePayload.SuiteVersion || row.Evaluator != candidatePayload.Evaluator || row.EvaluatorVersion != candidatePayload.EvaluatorVersion {
			continue
		}
		envelope := passport.Envelope{PayloadJSON: row.PayloadJSON, Digest: row.PayloadDigest, Signature: row.Signature, PublicKey: row.PublicKey, Algorithm: row.Algorithm, KeyID: row.KeyID}
		referencePayload, decodeErr := qualityevidence.Decode(envelope)
		if decodeErr != nil {
			continue
		}
		verdict := qualitycheck.MigrationVerdict(referencePayload, candidatePayload, migration.MaxQualityRegressionPercent)
		return c.recordVerdict(ctx, campaign, candidate, migration, domain.MigrationBaseline{Endpoint: resolved, Binding: binding}, row.PayloadDigest, *customer, verdict)
	}
	return MigrationResult{}, ErrMigrationEvidencePending
}

// ErrMigrationEvidencePending means the customer evidence a migration
// verdict needs, for the candidate or for the closed API, is not attached yet.
var ErrMigrationEvidencePending = errors.New("attach signed evaluations of the candidate revision and of the closed API (binding:<id>) from the same suite")

func (c MigrationQualityCheck) recordVerdict(ctx context.Context, campaign domain.OptimizationCampaign, candidate domain.OptimizationCandidateRun, migration optimizer.MigrationBaseline, baseline domain.MigrationBaseline, referenceDigest string, evidence domain.QualityEvidence, eval releaseguard.QualityEval) (MigrationResult, error) {
	resolved, binding := baseline.Endpoint, baseline.Binding
	payload := qualityevidence.MigrationVerdict{
		Schema: qualityevidence.MigrationVerdictSchema, CampaignID: campaign.ID, Endpoint: resolved.Endpoint.Name, BindingID: binding.ID,
		BaselineDeploymentID: baseline.Deployment.ID, BaselineRevisionID: baseline.Deployment.ActiveRevisionID,
		CandidateDeployment: candidate.DeploymentName, CandidateRevisionID: candidate.RevisionID,
		ReferenceEvidenceDigest: referenceDigest, CandidateEvidenceDigest: evidence.PayloadDigest,
		Suite: evidence.Suite, SuiteVersion: evidence.SuiteVersion, Evaluator: evidence.Evaluator, EvaluatorVersion: evidence.EvaluatorVersion,
		MarginPercent: migration.MaxQualityRegressionPercent, Verdict: eval.Verdict, Code: eval.Code,
		ReferenceScore: eval.ReferenceScore, CandidateScore: eval.CandidateScore, Bootstrap: eval.Bootstrap,
		EvaluatedAt: c.now().Truncate(time.Second),
	}
	envelope, err := passport.Sign(payload, c.Signer)
	if err != nil {
		return MigrationResult{}, err
	}
	if _, err = qualityevidence.DecodeMigrationVerdict(envelope); err != nil {
		return MigrationResult{}, err
	}
	stored, err := c.Store.RecordMigrationVerdict(ctx, campaign.TenantID, candidate.DeploymentName, domain.MigrationQualityVerdict{
		CampaignID: campaign.ID, CandidateRunID: candidate.ID, EndpointID: resolved.Endpoint.ID, BindingID: binding.ID, RevisionID: candidate.RevisionID,
		Verdict: eval.Verdict, Code: eval.Code, MarginPercent: migration.MaxQualityRegressionPercent,
		PayloadJSON: envelope.PayloadJSON, PayloadDigest: envelope.Digest, Signature: envelope.Signature, PublicKey: envelope.PublicKey, Algorithm: envelope.Algorithm, KeyID: envelope.KeyID, EvaluatedAt: payload.EvaluatedAt,
	})
	if err != nil {
		return MigrationResult{}, fmt.Errorf("record migration verdict: %w", err)
	}
	return MigrationResult{Verdict: stored, Evidence: evidence}, nil
}

func (c MigrationQualityCheck) sign(payload qualityevidence.Payload) (passport.Envelope, error) {
	envelope, err := passport.Sign(payload, c.Signer)
	if err != nil {
		return passport.Envelope{}, err
	}
	if _, err = qualityevidence.Decode(envelope); err != nil {
		return passport.Envelope{}, err
	}
	return envelope, nil
}

func bindingEvidence(payload qualityevidence.Payload, envelope passport.Envelope, source string) domain.BindingQualityEvidence {
	pairing := ""
	if payload.Distribution != nil {
		pairing = payload.Distribution.PairingDigest
	}
	return domain.BindingQualityEvidence{Source: source, Suite: payload.Suite, SuiteVersion: payload.SuiteVersion, Evaluator: payload.Evaluator, EvaluatorVersion: payload.EvaluatorVersion, Score: payload.Score, SampleCount: payload.SampleCount, PairingDigest: pairing, PayloadJSON: envelope.PayloadJSON, PayloadDigest: envelope.Digest, Signature: envelope.Signature, PublicKey: envelope.PublicKey, Algorithm: envelope.Algorithm, KeyID: envelope.KeyID, EvaluatedAt: payload.EvaluatedAt}
}

// payloadFromEvidence rebuilds the comparable fields of a stored revision
// evidence row, including its paired scores.
func payloadFromEvidence(row domain.QualityEvidence) (qualityevidence.Payload, error) {
	payload := qualityevidence.Payload{Schema: qualityevidence.Schema, RevisionID: row.RevisionID, Suite: row.Suite, SuiteVersion: row.SuiteVersion, Evaluator: row.Evaluator, EvaluatorVersion: row.EvaluatorVersion, Score: row.Score, Passed: row.Passed, SampleCount: row.SampleCount, ArtifactDigest: row.ArtifactDigest, EvaluatedAt: row.EvaluatedAt}
	if row.DistributionJSON != "" && row.DistributionJSON != "{}" {
		var distribution qualityevidence.Distribution
		if err := json.Unmarshal([]byte(row.DistributionJSON), &distribution); err != nil {
			return payload, fmt.Errorf("decode the candidate's paired scores: %w", err)
		}
		payload.Distribution = &distribution
	}
	return payload, nil
}
