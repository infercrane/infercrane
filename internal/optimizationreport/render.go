package optimizationreport

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/lab"
	"github.com/infercrane/infercrane/internal/optimizationcampaign"
	"github.com/infercrane/infercrane/internal/releaseguard"
)

// The renderers lead with outcomes in plain words. Mechanics appear only as
// evidence under the outcomes, and every unknown says why.

var stateWords = map[string]string{
	"proposed": "queued", "provisioning": "starting a server", "ready": "server ready",
	"measuring": "measuring against your current setup", "validating": "checking answer quality",
	"ranked": "measured and ranked", "guarding": "running the safety check", "guard_passed": "passed the safety check",
	"qualified": "winner, ready to roll out", "rejected": "rejected", "inconclusive": "no clear result",
	"promoted": "live", "observed": "live", "failed": "failed", "cancelled": "cancelled", "cleaned": "server removed",
}

var reasonWords = map[string]string{
	"measured_no_measurable_difference":       "no real difference from your current setup",
	"measured_candidate_regressed":            "worse than your current setup",
	"measured_comparison_unavailable":         "not compared reliably with your current setup",
	"measured_error_rate_regression":          "failed more requests than your current setup",
	"measured_output_length_regression":       "answered shorter than your current setup",
	"measured_candidate_superseded":           "another setup measured better",
	"measured_candidate_outside_constraints":  "missed your speed or cost limits",
	"measured_ranking_inconclusive":           "results were not comparable",
	"quality_gate_rejected":                   "failed the answer-quality check",
	"quality_answers_not_shown_held":          "answers not shown to hold within 1 point",
	"quality_model_change_needs_task_set":     "a model change needs a task set to show its answers held",
	"quality_model_change_task_set_too_small": "a model change needs a task set of at least 100 items to show its answers held",
	"release_guard_rejected":                  "failed the safety check",
	"release_guard_inconclusive":              "safety check had too little evidence",
	"approval_expired_before_activation":      "approval expired before rollout",
	"agent_setup_not_plain_server":            "the agent starts plain servers only, and this setup is another kind of server",
	"agent_setup_unsupported":                 "the agent cannot start this setup yet",
}

var decisionWords = map[string]string{
	DecisionImproved: "better", DecisionRegressed: "worse", DecisionNoDifference: "no real difference",
	DecisionUnchanged: "unchanged", DecisionUnknown: "unknown",
}

var metricWords = map[string]string{
	sourceOutputTPS: "output throughput", sourceTTFTP95: "p95 time to first token", lab.MetricLatencyP95: "p95 request latency",
}

// View is the formatted report shared by the text and HTML renderers and the
// CLI's styled terminal rendering. Every value is already formatted, and every
// missing value already reads "unknown", so a renderer only lays it out.
// Warnings, which name setups that failed more requests or answered shorter
// than the current setup, go under the headline.
type View struct {
	Title, Subtitle, Banner, Headline string
	Kind                              string
	Warnings                          []string
	Rows                              []ViewRow
	Measurement                       []string
	Candidates                        []ViewCandidate
	SignalsNote                       string
	Signals                           []ViewSignal
	Winner, Baseline                  []ViewField
	WinnerTitle, BaselineTitle        string
	// BaselineColumn heads the setup every other one is compared with, in the
	// outcome table and the engine signals; VersusColumn heads each setup's
	// comparison with it.
	BaselineColumn, VersusColumn string
	// CurrentAPI is the baseline a migration campaign compares with, headed
	// by CurrentAPITitle; both are empty for any other campaign.
	CurrentAPI      []ViewField
	CurrentAPITitle string
	// ServedBaseline: the migration's baseline is an open model the endpoint
	// already serves. The run's own baseline is then the new model's starting
	// setup, not that model, and ComparisonNote says so under the outcomes.
	ServedBaseline bool
	ComparisonNote string
	Evidence       []ViewField
	Unknown        []ViewField
	Digest         string
	// Signature says who signed the report and how to verify it, or why it
	// is not signed.
	Signature string
}

// ViewRow is one outcome: the current setup against the winner. Tone is good,
// bad, neutral, watch, or unknown.
type ViewRow struct {
	Label, Baseline, Winner, Change, Decision, Noise, Reason string
	Tone                                                     string
	// Lead is an outcome card's large value and LeadNote the line under it.
	Lead, LeadNote string
}

