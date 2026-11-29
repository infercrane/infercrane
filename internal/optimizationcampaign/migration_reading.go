package optimizationcampaign

import (
	"fmt"

	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/qualitycheck"
	"github.com/infercrane/infercrane/internal/releaseguard"
)

// MigrationVerdicts are a migration campaign's signed verdicts as one reader
// has them. Read is false when they could not be read, so nothing is known
// about any candidate; Read with no Rows means none is recorded.
type MigrationVerdicts struct {
	Rows []domain.MigrationQualityVerdict
	Read bool
}

// MigrationVerdictReading is how every reader shows a migration candidate's
// answer quality: the run's quality step, the report's answer check and its
// headline quality, and the technique result. Known is false when no verdict
// is known for the candidate's run and revision; Verdict is then empty and
// nothing may read as passed.
//
// Readers display recorded state and do not verify the verdict's signature.
// The staged switch verifies the verdict it acts on (StageMigration), so a
// reader showing a forged row could never move traffic with it.
type MigrationVerdictReading struct {
	Known bool
	// Verdict is releaseguard's PASS, BLOCK or UNKNOWN, from the recorded
	// verdict.
	Verdict string
	// Row is the recorded verdict the reading comes from.
	Row domain.MigrationQualityVerdict
	// Words say what the verdict means for its code, or why nothing is
	// known, as one sentence a reader can follow with its own details.
	Words string
}

// Passed is true only for a recorded PASS: the one reading that can let a
// setup be switched to or a technique be shown to hold its answers.
func (r MigrationVerdictReading) Passed() bool {
	return r.Known && r.Verdict == releaseguard.QualityPass
}

// ReadMigrationVerdict is the one rule for what a migration candidate's
// answer quality reads as. Only the newest verdict recorded for the
// candidate's own tenant, campaign, run and revision decides; the evidence
// row's score and passed flag never do.
func ReadMigrationVerdict(candidate domain.OptimizationCandidateRun, verdicts MigrationVerdicts) MigrationVerdictReading {
	if !verdicts.Read {
		return MigrationVerdictReading{Words: "not known: the verdicts could not be read"}
	}
	var newest *domain.MigrationQualityVerdict
	for index := range verdicts.Rows {
		row := &verdicts.Rows[index]
		if row.CandidateRunID != candidate.ID || row.RevisionID != candidate.RevisionID ||
			(row.TenantID != "" && candidate.TenantID != "" && row.TenantID != candidate.TenantID) ||
			(row.CampaignID != "" && candidate.CampaignID != "" && row.CampaignID != candidate.CampaignID) {
			continue
		}
		// Rows come newest first; a later timestamp still wins if they do not.
		if newest == nil || row.CreatedAt.After(newest.CreatedAt) {
			newest = row
		}
	}
	if newest == nil {
		return MigrationVerdictReading{Words: "not known: no signed verdict is recorded for this setup's revision"}
	}
	reading := MigrationVerdictReading{Known: true, Verdict: newest.Verdict, Row: *newest}
	margin := "the margin"
	if newest.MarginPercent > 0 {
		margin = fmt.Sprintf("the %g%% margin", newest.MarginPercent)
	}
	switch newest.Verdict {
	case releaseguard.QualityPass:
		reading.Words = "PASS against the baseline: the upper bound of the drop is within " + margin
	case releaseguard.QualityBlock:
		reading.Words = "BLOCK against the baseline: " + blockWords(newest.Code, margin)
	default:
		reading.Verdict = releaseguard.QualityUnknown
		reading.Words = "UNKNOWN against the baseline: " + unknownWords(newest.Code, margin) + ". A setup without a PASS verdict cannot be switched to"
	}
	return reading
}

func blockWords(code, margin string) string {
	switch code {
	case "quality_bootstrap_regression":
		return "the lower bound of the drop is above " + margin
	case "quality_evaluation_failed":
		return "the setup failed its own evaluation suite"
	case "quality_score_below_minimum":
		return "the setup's score is below the policy's minimum"
	}
	return "the verdict's code is " + code
}

func unknownWords(code, margin string) string {
	switch code {
	case "quality_bootstrap_inconclusive":
		return "the 95% interval of the drop straddles " + margin
	case "quality_bootstrap_insufficient":
		return "too few paired scores for the paired bootstrap to decide"
	case "quality_bootstrap_evidence_unavailable":
		return "the two sides' paired scores are missing or were not asked the same prompts"
	case "quality_evidence_not_comparable":
		return "the baseline has no evidence from the same suite and evaluator versions"
	case "quality_bootstrap_invalid":
		return "the paired scores could not be compared"
	}
	return "the verdict's code is " + code
}

// IsMigration reports whether the campaign replaces a baseline: its proposal
// names the endpoint and binding to migrate from.
func IsMigration(campaign domain.OptimizationCampaign) bool {
	return campaignRequest(campaign).Migration != nil
}

// MigrationReadingFor is the reading every reader takes for a candidate whose
// check ended: the shared reading in a migration campaign, or for a graded row
// (graded rows come only from migrations); nil for every other candidate,
// whose own evidence row decides. row is nil when it was not read.
func MigrationReadingFor(migration bool, candidate domain.OptimizationCandidateRun, row *domain.QualityEvidence, verdicts MigrationVerdicts) *MigrationVerdictReading {
	if candidate.QualityEvidenceID == "" || (!migration && (row == nil || row.Evaluator != qualitycheck.GradedEvaluator)) {
		return nil
	}
	reading := ReadMigrationVerdict(candidate, verdicts)
	return &reading
}
