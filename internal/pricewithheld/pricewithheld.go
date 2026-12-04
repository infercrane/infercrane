// Package pricewithheld keeps the price of InferCrane's managed compute out
// of the surfaces that would present it as the customer's own cost.
//
// On a control plane that sells managed compute (InferCrane Cloud,
// INFERCRANE_MANAGED_DEPLOYMENTS_ENABLED), a benchmark priced from the
// operator's catalog ran on InferCrane's compute: its recorded hourly price is
// the compute provider's list price, not what the customer pays InferCrane.
// The benchmark rows, passports, the Lab, recommendations, the FinOps
// fallback, campaign candidate evidence and Release Guard views withhold it.
// Some older surfaces still show it (docs/features/benchmarking.md lists
// them), and the same list price is public in the GPU price catalog. A price
// quoted through the tenant's own compute connection, or one the tenant
// recorded, is theirs and stays. On a self-hosted control plane the operator
// is the customer, and nothing is withheld.
//
// Every benchmark records where its price came from in its cost metadata
// (OriginKey). A row recorded before the marker is read from its evidence
// class: measured cost evidence is what the tenant recorded; a quote is the
// operator's.
//
// On a control plane that sells managed compute this package fails closed:
// cost metadata is served as recorded only when it is a JSON object that
// carries no price at all or whose price is the tenant's. Anything else,
// metadata that does not parse included, is withheld.
package pricewithheld

import (
	"bytes"
	"encoding/json"
	"strings"
)

// Marker is what a served field carries in place of a withheld price.
const Marker = "infercrane_rate"

// Text is how every rendering says so.
const Text = "priced at InferCrane's rate, not shown"

// OriginKey names, inside a benchmark's cost metadata, where its price came
// from.
const OriginKey = "price_origin"

// Where a recorded price came from.
const (
	// OriginOperator is a quote from the operator's price catalog: on a
	// control plane that sells managed compute, InferCrane's.
	OriginOperator = "operator_catalog"
	// OriginTenantConnection is a quote through the tenant's own compute
	// connection, from their own account.
	OriginTenantConnection = "tenant_connection"
	// OriginTenantRecorded is cost evidence the tenant recorded for its
	// deployment.
	OriginTenantRecorded = "tenant_recorded"
)

// priceFree are the cost metadata keys that hold neither a dollar figure nor
// the name of a supplier. Every writer (the campaign benchmark executor, the
// tenant's recorded cost evidence, the agent driver) puts its price in
// "hourly" alone and its supplier in "source" and "resource". Any other key,
// from a future writer or an old row, counts as a price.
var priceFree = map[string]bool{
	"available": true, "reason": true, "currency": true, "billing_unit": true,
	"evidence_class": true, "observed_at": true, "valid_until": true,
	"rate_locked": true, "revision_id": true, OriginKey: true, "withheld": true,
}

// QuoteOrigin is the origin of a campaign quote for a setup: the tenant's
// connection when the setup names one, the operator's catalog otherwise,
// the same choice optimizationcampaign.ConnectionPricingAuthority makes.
func QuoteOrigin(computeConnectionID string) string {
	if strings.TrimSpace(computeConnectionID) != "" {
		return OriginTenantConnection
	}
	return OriginOperator
}

// Tenant says whether a price from origin is the tenant's own.
func Tenant(origin string) bool {
	return origin == OriginTenantConnection || origin == OriginTenantRecorded
}

// Origin is where a benchmark's recorded price came from, or "" when its cost
// metadata is not a JSON object or names an origin that is not a string.
func Origin(costMetadata string) string {
	fields, ok := object(costMetadata)
	if !ok {
		return ""
	}
	return origin(fields)
}

func origin(fields map[string]json.RawMessage) string {
	if raw, found := fields[OriginKey]; found && !null(raw) {
		var named string
		if json.Unmarshal(raw, &named) != nil {
			return ""
		}
		return named
	}
	var class string
	if raw, found := fields["evidence_class"]; found && json.Unmarshal(raw, &class) == nil && class == "measured" {
		return OriginTenantRecorded
	}
	return OriginOperator
}

// Withheld says whether a reader may not see a benchmark's cost metadata as
// recorded. Off a control plane that sells managed compute (managed) nothing
// is. On one, the metadata is served only when it is a JSON object that
// either carries no price (every key outside priceFree is null) or whose
// price is the tenant's; anything else is withheld.
func Withheld(managed bool, costMetadata string) bool {
	if !managed {
		return false
	}
	fields, ok := object(costMetadata)
	if !ok {
		return true
	}
	if Tenant(origin(fields)) {
		return false
	}
	for key, value := range fields {
		if !priceFree[key] && !null(value) {
			return true
		}
	}
	return false
}

// CostMetadata is a benchmark's cost metadata as a reader may see it: as
// recorded, or, when Withheld, an object without any price, source or
// resource that says why. That object is itself served as is.
func CostMetadata(managed bool, costMetadata string) string {
	if !Withheld(managed, costMetadata) {
		return costMetadata
	}
	return withheld()
}

// Evidence is a campaign candidate's measured evidence as a reader may see
// it: its "cost" member, a copy of the benchmark's cost metadata, passes
// through CostMetadata. On a control plane that sells managed compute,
// evidence that is neither a JSON object nor null is withheld whole.
func Evidence(managed bool, evidence string) string {
	if !managed || null(json.RawMessage(evidence)) {
		return evidence
	}
	fields, ok := object(evidence)
	if !ok {
		return withheld()
	}
	cost, found := fields["cost"]
	if !found || !Withheld(managed, string(cost)) {
		return evidence
	}
	fields["cost"] = json.RawMessage(withheld())
	encoded, _ := json.Marshal(fields)
	return string(encoded)
}

