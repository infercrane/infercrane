package optimizationcampaign

import (
	"encoding/json"
	"reflect"
	"strings"

	"github.com/infercrane/infercrane/internal/domain"
)

// SameRequest is the one rule for an idempotent create: the run an
// idempotency key made answers a retry only when the retry is the same
// request, with the same input, model, objective, source, intent, targets,
// agent, proposal (compared as JSON values, so every setup's content counts,
// not only its ID), and number of setups. A key reused for anything else is
// a conflict. The proposals' eval-set digest is compared trimmed and in lower
// case, as it is stored now, so a run stored before that with an upper-case
// or padded digest still answers its retry.
func SameRequest(existing, requested domain.OptimizationCampaign, setups int) bool {
	return existing.InputDigest == requested.InputDigest && existing.ModelIdentity == requested.ModelIdentity &&
		existing.Objective == requested.Objective && existing.Source == requested.Source && existing.Intent == requested.Intent &&
		existing.TargetDeployment == requested.TargetDeployment && existing.TargetEndpoint == requested.TargetEndpoint &&
		existing.AgentID == requested.AgentID && sameProposal(existing.ProposalJSON, requested.ProposalJSON) && len(existing.Candidates) == setups
}

func sameProposal(left, right string) bool {
	var a, b any
	if json.Unmarshal([]byte(left), &a) != nil || json.Unmarshal([]byte(right), &b) != nil {
		return false
	}
	return reflect.DeepEqual(normalizedEvalSet(a), normalizedEvalSet(b))
}

// normalizedEvalSet trims and lower-cases a decoded proposal's
// input.quality_eval_set in place.
func normalizedEvalSet(proposal any) any {
	if object, ok := proposal.(map[string]any); ok {
		if input, ok := object["input"].(map[string]any); ok {
			if digest, ok := input["quality_eval_set"].(string); ok {
				input["quality_eval_set"] = strings.ToLower(strings.TrimSpace(digest))
			}
		}
	}
	return proposal
}
