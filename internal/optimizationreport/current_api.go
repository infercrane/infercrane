package optimizationreport

import (
	"encoding/json"
	"math"
	"strconv"
	"time"

	"github.com/infercrane/infercrane/internal/apibaseline"
	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/optimizationcampaign"
	"github.com/infercrane/infercrane/internal/qualityevidence"
	"github.com/infercrane/infercrane/internal/releaseguard"
	"github.com/infercrane/infercrane/internal/replay"
)

// Basis of the current API's figures.
const (
	BasisRateCard            = "rate_card_at_replayed_volume"
	BasisObservedLiveTraffic = "observed_live_traffic"
	BasisMigrationVerdict    = "signed_migration_verdict"
	// CurrentAPILatencyNote says why the closed API's latency is not a
	// controlled comparison with the setups'.
	CurrentAPILatencyNote = "Observed on your live traffic while it was captured, a different window from the setups' measurements; not a side-by-side run."
	// BaselineKindDeployment marks a migration whose baseline is an open model
	// the endpoint already serves, behind a deployment binding. A deployment
	// has no rate card, so its cost stays unknown and no change against it is
	// computed.
	BaselineKindDeployment = "deployment"
	// deploymentCostReason is why a deployment baseline's cost is unknown.
	deploymentCostReason = "a deployment has no rate card, so no saving against it is shown"
)

// CurrentAPIEvidence is what a migration campaign's report reads about the
// baseline it would replace: a closed API, or an open model the endpoint
// already serves. BindingKind is the baseline binding's kind. Now is when the
// rate card's validity is judged.
type CurrentAPIEvidence struct {
	Endpoint, Binding, BindingID, Model string
	BindingKind                         string
	RateCard                            *apibaseline.RateCard
	Verdicts                            []domain.MigrationQualityVerdict
	// VerdictsUnread is set when the verdicts could not be read; every
	// setup's verdict is then not known. They are read whether or not the
	// baseline still resolves.
	VerdictsUnread bool
	Reason         string
	Now            time.Time
}

// migrationVerdicts are the report's verdicts for the shared reading; none
// are read for a campaign that is not a migration.
func (e *CurrentAPIEvidence) migrationVerdicts() optimizationcampaign.MigrationVerdicts {
	if e == nil {
		return optimizationcampaign.MigrationVerdicts{}
	}
	return optimizationcampaign.MigrationVerdicts{Rows: e.Verdicts, Read: !e.VerdictsUnread}
}

// CurrentAPI is the baseline a migration campaign compares the open-model
// setups with: its cost from its rate card at the replayed volume, its
// latency as observed on live traffic, and the winner's quality verdict
// against it. Every pointer is null when its evidence is missing.
// BaselineKind is BaselineKindDeployment when the baseline is an open model
// the endpoint already serves; it is empty for a closed API. A deployment has
// no rate card, so its cost and every change against it stay unknown.
type CurrentAPI struct {
	Endpoint     string            `json:"endpoint"`
	Binding      string            `json:"binding"`
	Model        string            `json:"model"`
	BaselineKind string            `json:"baseline_kind,omitempty"`
	Cost         CurrentAPICost    `json:"cost"`
	Latency      CurrentAPILatency `json:"latency"`
	Quality      CurrentAPIQuality `json:"quality"`
}

// servedModel reports whether the baseline is an open model the endpoint
// already serves rather than a closed API.
func (current CurrentAPI) servedModel() bool {
	return current.BaselineKind == BaselineKindDeployment
}

// baselineWords name the baseline of a migration report in every renderer:
// the closed API, or the open model the endpoint already serves.
type baselineWords struct {
	// title heads the section; cost, latency, and quality lead the reasons a
	// field is unknown; score names the baseline's quality score.
	title, cost, latency, quality, score string
}

func (current CurrentAPI) words() baselineWords {
	if current.servedModel() {
		return baselineWords{title: "The model you serve today", cost: "Cost of the model you serve today", latency: "Latency of the model you serve today", quality: "Answer quality against the model you serve today", score: "current model"}
	}
	return baselineWords{title: "Your current API", cost: "Your current API's cost", latency: "Your current API's latency", quality: "Answer quality against your current API", score: "current API"}
}

