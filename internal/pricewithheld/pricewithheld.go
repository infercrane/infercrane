// Package pricewithheld keeps InferCrane's own rate out of everything the
// control plane serves.
//
// No InferCrane price is published. On a control plane that sells managed
// compute (InferCrane Cloud, INFERCRANE_MANAGED_DEPLOYMENTS_ENABLED), a
// benchmark priced from the operator's catalog ran on InferCrane's compute:
// the recorded hourly price is InferCrane's supply cost, and what the
// customer pays for that compute is InferCrane's rate. Neither is the
// customer's price, so no API, report or screen shows it. A price quoted
// through the tenant's own compute connection, or one the tenant recorded,
// is theirs and stays. On a self-hosted control plane the operator is the
// customer, and nothing is withheld.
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

// GuardEvaluation is a Release Guard evaluation's metrics and reasons as a
// reader may see them. The guard compares two revisions' sourced hourly
// cost, read from their benchmarks. On a control plane that sells managed
// compute, a side whose price is not the tenant's (its
// sourced_hourly_cost_origin, absent on evaluations recorded before it)
// loses sourced_hourly_cost, and a reason about that metric loses both
// dollar figures, keeping its percentage limit and message. Metrics or
// reasons that do not parse are withheld whole. The decision is not touched.
func GuardEvaluation(managed bool, metrics, reasons string) (string, string) {
	if !managed {
		return metrics, reasons
	}
	const metric, originKey = "sourced_hourly_cost", "sourced_hourly_cost_origin"
	priced := false
	sides, ok := object(metrics)
	if !ok {
		metrics, priced = withheld(), true
	} else {
		changed := false
		for _, name := range []string{"active", "candidate"} {
			raw, found := sides[name]
			if !found || null(raw) {
				continue
			}
			side, ok := object(string(raw))
			if !ok {
				sides[name], priced, changed = json.RawMessage(withheld()), true, true
				continue
			}
			cost, found := side[metric]
			if !found || null(cost) {
				continue
			}
			var from string
			if raw, found := side[originKey]; found {
				_ = json.Unmarshal(raw, &from)
			}
			if Tenant(from) {
				continue
			}
			delete(side, metric)
			side[metric+"_withheld"] = json.RawMessage(`"` + Marker + `"`)
			encoded, _ := json.Marshal(side)
			sides[name], priced, changed = encoded, true, true
		}
		if changed {
			encoded, _ := json.Marshal(sides)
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
	if !priced {
		return metrics, reasons
	}
	changed := false
	for _, reason := range list {
		var named string
		if raw, found := reason["metric"]; !found || json.Unmarshal(raw, &named) != nil || named != metric {
			continue
		}
		delete(reason, "active")
		delete(reason, "candidate")
		reason["withheld"] = json.RawMessage(`"` + Marker + `"`)
		changed = true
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
