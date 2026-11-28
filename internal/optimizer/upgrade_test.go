package optimizer

import (
	"errors"
	"strings"
	"testing"

	"github.com/infercrane/infercrane/internal/runtimecontract"
	"github.com/infercrane/infercrane/internal/support"
)

const (
	upgradeTaskSet   = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	qwenNextRevision = "0123456789abcdef0123456789abcdef01234567"
)

// The upgrade the product itself went through: the same setup on vLLM
// 0.22.1 and on 0.34.0, measured as a two-setup run with nothing else
// changed.
func TestUpgradeSetupsProvesAnEngineReleaseAlone(t *testing.T) {
	t.Parallel()
	current := specWithArgs(t, "--enable-prefix-caching")
	proposed, err := Upgraded(current, "0.34.0", "", "")
	if err != nil {
		t.Fatal(err)
	}
	proposal, err := UpgradeSetups(UpgradeComparison{Current: current, Proposed: proposed, Objective: "latency"})
	if err != nil {
		t.Fatal(err)
	}
	if err = ValidateProposal(proposal); err != nil {
		t.Fatalf("the control plane would refuse it: %v", err)
	}
	want := Upgrade{Kind: UpgradeEngine, From: "vllm 0.22.1", To: "vllm 0.34.0"}
	if proposal.AlgorithmVersion != UpgradeAlgorithmVersion || proposal.Upgrade == nil || *proposal.Upgrade != want || len(proposal.Candidates) != 2 {
		t.Fatalf("proposal %+v upgrade %+v", proposal, proposal.Upgrade)
	}
	if proposal.StartingPoint == nil || proposal.StartingPoint.CandidateID != proposal.Candidates[0].ID || proposal.Input.StartingSetup != nil {
		t.Fatalf("starting point %+v setup %+v", proposal.StartingPoint, proposal.Input.StartingSetup)
	}
	upgraded := proposal.Candidates[1]
	if upgraded.ConfigurationProfile != "engine-upgrade" || upgraded.Deployment.Runtime.Version != "0.34.0" || strings.Join(upgraded.Deployment.Runtime.Args, " ") != "--enable-prefix-caching" {
		t.Fatalf("upgraded setup %+v", upgraded)
	}
	if !strings.Contains(proposal.SelectionBoundary, "its own server") || !strings.Contains(proposal.SelectionBoundary, "same traffic") {
		t.Fatalf("boundary %q", proposal.SelectionBoundary)
	}
	lineage, err := ProposalLineage(proposal)
	if err != nil || len(lineage.Derived()) != 0 {
		t.Fatalf("an engine upgrade serves one model: %+v %v", lineage, err)
	}
	// Another release of the same setup is another identity than a
	// comparison of the same pair.
	compared, err := CompareSetups(Comparison{Current: current, Proposed: proposed, Objective: "latency"})
	if err != nil || compared.Candidates[1].ID == upgraded.ID {
		t.Fatalf("comparison %v ids %s", err, upgraded.ID)
	}
}

// A model change is judged on its answers: without a task set it is refused
// before anything is created, and with one its replacement model competes
// as a model change of the current one.
func TestUpgradeSetupsProvesAModelChangeOnATaskSet(t *testing.T) {
	t.Parallel()
	current := specWithArgs(t, "--enable-prefix-caching")
	proposed, err := Upgraded(current, "", "", "Qwen/Qwen3.5-9B@"+strings.ToUpper(qwenNextRevision))
	if err != nil {
		t.Fatal(err)
	}
	if proposed.Model.Revision != qwenNextRevision {
		t.Fatalf("revision %q", proposed.Model.Revision)
	}
	if _, err = UpgradeSetups(UpgradeComparison{Current: current, Proposed: proposed, Objective: "throughput"}); !errors.Is(err, ErrModelChangeNeedsTaskSet) {
		t.Fatalf("without a task set: %v", err)
	}
	proposal, err := UpgradeSetups(UpgradeComparison{Current: current, Proposed: proposed, Objective: "throughput", QualityEvalSet: upgradeTaskSet})
	if err != nil {
		t.Fatal(err)
	}
	if err = ValidateProposal(proposal); err != nil {
		t.Fatal(err)
	}
	if proposal.Upgrade.Kind != UpgradeModel || proposal.Upgrade.To != "Qwen/Qwen3.5-9B@"+qwenNextRevision || proposal.Input.QualityEvalSet != upgradeTaskSet || proposal.Input.QualityCheck == QualityCheckCustomer {
		t.Fatalf("proposal %+v input %+v", proposal.Upgrade, proposal.Input)
	}
	lineage, err := ProposalLineage(proposal)
	if err != nil || lineage.Base != "Qwen/Qwen3-8B@b968826d9c46dd6066d109eabc6255188de91218" || lineage.Candidates[proposal.Candidates[1].ID].Lineage != LineageModelChange {
		t.Fatalf("lineage %+v %v", lineage, err)
	}
	if derived := lineage.Derived(); len(derived) != 1 || derived[0] != "Qwen/Qwen3.5-9B@"+qwenNextRevision {
		t.Fatalf("derived %v", derived)
	}

	// The same pair without the stated upgrade is two base models, which no
	// run compares.
	stripped := proposal
	stripped.Upgrade, stripped.AlgorithmVersion = nil, ComparisonAlgorithmVersion
	if err = ValidateProposal(stripped); err == nil {
		t.Fatal("two base models without a stated model change were accepted")
	}
	// A model change whose eval set was removed is refused.
	unset := proposal
	unset.Input.QualityEvalSet = ""
	if err = validateUpgrade(unset); !errors.Is(err, ErrModelChangeNeedsTaskSet) {
		t.Fatalf("model change without an eval set: %v", err)
	}
}

