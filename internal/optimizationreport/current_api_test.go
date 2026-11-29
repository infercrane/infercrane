package optimizationreport

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/apibaseline"
	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/modelapicatalog"
	"github.com/infercrane/infercrane/internal/optimizationcampaign"
	"github.com/infercrane/infercrane/internal/optimizer"
	"github.com/infercrane/infercrane/internal/qualitycheck"
	"github.com/infercrane/infercrane/internal/qualityevidence"
	"github.com/infercrane/infercrane/internal/releaseguard"
)

func migrationEvidence(t *testing.T, card *apibaseline.RateCard) Evidence {
	t.Helper()
	evidence := winnerFixture().evidence()
	reference, lower, upper := 0.95, -1.5, 3.25
	payload, _ := json.Marshal(qualityevidence.MigrationVerdict{Schema: qualityevidence.MigrationVerdictSchema, CampaignID: "campaign-1", Endpoint: "support-bot", BindingID: "binding-1", CandidateDeployment: "qwen-chat-opt-winner", CandidateRevisionID: "rev-winner", Suite: "support-graded", SuiteVersion: "1@sha256:x", Evaluator: "infercrane-graded", EvaluatorVersion: "1", MarginPercent: 5, Verdict: releaseguard.QualityPass, Code: "quality_within_policy", ReferenceScore: &reference, CandidateScore: 0.94, Bootstrap: &releaseguard.BootstrapComparison{Status: "accept", IntervalLowerPercent: &lower, IntervalUpperPercent: &upper}})
	evidence.CurrentAPI = &CurrentAPIEvidence{Endpoint: "support-bot", Binding: "primary", BindingID: "binding-1", Model: "gpt-4.1-mini", RateCard: card, Now: time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC),
		Verdicts: []domain.MigrationQualityVerdict{{ID: "verdict-1", CandidateRunID: "winner", BindingID: "binding-1", RevisionID: "rev-winner", Verdict: releaseguard.QualityPass, PayloadJSON: string(payload)}}}
	// The closed API's live requests: 1h window, TTFT and cached input.
	shapes := []map[string]any{
		{"operation": "chat", "arrival_ms": 10, "duration_ms": 800, "ttft_ms": 300, "input_tokens": 100, "cached_input_tokens": 50, "output_tokens": 400},
		{"operation": "chat", "arrival_ms": 20, "duration_ms": 900, "ttft_ms": 350, "input_tokens": 100, "output_tokens": 600},
	}
	encoded, _ := json.Marshal(shapes)
	evidence.Replay.ShapeJSON = string(encoded)
	return evidence
}