// lead fills the card values. A card leads with the chosen setup; when the
// run chose none it leads with the current setup, which baseline names, so
// measured values stay visible instead of a large "unknown".
func (row *ViewRow) lead(chosen bool, baseline string) {
	if chosen {
		row.Lead, row.LeadNote = row.Winner, baseline+": "+row.Baseline
		return
	}
	row.Lead, row.LeadNote = row.Baseline, baseline
}

// setupWords name the setup every other one is measured against. In a
// migration from a model the endpoint already serves, that setup is the new
// model's starting setup, so no label may read as the model served today.
type setupWords struct {
	column, versusColumn, card, role, versus, title string
}

var (
	currentSetupWords  = setupWords{column: "Current setup", versusColumn: "Against your current setup", card: "current setup", role: "current setup", versus: "against your current setup", title: "Your current setup"}
	startingSetupWords = setupWords{column: "New model, starting setup", versusColumn: "Against the new model's starting setup", card: "new model, starting setup", role: "starting setup", versus: "against the new model's starting setup", title: "New model, starting setup"}
)

// servedBaselineNote goes under the outcomes of a migration from a model the
// endpoint already serves.
const servedBaselineNote = "These rows compare setups of the new model with each other, not with the model you serve today; its cost is unknown because a deployment has no rate card."

// ViewCandidate is one measured setup. Measured joins the known measurements;
// TokensPerSecond, TTFTP95, CostPerMillion, ErrorRate, and
// OutputTokensPerRequest hold them one by one and read "unknown" when the
// setup did not record them. State is the raw lifecycle state behind Status.
type ViewCandidate struct {
	Label, Role, Status, Measured, Versus, Tone string
	State                                       string
	TokensPerSecond, TTFTP95, CostPerMillion    string
	ErrorRate, OutputTokensPerRequest           string
}

// ViewSignal is one engine signal for both setups.
type ViewSignal struct {
	Name, Stat, Baseline, Winner string
}

// ViewField is one labelled value.
type ViewField struct {
	Name, Value string
}

// NewView formats a report and its signature for display without adding or
// dropping a value.
func NewView(d Document) View {
	r := d.Report
	v := View{Title: "Optimization result", Subtitle: subtitle(r), Banner: r.Banner, Headline: r.Outcome.Headline, Kind: r.Outcome.Kind, Warnings: r.Warnings, Digest: r.ReportDigest, Signature: signatureLine(d)}
	words := currentSetupWords
	if r.CurrentAPI != nil {
		v.CurrentAPI, v.CurrentAPITitle = currentAPIFields(*r.CurrentAPI), r.CurrentAPI.words().title
		if r.CurrentAPI.servedModel() {
			words, v.ServedBaseline, v.ComparisonNote = startingSetupWords, true, servedBaselineNote
		}
	}
	v.BaselineColumn, v.VersusColumn = words.column, words.versusColumn
	for _, metric := range r.Metrics {
		v.Rows = append(v.Rows, metricRow(metric))
	}
	v.Rows = append(v.Rows, qualityRow(r.Quality), monthlyRow(r.Monthly))
	chosen := r.Outcome.Kind == OutcomeWinnerSelected || r.Outcome.Kind == OutcomeBaselineKept
	for index := range v.Rows {
		v.Rows[index].lead(chosen, words.card)
	}
	v.Measurement = measurementLines(r)
	for _, candidate := range r.Candidates {
		v.Candidates = append(v.Candidates, candidateView(candidate, words))
	}
	if r.Bottleneck.State != BasisUnknown {
		v.SignalsNote = "What the serving engine reported while each setup was measured. GPU telemetry: " + strings.ReplaceAll(r.Bottleneck.GPUTelemetry, "_", " ") + "."
		for _, signal := range r.Bottleneck.Signals {
			v.Signals = append(v.Signals, ViewSignal{Name: signal.Name, Stat: signal.Stat, Baseline: plainNumber(signal.Baseline), Winner: plainNumber(signal.Winner)})
		}
	}
	if r.Appendix.Winner != nil {
		v.WinnerTitle, v.Winner = "Winning setup", setupFields(*r.Appendix.Winner)
		if r.Outcome.Kind == OutcomeBaselineKept {
			v.WinnerTitle = words.title + " (kept)"
		}
	}
	if r.Appendix.Baseline != nil && (r.Appendix.Winner == nil || r.Appendix.Baseline.CandidateID != r.Appendix.Winner.CandidateID) {
		v.BaselineTitle, v.Baseline = words.title, setupFields(*r.Appendix.Baseline)
	}
	for _, entry := range r.Appendix.Evidence {
		value := entry.Digest
		if entry.ID != "" && !strings.HasSuffix(entry.Digest, strings.TrimPrefix(entry.ID, "optlab-")) {
			value += "  (" + entry.ID + ")"
		}
		if entry.Subject != "" {
			value += "  " + entry.Subject
		}
		v.Evidence = append(v.Evidence, ViewField{evidenceName(entry.Kind), value})
	}
	if eval := r.Quality.Eval; eval != "" && !evidenceNames(v.Evidence, eval) {
		v.Evidence = append(v.Evidence, ViewField{"quality eval", eval})
	}
	v.Evidence = append(v.Evidence, ViewField{"this report", r.ReportDigest})
	for _, field := range r.Unknown {
		v.Unknown = append(v.Unknown, ViewField{field, unknownReason(r, field)})
	}
	if v.ServedBaseline {
		// Every line that compares with "your current setup" means the new
		// model's starting setup here, not the model served today.
		for index, line := range v.Measurement {
			v.Measurement[index] = strings.ReplaceAll(line, "your current setup", "the new model's starting setup")
		}
		for index := range v.Candidates {
			v.Candidates[index].Status = strings.ReplaceAll(v.Candidates[index].Status, "your current setup", "the new model's starting setup")
			v.Candidates[index].Versus = strings.ReplaceAll(v.Candidates[index].Versus, "your current setup", "the new model's starting setup")
		}
	}
	return v
}

