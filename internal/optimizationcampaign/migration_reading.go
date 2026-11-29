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

// SupersedingVerdict is the one rule for when a PASS no longer holds: another
// verdict for the same tenant, campaign, candidate run and revision that is
// not a PASS and was not recorded strictly before it supersedes it. It
// returns the newest such verdict, or nil when the PASS holds. Verdicts for
// another run or revision never supersede it, and neither does a PASS.
//
// created_at is the writer's clock (RecordMigrationVerdict reads it under the
// endpoint's lock, to the microsecond), so two verdicts can carry the same
// instant. Such a tie cannot be ordered and fails closed: the PASS does not
// hold. A PASS recorded after a BLOCK or UNKNOWN does not lift it for an
// older PASS either; the newer PASS is the one to cite.
func SupersedingVerdict(pass domain.MigrationQualityVerdict, rows []domain.MigrationQualityVerdict) *domain.MigrationQualityVerdict {
	var newest *domain.MigrationQualityVerdict
	for index := range rows {
		row := &rows[index]
		if !sameMigrationSubject(*row, pass) || row.Verdict == releaseguard.QualityPass || row.CreatedAt.Before(pass.CreatedAt) {
			continue
		}
		if newest == nil || row.CreatedAt.After(newest.CreatedAt) {
			newest = row
		}
	}
	return newest
}

// sameMigrationSubject reports whether two verdicts judged the same candidate
// run at the same revision. A tenant or campaign a reader left empty matches,
// so a reader that did not load them fails closed.
func sameMigrationSubject(a, b domain.MigrationQualityVerdict) bool {
	return a.CandidateRunID == b.CandidateRunID && a.RevisionID == b.RevisionID &&
		(a.TenantID == "" || b.TenantID == "" || a.TenantID == b.TenantID) &&
		(a.CampaignID == "" || b.CampaignID == "" || a.CampaignID == b.CampaignID)
}

// ReadMigrationVerdict is what a migration candidate's answer quality reads
// as. The verdicts recorded for the candidate's own tenant, campaign, run and
// revision decide, by SupersedingVerdict: the newest PASS when nothing
// supersedes it, otherwise the newest BLOCK or UNKNOWN. The evidence row's
// score and passed flag never do.
func ReadMigrationVerdict(candidate domain.OptimizationCandidateRun, verdicts MigrationVerdicts) MigrationVerdictReading {
	if !verdicts.Read {
		return MigrationVerdictReading{Words: "not known: the verdicts could not be read"}
	}
	var scoped []domain.MigrationQualityVerdict
	for _, row := range verdicts.Rows {
		if row.CandidateRunID != candidate.ID || row.RevisionID != candidate.RevisionID ||
			(row.TenantID != "" && candidate.TenantID != "" && row.TenantID != candidate.TenantID) ||
			(row.CampaignID != "" && candidate.CampaignID != "" && row.CampaignID != candidate.CampaignID) {
			continue
		}
		scoped = append(scoped, row)
	}
	var newest, newestPass *domain.MigrationQualityVerdict
	for index := range scoped {
		row := &scoped[index]
		// Rows come newest first; a later timestamp still wins if they do not.
		if newest == nil || row.CreatedAt.After(newest.CreatedAt) {
			newest = row
		}
		if row.Verdict == releaseguard.QualityPass && (newestPass == nil || row.CreatedAt.After(newestPass.CreatedAt)) {
			newestPass = row
		}
	}
	if newest == nil {
		return MigrationVerdictReading{Words: "not known: no signed verdict is recorded for this setup's revision"}
	}
	if newestPass != nil {
		newest = newestPass
		if by := SupersedingVerdict(*newestPass, scoped); by != nil {
			newest = by
		}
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
