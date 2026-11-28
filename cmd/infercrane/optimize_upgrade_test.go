package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/infercrane/infercrane/internal/optimizer"
	"github.com/infercrane/infercrane/internal/qualitycheck"
	"github.com/infercrane/infercrane/internal/runtimecontract"
	"github.com/infercrane/infercrane/internal/support"
	"github.com/infercrane/infercrane/internal/testtools/proofgatefixture"
	"gopkg.in/yaml.v3"
)

// upgradeSpec is the setup the product itself ran before vLLM 0.34.0, on a
// customer's own Kubernetes GPUs.
const upgradeSpec = `apiVersion: infercrane.dev/v1
kind: Deployment
name: support-bot
model:
  id: Qwen/Qwen3-8B
  revision: b968826d9c46dd6066d109eabc6255188de91218
runtime:
  engine: vllm
  version: 0.22.1
  args: [--enable-prefix-caching]
resources:
  gpu: NVIDIA-L4
provider:
  cloud: kubernetes
`

func upgradeControlPlane(t *testing.T, scenario string) *proofgatefixture.Server {
	t.Helper()
	fake := &proofgatefixture.Server{Key: fixtureSigningKey, APIKey: "test-secret", OnCreate: scenario}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	t.Setenv("INFERCRANE_URL", server.URL)
	t.Setenv("INFERCRANE_API_KEY", "test-secret")
	t.Setenv("INFERCRANE_CONFIG", filepath.Join(t.TempDir(), "missing.json"))
	return fake
}

// One command proves vLLM 0.22.1 to 0.34.0 on an agent's endpoint: it
// creates the run against the endpoint's own server, approves it, waits, and
// exits with the verdict.
func TestOptimizeUpgradeProvesAnEngineReleaseOnAnAgentEndpoint(t *testing.T) {
	fake := upgradeControlPlane(t, proofgatefixture.Pass)
	current := filepath.Join(t.TempDir(), "support-bot.yaml")
	if err := os.WriteFile(current, []byte(upgradeSpec), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, err := runCLI(t, "optimize", "upgrade", current, "--engine-version", "0.34.0", "--endpoint", "support-bot", "--objective", "throughput",
		"--max-cost-usd", "5", "--expires-in", "3h", "--wait", "1m", "--yes")
	if err != nil {
		t.Fatalf("upgrade: %v\n%s\n%s", err, stdout, stderr)
	}
	for _, want := range []string{"Upgrade Proof run-pass", "engine: vllm 0.22.1 → vllm 0.34.0", "endpoint support-bot's own server", "PASS"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("output lacks %q:\n%s", want, stdout)
		}
	}
	proposals, endpoints := fake.Proposals(), fake.TargetEndpoints()
	if len(proposals) != 1 || len(endpoints) != 1 || endpoints[0] != "support-bot" {
		t.Fatalf("created %d runs on %v", len(proposals), endpoints)
	}
	proposal := proposals[0]
	if proposal.Upgrade == nil || proposal.Upgrade.Kind != optimizer.UpgradeEngine || proposal.Input.StartingSetup == nil || proposal.Input.StartingSetup.Endpoint != "support-bot" ||
		proposal.Candidates[1].Deployment.Runtime.Version != "0.34.0" || strings.Join(proposal.Candidates[1].Deployment.Runtime.Args, " ") != "--enable-prefix-caching" {
		t.Fatalf("proposal %+v", proposal)
	}
	if fake.Approved()["run-pass"] != 5 {
		t.Fatalf("approved %v", fake.Approved())
	}

	// A verdict that blocks the upgrade fails the command.
	upgradeControlPlane(t, proofgatefixture.Block)
	stdout, _, err = runCLI(t, "optimize", "upgrade", current, "--engine-version", "0.34.0", "--max-cost-usd", "5", "--wait", "1m", "--yes")
	if !errors.As(err, new(errGateFailed)) || !strings.Contains(stdout, "BLOCK") {
		t.Fatalf("blocked upgrade: %v\n%s", err, stdout)
	}
}