// An upgrade Proof measures the upgrade alone.
func TestUpgradeSetupsRefusesAnythingButOneUpgrade(t *testing.T) {
	t.Parallel()
	current := specWithArgs(t, "--enable-prefix-caching")
	both, err := Upgraded(current, "0.34.0", "", "Qwen/Qwen3.5-9B@"+qwenNextRevision)
	if err != nil {
		t.Fatal(err)
	}
	argsToo, _ := Upgraded(specWithArgs(t, "--enable-prefix-caching, --max-num-seqs, '64'"), "0.34.0", "", "")
	sglang := current
	sglang.Runtime.Engine, sglang.Runtime.Version = "sglang", "0.5.23"
	mutable, _ := Upgraded(current, "", "", "")
	mutable.Model.ID, mutable.Model.Revision = "Qwen/Qwen3.5-9B", "main"
	for _, test := range []struct {
		name string
		run  func() error
		want string
	}{
		{"both", func() error {
			_, e := UpgradeSetups(UpgradeComparison{Current: current, Proposed: both, Objective: "latency", QualityEvalSet: upgradeTaskSet})
			return e
		}, "prove one upgrade at a time"},
		{"args too", func() error {
			_, e := UpgradeSetups(UpgradeComparison{Current: current, Proposed: argsToo, Objective: "latency"})
			return e
		}, "also changes runtime.args"},
		{"args only", func() error {
			_, e := UpgradeSetups(UpgradeComparison{Current: current, Proposed: specWithArgs(t, "--enable-prefix-caching, --max-num-seqs, '64'"), Objective: "latency"})
			return e
		}, "changes runtime.args, not the engine release or the model"},
		{"another engine", func() error {
			_, e := UpgradeSetups(UpgradeComparison{Current: current, Proposed: sglang, Objective: "latency"})
			return e
		}, "another engine changes every default"},
		{"nothing", func() error {
			_, e := UpgradeSetups(UpgradeComparison{Current: current, Proposed: current, Objective: "latency"})
			return e
		}, "nothing to upgrade"},
		{"mutable revision", func() error {
			_, e := UpgradeSetups(UpgradeComparison{Current: current, Proposed: mutable, Objective: "latency", QualityEvalSet: upgradeTaskSet})
			return e
		}, "must be an immutable"},
		{"pinned image needs its new image", func() error {
			pinned := current
			pinned.Runtime.Workload.Image = "registry.example.com/vllm@sha256:" + strings.Repeat("1", 64)
			_, e := Upgraded(pinned, "0.34.0", "", "")
			return e
		}, "name vllm 0.34.0's image too"},
		{"image without a pinned one", func() error {
			_, e := Upgraded(current, "", "registry.example.com/vllm:v0.34.0", "")
			return e
		}, "upgrade it with --engine-version alone"},
		{"model without a commit", func() error {
			_, e := Upgraded(current, "", "", "Qwen/Qwen3.5-9B")
			return e
		}, "OWNER/NAME@COMMIT"},
	} {
		if err := test.run(); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: %v, want %q", test.name, err, test.want)
		}
	}
	if _, err := UpgradeSetups(UpgradeComparison{Current: current, Proposed: current, Objective: "latency"}); !errors.Is(err, ErrNothingToUpgrade) {
		t.Fatalf("nothing: %v", err)
	}
}

