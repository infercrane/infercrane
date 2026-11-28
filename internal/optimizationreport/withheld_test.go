package optimizationreport

import (
	"crypto/ed25519"
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/infercrane/infercrane/internal/passport"
)

// managed is the evidence as a control plane that sells managed compute reads
// it.
func managed(f fixture) Evidence {
	evidence := f.evidence()
	evidence.ManagedCompute = true
	return evidence
}

// decisions is everything in a report that is decided rather than priced:
// with the rule on or off it must not change.
func decisions(report Report) map[string]any {
	out := map[string]any{"outcome": report.Outcome, "quality": report.Quality, "noise": report.Noise, "warnings": report.Warnings, "unknown": report.Unknown,
		"monthly": []any{report.Monthly.Basis, report.Monthly.Decision, report.Monthly.MonthlyOutputTokens}, "bottleneck": report.Bottleneck}
	for _, metric := range report.Metrics {
		out["metric "+metric.Key] = []any{metric.Decision, metric.Basis, metric.NoiseFloorPercent}
	}
	for _, candidate := range report.Candidates {
		out["candidate "+candidate.ID] = []any{candidate.Role, candidate.State, candidate.VersusBaseline, candidate.Confirmation, candidate.Guards, candidate.Regressions, candidate.OutputTokensPerSecond, candidate.Technique}
	}
	return out
}

// On a control plane that sells managed compute, every setup measured on the
// operator's compute is priced at InferCrane's rate: no amount that states it
// is in the report, the changes between two such setups stay, and every
// decision is the one the report makes without the rule.
func TestInferCranesRateIsWithheldOnManagedCompute(t *testing.T) {
	plain, report := Assemble(winnerFixture().evidence()), Assemble(managed(winnerFixture()))
	plainCost, cost := metricByKey(t, plain, MetricCostPerMillion), metricByKey(t, report, MetricCostPerMillion)
	if plain.Appendix.Winner.HourlyUSD == nil || plainCost.Baseline == nil || plainCost.ChangePercent == nil || plain.Monthly.BaselineUSD == nil {
		t.Fatalf("the fixture states no price to withhold: %+v %+v", plainCost, plain.Monthly)
	}
	if !reflect.DeepEqual(decisions(plain), decisions(report)) {
		t.Fatalf("decisions changed:\n%v\n%v", decisions(plain), decisions(report))
	}
	for _, setup := range []*Setup{report.Appendix.Baseline, report.Appendix.Winner} {
		if setup.HourlyUSD != nil || setup.PriceSource != "" || setup.PriceWithheld != PriceWithheldInferCraneRate {
			t.Fatalf("setup = %+v", setup)
		}
	}
	if cost.Baseline != nil || cost.Winner != nil || cost.Withheld != PriceWithheldInferCraneRate || !near(cost.ChangePercent, *plainCost.ChangePercent) {
		t.Fatalf("cost = %+v", cost)
	}
	monthly := report.Monthly
	if monthly.BaselineUSD != nil || monthly.WinnerUSD != nil || monthly.ChangeUSD != nil || monthly.Withheld != PriceWithheldInferCraneRate || !near(monthly.ChangePercent, *plain.Monthly.ChangePercent) {
		t.Fatalf("monthly = %+v", monthly)
	}
	for _, candidate := range report.Candidates {
		if candidate.CostPerMillionOutputTokens != nil || candidate.CostWithheld != PriceWithheldInferCraneRate {
			t.Fatalf("candidate %s cost = %v %q", candidate.ID, candidate.CostPerMillionOutputTokens, candidate.CostWithheld)
		}
	}
	// No byte of the served report states the price: neither the hourly rate
	// nor a cost per token, and the rendering says why.
	encoded, _ := json.Marshal(report)
	if strings.Count(string(encoded), `"hourly_usd_per_replica":null`) != 2 {
		t.Errorf("an hourly price is stated: %s", encoded)
	}
	for _, value := range []float64{*plainCost.Baseline, *plainCost.Winner, *plain.Monthly.BaselineUSD, *plain.Monthly.WinnerUSD} {
		if strings.Contains(string(encoded), strconv.FormatFloat(value, 'g', -1, 64)) {
			t.Errorf("the report states %v", value)
		}
	}
	if strings.Contains(string(encoded), plain.Appendix.Winner.PriceSource) {
		t.Error("the report names the price source")
	}
	_, key, err := passport.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	document, err := Sign(report, key)
	if err != nil {
		t.Fatal(err)
	}
	text := Text(document)
	if !strings.Contains(text, PriceWithheldText) || strings.Contains(text, "per hour per replica") {
		t.Fatalf("text:\n%s", text)
	}
	// The report is signed as served: it verifies against the signing key.
	saved, _ := json.MarshalIndent(document, "", "  ")
	if verified, err := Verify(saved, key.Public().(ed25519.PublicKey)); err != nil || !verified.Pinned || verified.Digest != report.ReportDigest {
		t.Fatalf("verify: %+v %v", verified, err)
	}
	if report.ReportDigest == plain.ReportDigest {
		t.Fatal("the withheld report kept the digest of the priced one")
	}
}

// The tenant's own compute connection is the customer's price: on a control
// plane that sells managed compute the report is the same as without the
// rule. Against a setup at InferCrane's rate, a shown price would state that
// rate through the change, so the change goes too, and the decision stays.
func TestTheCustomersOwnPriceStays(t *testing.T) {
	own := winnerFixture()
	for index := range own.arms {
		own.arms[index].connection = "conn-own"
	}
	if plain, report := Assemble(own.evidence()), Assemble(managed(own)); !reflect.DeepEqual(plain, report) {
		t.Fatal("a setup on the customer's own connection changed under the rule")
	}

	mixed := winnerFixture()
	mixed.arms[0].connection = "conn-own" // the current setup; the winner runs on InferCrane's compute
	plain, report := Assemble(mixed.evidence()), Assemble(managed(mixed))
	if !reflect.DeepEqual(decisions(plain), decisions(report)) {
		t.Fatal("decisions changed")
	}
	cost := metricByKey(t, report, MetricCostPerMillion)
	if cost.Baseline == nil || cost.Winner != nil || cost.ChangePercent != nil || cost.Withheld != PriceWithheldInferCraneRate || cost.Decision != metricByKey(t, plain, MetricCostPerMillion).Decision {
		t.Fatalf("cost = %+v", cost)
	}
	if report.Appendix.Baseline.HourlyUSD == nil || report.Appendix.Baseline.PriceWithheld != "" || report.Appendix.Winner.PriceWithheld != PriceWithheldInferCraneRate {
		t.Fatalf("setups = %+v %+v", report.Appendix.Baseline, report.Appendix.Winner)
	}
	if monthly := report.Monthly; monthly.BaselineUSD == nil || monthly.WinnerUSD != nil || monthly.ChangeUSD != nil || monthly.ChangePercent != nil || monthly.Decision != plain.Monthly.Decision {
		t.Fatalf("monthly = %+v", monthly)
	}
}

// A self-hosted control plane does not sell managed compute: its operator's
// prices are the customer's own, and nothing is withheld.
func TestASelfHostedControlPlaneWithholdsNothing(t *testing.T) {
	report := Assemble(winnerFixture().evidence())
	encoded, _ := json.Marshal(report)
	if strings.Contains(string(encoded), PriceWithheldInferCraneRate) || report.Appendix.Winner.HourlyUSD == nil {
		t.Fatalf("a self-hosted report withheld a price: %+v", report.Appendix.Winner)
	}
}