// evidenceName labels one evidence entry. The report calls the run's input
// "campaign_input", the control API's name for it.
func evidenceName(kind string) string {
	if kind == "campaign_input" {
		return "run input"
	}
	return strings.ReplaceAll(kind, "_", " ")
}

// evidenceNames reports whether an evidence entry already names value.
func evidenceNames(fields []ViewField, value string) bool {
	for _, field := range fields {
		if strings.Contains(field.Value, value) {
			return true
		}
	}
	return false
}

func subtitle(r Report) string {
	parts := []string{}
	if r.ModelIdentity != "" {
		parts = append(parts, r.ModelIdentity)
	}
	if r.Objective != "" {
		goal := "goal: " + r.Objective
		if r.ObjectiveNote != "" {
			// The objective ranked on another metric than its usual one.
			goal += ", ranked on " + metricName(r.ObjectiveMetric)
		}
		parts = append(parts, goal)
	}
	parts = append(parts, "run "+r.CampaignID)
	return strings.Join(parts, " · ")
}

func metricRow(metric Metric) ViewRow {
	format := formatterFor(metric.Key)
	row := ViewRow{Label: metric.Label, Baseline: orWithheld(metric.Baseline, format, metric.Withheld), Winner: orWithheld(metric.Winner, format, metric.Withheld), Decision: decisionWords[metric.Decision], Reason: metric.Reason}
	if metric.Withheld != "" {
		row.Reason = joinReasons(PriceWithheldText, metric.Reason)
	}
	switch {
	case metric.ChangePercent != nil:
		row.Change = signedPercent(*metric.ChangePercent)
	case metric.Decision == DecisionUnchanged:
		row.Change = "no change"
	case metric.Withheld != "":
		row.Change = "not shown"
	default:
		row.Change = "unknown"
	}
	if metric.NoiseFloorPercent != nil {
		row.Noise = fmt.Sprintf("noise ±%.1f%%", *metric.NoiseFloorPercent)
	}
	switch {
	case metric.Decision == DecisionUnknown && metric.ChangePercent != nil:
		row.Decision = "not checked against noise"
	case metric.Decision == DecisionUnknown:
		row.Decision = ""
	}
	row.Tone = tone(metric.Decision)
	return row
}

func qualityRow(quality Quality) ViewRow {
	row := ViewRow{Label: qualityLabel(quality), Baseline: orUnknown(quality.BaselineScore, score), Winner: orUnknown(quality.WinnerScore, score), Decision: quality.Verdict, Reason: quality.Reason}
	switch {
	case quality.Delta != nil:
		row.Change = fmt.Sprintf("%+.3f", *quality.Delta)
	case quality.Basis == BasisBaselineKept:
		row.Change = "no change"
	default:
		row.Change = "unknown"
	}
	if quality.WatchThresholdPercent != nil {
		row.Noise = fmt.Sprintf("watch above %.1f%% drop", *quality.WatchThresholdPercent)
	}
	switch quality.Verdict {
	case releaseguard.QualityPass:
		row.Tone = "good"
	case releaseguard.QualityWatch:
		row.Tone = "watch"
	case releaseguard.QualityBlock:
		row.Tone = "bad"
	default:
		row.Tone = "unknown"
	}
	return row
}

