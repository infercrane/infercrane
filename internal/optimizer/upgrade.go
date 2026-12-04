package optimizer

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/infercrane/infercrane/internal/runtimecontract"
	"github.com/infercrane/infercrane/internal/spec"
	"github.com/infercrane/infercrane/internal/support"
)

// An upgrade Proof measures the setup that serves today against the same
// setup with one thing upgraded: its engine release (the version, or the
// image that pins it) or its model (another revision, or another base model).
// It is a two-setup run like CompareSetups, with one rule more: nothing else
// may change, so the run measures the upgrade alone. Both setups are measured
// on the same traffic and judged by the campaign judge, and a gain is
// confirmed on a fresh server. A model change gives other answers by design,
// so it is judged on a task set and must show its answers held within a point.

// UpgradeAlgorithmVersion marks a proposal built by UpgradeSetups.
const UpgradeAlgorithmVersion = "upgrade-proof-v1"

// Kinds of upgrade.
const (
	// UpgradeEngine is a new release of the same engine: another version, or
	// another image for a setup that pins its own.
	UpgradeEngine = "engine"
	// UpgradeModel is another model revision or another base model on the
	// same engine and settings.
	UpgradeModel = "model"
)

// Upgrade is what the second setup of an upgrade Proof changes.
type Upgrade struct {
	Kind string `json:"kind"`
	From string `json:"from"`
	To   string `json:"to"`
}

var (
	// ErrNothingToUpgrade means the two setups run the same engine release
	// and the same model.
	ErrNothingToUpgrade = errors.New("nothing to upgrade")
	// ErrNotAnUpgrade means the proposed setup changes something other than
	// the engine release or the model, and neither of those.
	ErrNotAnUpgrade = errors.New("not an upgrade")
	// ErrSameImage means the proposed setup names a new engine release but
	// runs the same image, so the new release would never run. It is also
	// ErrNotAnUpgrade.
	ErrSameImage = fmt.Errorf("%w: both setups run the same image", ErrNotAnUpgrade)
)

// UpgradeComparison is an upgrade Proof's input: the setup that serves today,
// the same setup upgraded, and how to measure them.
type UpgradeComparison struct {
	Current, Proposed spec.Deployment
	// Endpoint names an endpoint an InferCrane agent serves. The run then
	// measures the endpoint's own server as the current setup, and Current
	// is what its operator declares that server runs.
	Endpoint            string
	Objective           string
	WorkloadProfile     string
	WorkloadFingerprint string
	QualityEvalSet      string
}

// UpgradeSetups builds the proposal of an upgrade Proof. It refuses a pair
// that changes anything but the engine release or the model, a pair that
// changes both, and a model change without an eval set.
func UpgradeSetups(comparison UpgradeComparison) (Proposal, error) {
	current, proposed := DraftFromSpec(comparison.Current), DraftFromSpec(comparison.Proposed)
	upgrade, err := UpgradeOf(current, proposed)
	if err != nil {
		return Proposal{}, err
	}
	for _, draft := range []DeploymentDraft{current, proposed} {
		if !immutableModelRevision(strings.ToLower(draft.Model.Revision)) {
			return Proposal{}, fmt.Errorf("model.revision %q of %s must be an immutable 40 to 64 character commit: a branch name can serve other weights than the ones measured", draft.Model.Revision, draft.Model.ID)
		}
	}
	kind := twoSetupKind{algorithm: UpgradeAlgorithmVersion, source: "infercrane-upgrade-proof", upgrade: &upgrade,
		boundary: "the current setup and the same setup with one upgrade (" + upgrade.Kind + ": " + upgrade.From + " to " + upgrade.To + "); each runs on its own server in the same window, on the same traffic, and the upgraded setup's answers are checked against the current one's"}
	switch upgrade.Kind {
	case UpgradeEngine:
		kind.proposedProfile = "engine-upgrade"
		kind.limitations = []string{"An engine release can change defaults under the same flags; the run measures the release as a whole, not each changed default."}
	case UpgradeModel:
		if strings.TrimSpace(comparison.QualityEvalSet) == "" {
			return Proposal{}, ErrModelChangeNeedsTaskSet
		}
		kind.proposedProfile = "model-change"
		kind.required = []string{"the task set's items answered by both models, held within 1 point of the current model's"}
	}
	if comparison.Endpoint != "" {
		declared, declareErr := DeclaredSetup{Engine: current.Runtime.Engine, Version: current.Runtime.Version, Args: current.Runtime.Args, Env: current.Runtime.Env,
			GPU: current.Resources.GPU, GPUCount: current.Resources.GPUCount}.StartingSetup(comparison.Endpoint)
		if declareErr != nil {
			return Proposal{}, declareErr
		}
		kind.starting = &declared
		kind.limitations = append(kind.limitations, "The current setup is what you declared endpoint "+declared.Endpoint+"'s own server runs; InferCrane does not read a server's engine flags.")
	}
	return twoSetups(current, proposed, Comparison{Objective: comparison.Objective, WorkloadProfile: comparison.WorkloadProfile, WorkloadFingerprint: comparison.WorkloadFingerprint,
		QualityCheck: QualityCheckBuiltin, QualityEvalSet: comparison.QualityEvalSet}, kind)
}

