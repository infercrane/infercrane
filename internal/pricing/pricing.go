// Package pricing defines timestamped provider-price estimates.
package pricing

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

var ErrUnavailable = errors.New("pricing unavailable")

// ErrCredentialRejected means a provider refused the credential a price was
// read with. The credential may still be able to launch: RunPod keys can be
// limited to some APIs, and its GPU price list is public.
var ErrCredentialRejected = errors.New("provider refused the credential for price reads")

type CostScope string

const (
	// CostScopeUnknown means the collector has not proven whether the amount is
	// a complete instance total or only one billing component. Unknown values
	// remain useful observations, but fail closed for deployment decisions.
	CostScopeUnknown CostScope = "unknown"
	// CostScopeInstanceTotal is the complete hourly price for the described
	// provider instance or marketplace offer. Only complete totals are eligible
	// for cross-provider ranking and launch-cost decisions.
	CostScopeInstanceTotal CostScope = "instance_total"
	// CostScopeAcceleratorOnly is one billing component of a larger instance
	// price. It is useful market evidence, but cannot be compared with a complete
	// instance total until the remaining components are assembled.
	CostScopeAcceleratorOnly CostScope = "accelerator_only"
)

type PriceAuthority string

const (
	// PriceAuthorityUnknown is the default for imported, manual, and historical
	// observations. A URL or source label alone never creates spend authority.
	PriceAuthorityUnknown PriceAuthority = "unknown"
	// PriceAuthorityProviderAPI identifies a quote fetched directly from the
	// provider's current pricing or marketplace API by a reviewed collector.
	PriceAuthorityProviderAPI PriceAuthority = "provider_api"
	// PriceAuthorityAccountContract is reserved for a verified customer-specific
	// contract or rate card. It is not inferred from user-supplied metadata.
	PriceAuthorityAccountContract PriceAuthority = "account_contract"
	// PriceAuthorityMeasuredInvoice identifies a complete rate derived from a
	// verified provider invoice or allocation export.
	PriceAuthorityMeasuredInvoice PriceAuthority = "measured_invoice"
)

type Request struct {
	Cloud, Region, GPU string
	GPUCount, Replicas int
}
type Estimate struct {
	Currency, Source string
	Hourly           float64
	CostScope        CostScope
	Authority        PriceAuthority
	// ScalesLinearlyByReplica is true only when Hourly is the complete rate for
	// one independently billed replica and the reviewed provider contract bills
	// identical replicas at the same rate. Marketplace capacity remains a
	// separate launch-time check; this flag is never inferred from price alone.
	ScalesLinearlyByReplica bool
	ObservedAt              time.Time
	StaleAfter              time.Duration
	// GuaranteedUntil is set only when the provider/operator actually locks or
	// guarantees the quoted rate. Fresh marketplace observations leave it zero:
	// they may rank plans, but cannot authorize future spend.
	GuaranteedUntil time.Time
}

func (e Estimate) ComparableTotal() bool {
	return e.CostScope == CostScopeInstanceTotal
}