// qualityLabel names the answer-quality outcome in a few words: the built-in
// check, or the eval suite's name. The full suite identity, whose version
// carries a content digest, is listed under the evidence instead.
func qualityLabel(quality Quality) string {
	if quality.Source == domain.QualityEvidenceSourceInferCrane {
		return "Answer quality · InferCrane answer check"
	}
	if name, _, _ := strings.Cut(quality.Eval, "@"); name != "" {
		return "Answer quality · " + name
	}
	return "Answer quality"
}

func monthlyRow(monthly Monthly) ViewRow {
	row := ViewRow{Label: "Monthly cost at your traffic", Baseline: orWithheld(monthly.BaselineUSD, usd, monthly.Withheld), Winner: orWithheld(monthly.WinnerUSD, usd, monthly.Withheld), Reason: monthly.Reason, Tone: tone(monthly.Decision)}
	if monthly.Withheld != "" {
		row.Reason = joinReasons(PriceWithheldText, monthly.Reason)
	}
	if monthly.Decision != DecisionUnknown {
		row.Decision = decisionWords[monthly.Decision]
	}
	switch {
	case monthly.ChangeUSD != nil && monthly.ChangePercent != nil:
		row.Change = signedUSD(*monthly.ChangeUSD) + " (" + signedPercent(*monthly.ChangePercent) + ")"
	case monthly.ChangePercent != nil:
		row.Change = signedPercent(*monthly.ChangePercent)
	case monthly.Decision == DecisionUnchanged:
		row.Change = "no change"
	case monthly.Withheld != "":
		row.Change = "not shown"
	default:
		row.Change = "unknown"
	}
	if monthly.Basis == BasisReplayVolume && monthly.WinnerUSD != nil {
		row.Noise = "projection at your replayed traffic"
	}
	return row
}

func measurementLines(r Report) []string {
	lines := []string{}
	n := r.Noise
	if n.Basis == BasisInterleaved {
		line := "Noise band: "
		if n.ObjectiveNoiseFloorPercent != nil {
			line += fmt.Sprintf("±%.1f%% on %s", *n.ObjectiveNoiseFloorPercent, metricName(n.ObjectiveMetric))
		} else {
			line += "unknown on " + metricName(n.ObjectiveMetric)
		}
		if n.ControlDriftPercent != nil && n.DriftLimitPercent != nil {
			line += fmt.Sprintf("; your current setup varied %.1f%% between runs (limit %.0f%%)", *n.ControlDriftPercent, *n.DriftLimitPercent)
		}
		other := "the winner"
		if r.Outcome.Kind != OutcomeWinnerSelected {
			other = "the closest challenger"
		}
		line += fmt.Sprintf("; %d runs of your current setup and %d of %s, each on its own server in the same time window.", n.ControlRuns, n.CandidateRuns, other)
		lines = append(lines, line)
		if r.Outcome.Kind != OutcomeWinnerSelected && n.ObjectiveChangePercent != nil {
			lines = append(lines, fmt.Sprintf("Closest challenger: %s %s against your current setup, %s.", metricName(n.ObjectiveMetric), signedPercent(*n.ObjectiveChangePercent), decisionWords[n.ObjectiveDecision]))
		}
	} else {
		lines = append(lines, "Noise band: unknown ("+n.Reason+").")
	}
	load := "Load: "
	switch r.Workload.Source {
	case "customer_replay":
		load += "a replay of your traffic"
	case "synthetic_profile":
		load += "a synthetic profile, not your traffic"
	default:
		load += "unknown"
	}
	details := []string{}
	if r.Workload.Profile != "" {
		details = append(details, "profile "+r.Workload.Profile)
	}
	if r.Workload.Concurrency != nil {
		details = append(details, fmt.Sprintf("%d concurrent requests", *r.Workload.Concurrency))
	}
	if r.Workload.RequestsPerRun != nil {
		details = append(details, fmt.Sprintf("%d requests per run", *r.Workload.RequestsPerRun))
	}
	if len(details) > 0 {
		load += " (" + strings.Join(details, ", ") + ")"
	}
	lines = append(lines, load+".")
	m := r.Monthly
	if m.Basis == BasisReplayVolume && m.RequestsInWindow != nil && m.OutputTokensInWindow != nil && m.WindowSeconds != nil {
		lines = append(lines, fmt.Sprintf("Monthly projection: %s requests and %s output tokens in %s of your traffic, scaled to a %.0f-hour month; %s.", grouped(int64(*m.RequestsInWindow)), grouped(*m.OutputTokensInWindow), duration(*m.WindowSeconds), m.HoursPerMonth, m.Assumption))
		if m.CaptureCutOff != nil && *m.CaptureCutOff && m.CaptureWindowSeconds != nil {
			lines = append(lines, fmt.Sprintf("Capture: it reached its request limit and kept only the newest requests, so the projection uses the %s from the first to the last kept request, not the whole %s window.", duration(*m.WindowSeconds), duration(*m.CaptureWindowSeconds)))
		}
	}
	switch r.Quality.Basis {
	case BasisReleaseGuard:
		lines = append(lines, "Answer quality: Release Guard compared signed evals of both setups under your quality policy.")
	case BasisCampaignGate:
		if r.CurrentAPI != nil {
			lines = append(lines, "Answer quality: the winner needed a signed PASS verdict against the baseline. No agreement thresholds apply to this run.")
			break
		}
		lines = append(lines, "Answer quality: the winner's signed eval had to pass. No Release Guard watch band applies to this run.")
	}
	if r.SimulatedAccelerator {
		lines = append(lines, "Hardware: a simulated accelerator on a CPU. These numbers show the process works; they are not GPU results.")
	}
	return lines
}