// CurrentAPICost is the closed API's measured cost. WinnerMonthlyUSD is the
// winning setup at the same replayed volume, so the change is the switch.
type CurrentAPICost struct {
	Basis                      string     `json:"basis"`
	Authority                  string     `json:"authority,omitempty"`
	RateCardID                 string     `json:"rate_card_id,omitempty"`
	Source                     string     `json:"source,omitempty"`
	ValidUntil                 *time.Time `json:"valid_until"`
	InputTokens                *int64     `json:"input_tokens"`
	CachedInputTokens          *int64     `json:"cached_input_tokens"`
	OutputTokens               *int64     `json:"output_tokens"`
	BlendedUSDPerMillionTokens *float64   `json:"blended_usd_per_million_tokens"`
	USDPerMillionOutputTokens  *float64   `json:"usd_per_million_output_tokens"`
	MonthlyUSD                 *float64   `json:"monthly_usd"`
	WinnerMonthlyUSD           *float64   `json:"winner_monthly_usd"`
	MonthlyChangeUSD           *float64   `json:"monthly_change_usd"`
	MonthlyChangePercent       *float64   `json:"monthly_change_percent"`
	Reason                     string     `json:"reason,omitempty"`
	// Withheld is PriceWithheldInferCraneRate when the chosen setup's side is
	// not shown because it is at InferCrane's rate: its monthly cost, and the
	// change, which with the closed API's own cost would state it.
	Withheld string `json:"withheld,omitempty"`
}

// CurrentAPILatency is what the closed API's live requests observed.
type CurrentAPILatency struct {
	Basis           string     `json:"basis"`
	WindowStart     *time.Time `json:"window_start"`
	WindowEnd       *time.Time `json:"window_end"`
	Requests        int        `json:"requests"`
	TTFTP95MS       *float64   `json:"ttft_p95_ms"`
	LatencyP95MS    *float64   `json:"latency_p95_ms"`
	WinnerTTFTP95MS *float64   `json:"winner_ttft_p95_ms"`
	Note            string     `json:"note"`
	Reason          string     `json:"reason,omitempty"`
}

// CurrentAPIQuality is the winner's signed verdict against the closed API.
type CurrentAPIQuality struct {
	Verdict              string   `json:"verdict"`
	Basis                string   `json:"basis"`
	VerdictID            string   `json:"verdict_id,omitempty"`
	Suite                string   `json:"suite,omitempty"`
	Evaluator            string   `json:"evaluator,omitempty"`
	MarginPercent        *float64 `json:"margin_percent"`
	CurrentAPIScore      *float64 `json:"current_api_score"`
	WinnerScore          *float64 `json:"winner_score"`
	IntervalLowerPercent *float64 `json:"interval_lower_percent"`
	IntervalUpperPercent *float64 `json:"interval_upper_percent"`
	Reason               string   `json:"reason,omitempty"`
}

func currentAPI(e Evidence, report Report) *CurrentAPI {
	if e.CurrentAPI == nil {
		return nil
	}
	evidence := *e.CurrentAPI
	result := &CurrentAPI{Endpoint: evidence.Endpoint, Binding: evidence.Binding, Model: evidence.Model,
		Cost:    CurrentAPICost{Basis: BasisUnknown},
		Latency: CurrentAPILatency{Basis: BasisUnknown, Note: CurrentAPILatencyNote},
		Quality: CurrentAPIQuality{Verdict: releaseguard.QualityUnknown, Basis: BasisUnknown}}
	if evidence.BindingKind == BaselineKindDeployment {
		result.BaselineKind = BaselineKindDeployment
	}
	if evidence.Reason != "" {
		// The verdicts do not depend on the baseline still resolving.
		result.Cost.Reason, result.Latency.Reason = evidence.Reason, evidence.Reason
		currentAPIQuality(&result.Quality, e, report.Outcome.WinnerCandidateID, "the "+result.words().score)
		return result
	}
	for _, metric := range report.Metrics {
		if metric.Key == MetricTTFTP95 {
			result.Latency.WinnerTTFTP95MS = metric.Winner
		}
	}
	currentAPICost(&result.Cost, evidence, e.Replay, e.ReplayReason, report.Monthly)
	currentAPILatency(&result.Latency, e.Replay, e.ReplayReason)
	currentAPIQuality(&result.Quality, e, report.Outcome.WinnerCandidateID, "the "+result.words().score)
	return result
}

