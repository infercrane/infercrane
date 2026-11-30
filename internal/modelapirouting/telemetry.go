package modelapirouting

import (
	"fmt"
	"io"
	"sort"
	"sync"
	"time"
)

// Refusal reasons counted on /metrics. The set is fixed so the public page
// carries no workspace or model names.
const (
	RefusalInsufficientBalance = "insufficient_balance"
	RefusalInvalidRequest      = "invalid_request"
	RefusalRateLimited         = "rate_limited"
	RefusalConcurrencyLimited  = "concurrency_limited"
	RefusalNotEntitled         = "not_entitled"
)

// Telemetry counts hosted Model API refusals, supplier errors, and hold
// outcomes recorded on the request path.
type Telemetry struct {
	mu             sync.Mutex
	refusals       map[string]uint64
	supplierErrors map[string]uint64
	holdEvidence   map[string]uint64
	logged         map[string]time.Time
}

func (t *Telemetry) count(table *map[string]uint64, key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if *table == nil {
		*table = make(map[string]uint64)
	}
	(*table)[key]++
}

func (t *Telemetry) refused(reason string) {
	if t != nil {
		t.count(&t.refusals, reason)
	}
}

func (t *Telemetry) supplierError(code string) {
	if t != nil {
		t.count(&t.supplierErrors, code)
	}
}

func (t *Telemetry) holdOutcome(outcome string) {
	if t != nil {
		t.count(&t.holdEvidence, outcome)
	}
}

// shouldLog reports whether a log line for key may be written now: at most
// one per key per minute, so a flood of refusals cannot flood the log.
func (t *Telemetry) shouldLog(key string, now time.Time) bool {
	if t == nil {
		return true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.logged == nil {
		t.logged = make(map[string]time.Time)
	}
	if last, seen := t.logged[key]; seen && now.Sub(last) < time.Minute {
		return false
	}
	if len(t.logged) > 10_000 {
		for logged, at := range t.logged {
			if now.Sub(at) >= time.Minute {
				delete(t.logged, logged)
			}
		}
	}
	t.logged[key] = now
	return true
}

// WritePrometheus writes the counters without workspace or model labels.
func (t *Telemetry) WritePrometheus(w io.Writer) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	writeLabelled(w, "infercrane_model_api_refusals_total", "reason", t.refusals)
	writeLabelled(w, "infercrane_model_api_supplier_errors_total", "code", t.supplierErrors)
	writeLabelled(w, "infercrane_model_api_hold_evidence_total", "outcome", t.holdEvidence)
}

func writeLabelled(w io.Writer, name, label string, values map[string]uint64) {
	fmt.Fprintf(w, "# TYPE %s counter\n", name)
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		fmt.Fprintf(w, "%s{%s=%q} %d\n", name, label, key, values[key])
	}
}