func candidateView(candidate CandidateResult, words setupWords) ViewCandidate {
	result := ViewCandidate{Label: candidate.Label, Status: candidateStatus(candidate), State: candidate.State}
	result.TokensPerSecond = orUnknown(candidate.OutputTokensPerSecond, tokens)
	result.TTFTP95 = orUnknown(candidate.TTFTP95MS, ms)
	result.CostPerMillion = orUnknown(candidate.CostPerMillionOutputTokens, usd)
	if candidate.CostWithheld != "" {
		result.CostPerMillion = PriceWithheldText
	}
	result.ErrorRate = orUnknown(candidate.ErrorRatePercent, percent)
	result.OutputTokensPerRequest = orUnknown(candidate.OutputTokensPerRequest, tokens)
	switch candidate.Role {
	case "baseline":
		result.Role = words.role
	case "baseline_kept":
		result.Role = words.role + ", kept"
	case "winner":
		result.Role = "winner"
	}
	parts := []string{}
	if candidate.OutputTokensPerSecond != nil {
		parts = append(parts, tokens(*candidate.OutputTokensPerSecond)+" tokens/s")
	}
	if candidate.TTFTP95MS != nil {
		parts = append(parts, "p95 first token "+ms(*candidate.TTFTP95MS))
	}
	if candidate.CostPerMillionOutputTokens != nil {
		parts = append(parts, usd(*candidate.CostPerMillionOutputTokens)+" per 1M output tokens")
	}
	if candidate.ErrorRatePercent != nil {
		parts = append(parts, percent(*candidate.ErrorRatePercent)+" of requests failed")
	}
	if candidate.OutputTokensPerRequest != nil {
		parts = append(parts, tokens(*candidate.OutputTokensPerRequest)+" output tokens per request")
	}
	if len(parts) == 0 {
		parts = append(parts, "not measured")
	}
	result.Measured = strings.Join(parts, " · ")
	if candidate.VersusBaseline != nil {
		comparison := candidate.VersusBaseline
		result.Versus = fmt.Sprintf("%s %s %s (noise ±%.1f%%): %s", metricName(comparison.Metric), signedPercent(comparison.ChangePercent), words.versus, comparison.NoiseFloorPercent, decisionWords[comparison.Decision])
		result.Tone = tone(comparison.Decision)
	} else if candidate.Reason != "" && candidate.Role != "baseline" && candidate.Role != "baseline_kept" {
		result.Versus = candidate.Reason
		result.Tone = "unknown"
	}
	return result
}