// Each setup's answer check in a migration report follows the signed verdict
// recorded for its run and revision, by the same rule the run's quality step
// uses. A graded share right is never read by the agreement rule ("answers
// matched the reference 89%; more than 10% different blocks a setup"), and
// without a recorded verdict, or with the verdicts unread, it is unknown.
func TestAMigrationSetupsAnswerCheckFollowsItsVerdict(t *testing.T) {
	t.Parallel()
	verdict := func(outcome, code, revision string) []domain.MigrationQualityVerdict {
		return []domain.MigrationQualityVerdict{{ID: "verdict-1", CandidateRunID: "winner", BindingID: "binding-1", RevisionID: revision, Verdict: outcome, Code: code, MarginPercent: 5}}
	}
	graded := func(passed bool) *domain.QualityEvidence {
		return &domain.QualityEvidence{ID: "quality-winner", RevisionID: "rev-winner", Source: domain.QualityEvidenceSourceInferCrane, Evaluator: qualitycheck.GradedEvaluator, Suite: "gsm8k-500", Score: 0.89, Passed: passed, SampleCount: 500}
	}
	customer := &domain.QualityEvidence{ID: "quality-winner", RevisionID: "rev-winner", Source: domain.QualityEvidenceSourceCustomer, Evaluator: "acme-eval", Suite: "support", Score: 0.91, Passed: true, SampleCount: 500}
	for name, test := range map[string]struct {
		row      *domain.QualityEvidence
		verdicts []domain.MigrationQualityVerdict
		unread   bool
		want     string
		says     string
	}{
		"PASS at 0.89 right":             {graded(true), verdict(releaseguard.QualityPass, "quality_within_policy", "rev-winner"), false, releaseguard.QualityPass, "89.0% of 500 graded prompts right; PASS against the baseline: the upper bound of the drop is within the 5% margin"},
		"PASS whatever the row's flag":   {graded(false), verdict(releaseguard.QualityPass, "quality_within_policy", "rev-winner"), false, releaseguard.QualityPass, "PASS against the baseline"},
		"BLOCK":                          {graded(true), verdict(releaseguard.QualityBlock, "quality_bootstrap_regression", "rev-winner"), false, releaseguard.QualityBlock, "BLOCK against the baseline: the lower bound of the drop is above the 5% margin"},
		"UNKNOWN":                        {graded(true), verdict(releaseguard.QualityUnknown, "quality_bootstrap_insufficient", "rev-winner"), false, releaseguard.QualityUnknown, "UNKNOWN against the baseline: too few paired scores for the paired bootstrap to decide"},
		"no verdict recorded":            {graded(true), nil, false, releaseguard.QualityUnknown, "not known: no signed verdict is recorded for this setup's revision"},
		"a verdict for another revision": {graded(true), verdict(releaseguard.QualityPass, "quality_within_policy", "rev-old"), false, releaseguard.QualityUnknown, "no signed verdict is recorded"},
		"verdicts unread":                {graded(true), verdict(releaseguard.QualityPass, "quality_within_policy", "rev-winner"), true, releaseguard.QualityUnknown, "89.0% of 500 graded prompts right; not known: the verdicts could not be read"},
		"your own evaluator, BLOCK":      {customer, verdict(releaseguard.QualityBlock, "quality_bootstrap_regression", "rev-winner"), false, releaseguard.QualityBlock, "the signed eval support scored 0.91; BLOCK against the baseline"},
		"your own evaluator, UNKNOWN":    {customer, verdict(releaseguard.QualityUnknown, "quality_bootstrap_inconclusive", "rev-winner"), false, releaseguard.QualityUnknown, "the signed eval support scored 0.91; UNKNOWN against the baseline: the 95% interval of the drop straddles the 5% margin"},
		"the row missing, PASS":          {nil, verdict(releaseguard.QualityPass, "quality_within_policy", "rev-winner"), false, releaseguard.QualityPass, "PASS against the baseline"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			evidence := migrationEvidence(t, rateCard())
			delete(evidence.Quality, "quality-winner")
			if test.row != nil {
				evidence.Quality["quality-winner"] = *test.row
			}
			evidence.CurrentAPI.Verdicts, evidence.CurrentAPI.VerdictsUnread = test.verdicts, test.unread
			check := candidateByID(t, Assemble(evidence), "winner").AnswerCheck
			if check == nil || check.Verdict != test.want || !strings.Contains(check.Reason, test.says) {
				t.Fatalf("answer check %+v, want %s saying %q", check, test.want, test.says)
			}
			if check.WatchThresholdPercent != nil || check.BlockThresholdPercent != nil || check.RegressionPercent != nil || strings.Contains(check.Reason, "matched the reference") {
				t.Fatalf("a migration row read by the agreement rule: %+v", check)
			}
			if (test.row == nil) != (check.Score == nil) {
				t.Fatalf("the row's score is shown only when the row was found: %+v", check)
			}
		})
	}
}

