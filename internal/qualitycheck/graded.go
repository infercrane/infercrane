package qualitycheck

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/qualityevidence"
	"github.com/infercrane/infercrane/internal/releaseguard"
)

const (
	// GradedEvaluator names InferCrane's graded check in evidence: both the
	// closed API and the candidate answer a graded eval set and each answer
	// is scored against the expected answers.
	GradedEvaluator = releaseguard.GradedEvaluator
	// GradedEvaluatorVersion 3 records the candidate's row as passed only for
	// a PASS migration verdict (releaseguard.GradedPassedIsVerdictSince);
	// version 2 and earlier recorded passed for anything but BLOCK. Version 2
	// asks each side in batches (CompareGraded) and commits each side's
	// concurrency to the result digest; version 1 asked one prompt at a time.
	GradedEvaluatorVersion = "3"
	// ClosedAPIAtOnce is how many prompts the graded check sends a closed
	// API at once, so a burst stays inside common rate limits. Servers
	// InferCrane runs are asked 32 at a time.
	ClosedAPIAtOnce = 8
	// The migration verdict's paired bootstrap. Fixed so the same scores
	// always give the same verdict.
	MigrationBootstrapAlpha      = 0.05
	MigrationBootstrapMinSamples = 30
	MigrationBootstrapSeed       = 20261119
)

// ErrGradedReference marks a graded check stopped by the reference's own
// request: the closed API, or the current model's server.
var ErrGradedReference = errors.New("current API")

// GradedComparison is the in-memory result of one candidate and a closed API
// answering the same graded eval set. Answers are discarded; only scores and
// digests remain.
type GradedComparison struct {
	Set                 EvalSet
	ReferenceID         string
	CandidateRevisionID string
	ReferenceScores     []float64
	CandidateScores     []float64
	// ReferenceAtOnce and CandidateAtOnce are how many prompts each side was
	// asked at once.
	ReferenceAtOnce, CandidateAtOnce int
	ResultDigest                     string
	EvaluatedAt                      time.Time
}

// CompareGraded asks the reference (the closed API, or the current model on
// its own server) every prompt of a graded set, then the candidate, each in
// batches of its Target.AtOnce (32 for servers InferCrane runs, as the
// built-in check asks a task set; ClosedAPIAtOnce for a closed API), and
// scores each answer against the expected answers. Asked one at a time, a set
// of 500 items with worked answers outlasts the check's limit on a small GPU.
// A failed request on either side stops the check: a missing answer must
// never be scored as a wrong one, or a candidate could win when the closed API
// is merely rate limited. The reference's failure is marked
// ErrGradedReference. An answer with no text scores 0 on either side.
func CompareGraded(ctx context.Context, completer Completer, set EvalSet, reference, candidate Target, now func() time.Time) (GradedComparison, error) {
	if completer == nil || !set.Graded() || len(set.Prompts) == 0 || !ValidDigest(set.Digest) || reference.SubjectID == "" || candidate.SubjectID == "" || reference.SubjectID == candidate.SubjectID {
		return GradedComparison{}, errors.New("graded check requires a completer, a graded eval set, and two different subjects")
	}
	referenceAnswered, err := askAll(ctx, completer, reference, set)
	if err != nil {
		return GradedComparison{}, fmt.Errorf("%w: %w", ErrGradedReference, err)
	}
	candidateAnswered, err := askAll(ctx, completer, candidate, set)
	if err != nil {
		return GradedComparison{}, fmt.Errorf("candidate revision: %w", err)
	}
	comparison := GradedComparison{Set: set, ReferenceID: reference.SubjectID, CandidateRevisionID: candidate.SubjectID, ReferenceAtOnce: reference.atOnce(), CandidateAtOnce: candidate.atOnce()}
	referenceAnswers := make([]string, 0, len(set.Prompts))
	candidateAnswers := make([]string, 0, len(set.Prompts))
	for index, prompt := range set.Prompts {
		comparison.ReferenceScores = append(comparison.ReferenceScores, Grade(set.Grading, prompt, referenceAnswered[index].Content))
		comparison.CandidateScores = append(comparison.CandidateScores, Grade(set.Grading, prompt, candidateAnswered[index].Content))
		referenceAnswers = append(referenceAnswers, referenceAnswered[index].digest())
		candidateAnswers = append(candidateAnswers, candidateAnswered[index].digest())
	}
	bundle, _ := json.Marshal(map[string]any{
		"evaluator": GradedEvaluator, "evaluator_version": GradedEvaluatorVersion, "eval_set": set.Digest, "grading": set.Grading,
		"reference_id": reference.SubjectID, "candidate_revision_id": candidate.SubjectID,
		"reference_answers": referenceAnswers, "candidate_answers": candidateAnswers,
		"reference_scores": comparison.ReferenceScores, "candidate_scores": comparison.CandidateScores,
		"reference_items_at_once": comparison.ReferenceAtOnce, "candidate_items_at_once": comparison.CandidateAtOnce,
	})
	comparison.ResultDigest = Digest(bundle)
	stamp := time.Now().UTC()
	if now != nil {
		stamp = now().UTC()
	}
	comparison.EvaluatedAt = stamp.Truncate(time.Second)
	return comparison, nil
}

