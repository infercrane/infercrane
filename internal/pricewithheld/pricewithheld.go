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
package pricewithheld

import (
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

// QuoteOrigin is the origin of a campaign quote for a setup: the tenant's
// connection when the setup names one, the operator's catalog otherwise,
// the same choice optimizationcampaign.ConnectionPricingAuthority makes.
func QuoteOrigin(computeConnectionID string) string {
	if strings.TrimSpace(computeConnectionID) != "" {
		return OriginTenantConnection
	}
	return OriginOperator
}

// cost is the part of a benchmark's cost metadata this package reads.
type cost struct {
	Available     bool     `json:"available"`
	Hourly        *float64 `json:"hourly"`
	Origin        string   `json:"price_origin"`
	EvidenceClass string   `json:"evidence_class"`
}

// origin is where the price came from, read from the evidence class for a
// row recorded before the marker.
func (c cost) origin() string {
	switch {
	case c.Origin != "":
		return c.Origin
	case c.EvidenceClass == "measured":
		return OriginTenantRecorded
	default:
		return OriginOperator
	}
}

// Withheld says whether a benchmark's recorded price is at InferCrane's rate
// on a control plane that sells managed compute (managed).
func Withheld(managed bool, costMetadata string) bool {
	if !managed {
		return false
	}
	var parsed cost
	if json.Unmarshal([]byte(costMetadata), &parsed) != nil || !parsed.Available || parsed.Hourly == nil {
		return false
	}
	return parsed.origin() == OriginOperator
}

// CostMetadata is a benchmark's cost metadata as a reader may see it: as
// recorded, or, when Withheld, without the price, its source or its
// resource, saying why.
func CostMetadata(managed bool, costMetadata string) string {
	if !Withheld(managed, costMetadata) {
		return costMetadata
	}
	encoded, _ := json.Marshal(map[string]any{"available": false, "withheld": Marker, "reason": Text, OriginKey: OriginOperator})
	return string(encoded)
}