// The report's headline quality follows the winner's signed verdict too, with
// the scores it compared. The reviewer's case: a winner graded 0.80 with a
// signed PASS against a control graded 0.93 read BLOCK with watch 5 and block
// 10 by the agreement rule.
func TestAMigrationReportsHeadlineQualityFollowsTheVerdict(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		outcome string
		unread  bool
		want    string
		says    string
	}{
		"PASS":            {releaseguard.QualityPass, false, releaseguard.QualityPass, "PASS against the baseline"},
		"BLOCK":           {releaseguard.QualityBlock, false, releaseguard.QualityBlock, "BLOCK against the baseline"},
		"verdicts unread": {releaseguard.QualityPass, true, releaseguard.QualityUnknown, "not known: the verdicts could not be read"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			evidence := migrationEvidence(t, rateCard())
			evidence.Quality["quality-winner"] = domain.QualityEvidence{ID: "quality-winner", RevisionID: "rev-winner", Source: domain.QualityEvidenceSourceInferCrane, Evaluator: qualitycheck.GradedEvaluator, Suite: "support-graded", Score: 0.80, Passed: true, SampleCount: 500}
			evidence.Quality["quality-control"] = domain.QualityEvidence{ID: "quality-control", RevisionID: "rev-control", Source: domain.QualityEvidenceSourceInferCrane, Evaluator: qualitycheck.GradedEvaluator, Suite: "support-graded", Score: 0.93, Passed: true, SampleCount: 500}
			evidence.CurrentAPI.Verdicts[0].Verdict, evidence.CurrentAPI.VerdictsUnread = test.outcome, test.unread
			quality := Assemble(evidence).Quality
			if quality.Verdict != test.want || !strings.Contains(quality.Reason, test.says) || quality.WatchThresholdPercent != nil || quality.BlockThresholdPercent != nil || quality.RegressionPercent != nil {
				t.Fatalf("headline quality %+v, want %s saying %q and no agreement thresholds", quality, test.want, test.says)
			}
			if !test.unread && (quality.Basis != BasisCampaignGate || quality.WinnerScore == nil || *quality.WinnerScore != 0.94 || quality.BaselineScore == nil || *quality.BaselineScore != 0.95) {
				t.Fatalf("the headline does not carry the verdict's own scores: %+v", quality)
			}
		})
	}
}

// The report reads the verdicts even when the baseline no longer resolves,
// and a failed verdict read leaves them not known instead of failing it.
func TestALoadReadsTheVerdictsWhateverTheBaseline(t *testing.T) {
	evidence := migrationEvidence(t, rateCard())
	evidence.Quality["quality-winner"] = domain.QualityEvidence{ID: "quality-winner", RevisionID: "rev-winner", Source: domain.QualityEvidenceSourceInferCrane, Evaluator: qualitycheck.GradedEvaluator, Suite: "support-graded", Score: 0.80, Passed: true, SampleCount: 500}
	var proposal optimizer.Proposal
	if err := json.Unmarshal([]byte(evidence.Campaign.ProposalJSON), &proposal); err != nil {
		t.Fatal(err)
	}
	proposal.Input.Migration = &optimizer.MigrationBaseline{Endpoint: "support-bot", Binding: "primary"}
	encoded, _ := json.Marshal(proposal)
	evidence.Campaign.ProposalJSON = string(encoded)
	verdicts := evidence.CurrentAPI.Verdicts
	gone := &baselineStore{fakeStore: &fakeStore{evidence: evidence, owner: "tenant-a"}, baselineErr: domain.ErrNotFound, verdicts: verdicts}
	report, err := Load(t.Context(), gone, "tenant-a", "campaign-1", Options{})
	if err != nil {
		t.Fatal(err)
	}
	if report.CurrentAPI == nil || report.CurrentAPI.Quality.Verdict != releaseguard.QualityPass || report.Quality.Verdict != releaseguard.QualityPass ||
		candidateByID(t, report, "winner").AnswerCheck.Verdict != releaseguard.QualityPass || !strings.Contains(report.CurrentAPI.Latency.Reason, "no longer exists") {
		t.Fatalf("a baseline that no longer resolves hid its verdicts: current %+v, quality %+v", report.CurrentAPI, report.Quality)
	}
	failing := &baselineStore{fakeStore: &fakeStore{evidence: evidence, owner: "tenant-a"}, verdictsErr: errors.New("database unavailable")}
	report, err = Load(t.Context(), failing, "tenant-a", "campaign-1", Options{})
	if err != nil {
		t.Fatalf("a failed verdict read failed the whole report: %v", err)
	}
	check := candidateByID(t, report, "winner").AnswerCheck
	if check.Verdict != releaseguard.QualityUnknown || !strings.Contains(check.Reason, "the verdicts could not be read") || report.Quality.Verdict != releaseguard.QualityUnknown ||
		!strings.Contains(report.CurrentAPI.Quality.Reason, "could not be read") {
		t.Fatalf("unread verdicts: answer check %+v, quality %+v, current %+v", check, report.Quality, report.CurrentAPI.Quality)
	}
}