// On an agent's endpoint the current setup is the endpoint's own server, and
// the spec is what its operator declares it runs: the proposal records it as
// the declared starting setup, and a declaration that is not the current
// setup is refused.
func TestUpgradeSetupsOnAnAgentEndpointDeclaresTheLiveSetup(t *testing.T) {
	t.Parallel()
	current := loadSpec(t, strings.Replace(strings.Replace(comparisonSpec, "%s", "--enable-prefix-caching", 1), "cloud: runpod", "cloud: kubernetes", 1))
	proposed, err := Upgraded(current, "0.34.0", "", "")
	if err != nil {
		t.Fatal(err)
	}
	proposal, err := UpgradeSetups(UpgradeComparison{Current: current, Proposed: proposed, Endpoint: "support-bot", Objective: "throughput"})
	if err != nil {
		t.Fatal(err)
	}
	setup := proposal.Input.StartingSetup
	if setup == nil || setup.Endpoint != "support-bot" || setup.Engine != "vllm" || setup.Version != "0.22.1" || strings.Join(setup.Args, " ") != "--enable-prefix-caching" || setup.GPU != "L40S" {
		t.Fatalf("declared setup %+v", setup)
	}
	if err = ValidateProposal(proposal); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(proposal.Candidates[1].Limitations, " "), "declared endpoint support-bot's own server runs") {
		t.Fatalf("limitations %v", proposal.Candidates[1].Limitations)
	}
	tampered := proposal
	declared := *setup
	declared.Version = "0.34.0"
	tampered.Input.StartingSetup = &declared
	if err = validateUpgrade(tampered); err == nil || !strings.Contains(err.Error(), "declared setup is its current setup") {
		t.Fatalf("tampered declaration: %v", err)
	}
	// A starting setup read from a revision still needs its diagnosis, and
	// only an upgrade Proof declares one alone.
	revisioned := StartingSetup{Deployment: "qwen", Revision: 3, Engine: "vllm", Version: "0.22.1"}
	request := proposal.Input
	request.StartingSetup = &revisioned
	if err = startingSetupSource(normalizeRequest(request), true); err == nil || !strings.Contains(err.Error(), "comes with the endpoint's diagnosis") {
		t.Fatalf("revisioned setup without a diagnosis: %v", err)
	}
	if err = startingSetupSource(proposal.Input, false); err == nil || !strings.Contains(err.Error(), "only an upgrade Proof declares one alone") {
		t.Fatalf("a declared setup on another kind of proposal: %v", err)
	}
	compared := proposal
	compared.AlgorithmVersion, compared.Upgrade = ComparisonAlgorithmVersion, nil
	if err = ValidateProposal(compared); err == nil || !strings.Contains(err.Error(), "only an upgrade Proof declares one alone") {
		t.Fatalf("a comparison carrying a declared setup: %v", err)
	}
}