func setupFields(setup Setup) []ViewField {
	fields := []ViewField{{"Setup", setup.Label}}
	engine := setup.Engine
	if engine == "" {
		engine = "unknown"
	}
	if setup.EngineVersion != "" {
		engine += " " + setup.EngineVersion
	}
	fields = append(fields, ViewField{"Engine", engine})
	args := "default settings"
	if len(setup.Args) > 0 {
		args = strings.Join(setup.Args, " ")
	}
	fields = append(fields, ViewField{"Args", args})
	if len(setup.Env) > 0 {
		settings := make([]string, 0, len(setup.Env))
		for _, name := range slices.Sorted(maps.Keys(setup.Env)) {
			settings = append(settings, name+"="+setup.Env[name])
		}
		fields = append(fields, ViewField{"Engine settings", strings.Join(settings, " ")})
	}
	if setup.Image != "" {
		fields = append(fields, ViewField{"Image", setup.Image})
	}
	hardware := "unknown"
	if setup.Accelerator != "" {
		count := "?"
		if setup.AcceleratorCount != nil {
			count = strconv.Itoa(*setup.AcceleratorCount)
		}
		hardware = count + " × " + setup.Accelerator
		if setup.AcceleratorClass == AcceleratorSimulated {
			hardware += " (simulated accelerator on CPU, not a GPU)"
		}
	}
	location := []string{}
	for _, part := range []string{setup.Provider, setup.Region, setup.ComputeMode} {
		if part != "" {
			location = append(location, part)
		}
	}
	if len(location) > 0 {
		hardware += " · " + strings.Join(location, " ")
	}
	if setup.MaxReplicas > 0 {
		hardware += fmt.Sprintf(" · %d–%d replicas", setup.MinReplicas, setup.MaxReplicas)
	}
	fields = append(fields, ViewField{"Hardware", hardware})
	if setup.Model != "" {
		fields = append(fields, ViewField{"Model", setup.Model})
	}
	price := "unknown (no sourced price)"
	switch {
	case setup.PriceWithheld != "":
		price = PriceWithheldText
	case setup.HourlyUSD != nil:
		price = usd(*setup.HourlyUSD) + " per hour per replica · " + setup.PriceSource
	}
	fields = append(fields, ViewField{"Price", price})
	if setup.RevisionID != "" {
		fields = append(fields, ViewField{"Revision", setup.DeploymentName + " " + setup.RevisionID})
	}
	return fields
}

func unknownReason(r Report, field string) string {
	switch {
	case strings.HasPrefix(field, "metrics."):
		for _, metric := range r.Metrics {
			if "metrics."+metric.Key == field {
				return metric.Label + ": " + emptyAs(metric.Reason, "missing input")
			}
		}
	case strings.HasPrefix(field, "quality."):
		return "Answer quality: " + emptyAs(r.Quality.Reason, "missing input")
	case field == "noise":
		return "Noise band: " + emptyAs(r.Noise.Reason, "missing input")
	case field == "monthly.capture_cut_off":
		return "Monthly cost: the capture did not record whether it reached its request limit; if it did, the projection is too low"
	case strings.HasPrefix(field, "monthly"):
		return "Monthly cost: " + emptyAs(r.Monthly.Reason, "missing input")
	case field == "bottleneck":
		return "Bottleneck signals: " + emptyAs(r.Bottleneck.Reason, "missing input")
	case strings.HasPrefix(field, "current_api.cost") && r.CurrentAPI != nil:
		return r.CurrentAPI.words().cost + ": " + emptyAs(r.CurrentAPI.Cost.Reason, "missing input")
	case field == "current_api.latency" && r.CurrentAPI != nil:
		return r.CurrentAPI.words().latency + ": " + emptyAs(r.CurrentAPI.Latency.Reason, "missing input")
	case field == "current_api.quality" && r.CurrentAPI != nil:
		return r.CurrentAPI.words().quality + ": " + emptyAs(r.CurrentAPI.Quality.Reason, "missing input")
	}
	return "missing input"
}

// measuredLoss lists the ranking codes whose words a measured regression
// replaces. A setup that lost to the baseline and measured worse on an
// outcome says which one, including runs ranked before the gate named it.
var measuredLoss = map[string]bool{
	optimizationcampaign.FailureNoMeasurableDifference: true, optimizationcampaign.FailureRegressed: true,
	optimizationcampaign.FailureComparisonUnavailable: true, "measured_candidate_superseded": true,
}

func candidateStatus(candidate CandidateResult) string {
	if candidate.Role == "baseline_kept" && (candidate.State == optimizationcampaign.CandidateQualified || candidate.State == optimizationcampaign.CandidateGuardPassed) {
		return keptWords
	}
	if guardLoss[candidate.FailureCode] && len(candidate.Guards) > 0 {
		reasons := make([]string, 0, len(candidate.Guards))
		for _, guard := range candidate.Guards {
			reasons = append(reasons, guard.Reason)
		}
		return statusWords(candidate.State, "") + " · " + strings.Join(reasons, " · ")
	}
	if measuredLoss[candidate.FailureCode] && len(candidate.Regressions) > 0 {
		regressions := make([]optimizationcampaign.Regression, 0, len(candidate.Regressions))
		for _, regression := range candidate.Regressions {
			regressions = append(regressions, optimizationcampaign.Regression{Metric: regression.Metric, Delta: regression.ChangePercent / 100, NoiseFloor: regression.NoiseFloorPercent / 100, Basis: regression.Basis})
		}
		return statusWords(candidate.State, "") + " · " + optimizationcampaign.DescribeRegressions(regressions)
	}
	if candidate.Role == "baseline" && candidate.State == optimizationcampaign.CandidateRejected {
		return statusWords(baselineWord, candidate.FailureCode)
	}
	return statusWords(candidate.State, candidate.FailureCode)
}

