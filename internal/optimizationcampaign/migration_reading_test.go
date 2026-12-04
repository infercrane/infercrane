package optimizationcampaign

import (
	"strings"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/releaseguard"
)

// The one rule every reader of a migration candidate's answer quality uses:
// only the newest verdict for the candidate's own tenant, campaign, run and
// revision decides, and Passed is true only for a known PASS.
func TestReadMigrationVerdictMatchesTheCandidateAndTakesTheNewest(t *testing.T) {
	candidate := domain.OptimizationCandidateRun{ID: "c1", TenantID: "tenant-a", CampaignID: "campaign-1", RevisionID: "rev-1"}
	at := func(minute int) time.Time { return time.Date(2026, 11, 29, 7, minute, 0, 0, time.UTC) }
	row := func(tenant, campaign, run, revision, verdict string, minute int) domain.MigrationQualityVerdict {
		return domain.MigrationQualityVerdict{TenantID: tenant, CampaignID: campaign, CandidateRunID: run, RevisionID: revision, Verdict: verdict, Code: "quality_within_policy", MarginPercent: 5, CreatedAt: at(minute)}
	}
	for name, test := range map[string]struct {
		rows   []domain.MigrationQualityVerdict
		read   bool
		known  bool
		passed bool
		says   string
	}{
		"its own PASS":                {[]domain.MigrationQualityVerdict{row("tenant-a", "campaign-1", "c1", "rev-1", releaseguard.QualityPass, 1)}, true, true, true, "PASS against the baseline"},
		"another tenant's PASS":       {[]domain.MigrationQualityVerdict{row("tenant-b", "campaign-1", "c1", "rev-1", releaseguard.QualityPass, 1)}, true, false, false, "no signed verdict is recorded"},
		"another campaign's PASS":     {[]domain.MigrationQualityVerdict{row("tenant-a", "campaign-2", "c1", "rev-1", releaseguard.QualityPass, 1)}, true, false, false, "no signed verdict is recorded"},
		"another run's PASS":          {[]domain.MigrationQualityVerdict{row("tenant-a", "campaign-1", "c2", "rev-1", releaseguard.QualityPass, 1)}, true, false, false, "no signed verdict is recorded"},
		"another revision's PASS":     {[]domain.MigrationQualityVerdict{row("tenant-a", "campaign-1", "c1", "rev-0", releaseguard.QualityPass, 1)}, true, false, false, "no signed verdict is recorded"},
		"a newer UNKNOWN wins":        {[]domain.MigrationQualityVerdict{row("tenant-a", "campaign-1", "c1", "rev-1", releaseguard.QualityPass, 1), row("tenant-a", "campaign-1", "c1", "rev-1", releaseguard.QualityUnknown, 5)}, true, true, false, "UNKNOWN against the baseline"},
		"a newer PASS wins":           {[]domain.MigrationQualityVerdict{row("tenant-a", "campaign-1", "c1", "rev-1", releaseguard.QualityUnknown, 1), row("tenant-a", "campaign-1", "c1", "rev-1", releaseguard.QualityPass, 5)}, true, true, true, "PASS against the baseline"},
		"a tie fails closed":          {[]domain.MigrationQualityVerdict{row("tenant-a", "campaign-1", "c1", "rev-1", releaseguard.QualityPass, 3), row("tenant-a", "campaign-1", "c1", "rev-1", releaseguard.QualityBlock, 3)}, true, true, false, "BLOCK against the baseline"},
		"a tie listed PASS first":     {[]domain.MigrationQualityVerdict{row("tenant-a", "campaign-1", "c1", "rev-1", releaseguard.QualityUnknown, 3), row("tenant-a", "campaign-1", "c1", "rev-1", releaseguard.QualityPass, 3)}, true, true, false, "UNKNOWN against the baseline"},
		"PASS, BLOCK, then PASS":      {[]domain.MigrationQualityVerdict{row("tenant-a", "campaign-1", "c1", "rev-1", releaseguard.QualityPass, 1), row("tenant-a", "campaign-1", "c1", "rev-1", releaseguard.QualityBlock, 2), row("tenant-a", "campaign-1", "c1", "rev-1", releaseguard.QualityPass, 3)}, true, true, true, "PASS against the baseline"},
		"another run's newer BLOCK":   {[]domain.MigrationQualityVerdict{row("tenant-a", "campaign-1", "c1", "rev-1", releaseguard.QualityPass, 1), row("tenant-a", "campaign-1", "c2", "rev-1", releaseguard.QualityBlock, 5)}, true, true, true, "PASS against the baseline"},
		"another revision's BLOCK":    {[]domain.MigrationQualityVerdict{row("tenant-a", "campaign-1", "c1", "rev-1", releaseguard.QualityPass, 1), row("tenant-a", "campaign-1", "c1", "rev-2", releaseguard.QualityBlock, 5)}, true, true, true, "PASS against the baseline"},
		"a WATCH is not a PASS":       {[]domain.MigrationQualityVerdict{row("tenant-a", "campaign-1", "c1", "rev-1", releaseguard.QualityWatch, 1)}, true, true, false, "UNKNOWN against the baseline"},
		"verdicts that were not read": {[]domain.MigrationQualityVerdict{row("tenant-a", "campaign-1", "c1", "rev-1", releaseguard.QualityPass, 1)}, false, false, false, "not known: the verdicts could not be read"},
	} {
		reading := ReadMigrationVerdict(candidate, MigrationVerdicts{Rows: test.rows, Read: test.read})
		if reading.Known != test.known || reading.Passed() != test.passed || !strings.Contains(reading.Words, test.says) {
			t.Errorf("%s: reading %+v, want known %v passed %v saying %q", name, reading, test.known, test.passed, test.says)
		}
	}
	// Only a migration campaign, or a graded row, is read this way.
	plain := &domain.QualityEvidence{Evaluator: "infercrane-task"}
	finished := candidate
	finished.QualityEvidenceID = "q1"
	if MigrationReadingFor(false, finished, plain, MigrationVerdicts{}) != nil || MigrationReadingFor(true, candidate, plain, MigrationVerdicts{}) != nil {
		t.Fatal("a plain row, or a candidate whose check has not ended, was read as a migration verdict")
	}
	if reading := MigrationReadingFor(false, finished, &domain.QualityEvidence{Evaluator: "infercrane-graded"}, MigrationVerdicts{}); reading == nil || reading.Known {
		t.Fatalf("a graded row outside a known migration: %+v", reading)
	}
}