func currentAPICost(cost *CurrentAPICost, evidence CurrentAPIEvidence, trace *domain.ReplayTrace, replayReason string, monthly Monthly) {
	if evidence.BindingKind == BaselineKindDeployment {
		// The model the endpoint serves has no rate card, so neither its cost
		// nor a change against it is computed, even when one is recorded.
		cost.Reason = deploymentCostReason
		return
	}
	if trace == nil {
		cost.Reason = replayReason
		if cost.Reason == "" {
			cost.Reason = "the replayed traffic record was not found"
		}
		return
	}
	volume, err := replay.TraceTokenVolume(*trace)
	if err != nil {
		cost.Reason = "the replayed traffic could not be read"
		return
	}
	span := time.Duration(0)
	if monthly.WindowSeconds != nil {
		span = time.Duration(*monthly.WindowSeconds * float64(time.Second))
	}
	priced := apibaseline.Price(evidence.RateCard, volume, span, evidence.Now)
	cost.Authority, cost.RateCardID, cost.ValidUntil = priced.Authority, priced.RateCardID, priced.ValidUntil
	if evidence.RateCard != nil {
		cost.Source = evidence.RateCard.Source
	}
	if volume.MissingInput == 0 && volume.MissingOutput == 0 {
		cost.InputTokens, cost.CachedInputTokens, cost.OutputTokens = &volume.InputTokens, &volume.CachedInputTokens, &volume.OutputTokens
	}
	if priced.Unknown != "" {
		cost.Reason = costUnknownReason(priced.Unknown)
		return
	}
	cost.Basis, cost.BlendedUSDPerMillionTokens, cost.USDPerMillionOutputTokens = BasisRateCard, priced.BlendedUSDPerMillionTokens, priced.USDPerMillionOutputTokens
	switch {
	case monthly.WindowSeconds == nil:
		cost.Reason = "monthly cost is unknown: " + monthly.Reason
	case priced.MonthlyUnknown != "":
		cost.Reason = "monthly cost is unknown: " + costUnknownReason(priced.MonthlyUnknown)
	default:
		cost.MonthlyUSD = priced.MonthlyUSD
	}
	cost.WinnerMonthlyUSD = monthly.WinnerUSD
	if cost.MonthlyUSD != nil && cost.WinnerMonthlyUSD != nil && *cost.MonthlyUSD > 0 {
		cost.MonthlyChangeUSD = ptr(*cost.WinnerMonthlyUSD - *cost.MonthlyUSD)
		cost.MonthlyChangePercent = ptr(math.Round(*cost.MonthlyChangeUSD / *cost.MonthlyUSD * 10000) / 100)
	} else if cost.MonthlyUSD != nil && cost.Reason == "" {
		cost.Reason = "the winning setup's monthly cost at this volume is unknown"
	}
}

func costUnknownReason(code string) string {
	switch code {
	case apibaseline.UnknownNoRateCard:
		return "no rate card is recorded for the current API"
	case apibaseline.UnknownRateCardExpired:
		return "the current API's rate card has expired"
	case apibaseline.UnknownNoTraffic:
		return "the replayed traffic has no generation requests"
	case apibaseline.UnknownMissingTokens:
		return "some replayed requests have no token counts"
	case apibaseline.UnknownSpanTooShort:
		return "the replayed requests arrived over less than a minute"
	}
	return code
}

func currentAPILatency(latency *CurrentAPILatency, trace *domain.ReplayTrace, replayReason string) {
	if trace == nil {
		latency.Reason = replayReason
		if latency.Reason == "" {
			latency.Reason = "the replayed traffic record was not found"
		}
		return
	}
	observed, err := replay.TraceLatency(*trace)
	if err != nil || observed.Requests == 0 {
		latency.Reason = "the replayed traffic holds no generation requests"
		return
	}
	start, end := trace.WindowStart, trace.WindowEnd
	latency.Basis, latency.WindowStart, latency.WindowEnd, latency.Requests = BasisObservedLiveTraffic, &start, &end, observed.Requests
	latency.TTFTP95MS, latency.LatencyP95MS = observed.TTFTP95MS, observed.LatencyP95MS
	if latency.TTFTP95MS == nil {
		latency.Reason = "the live requests recorded no time to first token"
	}
}