// RepositorySnapshotSource reports whether a price came from a repository-
// hosted snapshot rather than a provider or account pricing authority. These
// snapshots are useful for discovery and historical comparison, but their
// publication cadence and availability semantics are outside InferCrane's
// control, so they must never authorize an optimization run or deployment.
func RepositorySnapshotSource(source string) bool {
	parsed, err := url.Parse(strings.TrimSpace(source))
	if err != nil {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	return host == "raw.githubusercontent.com" || host == "github.com" || strings.HasSuffix(host, ".githubusercontent.com")
}

func (e Estimate) DeploymentComparable() bool {
	if !e.ComparableTotal() || RepositorySnapshotSource(e.Source) {
		return false
	}
	return e.Authority == PriceAuthorityProviderAPI || e.Authority == PriceAuthorityAccountContract || e.Authority == PriceAuthorityMeasuredInvoice
}

func (e Estimate) Stale(now time.Time) bool {
	return e.ObservedAt.IsZero() || e.StaleAfter <= 0 || now.Sub(e.ObservedAt) > e.StaleAfter
}

type Provider interface {
	Estimate(context.Context, Request) (Estimate, error)
}

// ReplicaScalingProvider preserves exact quotes and derives a multi-replica
// total only from an explicitly reviewed one-replica rate. It exists at the
// spend-authority boundary rather than in Catalog so discovery and ranking
// callers continue to receive only the exact rows they requested.
type ReplicaScalingProvider struct{ Delegate Provider }

func (p ReplicaScalingProvider) Estimate(ctx context.Context, request Request) (Estimate, error) {
	if p.Delegate == nil {
		return Estimate{}, ErrUnavailable
	}
	estimate, err := p.Delegate.Estimate(ctx, request)
	if err == nil || !errors.Is(err, ErrUnavailable) || request.Replicas <= 1 {
		return estimate, err
	}
	oneReplica := request
	oneReplica.Replicas = 1
	estimate, err = p.Delegate.Estimate(ctx, oneReplica)
	if err != nil {
		return Estimate{}, err
	}
	if !estimate.ScalesLinearlyByReplica || estimate.Hourly <= 0 {
		return Estimate{}, ErrUnavailable
	}
	estimate.Hourly *= float64(request.Replicas)
	return estimate, nil
}

type Catalog struct{ Prices map[Request]Estimate }

func (c Catalog) Estimate(_ context.Context, request Request) (Estimate, error) {
	estimate, ok := c.Prices[request]
	if !ok {
		return Estimate{}, ErrUnavailable
	}
	return estimate, nil
}

// DynamicCatalog combines operator-supplied price evidence with periodically
// refreshed provider catalogs. Manual evidence always wins for an exact tuple.
// Provider refreshes replace only that provider's prior feed rows, so one
// unavailable source cannot erase other fresh observations.
type DynamicCatalog struct {
	mu     sync.RWMutex
	manual map[Request]Estimate
	feed   map[Request]Estimate
}

func NewDynamicCatalog(manual map[Request]Estimate) *DynamicCatalog {
	return &DynamicCatalog{manual: clonePrices(manual), feed: map[Request]Estimate{}}
}

func (c *DynamicCatalog) Estimate(_ context.Context, request Request) (Estimate, error) {
	if c == nil {
		return Estimate{}, ErrUnavailable
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	manual, hasManual := c.manual[request]
	feed, hasFeed := c.feed[request]
	// Operator observations are useful overrides only while they remain current
	// and carry at least the same deployment authority as the provider feed.
	// A forgotten JSON snapshot must never shadow a fresh provider-native quote
	// and silently disable a launch or optimization campaign.
	now := time.Now().UTC()
	if hasManual && !manual.Stale(now) && (manual.DeploymentComparable() || !hasFeed) {
		return manual, nil
	}
	if hasFeed {
		return feed, nil
	}
	if hasManual {
		return manual, nil
	}
	return Estimate{}, ErrUnavailable
}

func (c *DynamicCatalog) ReplaceProvider(provider string, prices map[Request]Estimate) {
	if c == nil || provider == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for request := range c.feed {
		if request.Cloud == provider {
			delete(c.feed, request)
		}
	}
	for request, estimate := range prices {
		if request.Cloud == provider {
			c.feed[request] = estimate
		}
	}
}

// ReplaceProviderGPU atomically replaces one provider/GPU shard. Marketplace
// APIs with strict request budgets can refresh exact accelerator SKUs over
// several rate-limit windows without presenting a capped mixed response as a
// complete provider snapshot.
func (c *DynamicCatalog) ReplaceProviderGPU(provider, gpu string, prices map[Request]Estimate) {
	if c == nil || provider == "" || gpu == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for request := range c.feed {
		if request.Cloud == provider && request.GPU == gpu {
			delete(c.feed, request)
		}
	}
	for request, estimate := range prices {
		if request.Cloud == provider && request.GPU == gpu {
			c.feed[request] = estimate
		}
	}
}

func (c *DynamicCatalog) Snapshot() map[Request]Estimate {
	if c == nil {
		return nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	prices := clonePrices(c.feed)
	for request, estimate := range c.manual {
		prices[request] = estimate
	}
	return prices
}

func clonePrices(source map[Request]Estimate) map[Request]Estimate {
	cloned := make(map[Request]Estimate, len(source))
	for request, estimate := range source {
		cloned[request] = estimate
	}
	return cloned
}

// MissingPriceError names the exact price row a spend quote needed and could
// not get fresh. When a feed owns the row it also says when that feed's own
// schedule fetches it next, and what an on-demand fetch found. It wraps
// ErrUnavailable, so callers keep treating it as retryable.
type MissingPriceError struct {
	Request Request
	// Feed names the provider feed that refreshes the row; empty when none
	// does.
	Feed string
	// NextRefreshAt is when the feed's schedule next fetches the row. It is
	// zero when unknown.
	NextRefreshAt time.Time
	// Detail says what happened when the row was asked for on demand.
	Detail string
}

func (e *MissingPriceError) Error() string {
	request := e.Request
	replicas := "1 replica"
	if request.Replicas > 1 {
		replicas = strconv.Itoa(request.Replicas) + " replicas"
	}
	count := request.GPUCount
	if count < 1 {
		count = 1
	}
	message := fmt.Sprintf("no fresh %s price for %d × %s (region %s, %s)", request.Cloud, count, request.GPU, emptyAs(request.Region, "any"), replicas)
	if e.Detail != "" {
		message += "; " + e.Detail
	}
	switch {
	case e.Feed != "" && !e.NextRefreshAt.IsZero():
		message += "; " + e.Feed + " fetches it next at about " + e.NextRefreshAt.UTC().Format("2006-01-02 15:04 UTC")
	case e.Feed == "":
		message += "; no provider feed refreshes this row"
	}
	return message
}

func (e *MissingPriceError) Unwrap() error { return ErrUnavailable }

// WarmResult is what an on-demand fetch of one price row did.
type WarmResult struct {
	// Feed names the feed that owns the row; empty when none does.
	Feed string
	// Fetched is true when a fetch ran now and succeeded.
	Fetched bool
	// NextRefreshAt is when the feed's schedule next fetches the row.
	NextRefreshAt time.Time
	// Detail says why nothing was fetched, or what the fetch found.
	Detail string
}

// Warmer fetches the feed rows one request needs, now.
type Warmer func(context.Context, Request) WarmResult

// WarmingProvider asks the feed that owns a missing or stale row to fetch it
// now, then quotes again. A feed that rotates through shards on a schedule
// (Vast) can otherwise leave a requested accelerator unpriced for several
// sweeps after a restart. It never invents a price: a row the fetch did not
// produce is still missing, and the error names it. It belongs at the spend
// boundary only; discovery and ranking read the catalog directly.
type WarmingProvider struct {
	Delegate Provider
	// Warmers are keyed by lowercase cloud.
	Warmers map[string]Warmer
	Now     func() time.Time
}

func (p WarmingProvider) Estimate(ctx context.Context, request Request) (Estimate, error) {
	if p.Delegate == nil {
		return Estimate{}, &MissingPriceError{Request: request}
	}
	estimate, err := p.Delegate.Estimate(ctx, request)
	if err != nil && !errors.Is(err, ErrUnavailable) {
		return Estimate{}, err
	}
	if err == nil && !estimate.Stale(p.now()) {
		return estimate, nil
	}
	warm := p.Warmers[strings.ToLower(strings.TrimSpace(request.Cloud))]
	if warm == nil {
		if err == nil {
			// A stale row with no feed to refresh it: the spend authority
			// rejects it with its own freshness reason.
			return estimate, nil
		}
		return Estimate{}, &MissingPriceError{Request: request}
	}
	result := warm(ctx, request)
	if refreshed, retryErr := p.Delegate.Estimate(ctx, request); retryErr == nil && !refreshed.Stale(p.now()) {
		return refreshed, nil
	}
	missing := &MissingPriceError{Request: request, Feed: result.Feed, NextRefreshAt: result.NextRefreshAt, Detail: result.Detail}
	if err == nil && missing.Detail == "" {
		missing.Detail = "the last price was observed at " + estimate.ObservedAt.UTC().Format("2006-01-02 15:04 UTC") + " and has expired"
	}
	return Estimate{}, missing
}

func (p WarmingProvider) now() time.Time {
	if p.Now != nil {
		return p.Now().UTC()
	}
	return time.Now().UTC()
}

func emptyAs(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}
