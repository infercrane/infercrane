package pricewithheld

import (
	"encoding/json"
	"strings"
	"testing"
)

// states says whether a served document still names the operator's price or
// its supplier.
func states(served string) bool {
	return strings.Contains(served, "0.83") || strings.Contains(served, "0.44") || strings.Contains(served, "runpod")
}

// A price is served on a control plane that sells managed compute only when
// it is the tenant's: an operator quote, a row from before the marker that is
// not measured cost evidence, and metadata that does not parse are withheld.
// Metadata without any price is served as is, and a self-hosted control plane
// withholds nothing.
func TestOnlyTheTenantsPriceIsServed(t *testing.T) {
	quote := func(origin string) string {
		row := map[string]any{"available": true, "hourly": 0.83, "currency": "USD", "source": "https://api.runpod.io/graphql", "evidence_class": "provider_reported"}
		if origin != "" {
			row[OriginKey] = origin
		}
		encoded, _ := json.Marshal(row)
		return string(encoded)
	}
	recorded := `{"available":true,"hourly":1.2,"currency":"USD","source":"your-invoice","evidence_class":"measured"}`
	for name, test := range map[string]struct {
		cost     string
		withheld bool
	}{
		"an operator quote":                      {quote(OriginOperator), true},
		"the tenant's own connection":            {quote(OriginTenantConnection), false},
		"cost evidence the tenant recorded":      {quote(OriginTenantRecorded), false},
		"a quote recorded before the marker":     {quote(""), true},
		"tenant cost recorded before the marker": {recorded, false},
		"an origin that is not a string":         {`{"available":true,"hourly":0.83,"price_origin":7}`, true},
		"an origin nobody writes":                {`{"available":true,"hourly":0.83,"price_origin":"tenant"}`, true},
		"hourly as a string":                     {`{"available":true,"hourly":"0.44","source":"https://api.runpod.io/graphql"}`, true},
		"hourly with available false":            {`{"available":false,"hourly":0.44,"reason":"quote expired"}`, true},
		"a source without a price":               {`{"available":false,"source":"https://api.runpod.io/graphql"}`, true},
		"a price under a key nobody writes":      {`{"available":false,"hourly_usd":0.44}`, true},
		"an empty string":                        {``, true},
		"null":                                   {`null`, true},
		"an array":                               {`[{"hourly":0.44}]`, true},
		"not JSON":                               {`not json`, true},
		"no price":                               {`{"available":false,"reason":"no fresh quote"}`, false},
		"no price, hourly null":                  {`{"available":false,"hourly":null,"reason":"no fresh quote"}`, false},
		"the agent's own GPUs":                   {`{"available":false,"reason":"the setup ran on the customer's own GPUs, measured by an InferCrane agent; no hourly rate is declared"}`, false},
		"a withheld object, served again":        {CostMetadata(true, quote(OriginOperator)), false},
	} {
		if got := Withheld(false, test.cost); got {
			t.Errorf("%s: withheld on a self-hosted control plane", name)
		}
		if served := CostMetadata(false, test.cost); served != test.cost {
			t.Errorf("%s: self-hosted served %s, recorded %s", name, served, test.cost)
		}
		if got := Withheld(true, test.cost); got != test.withheld {
			t.Errorf("%s: withheld %v, want %v", name, got, test.withheld)
		}
		served := CostMetadata(true, test.cost)
		if !test.withheld {
			if served != test.cost {
				t.Errorf("%s: served %s, recorded %s", name, served, test.cost)
			}
			continue
		}
		var parsed map[string]any
		if err := json.Unmarshal([]byte(served), &parsed); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if parsed["available"] != false || parsed["withheld"] != Marker || parsed["reason"] != Text || states(served) || len(parsed) != 3 {
			t.Errorf("%s: served %s", name, served)
		}
	}
}

// The readers that parse served cost metadata for a price (FinOps,
// recommendations, the Lab, the CLI) find none in the withheld object.
func TestTheWithheldObjectCarriesNoPrice(t *testing.T) {
	var cost struct {
		Available bool     `json:"available"`
		Hourly    *float64 `json:"hourly"`
		Source    string   `json:"source"`
		Currency  string   `json:"currency"`
	}
	served := CostMetadata(true, `{"available":true,"hourly":0.83,"source":"https://api.runpod.io/graphql"}`)
	if err := json.Unmarshal([]byte(served), &cost); err != nil || cost.Available || cost.Hourly != nil || cost.Source != "" || cost.Currency != "" {
		t.Fatalf("served %s: %+v %v", served, cost, err)
	}
}