// A migration run that qualified a setup and was then cleaned up, or
// cancelled, recovers its winner from the recorded verdict
// (decidedBeforeCleanup). With the verdicts unread, the report states no
// outcome, never "No setup qualified" or "Cancelled", every reason under it
// says not known, and it says it is not ready; once they are read, it shows
// the recorded winner.
func TestACleanedMigrationRunStatesNoOutcomeWithoutItsVerdicts(t *testing.T) {
	t.Parallel()
	for name, prepare := range map[string]func(*fixture){
		"approval ended": func(f *fixture) { f.arms[1].failure = "approval_expired_before_activation" },
		"cancelled": func(f *fixture) {
			f.state, f.arms[1].state, f.arms[1].failure = optimizationcampaign.CampaignCancelled, optimizationcampaign.CandidateCancelled, "execution_cancelled"
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			evidence := func(unread bool) Evidence {
				f := cleanedFixture("winner")
				prepare(&f)
				e := f.evidence()
				e.CurrentAPI = &CurrentAPIEvidence{Endpoint: "support-bot", Binding: "primary", BindingID: "binding-1", Now: time.Date(2026, 11, 29, 8, 0, 0, 0, time.UTC), VerdictsUnread: unread,
					Verdicts: []domain.MigrationQualityVerdict{{ID: "verdict-1", CandidateRunID: "winner", BindingID: "binding-1", RevisionID: "rev-winner", Verdict: releaseguard.QualityPass, Code: "quality_within_policy", MarginPercent: 5}}}
				if unread {
					e.CurrentAPI.Verdicts = nil
				}
				return e
			}
			unread := Assemble(evidence(true))
			if unread.Outcome.Kind != OutcomeUnknown || !strings.Contains(unread.Outcome.Headline, "Not known: the verdicts could not be read") || strings.Contains(unread.Outcome.Headline, "No setup qualified") || !unread.VerdictsUnread() {
				t.Fatalf("unread verdicts stated an outcome: %+v (not ready %v)", unread.Outcome, unread.VerdictsUnread())
			}
			reasons := []string{unread.Quality.Reason, unread.Noise.Reason, unread.CurrentAPI.Quality.Reason}
			for _, metric := range unread.Metrics {
				reasons = append(reasons, metric.Reason)
			}
			for _, reason := range reasons {
				if !strings.Contains(reason, "not known") || strings.Contains(reason, "qualified") || strings.Contains(reason, "chosen") || strings.Contains(reason, "cancelled") {
					t.Fatalf("a reason under an unknown outcome says otherwise: %q (all %q)", reason, reasons)
				}
			}
			if text := Text(Document{Report: unread}); strings.Contains(text, "No setup qualified") || strings.Contains(text, "Cancelled.") {
				t.Fatalf("the rendered report states an outcome: %s", text)
			}
			read := Assemble(evidence(false))
			if read.Outcome.Kind != OutcomeWinnerSelected || read.Outcome.WinnerCandidateID != "winner" || read.VerdictsUnread() {
				t.Fatalf("the recorded winner was not recovered once the verdicts were read: %+v", read.Outcome)
			}
		})
	}
}

func rateCard() *apibaseline.RateCard {
	input, cached, output := int64(2_000_000), int64(500_000), int64(8_000_000)
	return &apibaseline.RateCard{ID: "card-1", Authority: apibaseline.AuthorityListPrice, Pricing: modelapicatalog.Pricing{Currency: "USD", InputMicrousdPerMillion: &input, CachedInputMicrousdPerMillion: &cached, OutputMicrousdPerMillion: &output}, Source: "https://openai.com/api/pricing", ValidUntil: time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)}
}

