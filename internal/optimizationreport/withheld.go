package optimizationreport

import "github.com/infercrane/infercrane/internal/pricewithheld"

// No InferCrane price is published. On a control plane that sells managed
// compute (Evidence.ManagedCompute), a setup measured without the tenant's
// own compute connection ran on InferCrane's compute: what the customer pays
// for it is InferCrane's rate, and the price recorded with the measurement is
// InferCrane's supplier cost. Neither is the customer's compute price, so the
// report shows neither. What stays is what states no price: output per GPU,
// GPU hours, every decision, and a cost change between two setups that are
// both at InferCrane's rate, whose ratio does not depend on it.

// PriceWithheldInferCraneRate marks a price the report does not show, the
// same marker every served benchmark carries (pricewithheld).
const PriceWithheldInferCraneRate = pricewithheld.Marker

// PriceWithheldText is how every rendering says so.
const PriceWithheldText = pricewithheld.Text

// withholdInferCraneRate empties every amount that states a price at
// InferCrane's rate, after every decision has been made from it. A change
// between a setup at InferCrane's rate and one at a shown price would state
// the rate, so it goes too; between two at InferCrane's rate it stays.
func withholdInferCraneRate(report *Report, baseline, winner *arm, arms map[string]*arm) {
	ours := func(a *arm) bool { return a != nil && a.inferCranePriced }
	priced := false
	for _, current := range arms {
		priced = priced || ours(current)
	}
	if !priced {
		return
	}
	// drop empties one amount and says whether it held one.
	drop := func(value **float64) bool {
		held := *value != nil
		*value = nil
		return held
	}
	for _, setup := range []*Setup{report.Appendix.Baseline, report.Appendix.Winner} {
		if setup != nil && ours(arms[setup.CandidateID]) && drop(&setup.HourlyUSD) {
			setup.PriceSource, setup.PriceWithheld = "", PriceWithheldInferCraneRate
		}
	}
	for index := range report.Candidates {
		if candidate := &report.Candidates[index]; ours(arms[candidate.ID]) && drop(&candidate.CostPerMillionOutputTokens) {
			candidate.CostWithheld = PriceWithheldInferCraneRate
		}
	}
	before, after := ours(baseline), ours(winner)
	// mixed: one side at InferCrane's rate and the other at a price the
	// report shows, so their ratio and difference would state the rate.
	mixed := before != after && baseline != nil && winner != nil
	for index := range report.Metrics {
		metric := &report.Metrics[index]
		if metric.Key != MetricCostPerMillion {
			continue
		}
		dropped := before && drop(&metric.Baseline)
		dropped = after && drop(&metric.Winner) || dropped
		dropped = mixed && drop(&metric.ChangePercent) || dropped
		if dropped {
			metric.Withheld = PriceWithheldInferCraneRate
		}
	}
	monthly := &report.Monthly
	dropped := before && drop(&monthly.BaselineUSD)
	dropped = after && drop(&monthly.WinnerUSD) || dropped
	dropped = (before || after) && drop(&monthly.ChangeUSD) || dropped
	dropped = mixed && drop(&monthly.ChangePercent) || dropped
	if dropped {
		monthly.Withheld = PriceWithheldInferCraneRate
	}
	// The closed API's own cost is the customer's rate card; the chosen
	// setup's side and the change against it would state InferCrane's rate.
	if current := report.CurrentAPI; current != nil && after {
		cost := &current.Cost
		dropped := drop(&cost.WinnerMonthlyUSD)
		dropped = drop(&cost.MonthlyChangeUSD) || dropped
		dropped = drop(&cost.MonthlyChangePercent) || dropped
		if dropped {
			cost.Withheld = PriceWithheldInferCraneRate
		}
	}
}