// ErrModelChangeNeedsTaskSet refuses a model change without the task set its
// answers are judged on.
var ErrModelChangeNeedsTaskSet = errors.New("a model change is proved on its answers, so it needs a task set: an eval set with grading answer_line and an expected answer for every item (see infercrane evaluation set). Name it with --eval-set")

// ModelChangeMinItems is the fewest graded items a model change's task set
// may have. The new model must hold within 1 point of the current one's
// answers; with fewer than 100 items one item moves the score by more than a
// point, so the rule cannot be resolved, and two models scoring alike on a
// handful of items would pass it.
const ModelChangeMinItems = 100

// ModelChangeTaskSetSize refuses a model change's task set with fewer than
// ModelChangeMinItems graded items. Other runs keep their own rule.
func ModelChangeTaskSetSize(items int) error {
	if items >= ModelChangeMinItems {
		return nil
	}
	return fmt.Errorf("a model change must hold within 1 point of the current model's answers, which takes a task set of at least %d graded items to resolve; this one has %d", ModelChangeMinItems, items)
}

// UpgradeOf says what proposed upgrades from current: the engine release or
// the model. It returns ErrNothingToUpgrade when neither changed and nothing
// else did either, ErrNotAnUpgrade when something else changed instead, and
// an error naming the other parts when they changed too. An engine upgrade is
// a change of the image the setup runs: a new runtime.version on the same
// image is refused, so a verdict is never credited to a release that did not
// run.
func UpgradeOf(current, proposed DeploymentDraft) (Upgrade, error) {
	if current.Runtime.Engine != proposed.Runtime.Engine {
		return Upgrade{}, fmt.Errorf("%w: the proposed setup runs %s and the current one %s, and another engine changes every default; prove it with optimize compare", ErrNotAnUpgrade, proposed.Runtime.Engine, current.Runtime.Engine)
	}
	if err := releaseNamed("current", "its server runs today, so the Proof knows what it upgrades from", current); err != nil {
		return Upgrade{}, err
	}
	if err := releaseNamed("upgraded", "to prove", proposed); err != nil {
		return Upgrade{}, err
	}
	release := current.Runtime.Version != proposed.Runtime.Version || current.Runtime.Workload.Image != proposed.Runtime.Workload.Image
	model := current.Model.ID != proposed.Model.ID || current.Model.Revision != proposed.Model.Revision
	others := changedParts(current, proposed)
	switch {
	case release && model:
		return Upgrade{}, errors.New("the proposed setup changes the engine release and the model: prove one upgrade at a time, so the run can tell which one made the difference")
	case len(others) > 0 && (release || model):
		return Upgrade{}, fmt.Errorf("the proposed setup also changes %s: an upgrade Proof measures the upgrade alone; prove the other change with optimize compare", strings.Join(others, ", "))
	case len(others) > 0:
		return Upgrade{}, fmt.Errorf("%w: the proposed setup changes %s, not the engine release or the model; prove it with optimize compare", ErrNotAnUpgrade, strings.Join(others, ", "))
	case model:
		return Upgrade{Kind: UpgradeModel, From: current.Model.ID + "@" + current.Model.Revision, To: proposed.Model.ID + "@" + proposed.Model.Revision}, nil
	case !release:
		return Upgrade{}, fmt.Errorf("%w: both setups run %s with %s@%s", ErrNothingToUpgrade, engineRelease(current), current.Model.ID, current.Model.Revision)
	}
	from, err := servedImage(current)
	if err != nil {
		return Upgrade{}, fmt.Errorf("%w: %v", ErrNotAnUpgrade, err)
	}
	to, err := servedImage(proposed)
	if err != nil {
		return Upgrade{}, fmt.Errorf("%w: %v", ErrNotAnUpgrade, err)
	}
	if imageDigest(from) == imageDigest(to) {
		hint := "runtime.version " + current.Runtime.Version + " and " + proposed.Runtime.Version + " name the same pinned release; name another release (pinned releases: " + strings.Join(support.RuntimeVersions(current.Runtime.Engine), ", ") + ")"
		if !builtInWorkload(current) {
			hint = "a pinned image runs the release it was built from, whatever runtime.version says; name the new release's image in runtime.workload.image"
		}
		return Upgrade{}, fmt.Errorf("%w (%s), so the new release would never run: %s", ErrSameImage, from, hint)
	}
	return Upgrade{Kind: UpgradeEngine, From: engineRelease(current), To: engineRelease(proposed)}, nil
}