// guardLoss lists the ranking codes a guard sets; the setup's own guard
// reasons replace their words, so the numbers are shown.
var guardLoss = map[string]bool{
	optimizationcampaign.FailureErrorRateRegression: true, optimizationcampaign.FailureOutputLengthRegression: true,
}

// keptWords describe a baseline the run kept. It is not a winner, and
// rolling it out changes nothing.
const keptWords = "kept · nothing to roll out"

// baselineWord is the current setup's status once another setup was chosen.
// It is what the others were measured against, so it never reads "rejected".
const baselineWord = "baseline"

func statusWords(state, failure string) string {
	text := stateWords[state]
	if text == "" {
		text = strings.ReplaceAll(state, "_", " ")
	}
	if failure != "" {
		reason := reasonWords[failure]
		if reason == "" {
			reason = strings.ReplaceAll(failure, "_", " ")
		}
		text += " · " + reason
	}
	return text
}

func tone(decision string) string {
	switch decision {
	case DecisionImproved:
		return "good"
	case DecisionRegressed:
		return "bad"
	case DecisionNoDifference, DecisionUnchanged:
		return "neutral"
	}
	return "unknown"
}

func metricName(metric string) string {
	if name := metricWords[metric]; name != "" {
		return name
	}
	if metric == "" {
		return "the goal metric"
	}
	return strings.ReplaceAll(metric, "_", " ")
}

func formatterFor(key string) func(float64) string {
	switch key {
	case MetricCostPerMillion:
		return usd
	case MetricTTFTP95:
		return ms
	case MetricRequestsPerSec:
		return func(value float64) string { return fmt.Sprintf("%.2f", value) }
	default:
		return tokens
	}
}

func orUnknown(value *float64, format func(float64) string) string {
	if value == nil {
		return "unknown"
	}
	return format(*value)
}

// orWithheld is orUnknown for an amount the report may withhold: "not shown"
// when it is withheld, which is not unknown.
func orWithheld(value *float64, format func(float64) string, withheld string) string {
	if value == nil && withheld != "" {
		return "not shown"
	}
	return orUnknown(value, format)
}

// joinReasons puts the withheld price first, then the row's own reason.
func joinReasons(first, rest string) string {
	if rest == "" {
		return first
	}
	return first + "; " + rest
}

func usd(value float64) string {
	switch {
	case math.Abs(value) >= 100:
		return "$" + grouped(int64(math.Round(value)))
	case math.Abs(value) >= 1:
		return fmt.Sprintf("$%.2f", value)
	case value == 0:
		return "$0"
	default:
		return "$" + strconv.FormatFloat(value, 'g', 3, 64)
	}
}

func signedUSD(value float64) string {
	if value < 0 {
		return "−" + usd(-value)
	}
	return "+" + usd(value)
}

func signedPercent(value float64) string {
	if value < 0 {
		return fmt.Sprintf("−%.1f%%", -value)
	}
	return fmt.Sprintf("+%.1f%%", value)
}

func ms(value float64) string { return fmt.Sprintf("%.0f ms", value) }

func percent(value float64) string { return fmt.Sprintf("%.1f%%", value) }

func tokens(value float64) string {
	switch {
	case value >= 100:
		return fmt.Sprintf("%.0f", value)
	case value >= 10:
		return fmt.Sprintf("%.1f", value)
	default:
		return fmt.Sprintf("%.2f", value)
	}
}

func score(value float64) string { return strconv.FormatFloat(value, 'f', 3, 64) }

func plainNumber(value *float64) string {
	if value == nil {
		return "unknown"
	}
	return strconv.FormatFloat(*value, 'g', 4, 64)
}

func grouped(value int64) string {
	text := strconv.FormatInt(value, 10)
	negative := strings.HasPrefix(text, "-")
	text = strings.TrimPrefix(text, "-")
	var out strings.Builder
	for index, digit := range text {
		if index > 0 && (len(text)-index)%3 == 0 {
			out.WriteByte(',')
		}
		out.WriteRune(digit)
	}
	if negative {
		return "-" + out.String()
	}
	return out.String()
}