// The upgraded spec can come as a file, as a pull request has it; --plan
// shows what would be proved without the control plane, and says when a
// change is no upgrade at all.
func TestOptimizeUpgradePlansFromTwoSpecsOffline(t *testing.T) {
	t.Setenv("INFERCRANE_URL", "http://127.0.0.1:1")
	t.Setenv("INFERCRANE_CONFIG", filepath.Join(t.TempDir(), "missing.json"))
	directory := t.TempDir()
	current, upgraded, scaled := filepath.Join(directory, "current.yaml"), filepath.Join(directory, "upgraded.yaml"), filepath.Join(directory, "scaled.yaml")
	_ = os.WriteFile(current, []byte(upgradeSpec), 0o600)
	_ = os.WriteFile(upgraded, []byte(strings.Replace(upgradeSpec, "version: 0.22.1", "version: 0.34.0", 1)), 0o600)
	_ = os.WriteFile(scaled, []byte(upgradeSpec+"scaling:\n  min_replicas: 1\n  max_replicas: 2\n"), 0o600)

	stdout, stderr, err := runCLI(t, "optimize", "upgrade", current, upgraded, "--plan", "--output", "json")
	if err != nil {
		t.Fatalf("plan: %v\n%s", err, stderr)
	}
	var plan struct {
		Change   string             `json:"change"`
		Upgrade  optimizer.Upgrade  `json:"upgrade"`
		Proposal optimizer.Proposal `json:"proposal"`
	}
	if err = json.Unmarshal([]byte(stdout), &plan); err != nil || plan.Change != optimizer.UpgradeEngine || plan.Upgrade.To != "vllm 0.34.0" || optimizer.ValidateProposal(plan.Proposal) != nil {
		t.Fatalf("plan %v:\n%s", err, stdout)
	}
	stdout, _, err = runCLI(t, "optimize", "upgrade", current, current, "--plan", "--output", "json")
	if err != nil || !strings.Contains(stdout, `"change": "none"`) {
		t.Fatalf("nothing to upgrade: %v\n%s", err, stdout)
	}
	stdout, _, err = runCLI(t, "optimize", "upgrade", current, scaled, "--plan", "--output", "json")
	if err != nil || !strings.Contains(stdout, `"change": "other"`) || !strings.Contains(stdout, "changes scaling, not the engine release or the model") {
		t.Fatalf("not an upgrade, planned: %v\n%s", err, stdout)
	}
	if _, stderr, err = runCLI(t, "optimize", "upgrade", current, scaled); err == nil || !strings.Contains(stderr, "changes scaling, not the engine release or the model") {
		t.Fatalf("not an upgrade: %v\n%s", err, stderr)
	}
	// A new version label on the same image is no upgrade: the gate fails it
	// instead of crediting a release that never ran.
	relabelled := filepath.Join(directory, "relabelled.yaml")
	_ = os.WriteFile(relabelled, []byte(strings.Replace(upgradeSpec, "version: 0.22.1", "version: v0.22.1", 1)), 0o600)
	stdout, _, err = runCLI(t, "optimize", "upgrade", current, relabelled, "--plan", "--output", "json")
	if err != nil || !strings.Contains(stdout, `"change": "same_image"`) || !strings.Contains(stdout, "name the same pinned release") {
		t.Fatalf("relabelled release: %v\n%s", err, stdout)
	}
	// A spec that spells out InferCrane's pinned image and contract for its
	// release upgrades by flag like one that leaves them out.
	pinned := support.ServedWorkloadFor("vllm", "0.22.1", "NVIDIA-L4", runtimecontract.Workload{})
	next := support.ServedWorkloadFor("vllm", "0.34.0", "NVIDIA-L4", runtimecontract.Workload{})
	workload, err := yaml.Marshal(pinned)
	if err != nil {
		t.Fatal(err)
	}
	spelled := filepath.Join(directory, "spelled.yaml")
	_ = os.WriteFile(spelled, []byte(strings.Replace(upgradeSpec, "  args: [--enable-prefix-caching]\n",
		"  args: [--enable-prefix-caching]\n  workload:\n    "+strings.ReplaceAll(strings.TrimSpace(string(workload)), "\n", "\n    ")+"\n", 1)), 0o600)
	for _, args := range [][]string{{"--engine-version", "0.34.0"}, {"--engine-version", "0.34.0", "--image", next.Image}} {
		stdout, stderr, err = runCLI(t, append([]string{"optimize", "upgrade", spelled, "--plan", "--output", "json"}, args...)...)
		if err != nil || !strings.Contains(stdout, `"change": "engine"`) || !strings.Contains(stdout, next.Image) {
			t.Fatalf("spelled-out pinned setup %v: %v\n%s%s", args, err, stdout, stderr)
		}
	}
	// The flag path is checked as a spec file is, before anything is planned.
	if _, stderr, err = runCLI(t, "optimize", "upgrade", current, "--engine-version", "9.9.9", "--plan"); err == nil || !strings.Contains(stderr, "runtime vllm 9.9.9 is not pinned") {
		t.Fatalf("unlisted release: %v\n%s", err, stderr)
	}
}