func TestReportComparesTheWinnerWithTheCurrentAPI(t *testing.T) {
	report := Assemble(migrationEvidence(t, rateCard()))
	current := report.CurrentAPI
	if current == nil || current.Model != "gpt-4.1-mini" || current.Endpoint != "support-bot" {
		t.Fatalf("current API = %+v", current)
	}
	// 150 uncached × $2 + 50 cached × $0.5 + 1000 output × $8 per 1M tokens.
	window := (150*2.0 + 50*0.5 + 1000*8.0) / 1e6
	cost := current.Cost
	if cost.Basis != BasisRateCard || !near(cost.MonthlyUSD, window*730) || !near(cost.BlendedUSDPerMillionTokens, window/1200*1e6) || *cost.CachedInputTokens != 50 || cost.Authority != apibaseline.AuthorityListPrice {
		t.Fatalf("cost = %+v", cost)
	}
	if !near(cost.WinnerMonthlyUSD, *report.Monthly.WinnerUSD) || !near(cost.MonthlyChangeUSD, *report.Monthly.WinnerUSD-window*730) || cost.MonthlyChangePercent == nil || *cost.MonthlyChangePercent > -90 {
		t.Fatalf("switch = %+v", cost)
	}
	latency := current.Latency
	if latency.Basis != BasisObservedLiveTraffic || !near(latency.TTFTP95MS, 350) || !near(latency.LatencyP95MS, 900) || latency.Requests != 2 || !near(latency.WinnerTTFTP95MS, 380) || latency.Note != CurrentAPILatencyNote {
		t.Fatalf("latency = %+v", latency)
	}
	quality := current.Quality
	if quality.Verdict != releaseguard.QualityPass || quality.VerdictID != "verdict-1" || !near(quality.CurrentAPIScore, 0.95) || !near(quality.WinnerScore, 0.94) || !near(quality.IntervalUpperPercent, 3.25) {
		t.Fatalf("quality = %+v", quality)
	}
	for _, field := range report.Unknown {
		if strings.HasPrefix(field, "current_api") {
			t.Fatalf("complete current API reported unknown %s", field)
		}
	}
	text := Text(Document{Report: report})
	for _, want := range []string{"Your current API", "a month at your traffic", "list price", "different window", "PASS · current API 0.950, chosen setup 0.940", "against a 5.0% margin"} {
		if !strings.Contains(text, want) {
			t.Fatalf("text lacks %q:\n%s", want, text)
		}
	}
	if html, err := HTML(Document{Report: report}); err != nil || !strings.Contains(string(html), "Your current API") {
		t.Fatalf("html err=%v", err)
	}
	assertClosedAPILabels(t, report)
}

// assertClosedAPILabels checks that a closed-API baseline keeps the words it
// had before a deployment could be a baseline, in every rendering.
func assertClosedAPILabels(t *testing.T, report Report) {
	t.Helper()
	if report.CurrentAPI == nil || report.CurrentAPI.BaselineKind != "" {
		t.Fatalf("closed API carries a baseline kind: %+v", report.CurrentAPI)
	}
	encoded, err := json.Marshal(report)
	if err != nil || strings.Contains(string(encoded), "baseline_kind") {
		t.Fatalf("closed-API JSON names a baseline kind (err=%v)", err)
	}
	text := Text(Document{Report: report})
	page, err := HTML(Document{Report: report})
	if err != nil {
		t.Fatal(err)
	}
	if header := tableHeader(t, text); !strings.Contains(header, " Current setup  ") {
		t.Fatalf("closed-API table header = %q", header)
	}
	for _, want := range []string{"\nYour current API\n", "[current setup]", "against your current setup"} {
		if !strings.Contains(text, want) {
			t.Fatalf("closed-API text lacks %q:\n%s", want, text)
		}
	}
	for _, want := range []string{"<h2>Your current API</h2>", "<th>Against your current setup</th>", "<th>Current setup</th>", "current setup: "} {
		if !strings.Contains(string(page), want) {
			t.Fatalf("closed-API HTML lacks %q", want)
		}
	}
	for _, wrong := range []string{"The model you serve today", "New model, starting setup", servedBaselineNote} {
		if strings.Contains(text, wrong) || strings.Contains(string(page), wrong) {
			t.Fatalf("closed-API report says %q", wrong)
		}
	}
}

