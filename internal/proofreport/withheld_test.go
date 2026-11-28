package proofreport

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"html"
	"strings"
	"testing"

	"github.com/infercrane/infercrane/internal/optimizationreport"
)

// On a control plane that sells managed compute, a run on InferCrane's
// compute is priced at InferCrane's rate. The Proof Report shows no hourly
// price, cost per token or dollar amount for it, keeps every percentage and
// GPU hour, and decides exactly as it does without the rule.
func TestInferCranesRateIsNotShown(t *testing.T) {
	f := goodRun("run-a", 16, 0.30)
	plain := assemble(t, f)
	f.managed = true
	report := assemble(t, f)
	before, after := plain.Workloads[0].Runs[0], report.Workloads[0].Runs[0]

	if after.Claim.Claim != before.Claim.Claim || after.Saving.State != SavingVerified || before.Saving.State != SavingVerified || after.Outcome != before.Outcome ||
		report.Workloads[0].Verdict != plain.Workloads[0].Verdict || report.Summary.VerifiedWorkloads != plain.Summary.VerifiedWorkloads || len(after.Saving.Reasons) != 0 {
		t.Fatalf("decisions changed: claim %s → %s, saving %s → %s", before.Claim.Claim, after.Claim.Claim, before.Saving.State, after.Saving.State)
	}
	for index, number := range after.Numbers {
		if number.Decision != before.Numbers[index].Decision {
			t.Fatalf("%s decided %s, without the rule %s", number.Key, number.Decision, before.Numbers[index].Decision)
		}
	}
	kept := []struct {
		name      string
		was, now  *float64
		mustExist bool
	}{
		{"output per GPU", before.Saving.OutputPerGPUChange, after.Saving.OutputPerGPUChange, true},
		{"cost per 1M change", before.Saving.CostPerMillionChange, after.Saving.CostPerMillionChange, true},
		{"GPU hours change", before.Saving.GPUHoursChange, after.Saving.GPUHoursChange, true},
		{"monthly GPU hours before", before.Saving.MonthlyGPUHoursBefore, after.Saving.MonthlyGPUHoursBefore, true},
		{"monthly GPU hours after", before.Saving.MonthlyGPUHoursAfter, after.Saving.MonthlyGPUHoursAfter, true},
		{"summary cost per 1M change", plain.Workloads[0].CostPerMillionChange, report.Summary.CostPerMillionChange, true},
	}
	for _, value := range kept {
		if value.was == nil || !near(value.now, *value.was) {
			t.Errorf("%s: %v, without the rule %v", value.name, value.now, value.was)
		}
	}

	for _, setup := range []*Setup{after.Before, after.After} {
		if setup.HourlyUSD != nil || setup.PriceSource != "" || setup.PriceWithheld != optimizationreport.PriceWithheldInferCraneRate {
			t.Fatalf("setup = %+v", setup)
		}
	}
	for _, number := range after.Numbers {
		if number.Key == optimizationreport.MetricCostPerMillion && (number.Before != nil || number.After != nil || number.ChangePercent == nil || number.Withheld == "") {
			t.Fatalf("cost = %+v", number)
		}
	}
	saving := after.Saving
	if saving.MonthlyCostBeforeUSD != nil || saving.MonthlyCostAfterUSD != nil || saving.MonthlySavingUSD != nil || saving.AnnualSavingUSD != nil ||
		saving.Withheld != optimizationreport.PriceWithheldInferCraneRate || saving.MonthlyUnavailableReason != optimizationreport.PriceWithheldText {
		t.Fatalf("saving = %+v", saving)
	}
	if report.Summary.MonthlySavingUSD != nil || report.Summary.AnnualSavingUSD != nil || !strings.Contains(report.Summary.Headline, "cost per output token at least 23.1% lower") {
		t.Fatalf("summary = %+v", report.Summary)
	}
	for _, item := range report.Unknown {
		if strings.Contains(item, "monthly saving") {
			t.Errorf("a withheld amount is listed as unknown: %s", item)
		}
	}
	if !strings.Contains(strings.Join(report.Limits, "\n"), "InferCrane's managed compute is priced at InferCrane's rate, not shown") {
		t.Fatalf("limits = %q", report.Limits)
	}

	// Signed as served, and no rendering states a price.
	seed := sha256.Sum256([]byte("proof report test key"))
	key := ed25519.NewKeyFromSeed(seed[:])
	document, err := Sign(report, key)
	if err != nil {
		t.Fatal(err)
	}
	page, err := HTML(document)
	if err != nil {
		t.Fatal(err)
	}
	priced, _ := Sign(plain, key)
	for name, rendering := range map[string]string{"markdown": string(Markdown(document)), "html": html.UnescapeString(string(page)), "text": Text(document)} {
		if !strings.Contains(rendering, optimizationreport.PriceWithheldText) {
			t.Errorf("%s does not say the price is withheld", name)
		}
		for _, amount := range []string{"$0.80", money(*before.Saving.MonthlySavingUSD), money(*before.Saving.MonthlyCostBeforeUSD)} {
			if strings.Contains(rendering, amount) {
				t.Errorf("%s states %s", name, amount)
			}
		}
	}
	if !strings.Contains(string(Markdown(priced)), "$0.80") {
		t.Fatal("the priced rendering does not state the price the test looks for")
	}
	saved, _ := json.MarshalIndent(document, "", "  ")
	if strings.Contains(string(saved), `"hourly_usd_per_replica": 0.8`) || strings.Contains(string(saved), "your-aws-price-list") {
		t.Fatal("the served report states the price or its source")
	}
	if verified, err := Verify(saved, key.Public().(ed25519.PublicKey)); err != nil || !verified.Pinned || verified.Digest != report.ReportDigest {
		t.Fatalf("verify: %+v %v", verified, err)
	}
}