// An engine upgrade is the image the upgraded setup runs. A new
// runtime.version on the same image, or a version that names the same pinned
// release, would credit a verdict to a release that never ran.
func TestUpgradeOfNeedsTheNewReleasesImage(t *testing.T) {
	t.Parallel()
	current := specWithArgs(t, "--enable-prefix-caching")
	digest := func(c string) string { return "@sha256:" + strings.Repeat(c, 64) }
	pinned := func(version, image string) DeploymentDraft {
		draft := DraftFromSpec(current)
		draft.Runtime.Version, draft.Runtime.Workload = version, support.VLLMWorkload()
		draft.Runtime.Workload.Image = image
		return draft
	}
	labelled := func(draft DeploymentDraft, version string) DeploymentDraft {
		draft.Runtime.Version = version
		return draft
	}
	builtIn, old := DraftFromSpec(current), pinned("0.22.1", "registry.example.com/vllm:v0.22.1"+digest("1"))
	serverless := builtIn
	serverless.Compute.Mode = support.ServerlessMode
	for name, test := range map[string]struct {
		current, proposed DeploymentDraft
		want              string
	}{
		"a new version on the same image": {old, pinned("0.34.0", old.Runtime.Workload.Image), "name the new release's image in runtime.workload.image"},
		"another tag of the same image":   {old, pinned("0.34.0", "registry.example.com/vllm:v0.34.0"+digest("1")), "both setups run the same image"},
		"the same pinned release":         {builtIn, labelled(builtIn, "v0.22.1"), "runtime.version 0.22.1 and v0.22.1 name the same pinned release"},
		"a serverless worker":             {serverless, labelled(serverless, "0.34.0"), "a serverless worker runs your template's image"},
	} {
		if _, err := UpgradeOf(test.current, test.proposed); !errors.Is(err, ErrNotAnUpgrade) || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: %v, want %q", name, err, test.want)
		} else if sameImage := errors.Is(err, ErrSameImage); sameImage != (name != "a serverless worker") {
			t.Errorf("%s: same image %t: %v", name, sameImage, err)
		}
	}
	if _, err := UpgradeOf(labelled(builtIn, ""), builtIn); err == nil || !strings.Contains(err.Error(), "the current setup names no runtime.version: add the vllm release its server runs today") ||
		!strings.Contains(err.Error(), support.DefaultRuntimeVersion+", "+support.LegacyVLLMRuntimeVersion) {
		t.Errorf("no version: %v", err)
	}
	for name, proposed := range map[string]DeploymentDraft{
		"a new build of the same release": pinned("0.22.1", "registry.example.com/vllm:v0.22.1"+digest("2")),
		"a new release's image":           pinned("0.34.0", "registry.example.com/vllm:v0.34.0"+digest("2")),
	} {
		if upgrade, err := UpgradeOf(old, proposed); err != nil || upgrade.Kind != UpgradeEngine || !strings.Contains(upgrade.To, digest("2")) {
			t.Errorf("%s: %+v %v", name, upgrade, err)
		}
	}
	// The control plane applies the same rule to a proposal it is sent.
	upgraded, err := Upgraded(current, "0.34.0", "", "")
	if err != nil {
		t.Fatal(err)
	}
	proposal, err := UpgradeSetups(UpgradeComparison{Current: current, Proposed: upgraded, Objective: "latency"})
	if err != nil {
		t.Fatal(err)
	}
	proposal.Candidates[1].Deployment.Runtime.Version = "v0.22.1"
	proposal.Upgrade = &Upgrade{Kind: UpgradeEngine, From: "vllm 0.22.1", To: "vllm v0.22.1"}
	if err = validateUpgrade(proposal); !errors.Is(err, ErrNotAnUpgrade) {
		t.Fatalf("a relabelled release: %v", err)
	}
}

// The flag path is checked as a DeploymentSpec file is, so an unpinned
// release or image is refused before anything is planned, and SGLang's
// built-in image is InferCrane's, not one the operator pinned.
func TestUpgradedChecksTheUpgradeAsASpecFile(t *testing.T) {
	t.Parallel()
	current := specWithArgs(t, "--enable-prefix-caching")
	if _, err := Upgraded(current, "9.9.9", "", ""); err == nil || !strings.Contains(err.Error(), "runtime vllm 9.9.9 is not pinned") {
		t.Fatalf("unlisted release: %v", err)
	}
	own := current
	own.Runtime.Workload = support.VLLMWorkload()
	own.Runtime.Workload.Image = "registry.example.com/vllm:v0.22.1@sha256:" + strings.Repeat("1", 64)
	if _, err := Upgraded(own, "0.34.0", "vllm/vllm-openai:latest", ""); err == nil || !strings.Contains(err.Error(), "pinned by @sha256") {
		t.Fatalf("unpinned image: %v", err)
	}
	sglang := loadSpec(t, "name: qwen\nmodel: {id: Qwen/Qwen3-8B, revision: b968826d9c46dd6066d109eabc6255188de91218}\nruntime: {engine: sglang, version: "+support.LegacySGLangRuntimeVersion+"}\nresources: {gpu: H100}\nprovider: {cloud: kubernetes}\n")
	upgraded, err := Upgraded(sglang, support.SGLangRuntimeVersion, "", "")
	if err != nil {
		t.Fatalf("SGLang by version: %v", err)
	}
	want, _ := support.PinnedImage("sglang", support.SGLangRuntimeVersion, "cuda")
	if upgraded.Runtime.Workload.Image != want.Image {
		t.Fatalf("SGLang %s runs %q", support.SGLangRuntimeVersion, upgraded.Runtime.Workload.Image)
	}
	if upgrade, err := UpgradeOf(DraftFromSpec(sglang), DraftFromSpec(upgraded)); err != nil || upgrade.Kind != UpgradeEngine {
		t.Fatalf("SGLang upgrade: %+v %v", upgrade, err)
	}
	if _, err = Upgraded(sglang, "", own.Runtime.Workload.Image, ""); err == nil || !strings.Contains(err.Error(), "runs InferCrane's pinned sglang image for its release") {
		t.Fatalf("SGLang by image: %v", err)
	}
}