// tableHeader is the text rendering's outcome table header line.
func tableHeader(t *testing.T, text string) string {
	t.Helper()
	for line := range strings.SplitSeq(text, "\n") {
		if strings.HasSuffix(line, "  Change") {
			return line
		}
	}
	t.Fatalf("no table header in:\n%s", text)
	return ""
}

// signedChange matches a signed dollar amount or percentage as the renderers
// write them: "+" (escaped in HTML) or "−", or a plain minus that starts a
// number, which a hyphen inside a model name does not.
var signedChange = regexp.MustCompile(`(\+|&#43;|−|(^|[\s(])-)\$?[0-9]`)

// between returns the text from start up to end.
func between(t *testing.T, text, start, end string) string {
	t.Helper()
	_, after, found := strings.Cut(text, start)
	section, _, closed := strings.Cut(after, end)
	if !found || !closed {
		t.Fatalf("no section from %q to %q in:\n%s", start, end, text)
	}
	return section
}

// A migration from an open model the endpoint already serves: the baseline is
// a deployment, which has no rate card. The run's own starting setup of the
// new model has a monthly cost, and the report must not present the change
// from it as a saving against the model served today.
func TestADeploymentBaselineShowsNoSavingAgainstTheModelServedToday(t *testing.T) {
	evidence := migrationEvidence(t, nil)
	evidence.CurrentAPI.BindingKind, evidence.CurrentAPI.Model = BaselineKindDeployment, "Qwen/Qwen2.5-14B-Instruct"
	report := Assemble(evidence)
	if report.Monthly.BaselineUSD == nil || report.Monthly.WinnerUSD == nil || report.Monthly.ChangeUSD == nil {
		t.Fatalf("the fixture needs a monthly cost for the starting setup and the winner: %+v", report.Monthly)
	}
	current := report.CurrentAPI
	if current == nil || current.BaselineKind != BaselineKindDeployment || current.Model != "Qwen/Qwen2.5-14B-Instruct" {
		t.Fatalf("current = %+v", current)
	}
	cost := current.Cost
	if cost.Basis != BasisUnknown || cost.MonthlyUSD != nil || cost.WinnerMonthlyUSD != nil || cost.MonthlyChangeUSD != nil || cost.MonthlyChangePercent != nil || !strings.Contains(cost.Reason, "a deployment has no rate card") {
		t.Fatalf("deployment cost = %+v", cost)
	}
	assertUnknown(t, report, "current_api.cost")
	encoded, err := json.Marshal(report)
	if err != nil || !strings.Contains(string(encoded), `"baseline_kind":"deployment"`) {
		t.Fatalf("JSON lacks the baseline kind (err=%v)", err)
	}

	text := Text(Document{Report: report})
	header := tableHeader(t, text)
	if !strings.Contains(header, " New model, starting setup  ") || strings.Contains(header, "Current setup") {
		t.Fatalf("table header = %q", header)
	}
	orderedIn(t, text, "Monthly cost at your traffic", "\n"+servedBaselineNote+"\n", "\nThe model you serve today\n", "How it was measured")
	section := between(t, text, "\nThe model you serve today\n", "\nHow it was measured\n")
	if strings.Contains(section, "$") || signedChange.MatchString(section) {
		t.Fatalf("the section about the model served today shows a cost or a change:\n%s", section)
	}
	for _, want := range []string{"Cost: unknown: a deployment has no rate card, so no saving against it is shown", "PASS · current model 0.950, chosen setup 0.940", "Cost of the model you serve today: a deployment has no rate card", "[starting setup]", "against the new model's starting setup", "\nNew model, starting setup\n"} {
		if !strings.Contains(text, want) {
			t.Fatalf("text lacks %q:\n%s", want, text)
		}
	}
	for _, wrong := range []string{"Your current API", "current API", "[current setup]", "against your current setup", "\nYour current setup\n"} {
		if strings.Contains(text, wrong) {
			t.Fatalf("text says %q:\n%s", wrong, text)
		}
	}
	// No line, the headline included, compares with "your current setup":
	// the comparison is with the new model's starting setup.
	if strings.Contains(text, "your current setup") || strings.Contains(string(encoded), "your current setup") || !strings.Contains(report.Outcome.Headline, "the new model's starting setup") {
		t.Fatalf("headline %q; text:\n%s", report.Outcome.Headline, text)
	}

	page, err := HTML(Document{Report: report})
	if err != nil {
		t.Fatal(err)
	}
	html := string(page)
	orderedIn(t, html, `<section aria-label="Outcomes"`, `<p class="note">`+servedBaselineNote+`</p>`, "<h2>The model you serve today</h2>", "<h2>How it was measured</h2>")
	section = between(t, html, "<h2>The model you serve today</h2>", "<h2>How it was measured</h2>")
	if strings.Contains(section, "$") || signedChange.MatchString(section) {
		t.Fatalf("the HTML section about the model served today shows a cost or a change:\n%s", section)
	}
	for _, want := range []string{"<th>Against the new model&#39;s starting setup</th>", "<th>New model, starting setup</th>", "new model, starting setup: "} {
		if !strings.Contains(html, want) {
			t.Fatalf("HTML lacks %q", want)
		}
	}
	for _, wrong := range []string{"Your current API", "current API", "<th>Current setup</th>", "Against your current setup", "current setup: "} {
		if strings.Contains(html, wrong) {
			t.Fatalf("HTML says %q", wrong)
		}
	}

	// The same evidence with a closed API keeps every closed-API word.
	closed := migrationEvidence(t, nil)
	closedReport := Assemble(closed)
	assertClosedAPILabels(t, closedReport)
	if reason := unknownReason(closedReport, "current_api.cost"); reason != "Your current API's cost: no rate card is recorded for the current API" {
		t.Fatalf("closed-API cost reason = %q", reason)
	}
}

