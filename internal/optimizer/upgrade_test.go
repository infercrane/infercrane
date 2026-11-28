package optimizer

import (
	"errors"
	"strings"
	"testing"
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
		}, "upgrade it by version instead"},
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
	// A starting setup read from a revision still needs its diagnosis.
	revisioned := StartingSetup{Deployment: "qwen", Revision: 3, Engine: "vllm", Version: "0.22.1"}
	request := proposal.Input
	request.StartingSetup = &revisioned
	if err = validateRequest(normalizeRequest(request)); err == nil || !strings.Contains(err.Error(), "comes with the endpoint's diagnosis") {
		t.Fatalf("revisioned setup without a diagnosis: %v", err)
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
