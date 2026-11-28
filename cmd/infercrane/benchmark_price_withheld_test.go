package main

import (
	"encoding/json"
	"testing"

	"github.com/infercrane/infercrane/internal/pricewithheld"
)

// A benchmark whose price the control plane withholds reads "priced at
// InferCrane's rate, not shown" in the CLI, never a blank or a price.
func TestTheCLISaysAWithheldPriceIsNotShown(t *testing.T) {
	served := pricewithheld.CostMetadata(true, `{"available":true,"hourly":0.83,"source":"https://api.runpod.io/graphql","evidence_class":"provider_reported","price_origin":"operator_catalog"}`)
	var cost map[string]any
	if err := json.Unmarshal([]byte(served), &cost); err != nil {
		t.Fatal(err)
	}
	if words := costWords(cost); words != pricewithheld.Text {
		t.Fatalf("benchmark cost line: %q", words)
	}
	if value := nestedValue(map[string]any{"cost_metadata": cost}, "cost_metadata", "hourly"); value != "not shown" {
		t.Fatalf("lab hourly column: %q", value)
	}
	tps := 1300.0
	raw, _ := json.Marshal(map[string]any{"id": "bench-1", "output_token_throughput": tps, "cost_metadata": json.RawMessage(served)})
	measurement, ok := parseWatchBenchmark(raw, "bench-1")
	if !ok || !measurement.CostWithheld || measurement.CostPerMillon != nil {
		t.Fatalf("watch measurement: %+v", measurement)
	}
	priced := `{"available":true,"hourly":0.83,"source":"your-invoice","evidence_class":"measured"}`
	if costWords(map[string]any{"available": true, "hourly": 0.83}) == pricewithheld.Text || pricewithheld.CostMetadata(true, priced) == served {
		t.Fatal("a price that is not withheld reads as withheld")
	}
}
