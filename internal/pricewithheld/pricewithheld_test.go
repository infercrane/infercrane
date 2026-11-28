package pricewithheld

import (
	"encoding/json"
	"strings"
	"testing"
)

// A price at InferCrane's rate is withheld only on a control plane that sells
// managed compute; the tenant's own connection or recorded cost stays, and a
// row from before the marker is read from its evidence class.
func TestOnlyInferCranesRateIsWithheld(t *testing.T) {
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
		managed  bool
		cost     string
		withheld bool
	}{
		"an operator quote on managed compute":             {true, quote(OriginOperator), true},
		"an operator quote on a self-hosted control plane": {false, quote(OriginOperator), false},
		"the tenant's own connection":                      {true, quote(OriginTenantConnection), false},
		"cost evidence the tenant recorded":                {true, quote(OriginTenantRecorded), false},
		"a quote recorded before the marker":               {true, quote(""), true},
		"tenant cost evidence recorded before the marker":  {true, recorded, false},
		"no price": {true, `{"available":false,"reason":"no fresh quote"}`, false},
		"not JSON": {true, `not json`, false},
	} {
		if got := Withheld(test.managed, test.cost); got != test.withheld {
			t.Errorf("%s: withheld %v, want %v", name, got, test.withheld)
		}
		served := CostMetadata(test.managed, test.cost)
		if !test.withheld {
			if served != test.cost {
				t.Errorf("%s: served %s, recorded %s", name, served, test.cost)
			}
			continue
		}
		var parsed map[string]any
		if err := json.Unmarshal([]byte(served), &parsed); err != nil {
			t.Fatal(err)
		}
		if parsed["available"] != false || parsed["withheld"] != Marker || parsed["reason"] != Text || strings.Contains(served, "0.83") || strings.Contains(served, "runpod") {
			t.Errorf("%s: served %s", name, served)
		}
	}
}

// A campaign quote is the tenant's when the setup names its own connection,
// and the operator's otherwise.
func TestQuoteOrigin(t *testing.T) {
	if QuoteOrigin("conn-1") != OriginTenantConnection || QuoteOrigin("") != OriginOperator || QuoteOrigin("  ") != OriginOperator {
		t.Fatal("quote origin")
	}
}