// A campaign candidate's measured evidence carries the benchmark's cost
// metadata as "cost": the operator's price is withheld from it, the rest of
// the evidence stays, and evidence that is not an object is withheld whole.
func TestCandidateEvidenceWithholdsTheRate(t *testing.T) {
	operator := `{"benchmark_id":"b-1","ttft_p95_ms":180,"cost":{"available":true,"hourly":0.83,"source":"https://api.runpod.io/graphql","price_origin":"operator_catalog"}}`
	tenant := `{"benchmark_id":"b-2","cost":{"available":true,"hourly":1.17,"source":"runpod-account","price_origin":"tenant_connection"}}`
	for name, test := range map[string]struct {
		managed      bool
		evidence     string
		served       string
		keepsMeasure bool
	}{
		"self-hosted":                 {false, operator, operator, true},
		"the tenant's connection":     {true, tenant, tenant, true},
		"no measurement yet":          {true, `{}`, `{}`, false},
		"null":                        {true, `null`, `null`, false},
		"an operator quote":           {true, operator, "", true},
		"evidence that is not object": {true, `[0.83]`, "", false},
	} {
		served := Evidence(test.managed, test.evidence)
		if test.served != "" {
			if served != test.served {
				t.Errorf("%s: served %s", name, served)
			}
			continue
		}
		if states(served) || !strings.Contains(served, Marker) {
			t.Errorf("%s: served %s", name, served)
		}
		if test.keepsMeasure && (!strings.Contains(served, `"ttft_p95_ms":180`) || !strings.Contains(served, `"benchmark_id":"b-1"`)) {
			t.Errorf("%s: dropped the measurement: %s", name, served)
		}
	}
}

// A Release Guard evaluation shows the sourced hourly cost of each side only
// when it is the tenant's: the operator's price leaves the metrics and the
// cost reason, which keeps its percentage limit and message.
func TestGuardEvaluationWithholdsTheRate(t *testing.T) {
	metrics := func(activeOrigin, candidateOrigin string) string {
		side := func(cost float64, origin string) map[string]any {
			value := map[string]any{"requests": 100, "sourced_hourly_cost": cost}
			if origin != "" {
				value["sourced_hourly_cost_origin"] = origin
			}
			return value
		}
		encoded, _ := json.Marshal(map[string]any{"active": side(0.44, activeOrigin), "candidate": side(0.83, candidateOrigin)})
		return string(encoded)
	}
	reasons := `[{"code":"cost_regression","metric":"sourced_hourly_cost","active":0.44,"candidate":0.83,"limit":10,"message":"Candidate sourced cost regression 88.6% exceeds policy"},{"code":"ttft_regression","metric":"p95_ttft_ms","active":100,"candidate":180,"limit":20,"message":"m"}]`
	tenant := metrics(OriginTenantRecorded, OriginTenantConnection)
	if m, r := GuardEvaluation(false, metrics(OriginOperator, OriginOperator), reasons); m != metrics(OriginOperator, OriginOperator) || r != reasons {
		t.Fatalf("self-hosted: %s %s", m, r)
	}
	if m, r := GuardEvaluation(true, tenant, reasons); m != tenant || r != reasons {
		t.Fatalf("the tenant's prices: %s %s", m, r)
	}
	for name, recorded := range map[string]string{
		"an operator quote":                metrics(OriginTenantRecorded, OriginOperator),
		"an evaluation recorded before it": metrics("", ""),
		"metrics that do not parse":        `not json`,
	} {
		m, r := GuardEvaluation(true, recorded, reasons)
		if strings.Contains(m, "0.83") || strings.Contains(r, "0.83") || strings.Contains(r, "0.44") || !strings.Contains(m, Marker) {
			t.Errorf("%s: metrics %s reasons %s", name, m, r)
		}
		if !strings.Contains(r, "88.6%") || !strings.Contains(r, `"limit":10`) || !strings.Contains(r, `"active":100`) || !strings.Contains(r, `"candidate":180`) {
			t.Errorf("%s: lost what is not a price: %s", name, r)
		}
	}
	if m, r := GuardEvaluation(true, metrics(OriginOperator, OriginOperator), `not json`); r != "[]" || strings.Contains(m, "0.83") {
		t.Fatalf("reasons that do not parse: %s %s", m, r)
	}
	if m, r := GuardEvaluation(true, `{"active":{"requests":3},"candidate":{"requests":4}}`, `[]`); m != `{"active":{"requests":3},"candidate":{"requests":4}}` || r != `[]` {
		t.Fatalf("no cost: %s %s", m, r)
	}
}

// A campaign quote is the tenant's when the setup names its own connection,
// and the operator's otherwise.
func TestQuoteOrigin(t *testing.T) {
	if QuoteOrigin("conn-1") != OriginTenantConnection || QuoteOrigin("") != OriginOperator || QuoteOrigin("  ") != OriginOperator {
		t.Fatal("quote origin")
	}
	if Origin(`{"price_origin":"tenant_recorded"}`) != OriginTenantRecorded || Origin(`{"evidence_class":"measured"}`) != OriginTenantRecorded || Origin(`{"hourly":1}`) != OriginOperator || Origin(`[]`) != "" {
		t.Fatal("origin")
	}
}