func duration(seconds float64) string {
	total := int64(math.Round(seconds))
	hours, minutes, secs := total/3600, total%3600/60, total%60
	switch {
	case hours > 0:
		return fmt.Sprintf("%dh %dm", hours, minutes)
	case minutes > 0:
		return fmt.Sprintf("%dm %ds", minutes, secs)
	default:
		return fmt.Sprintf("%ds", secs)
	}
}

func emptyAs(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}

// Text renders the report as plain text for terminals and logs.
func Text(d Document) string {
	v := NewView(d)
	var b strings.Builder
	b.WriteString(v.Title + "\n" + v.Subtitle + "\n\n")
	if v.Banner != "" {
		b.WriteString("!! " + v.Banner + " !!\n\n")
	}
	b.WriteString(v.Headline + "\n\n")
	for _, warning := range v.Warnings {
		b.WriteString("Warning: " + warning + "\n")
	}
	if len(v.Warnings) > 0 {
		b.WriteString("\n")
	}
	labelWidth := 0
	for _, row := range v.Rows {
		labelWidth = max(labelWidth, len([]rune(row.Label)))
	}
	baselineWidth := max(14, len([]rune(v.BaselineColumn))+1)
	columns := func(label, baseline, winner, change, rest string) string {
		return fmt.Sprintf("%s  %-*s %-14s %-19s %s", pad(label, labelWidth), baselineWidth, baseline, winner, change, rest)
	}
	b.WriteString(strings.TrimRight(columns("", v.BaselineColumn, winnerColumn(v.Kind), "Change", ""), " ") + "\n")
	for _, row := range v.Rows {
		rest := strings.TrimSpace(row.Decision + "  " + row.Noise)
		b.WriteString(strings.TrimRight(columns(row.Label, row.Baseline, row.Winner, row.Change, rest), " ") + "\n")
		if row.Reason != "" && row.Tone == "unknown" {
			b.WriteString(pad("", labelWidth) + "  └ " + row.Reason + "\n")
		}
	}
	if v.ComparisonNote != "" {
		b.WriteString(v.ComparisonNote + "\n")
	}
	if len(v.CurrentAPI) > 0 {
		b.WriteString("\n" + v.CurrentAPITitle + "\n")
		for _, field := range v.CurrentAPI {
			b.WriteString("  " + field.Name + ": " + field.Value + "\n")
		}
	}
	b.WriteString("\nHow it was measured\n")
	for _, line := range v.Measurement {
		b.WriteString("  " + line + "\n")
	}
	if len(v.Candidates) > 0 {
		b.WriteString("\nEvery setup measured\n")
		for _, candidate := range v.Candidates {
			heading := candidate.Label
			if candidate.Role != "" {
				heading += " [" + candidate.Role + "]"
			}
			b.WriteString("  " + heading + " · " + candidate.Status + "\n")
			b.WriteString("    " + candidate.Measured + "\n")
			if candidate.Versus != "" {
				b.WriteString("    " + candidate.Versus + "\n")
			}
		}
	}
	if len(v.Signals) > 0 {
		b.WriteString("\nBottleneck signals\n  " + v.SignalsNote + "\n")
		baseline := "current"
		if v.ServedBaseline {
			baseline = "starting"
		}
		for _, signal := range v.Signals {
			b.WriteString(fmt.Sprintf("  %-44s %-5s %s %-10s winner %s\n", signal.Name, signal.Stat, baseline, signal.Baseline, signal.Winner))
		}
	}
	for _, block := range []struct {
		title  string
		fields []ViewField
	}{{v.WinnerTitle, v.Winner}, {v.BaselineTitle, v.Baseline}} {
		if len(block.fields) == 0 {
			continue
		}
		b.WriteString("\n" + block.title + "\n")
		for _, field := range block.fields {
			b.WriteString(fmt.Sprintf("  %-9s %s\n", field.Name, field.Value))
		}
	}
	b.WriteString("\nEvidence\n")
	for _, field := range v.Evidence {
		b.WriteString(fmt.Sprintf("  %-18s %s\n", field.Name, field.Value))
	}
	if len(v.Unknown) > 0 {
		b.WriteString("\nUnknown, never estimated\n")
		for _, field := range v.Unknown {
			b.WriteString("  " + field.Value + "\n")
		}
	}
	b.WriteString("\n" + v.Signature + "\n")
	return b.String()
}

func winnerColumn(kind string) string {
	if kind == OutcomeBaselineKept {
		return "Kept"
	}
	return "Winning setup"
}

func pad(text string, width int) string {
	if gap := width - len([]rune(text)); gap > 0 {
		return text + strings.Repeat(" ", gap)
	}
	return text
}