// A model change needs a task set large enough to resolve its 1-point rule,
// and the command says so before it contacts anything; a set given as a file
// is checked here.
func TestOptimizeUpgradeRefusesAModelChangeWithoutATaskSet(t *testing.T) {
	fake := upgradeControlPlane(t, proofgatefixture.Pass)
	directory := t.TempDir()
	current := filepath.Join(directory, "support-bot.yaml")
	_ = os.WriteFile(current, []byte(upgradeSpec), 0o600)
	agreement := filepath.Join(directory, "agreement.json")
	_ = os.WriteFile(agreement, qualitycheck.DefaultSuiteBytes(), 0o600)
	taskSet := func(n int) string {
		items := make([]string, n)
		for index := range items {
			items[index] = fmt.Sprintf(`{"id":"q%d","prompt":"What is %d+2? End with Answer: N","expected":["%d"]}`, index, index, index+2)
		}
		return `{"schema":"infercrane.dev/quality-eval-set/v1","name":"support-tasks","version":"1","grading":"answer_line","prompts":[` + strings.Join(items, ",") + `]}`
	}
	tasks, few := filepath.Join(directory, "tasks.json"), filepath.Join(directory, "few-tasks.json")
	taskBody := taskSet(optimizer.ModelChangeMinItems)
	_ = os.WriteFile(tasks, []byte(taskBody), 0o600)
	_ = os.WriteFile(few, []byte(taskSet(2)), 0o600)
	next := "--model=Qwen/Qwen3.5-9B@0123456789abcdef0123456789abcdef01234567"

	for name, test := range map[string]struct {
		args []string
		want string
	}{
		"no eval set":   {[]string{"optimize", "upgrade", current, next}, "needs a task set"},
		"agreement set": {[]string{"optimize", "upgrade", current, next, "--eval-set", agreement}, "needs a task set"},
		"two items":     {[]string{"optimize", "upgrade", current, next, "--eval-set", few, "--plan"}, "at least 100 graded items to resolve; this one has 2"},
	} {
		if _, stderr, err := runCLI(t, test.args...); err == nil || !strings.Contains(stderr, test.want) {
			t.Errorf("%s: %v\n%s", name, err, stderr)
		}
	}
	if len(fake.Proposals()) != 0 {
		t.Fatal("a refused model change reached the control plane")
	}
	stdout, stderr, err := runCLI(t, "optimize", "upgrade", current, next, "--eval-set", tasks, "--endpoint", "support-bot", "--output", "json")
	if err != nil {
		t.Fatalf("model change: %v\n%s", err, stderr)
	}
	proposals := fake.Proposals()
	if len(proposals) != 1 || proposals[0].Upgrade.Kind != optimizer.UpgradeModel || proposals[0].Input.QualityEvalSet != qualitycheck.Digest([]byte(taskBody)) || !strings.Contains(stdout, `"id": "run-pass"`) {
		t.Fatalf("created %+v\n%s", proposals, stdout)
	}
	for name, args := range map[string][]string{
		"both forms":        {"optimize", "upgrade", current, current, "--engine-version", "0.34.0"},
		"no upgrade named":  {"optimize", "upgrade", current},
		"wait without cap":  {"optimize", "upgrade", current, "--engine-version", "0.34.0", "--wait", "1m"},
		"json and approval": {"optimize", "upgrade", current, "--engine-version", "0.34.0", "--max-cost-usd", "5", "--output", "json"},
	} {
		if _, _, err := runCLI(t, args...); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