// A vLLM spec may spell out InferCrane's pinned image and contract for its
// release. It is still a built-in setup: --engine-version upgrades it to the
// new release's pinned image and contract, and --image may only repeat that
// image.
func TestUpgradedUpgradesASpelledOutPinnedSetup(t *testing.T) {
	t.Parallel()
	current := specWithArgs(t, "--enable-prefix-caching")
	gpu := DraftFromSpec(current).Resources.GPU
	spelled := current
	spelled.Runtime.Workload = support.ServedWorkloadFor("vllm", current.Runtime.Version, gpu, runtimecontract.Workload{})
	next := support.ServedWorkloadFor("vllm", "0.34.0", gpu, runtimecontract.Workload{})
	if spelled.Runtime.Workload.Image == "" || next.Image == "" || next.Image == spelled.Runtime.Workload.Image {
		t.Fatalf("pinned images %q and %q", spelled.Runtime.Workload.Image, next.Image)
	}
	for name, image := range map[string]string{"by version": "", "by version and its own image": next.Image} {
		upgraded, err := Upgraded(spelled, "0.34.0", image, "")
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if upgraded.Runtime.Workload.Image != next.Image {
			t.Errorf("%s runs %q", name, upgraded.Runtime.Workload.Image)
		}
		if upgrade, err := UpgradeOf(DraftFromSpec(spelled), DraftFromSpec(upgraded)); err != nil || upgrade.Kind != UpgradeEngine {
			t.Errorf("%s: %+v %v", name, upgrade, err)
		}
	}
	for name, test := range map[string]struct{ version, image string }{
		"an image alone":      {"", next.Image},
		"another image":       {"0.34.0", "registry.example.com/vllm:v0.34.0@sha256:" + strings.Repeat("2", 64)},
		"the current release": {"0.34.0", spelled.Runtime.Workload.Image},
	} {
		if _, err := Upgraded(spelled, test.version, test.image, ""); err == nil || !strings.Contains(err.Error(), "upgrade it with --engine-version alone") || !strings.Contains(err.Error(), "as a second file") {
			t.Errorf("%s: %v", name, err)
		}
	}
	// As two files, a spelled-out contract and an empty one are the same
	// built-in setup, each on its own release.
	plain, err := Upgraded(current, "0.34.0", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if upgrade, err := UpgradeOf(DraftFromSpec(spelled), DraftFromSpec(plain)); err != nil || upgrade.Kind != UpgradeEngine {
		t.Errorf("spelled out, then empty: %+v %v", upgrade, err)
	}
	// A contract that differs from the release's own is still a change.
	edited := spelled
	edited.Runtime.Workload.Port++
	if _, err := UpgradeOf(DraftFromSpec(edited), DraftFromSpec(plain)); err == nil {
		t.Error("an edited contract passed as built-in")
	}
}

// A stated upgrade must be the proposal's own.
func TestValidateUpgradeRefusesAStatedUpgradeThatIsNotTheProposals(t *testing.T) {
	t.Parallel()
	current := specWithArgs(t, "--enable-prefix-caching")
	proposed, _ := Upgraded(current, "0.34.0", "", "")
	proposal, err := UpgradeSetups(UpgradeComparison{Current: current, Proposed: proposed, Objective: "latency"})
	if err != nil {
		t.Fatal(err)
	}
	wrong := proposal
	wrong.Upgrade = &Upgrade{Kind: UpgradeEngine, From: "vllm 0.22.1", To: "vllm 0.35.0"}
	unstated := proposal
	unstated.Upgrade = nil
	stated := proposal
	stated.AlgorithmVersion = ComparisonAlgorithmVersion
	for name, candidate := range map[string]Proposal{"wrong": wrong, "unstated": unstated, "stated on a comparison": stated} {
		if err := validateUpgrade(candidate); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