// GuardCostText replaces a Release Guard cost reason whose comparison
// involves a withheld price: its dollar figures and its percentage would each
// give that price away.
const GuardCostText = "Cost comparison not shown: a revision is priced at InferCrane's rate"

// guardSideKeys are the keys of a Release Guard side (domain.RevisionMetrics)
// that hold no price. sourced_hourly_cost is the price;
// sourced_hourly_cost_origin says whose it is. A side whose price is not the
// tenant's keeps only these keys, so a field added later is left out until
// it is listed here.
var guardSideKeys = map[string]bool{
	"evidence_source": true, "evidence_id": true, "requests": true, "ready_replicas": true,
	"error_rate": true, "p95_ttft_ms": true, "p95_latency_ms": true, "output_tokens_per_second": true,
	"compatible": true, "compatibility_evidence": true, "synthetic_validation": true,
	"quality_score": true, "quality_passed": true, "quality_comparable": true, "quality_evidence_id": true,
	"quality_suite": true, "quality_sample_count": true, "quality_pairing_digest": true, "quality_scores": true,
}

// GuardEvaluation is a Release Guard evaluation's metrics and reasons as a
// reader may see them. The guard compares two revisions' sourced hourly
// cost, read from their benchmarks. On a control plane that sells managed
// compute it fails closed, as Withheld does. The metrics are served as
// recorded only when both sides are objects that either carry no price
// (only guardSideKeys) or whose price is the tenant's (its
// sourced_hourly_cost_origin, absent on evaluations recorded before it).
// Otherwise:
//   - a side keeps only guardSideKeys and says its price is withheld;
//   - metrics that do not parse are withheld whole;
//   - a key beside active, candidate and quality is left out, and the
//     metrics say so (withheld).
//
// A cost reason (metric sourced_hourly_cost, or a code that starts with
// cost_) is served only when both sides carry the tenant's price. Otherwise
// it keeps its code and says the comparison is not shown, because its
// dollar figures and its percentage would each give the price away. Reasons
// that do not parse are withheld as an empty list. The decision is not
// touched.
func GuardEvaluation(managed bool, metrics, reasons string) (string, string) {
	if !managed {
		return metrics, reasons
	}
	const price, origin = "sourced_hourly_cost", "sourced_hourly_cost_origin"
	tenantPriced := 0
	top, ok := object(metrics)
	if !ok {
		metrics = withheld()
	} else {
		served := map[string]json.RawMessage{}
		changed := false
		for key, raw := range top {
			if key == "quality" {
				served[key] = raw
				continue
			}
			if key != "active" && key != "candidate" {
				if !null(raw) {
					served["withheld"], changed = json.RawMessage(`"`+Marker+`"`), true
				}
				continue
			}
			if null(raw) {
				served[key] = raw
				continue
			}
			side, ok := object(string(raw))
			if !ok {
				served[key], changed = json.RawMessage(withheld()), true
				continue
			}
			var from string
			if named, found := side[origin]; found {
				_ = json.Unmarshal(named, &from)
			}
			cost, hasCost := side[price]
			hasCost = hasCost && !null(cost)
			if hasCost && Tenant(from) {
				tenantPriced++
				served[key] = raw
				continue
			}
			kept, dropped := map[string]json.RawMessage{}, false
			for name, value := range side {
				if guardSideKeys[name] {
					kept[name] = value
				} else if !null(value) && name != origin {
					dropped = true
				}
			}
			if !dropped {
				served[key] = raw
				continue
			}
			kept[price+"_withheld"] = json.RawMessage(`"` + Marker + `"`)
			encoded, _ := json.Marshal(kept)
			served[key], changed = encoded, true
		}
		if changed {
			encoded, _ := json.Marshal(served)
			metrics = string(encoded)
		}
	}
	if null(json.RawMessage(reasons)) {
		return metrics, reasons
	}
	var list []map[string]json.RawMessage
	if json.Unmarshal([]byte(reasons), &list) != nil {
		return metrics, "[]"
	}
	if tenantPriced == 2 {
		return metrics, reasons
	}
	changed := false
	for index, reason := range list {
		var code, metric string
		if raw, found := reason["code"]; found {
			_ = json.Unmarshal(raw, &code)
		}
		if raw, found := reason["metric"]; found {
			_ = json.Unmarshal(raw, &metric)
		}
		if metric != price && !strings.HasPrefix(code, "cost_") {
			continue
		}
		if _, active := reason["active"]; !active {
			if _, candidate := reason["candidate"]; !candidate && !strings.ContainsAny(string(reason["message"]), "0123456789") {
				continue
			}
		}
		redacted := map[string]json.RawMessage{"withheld": json.RawMessage(`"` + Marker + `"`)}
		if raw, found := reason["code"]; found {
			redacted["code"] = raw
		}
		if raw, found := reason["metric"]; found {
			redacted["metric"] = raw
		}
		message, _ := json.Marshal(GuardCostText)
		redacted["message"] = message
		list[index], changed = redacted, true
	}
	if changed {
		encoded, _ := json.Marshal(list)
		reasons = string(encoded)
	}
	return metrics, reasons
}

func withheld() string {
	encoded, _ := json.Marshal(map[string]any{"available": false, "withheld": Marker, "reason": Text})
	return string(encoded)
}

func object(document string) (map[string]json.RawMessage, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(document), &fields) != nil || fields == nil {
		return nil, false
	}
	return fields, true
}

func null(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}
