package optimizationcampaign

import (
	"encoding/json"
	"reflect"

	"github.com/infercrane/infercrane/internal/domain"
)

// SameRequest is the one rule for an idempotent create: the run an
// idempotency key made answers a retry only when the retry is the same
// request, with the same input, model, objective, source, intent, targets,
// agent, proposal (compared as JSON values, so every setup's content counts,
// not only its ID), and number of setups. A key reused for anything else is
// a conflict.
func SameRequest(existing, requested domain.OptimizationCampaign, setups int) bool {
	return existing.InputDigest == requested.InputDigest && existing.ModelIdentity == requested.ModelIdentity &&
		existing.Objective == requested.Objective && existing.Source == requested.Source && existing.Intent == requested.Intent &&
		existing.TargetDeployment == requested.TargetDeployment && existing.TargetEndpoint == requested.TargetEndpoint &&
		existing.AgentID == requested.AgentID && sameJSON(existing.ProposalJSON, requested.ProposalJSON) && len(existing.Candidates) == setups
}

func sameJSON(left, right string) bool {
	var a, b any
	if json.Unmarshal([]byte(left), &a) != nil || json.Unmarshal([]byte(right), &b) != nil {
		return false
	}
	return reflect.DeepEqual(a, b)
}