// releaseNamed refuses a setup of a built-in engine that names no release:
// the Proof would not know which release it measures.
func releaseNamed(side, purpose string, draft DeploymentDraft) error {
	versions := support.RuntimeVersions(draft.Runtime.Engine)
	if strings.TrimSpace(draft.Runtime.Version) != "" || len(versions) == 0 {
		return nil
	}
	return fmt.Errorf("the %s setup names no runtime.version: add the %s release %s (pinned releases: %s)", side, draft.Runtime.Engine, purpose, strings.Join(versions, ", "))
}

// builtInWorkload reports a setup that runs InferCrane's pinned image for its
// release: its workload is empty, or is that release's own contract, as a
// DeploymentSpec file fills it in for SGLang.
func builtInWorkload(draft DeploymentDraft) bool {
	runtime := draft.Runtime
	if runtime.Workload.Empty() {
		return true
	}
	pinned := support.ServedWorkloadFor(runtime.Engine, runtime.Version, draft.Resources.GPU, runtimecontract.Workload{})
	return !pinned.Empty() && sameJSON(pinned, runtime.Workload)
}

// servedImage is the image a setup's server runs: the one it pins, or
// InferCrane's pinned image for its release. A serverless worker or a Dynamo
// serving graph runs the operator's own image, so its release is unknown.
func servedImage(draft DeploymentDraft) (string, error) {
	if !builtInWorkload(draft) {
		return draft.Runtime.Workload.Image, nil
	}
	switch {
	case draft.Compute.Mode == support.ServerlessMode:
		return "", errors.New("a serverless worker runs your template's image whatever runtime.version says, so an upgrade Proof cannot tell which release it runs")
	case !draft.Serving.Normalize().Empty():
		return "", errors.New("a Dynamo serving graph runs your Dynamo image whatever runtime.version says, so an upgrade Proof cannot tell which release it runs")
	}
	if image := support.ServedWorkloadFor(draft.Runtime.Engine, draft.Runtime.Version, draft.Resources.GPU, runtimecontract.Workload{}).Image; image != "" {
		return image, nil
	}
	if err := support.ValidateRuntimeVersion(draft.Runtime.Engine, draft.Runtime.Version, draft.Resources.GPU); err != nil {
		return "", err
	}
	return "", fmt.Errorf("%s %s has no pinned image for %s", draft.Runtime.Engine, draft.Runtime.Version, draft.Resources.GPU)
}

// imageDigest names an image by its content: two references with one digest
// run the same image.
func imageDigest(image string) string {
	if _, digest, found := strings.Cut(image, "@"); found {
		return digest
	}
	return image
}

