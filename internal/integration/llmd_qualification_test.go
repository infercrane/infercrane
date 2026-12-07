package integration

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The llm-d kind run qualifies the observe-only path on CPU and nothing else:
// the real-cluster qualification stays deferred, no llm-d mutation is
// supported, and the local entry names a record that exists and says so.
func TestLLMDLocalQualificationIsObserveOnlyAndCitesItsRecord(t *testing.T) {
	t.Parallel()
	registry, err := V1Catalog()
	if err != nil {
		t.Fatal(err)
	}
	var llmd *CompositionProfile
	for _, profile := range registry.Snapshot().Compositions {
		if profile.Adapter == "llm-d" {
			llmd = &profile
		}
	}
	if llmd == nil {
		t.Fatal("catalog has no llm-d composition")
	}
	states := map[string]Qualification{}
	for _, qualification := range llmd.Qualification {
		states[qualification.Environment] = qualification
		if qualification.State == QualificationReal {
			t.Fatalf("a CPU kind run is not a real qualification: %+v", qualification)
		}
	}
	if states["real-llm-d-kubernetes"].State != QualificationDeferred {
		t.Fatalf("real llm-d cluster qualification must stay deferred: %+v", llmd.Qualification)
	}
	local := states["kind-cpu-vllm-observe-only"]
	if local.State != QualificationLocal || !strings.HasPrefix(local.Evidence, "docs:docs/testing/evidence/") {
		t.Fatalf("local llm-d qualification: %+v", local)
	}
	for _, capability := range llmd.Capabilities {
		if capability.Name == "mutation_ownership" && capability.State != CapabilityUnsupported {
			t.Fatalf("llm-d mutation ownership must stay unsupported: %+v", capability)
		}
	}
	body, err := os.ReadFile(filepath.Join("..", "..", strings.TrimPrefix(local.Evidence, "docs:")))
	if err != nil {
		t.Fatal(err)
	}
	var record struct {
		Schema string `json:"schema"`
		Scope  struct {
			GPU        bool     `json:"gpu"`
			WritesLLMD bool     `json:"writes_llm_d_resources"`
			Qualifies  string   `json:"qualifies"`
			NotCovered []string `json:"not_covered"`
		} `json:"scope"`
		Versions struct {
			LLMD string `json:"llm_d"`
		} `json:"versions"`
	}
	if err = json.Unmarshal(body, &record); err != nil {
		t.Fatal(err)
	}
	if record.Schema != "infercrane.integration-qualification/v1" || !strings.HasPrefix(record.Versions.LLMD, "v1.0.0 ") ||
		record.Scope.GPU || record.Scope.WritesLLMD || record.Scope.Qualifies != "observe-only" || len(record.Scope.NotCovered) == 0 {
		t.Fatalf("evidence record does not match the local entry: %+v", record)
	}
}