// A deployment baseline never reads as the current API in a reason, and a
// rate card recorded for it by mistake prices nothing.
func TestADeploymentBaselineNamesTheModelServedTodayInEveryReason(t *testing.T) {
	evidence := migrationEvidence(t, rateCard())
	evidence.CurrentAPI.BindingKind, evidence.CurrentAPI.Verdicts = BaselineKindDeployment, nil
	report := Assemble(evidence)
	if cost := report.CurrentAPI.Cost; cost.MonthlyUSD != nil || cost.BlendedUSDPerMillionTokens != nil || cost.MonthlyChangeUSD != nil || cost.Reason != deploymentCostReason {
		t.Fatalf("a deployment was priced: %+v", cost)
	}
	for path, want := range map[string]string{
		"current_api.cost":    "Cost of the model you serve today: " + deploymentCostReason,
		"current_api.quality": "Answer quality against the model you serve today: the winning setup has no signed verdict against the current model",
	} {
		assertUnknown(t, report, path)
		if got := unknownReason(report, path); got != want {
			t.Fatalf("%s reason = %q, want %q", path, got, want)
		}
	}
	evidence.Replay = nil
	report = Assemble(evidence)
	if got := unknownReason(report, "current_api.latency"); got != "Latency of the model you serve today: the replayed traffic record was not found" {
		t.Fatalf("latency reason = %q", got)
	}
}

// baselineStore serves a migration campaign's baseline binding and its
// verdicts, or fails either read.
type baselineStore struct {
	*fakeStore
	baseline    domain.MigrationBaseline
	baselineErr error
	verdicts    []domain.MigrationQualityVerdict
	verdictsErr error
}

func (s *baselineStore) MigrationBaseline(_ context.Context, tenant, endpoint, binding string) (domain.MigrationBaseline, error) {
	if s.baselineErr != nil {
		return domain.MigrationBaseline{}, s.baselineErr
	}
	if tenant != s.owner || endpoint != "support-bot" || binding != "primary" {
		return domain.MigrationBaseline{}, domain.ErrNotFound
	}
	return s.baseline, nil
}