// Upgraded is current with one upgrade applied: an engine version, an image,
// or a model as MODEL@COMMIT. Empty values leave that part as it is. The
// result is checked as a DeploymentSpec file would be, so an unpinned release
// or image is refused before anything is planned.
func Upgraded(current spec.Deployment, engineVersion, image, model string) (spec.Deployment, error) {
	proposed := current
	proposed.Runtime.Args = slices.Clone(current.Runtime.Args)
	proposed.Runtime.Env = maps.Clone(current.Runtime.Env)
	draft := DraftFromSpec(current)
	builtIn := builtInWorkload(draft)
	version := strings.TrimSpace(engineVersion)
	if builtIn {
		// A built-in runtime runs the new release's pinned image and
		// contract. A spec that spells out its release's contract gets the
		// new release's, and Normalize fills an empty one in for SGLang.
		proposed.Runtime.Workload = runtimecontract.Workload{}
		if version != "" && !current.Runtime.Workload.Empty() {
			proposed.Runtime.Workload = support.ServedWorkloadFor(current.Runtime.Engine, version, draft.Resources.GPU, runtimecontract.Workload{})
		}
	}
	if version != "" {
		proposed.Runtime.Version = version
		// A pinned image belongs to the release it was built from: the new
		// release needs its own image, named with it.
		if !builtIn && strings.TrimSpace(image) == "" {
			return spec.Deployment{}, fmt.Errorf("the current setup pins its own image (%s); name %s %s's image too, with --image", current.Runtime.Workload.Image, current.Runtime.Engine, version)
		}
	}
	if image = strings.TrimSpace(image); image != "" {
		if builtIn {
			// --image may only repeat the new release's pinned image.
			pinned := support.ServedWorkloadFor(current.Runtime.Engine, version, draft.Resources.GPU, runtimecontract.Workload{}).Image
			if version == "" || pinned == "" || imageDigest(pinned) != imageDigest(image) {
				return spec.Deployment{}, fmt.Errorf("the current setup runs InferCrane's pinned %s image for its release: upgrade it with --engine-version alone, which runs the new release's pinned image, or pass the upgraded setup as a second file to run an image of your own", current.Runtime.Engine)
			}
		} else {
			proposed.Runtime.Workload.Image = image
		}
	}
	if model = strings.TrimSpace(model); model != "" {
		id, revision, found := strings.Cut(model, "@")
		if !found || strings.TrimSpace(id) == "" || !immutableModelRevision(strings.ToLower(strings.TrimSpace(revision))) {
			return spec.Deployment{}, fmt.Errorf("name the model as OWNER/NAME@COMMIT, pinned to an immutable 40 to 64 character commit, not %q", model)
		}
		proposed.Model.ID, proposed.Model.Revision = strings.TrimSpace(id), strings.ToLower(strings.TrimSpace(revision))
	}
	normalized, err := spec.Normalize(proposed)
	if err != nil {
		return spec.Deployment{}, fmt.Errorf("upgraded setup: %w", err)
	}
	return normalized, nil
}