// Payload binds one side of a graded comparison to its subject: the closed
// API's binding:<id> under its endpoint, or the candidate's exact revision
// under its deployment. passed is the candidate's verdict; the reference
// side always records passed, since its scores are the baseline.
func (g GradedComparison) Payload(name string, reference, passed bool) qualityevidence.Payload {
	subject, scores, atOnce := g.CandidateRevisionID, g.CandidateScores, g.CandidateAtOnce
	if reference {
		subject, scores, atOnce, passed = g.ReferenceID, g.ReferenceScores, g.ReferenceAtOnce, true
	}
	return qualityevidence.Payload{
		Schema: qualityevidence.Schema, Deployment: name, RevisionID: subject,
		Suite: g.Set.Name, SuiteVersion: g.Set.SuiteVersion(), Evaluator: GradedEvaluator, EvaluatorVersion: GradedEvaluatorVersion,
		Score: round(mean(scores)), Passed: passed, SampleCount: len(scores), ArtifactDigest: g.ResultDigest, EvaluatedAt: g.EvaluatedAt,
		Distribution: &qualityevidence.Distribution{Schema: qualityevidence.DistributionSchema, Kind: "paired_scores", PairingDigest: g.Set.PairingDigest(), Scores: append([]float64(nil), scores...), ItemsAtOnce: atOnce},
	}
}

// MigrationPolicy is the policy a migration verdict applies: a paired
// bootstrap whose interval must stay within margin percent of the closed
// API's score.
func MigrationPolicy(margin float64) domain.ReleaseGuardPolicy {
	return domain.ReleaseGuardPolicy{Enabled: true, RequireQualityEvidence: true, QualityComparisonMode: "bootstrap", MaxQualityRegressionPercent: &margin, QualityBootstrapAlpha: MigrationBootstrapAlpha, QualityBootstrapMinSamples: MigrationBootstrapMinSamples, QualityBootstrapSeed: MigrationBootstrapSeed}
}

// MigrationVerdict compares a candidate's evidence with the closed API's on
// the same suite. PASS means the upper bound of the paired-bootstrap interval
// of the candidate's quality drop is within margin; BLOCK means the lower
// bound is above it or the candidate failed its suite; UNKNOWN covers too few
// pairs, an interval that straddles the margin, evidence from different
// suites or evaluators, and evidence without paired scores.
func MigrationVerdict(reference, candidate qualityevidence.Payload, margin float64) releaseguard.QualityEval {
	side := func(payload qualityevidence.Payload) domain.QualityEvalSide {
		out := domain.QualityEvalSide{Score: payload.Score, Passed: payload.Passed, SampleCount: payload.SampleCount}
		if payload.Distribution != nil {
			out.PairingDigest, out.Scores = payload.Distribution.PairingDigest, payload.Distribution.Scores
		}
		return out
	}
	referenceSide := side(reference)
	eval := domain.QualityEvalEvidence{Suite: candidate.Suite, SuiteVersion: candidate.SuiteVersion, Evaluator: candidate.Evaluator, EvaluatorVersion: candidate.EvaluatorVersion, Candidate: side(candidate)}
	if qualityevidence.Comparable(reference, candidate) {
		eval.Reference = &referenceSide
	}
	return releaseguard.CompareQuality(MigrationPolicy(margin), []domain.QualityEvalEvidence{eval}).Evals[0]
}