func (s *baselineStore) BindingRateCard(context.Context, string, string) (*apibaseline.RateCard, error) {
	return nil, nil
}

func (s *baselineStore) MigrationVerdictsForCampaign(context.Context, string, string) ([]domain.MigrationQualityVerdict, error) {
	return s.verdicts, s.verdictsErr
}

func TestLoadCarriesTheBaselineKind(t *testing.T) {
	evidence := winnerFixture().evidence()
	var proposal optimizer.Proposal
	if err := json.Unmarshal([]byte(evidence.Campaign.ProposalJSON), &proposal); err != nil {
		t.Fatal(err)
	}
	proposal.Input.Migration = &optimizer.MigrationBaseline{Endpoint: "support-bot", Binding: "primary"}
	encoded, _ := json.Marshal(proposal)
	evidence.Campaign.ProposalJSON = string(encoded)
	for kind, want := range map[string]struct{ baselineKind, model string }{
		"deployment": {BaselineKindDeployment, "Qwen/Qwen2.5-14B-Instruct"},
		"external":   {"", "gpt-4.1-mini"},
	} {
		store := &baselineStore{fakeStore: &fakeStore{evidence: evidence, owner: "tenant-a"}, baseline: domain.MigrationBaseline{
			Binding: domain.BackendBinding{ID: "binding-1", Name: "primary", Kind: kind},
			Target:  domain.Target{UpstreamModel: "gpt-4.1-mini"},
			Spec:    domain.DeploymentRevisionSpec{Model: "Qwen/Qwen2.5-14B-Instruct"},
		}}
		report, err := Load(t.Context(), store, "tenant-a", "campaign-1", Options{})
		if err != nil {
			t.Fatal(err)
		}
		if current := report.CurrentAPI; current == nil || current.BaselineKind != want.baselineKind || current.Model != want.model {
			t.Fatalf("%s baseline loaded as %+v", kind, current)
		}
	}
}

func TestCurrentAPIStaysUnknownWithoutEvidence(t *testing.T) {
	expired := rateCard()
	expired.ValidUntil = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	for name, test := range map[string]struct {
		edit func(*Evidence)
		path string
		want string
	}{
		"no rate card":    {func(e *Evidence) { e.CurrentAPI.RateCard = nil }, "current_api.cost", "no rate card"},
		"expired":         {func(e *Evidence) { e.CurrentAPI.RateCard = expired }, "current_api.cost", "expired"},
		"no verdict":      {func(e *Evidence) { e.CurrentAPI.Verdicts = nil }, "current_api.quality", "no signed verdict"},
		"binding deleted": {func(e *Evidence) { e.CurrentAPI.Reason = "the current API's binding no longer exists" }, "current_api.latency", "no longer exists"},
		"missing tokens": {func(e *Evidence) {
			e.Replay.ShapeJSON = `[{"operation":"chat","arrival_ms":1,"duration_ms":5,"ttft_ms":2}]`
		}, "current_api.cost", "token counts"},
	} {
		evidence := migrationEvidence(t, rateCard())
		test.edit(&evidence)
		report := Assemble(evidence)
		assertUnknown(t, report, test.path)
		reason := unknownReason(report, test.path)
		if !strings.Contains(reason, test.want) {
			t.Fatalf("%s: reason %q", name, reason)
		}
		if test.path == "current_api.cost" && (report.CurrentAPI.Cost.MonthlyUSD != nil || report.CurrentAPI.Cost.MonthlyChangeUSD != nil) {
			t.Fatalf("%s: cost invented: %+v", name, report.CurrentAPI.Cost)
		}
	}
	// A campaign that is not a migration has no current API at all.
	if report := Assemble(winnerFixture().evidence()); report.CurrentAPI != nil {
		t.Fatalf("current API on a non-migration campaign: %+v", report.CurrentAPI)
	}
}
