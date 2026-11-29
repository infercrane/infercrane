package optimizationcampaign

import (
	"strings"
	"testing"

	"github.com/infercrane/infercrane/internal/domain"
)

// A retry is the same request only with the same content, setups included;
// the eval-set digest alone is compared trimmed and in lower case, so a run
// stored with an upper-case or padded digest still answers its retry.
func TestSameRequestComparesContentAndNormalisesTheEvalSet(t *testing.T) {
	digest := "sha256:" + strings.Repeat("ab", 32)
	proposal := func(evalSet string, maxReplicas string) string {
		return `{"input":{"quality_eval_set":"` + evalSet + `"},"candidates":[{"id":"c1","deployment":{"scaling":{"max_replicas":` + maxReplicas + `}}}]}`
	}
	stored := domain.OptimizationCampaign{InputDigest: "d", ModelIdentity: "m", Objective: "o", Source: "s", Intent: "new_endpoint", ProposalJSON: proposal("  "+strings.ToUpper(digest)+" ", "2"), Candidates: []domain.OptimizationCandidateRun{{ID: "r1"}}}
	for name, test := range map[string]struct {
		request domain.OptimizationCampaign
		same    bool
	}{
		"the same request, digest normalised": {domain.OptimizationCampaign{InputDigest: "d", ModelIdentity: "m", Objective: "o", Source: "s", Intent: "new_endpoint", ProposalJSON: proposal(digest, "2")}, true},
		"a setup edited":                      {domain.OptimizationCampaign{InputDigest: "d", ModelIdentity: "m", Objective: "o", Source: "s", Intent: "new_endpoint", ProposalJSON: proposal(digest, "3")}, false},
		"another eval set":                    {domain.OptimizationCampaign{InputDigest: "d", ModelIdentity: "m", Objective: "o", Source: "s", Intent: "new_endpoint", ProposalJSON: proposal("sha256:"+strings.Repeat("cd", 32), "2")}, false},
		"another agent":                       {domain.OptimizationCampaign{InputDigest: "d", ModelIdentity: "m", Objective: "o", Source: "s", Intent: "new_endpoint", AgentID: "agent-2", ProposalJSON: proposal(digest, "2")}, false},
	} {
		if got := SameRequest(stored, test.request, 1); got != test.same {
			t.Errorf("%s: same=%v, want %v", name, got, test.same)
		}
	}
	if SameRequest(stored, domain.OptimizationCampaign{InputDigest: "d", ModelIdentity: "m", Objective: "o", Source: "s", Intent: "new_endpoint", ProposalJSON: proposal(digest, "2")}, 2) {
		t.Error("another number of setups was the same request")
	}
}
