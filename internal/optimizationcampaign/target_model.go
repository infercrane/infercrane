package optimizationcampaign

import (
	"errors"
	"strings"

	"github.com/infercrane/infercrane/internal/curatedrecipe"
)

// ErrTargetModelMismatch refuses a run that would improve a deployment
// serving another model. It is the customer's input to correct, never a
// storage failure.
var ErrTargetModelMismatch = errors.New("optimization run model does not match the deployment it improves")

// SameTargetModel reports whether a run's model is the model a deployment
// serves. The dashboard names a reviewed catalog model by its catalog name
// ("qwen3-8b") while a deployment stores the exact pinned identity it serves
// ("Qwen/Qwen3-8B@<commit>"), so a catalog name matches only the one
// repository and commit it pins. Nothing else is inferred: another revision,
// or a repository without a commit, is a different model.
func SameTargetModel(deploymentModel, runModel string) bool {
	deploymentModel, runModel = strings.TrimSpace(deploymentModel), strings.TrimSpace(runModel)
	if deploymentModel == "" || runModel == "" {
		return false
	}
	if deploymentModel == runModel {
		return true
	}
	entry, ok := curatedrecipe.Get(runModel)
	if !ok || entry.Model == "" || entry.Revision == "" {
		return false
	}
	return strings.EqualFold(deploymentModel, entry.Model+"@"+entry.Revision)
}