// validateUpgrade checks an upgrade Proof's proposal: exactly the current
// setup and the upgraded one, with the upgrade it states and nothing else.
// A model change names an eval set for the built-in check; a declared setup
// for an agent's endpoint is the current setup's engine release and flags.
func validateUpgrade(proposal Proposal) error {
	if (proposal.AlgorithmVersion == UpgradeAlgorithmVersion) != (proposal.Upgrade != nil) {
		return errors.New("an upgrade Proof states its upgrade, and only an upgrade Proof does")
	}
	if proposal.Upgrade == nil {
		return nil
	}
	if len(proposal.Candidates) != 2 || proposal.StartingPoint == nil || proposal.StartingPoint.CandidateID != proposal.Candidates[0].ID {
		return errors.New("an upgrade Proof measures exactly the current setup, its starting point, and the upgraded setup")
	}
	current, proposed := proposal.Candidates[0].Deployment, proposal.Candidates[1].Deployment
	if proposal.Candidates[0].ArtifactSeed != nil || proposal.Candidates[1].ArtifactSeed != nil || proposal.Candidates[0].Technique != nil || proposal.Candidates[1].Technique != nil {
		return errors.New("an upgrade Proof measures the setups it was given, not built artifacts or techniques")
	}
	upgrade, err := UpgradeOf(current, proposed)
	if err != nil {
		return err
	}
	if upgrade != *proposal.Upgrade {
		return errors.New("the proposal's stated upgrade does not match its setups")
	}
	input := proposal.Input
	if input.Migration != nil || input.Diagnosis != nil {
		return errors.New("an upgrade Proof is not a migration or a diagnosed plan")
	}
	// The built-in check is normalized to an empty quality_check.
	if upgrade.Kind == UpgradeModel && (input.QualityCheck == QualityCheckCustomer || strings.TrimSpace(input.QualityEvalSet) == "") {
		return ErrModelChangeNeedsTaskSet
	}
	if setup := input.StartingSetup; setup != nil {
		runtime := current.Runtime
		if setup.Endpoint == "" || setup.Engine != runtime.Engine || setup.Version != runtime.Version || !slices.Equal(setup.Args, runtime.Args) || !maps.Equal(setup.Env, runtime.Env) {
			return errors.New("an upgrade Proof's declared setup is its current setup: the same engine release and flags")
		}
	}
	return nil
}

// changedParts names what differs between two setups other than their name,
// engine version, image, and model. Two setups that each run their release's
// pinned contract differ in it only by their releases.
func changedParts(current, proposed DeploymentDraft) []string {
	if builtInWorkload(current) && builtInWorkload(proposed) {
		current.Runtime.Workload, proposed.Runtime.Workload = runtimecontract.Workload{}, runtimecontract.Workload{}
	}
	// Compare what is left once the parts an upgrade may change are equal.
	proposed.Name = current.Name
	proposed.Runtime.Version = current.Runtime.Version
	proposed.Runtime.Workload.Image = current.Runtime.Workload.Image
	proposed.Model.ID, proposed.Model.Revision = current.Model.ID, current.Model.Revision
	parts := []struct {
		name string
		a, b any
	}{
		{"runtime.engine", current.Runtime.Engine, proposed.Runtime.Engine},
		{"runtime.args", current.Runtime.Args, proposed.Runtime.Args},
		{"runtime.env", current.Runtime.Env, proposed.Runtime.Env},
		{"runtime.workload", current.Runtime.Workload, proposed.Runtime.Workload},
		{"runtime.kernel_configs", current.Runtime.KernelConfigs, proposed.Runtime.KernelConfigs},
		{"model.adapters", current.Model.Adapters, proposed.Model.Adapters},
		{"model secret", current.ModelSecretReferenceID, proposed.ModelSecretReferenceID},
		{"compute connection", current.ComputeConnectionID, proposed.ComputeConnectionID},
		{"compute", current.Compute, proposed.Compute},
		{"resources", current.Resources, proposed.Resources},
		{"provider", current.Provider, proposed.Provider},
		{"scaling", current.Scaling, proposed.Scaling},
		{"routing", current.Routing, proposed.Routing},
		{"serving", current.Serving, proposed.Serving},
	}
	var changed []string
	for _, part := range parts {
		if part.name == "runtime.engine" {
			// Another engine is refused on its own, with its own reason.
			continue
		}
		if !sameJSON(part.a, part.b) {
			changed = append(changed, part.name)
		}
	}
	return changed
}

// sameJSON compares two values by their JSON form, so an empty list and an
// absent one are the same, as they are in a spec.
func sameJSON(a, b any) bool {
	if reflect.DeepEqual(a, b) {
		return true
	}
	left, leftErr := json.Marshal(a)
	right, rightErr := json.Marshal(b)
	if leftErr != nil || rightErr != nil {
		return false
	}
	normalize := func(raw []byte) string {
		value := string(raw)
		if value == "[]" || value == "{}" || value == "null" {
			return ""
		}
		return value
	}
	return normalize(left) == normalize(right)
}

func engineRelease(draft DeploymentDraft) string {
	release := draft.Runtime.Engine + " " + draft.Runtime.Version
	if image := draft.Runtime.Workload.Image; image != "" {
		release += " (" + image + ")"
	}
	return release
}