// currentAPIQuality reads the winner's verdict against the baseline, which
// subject names in a reason, by the shared reading: the newest verdict for the
// winner's run and revision.
func currentAPIQuality(quality *CurrentAPIQuality, e Evidence, winnerID, subject string) {
	if winnerID == "" {
		quality.Reason = "no setup was chosen, so no verdict compares one with " + subject
		if !e.CurrentAPI.migrationVerdicts().Read {
			// Without the verdicts, whether a setup was chosen is not known.
			quality.Reason = "not known: the verdicts against " + subject + " could not be read"
		}
		return
	}
	var winner domain.OptimizationCandidateRun
	for _, run := range e.Campaign.Candidates {
		if run.ID == winnerID {
			winner = run
		}
	}
	if winner.ID == "" {
		winner.ID = winnerID
	}
	verdicts := e.CurrentAPI.migrationVerdicts()
	reading := optimizationcampaign.ReadMigrationVerdict(winner, verdicts)
	switch {
	case !verdicts.Read:
		quality.Reason = "not known: the verdicts against " + subject + " could not be read"
		return
	case !reading.Known:
		quality.Reason = "the winning setup has no signed verdict against " + subject
		return
	}
	var payload qualityevidence.MigrationVerdict
	if json.Unmarshal([]byte(reading.Row.PayloadJSON), &payload) != nil {
		quality.Reason = "the winning setup's verdict against " + subject + " could not be decoded"
		return
	}
	margin, winnerScore := payload.MarginPercent, payload.CandidateScore
	quality.Verdict, quality.Basis, quality.VerdictID = reading.Verdict, BasisMigrationVerdict, reading.Row.ID
	quality.Suite, quality.Evaluator, quality.MarginPercent = payload.Suite, payload.Evaluator, &margin
	quality.CurrentAPIScore, quality.WinnerScore = payload.ReferenceScore, &winnerScore
	if payload.Bootstrap != nil {
		quality.IntervalLowerPercent, quality.IntervalUpperPercent = payload.Bootstrap.IntervalLowerPercent, payload.Bootstrap.IntervalUpperPercent
	}
	if reading.Verdict != releaseguard.QualityPass {
		quality.Reason = reading.Row.Code
	}
}

// currentAPIFields formats the current API section for every renderer.
func currentAPIFields(current CurrentAPI) []ViewField {
	fields := []ViewField{{"Endpoint", current.Endpoint + " · binding " + current.Binding}}
	if current.Model != "" {
		fields = append(fields, ViewField{"Model", current.Model})
	}
	cost := current.Cost
	if cost.MonthlyUSD != nil || cost.BlendedUSDPerMillionTokens != nil {
		authority := map[string]string{apibaseline.AuthorityListPrice: "list price", apibaseline.AuthorityContract: "your contract"}[cost.Authority]
		line := orUnknown(cost.MonthlyUSD, usd) + " a month at your traffic · " + orUnknown(cost.BlendedUSDPerMillionTokens, usd) + " per 1M tokens (" + authority
		if cost.ValidUntil != nil {
			line += ", valid until " + cost.ValidUntil.Format("2 Jan 2006")
		}
		fields = append(fields, ViewField{"Cost", line + ")"})
	} else {
		fields = append(fields, ViewField{"Cost", "unknown: " + emptyAs(cost.Reason, "missing input")})
	}
	if cost.Withheld != "" {
		fields = append(fields, ViewField{"After switching", "the chosen setup is " + PriceWithheldText})
	} else if cost.WinnerMonthlyUSD != nil {
		line := usd(*cost.WinnerMonthlyUSD) + " a month for the chosen setup at the same traffic"
		if cost.MonthlyChangeUSD != nil && cost.MonthlyChangePercent != nil {
			line += " · " + signedUSD(*cost.MonthlyChangeUSD) + " (" + signedPercent(*cost.MonthlyChangePercent) + ")"
		}
		fields = append(fields, ViewField{"After switching", line})
	} else if cost.MonthlyUSD != nil {
		fields = append(fields, ViewField{"After switching", "unknown: " + emptyAs(cost.Reason, "the chosen setup's monthly cost is unknown")})
	}
	latency := current.Latency
	if latency.Basis == BasisObservedLiveTraffic {
		line := "p95 first token " + orUnknown(latency.TTFTP95MS, ms) + " · p95 total " + orUnknown(latency.LatencyP95MS, ms) + " on " + strconv.Itoa(latency.Requests) + " live requests"
		if latency.WinnerTTFTP95MS != nil {
			line += " · chosen setup p95 first token " + ms(*latency.WinnerTTFTP95MS)
		}
		fields = append(fields, ViewField{"Observed latency", line + ". " + latency.Note})
	} else {
		fields = append(fields, ViewField{"Observed latency", "unknown: " + emptyAs(latency.Reason, "missing input")})
	}
	quality := current.Quality
	if quality.Basis == BasisMigrationVerdict {
		line := quality.Verdict + " · " + current.words().score + " " + orUnknown(quality.CurrentAPIScore, score) + ", chosen setup " + orUnknown(quality.WinnerScore, score)
		if quality.IntervalUpperPercent != nil && quality.MarginPercent != nil {
			line += " · quality drop at most " + percent(math.Max(0, *quality.IntervalUpperPercent)) + " (95% interval) against a " + percent(*quality.MarginPercent) + " margin"
		}
		if quality.Suite != "" {
			line += " · " + quality.Suite + " graded by " + quality.Evaluator
		}
		fields = append(fields, ViewField{"Answer quality", line})
	} else {
		fields = append(fields, ViewField{"Answer quality", "unknown: " + emptyAs(quality.Reason, "missing input")})
	}
	return fields
}
