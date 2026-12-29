package router

import (
	"slices"
	"testing"
)

func TestWorkerSetHash(t *testing.T) {
	tests := []struct {
		name                 string
		strategyA, strategyB string
		workersA, workersB   []string
		wantEqual            bool
	}{
		{
			name:      "worker order",
			strategyA: "round-robin", strategyB: "round-robin",
			workersA:  []string{"http://b", "http://a"},
			workersB:  []string{"http://a", "http://b"},
			wantEqual: true,
		},
		{
			name:      "routing strategy",
			strategyA: "round-robin", strategyB: "cache-aware",
			workersA: []string{"http://b", "http://a"},
			workersB: []string{"http://b", "http://a"},
		},
		{
			name:      "worker replacement",
			strategyA: "round-robin", strategyB: "round-robin",
			workersA: []string{"http://a", "http://b", "http://d"},
			workersB: []string{"http://a", "http://c", "http://d"},
		},
		{
			name:      "worker boundaries",
			strategyA: "round-robin", strategyB: "round-robin",
			workersA: []string{"ab", "c"},
			workersB: []string{"a", "bc"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hash := func(strategy string, workers []string) string {
				t.Helper()
				before := slices.Clone(workers)
				got := WorkerSetHash(strategy, workers)
				if !slices.Equal(workers, before) {
					t.Errorf("WorkerSetHash changed workers from %q to %q", before, workers)
				}
				return got
			}
			a := hash(tt.strategyA, tt.workersA)
			b := hash(tt.strategyB, tt.workersB)
			if (a == b) != tt.wantEqual {
				t.Errorf("got hashes %q and %q, want equal = %t", a, b, tt.wantEqual)
			}
		})
	}
}