// The one rule for a cited PASS: any BLOCK, UNKNOWN or WATCH for the same
// tenant, campaign, run and revision that is not strictly older supersedes
// it, and the newest such verdict is named. A tie supersedes. A PASS never
// does, and a newer PASS does not lift a BLOCK recorded after an older PASS.
// Other runs and revisions are ignored.
func TestSupersedingVerdictFailsClosed(t *testing.T) {
	at := func(minute int) time.Time { return time.Date(2026, 11, 29, 7, minute, 0, 0, time.UTC) }
	row := func(id, run, revision, verdict string, minute int) domain.MigrationQualityVerdict {
		return domain.MigrationQualityVerdict{ID: id, TenantID: "tenant-a", CampaignID: "campaign-1", CandidateRunID: run, RevisionID: revision, Verdict: verdict, CreatedAt: at(minute)}
	}
	pass := row("pass", "c1", "rev-1", releaseguard.QualityPass, 3)
	for name, test := range map[string]struct {
		rows []domain.MigrationQualityVerdict
		want string
	}{
		"nothing else":                {[]domain.MigrationQualityVerdict{pass}, ""},
		"an older BLOCK":              {[]domain.MigrationQualityVerdict{pass, row("old", "c1", "rev-1", releaseguard.QualityBlock, 2)}, ""},
		"a newer PASS":                {[]domain.MigrationQualityVerdict{pass, row("pass-2", "c1", "rev-1", releaseguard.QualityPass, 5)}, ""},
		"a newer UNKNOWN":             {[]domain.MigrationQualityVerdict{pass, row("unknown", "c1", "rev-1", releaseguard.QualityUnknown, 4)}, "unknown"},
		"a BLOCK at the same instant": {[]domain.MigrationQualityVerdict{row("tie", "c1", "rev-1", releaseguard.QualityBlock, 3), pass}, "tie"},
		"a WATCH":                     {[]domain.MigrationQualityVerdict{pass, row("watch", "c1", "rev-1", releaseguard.QualityWatch, 4)}, "watch"},
		"the newest of two":           {[]domain.MigrationQualityVerdict{row("block", "c1", "rev-1", releaseguard.QualityBlock, 6), row("unknown", "c1", "rev-1", releaseguard.QualityUnknown, 4), pass}, "block"},
		"a BLOCK, then a newer PASS":  {[]domain.MigrationQualityVerdict{row("pass-2", "c1", "rev-1", releaseguard.QualityPass, 6), row("block", "c1", "rev-1", releaseguard.QualityBlock, 4), pass}, "block"},
		"another run's BLOCK":         {[]domain.MigrationQualityVerdict{pass, row("other-run", "c2", "rev-1", releaseguard.QualityBlock, 5)}, ""},
		"another revision's BLOCK":    {[]domain.MigrationQualityVerdict{pass, row("other-revision", "c1", "rev-2", releaseguard.QualityBlock, 5)}, ""},
	} {
		got := ""
		if by := SupersedingVerdict(pass, test.rows); by != nil {
			got = by.ID
		}
		if got != test.want {
			t.Errorf("%s: superseded by %q, want %q", name, got, test.want)
		}
	}
}
