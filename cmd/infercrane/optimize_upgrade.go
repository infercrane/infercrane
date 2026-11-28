package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/infercrane/infercrane/internal/config"
	"github.com/infercrane/infercrane/internal/optimizer"
	"github.com/infercrane/infercrane/internal/qualitycheck"
	"github.com/infercrane/infercrane/internal/spec"
)

// optimize upgrade proves an upgrade before it ships: the setup that serves
// today against the same setup on a new engine release, or with another
// model revision or base model. Both setups run on their own servers, on the
// same traffic, in one run judged like any other: a gain is confirmed on a
// fresh server and every answer is checked. A model change is judged on a
// task set. With --endpoint the run is measured by the InferCrane agent that
// serves that endpoint, against the endpoint's own server. With --max-cost-usd
// it also approves the run, and with --wait it waits for the verdict.

const optimizeUpgradeUsage = "usage: infercrane optimize upgrade CURRENT.yaml [UPGRADED.yaml] [--engine-version VERSION] [--image IMAGE] [--model OWNER/NAME@COMMIT] [--endpoint ENDPOINT] [--eval-set sha256:DIGEST|FILE] [--objective OBJECTIVE] [--profile PROFILE] [--workload-fingerprint sha256:DIGEST] [--plan] [--max-cost-usd AMOUNT] [--expires-in 3h] [--wait 3h] [--yes] [--idempotency-key KEY] [--output human|json]"

func optimizeUpgradeCommand(ctx context.Context, args []string) error {
	if len(args) < 1 || strings.HasPrefix(args[0], "-") {
		return errors.New(optimizeUpgradeUsage)
	}
	currentPath, upgradedPath := args[0], ""
	args = args[1:]
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		upgradedPath, args = args[0], args[1:]
	}
	fs := newFlagSet("optimize upgrade")
	engineVersion := fs.String("engine-version", "", "the engine release to prove, such as 0.34.0")
	image := fs.String("image", "", "the new release's image, for a setup that pins its own")
	model := fs.String("model", "", "the model to prove instead of the current one, as OWNER/NAME@COMMIT")
	endpoint := fs.String("endpoint", "", "endpoint an InferCrane agent serves: the run measures its own server as the current setup, which CURRENT.yaml declares")
	evalSet := fs.String("eval-set", "", "eval set for the answer check: its digest, or its file; a model change needs a task set")
	objective := fs.String("objective", "interactive", "interactive, latency, throughput, or cost-efficiency")
	profile := fs.String("profile", "", "benchmark workload profile; defaults from objective")
	fingerprint := fs.String("workload-fingerprint", "", "content-free fingerprint of your captured traffic, so both setups replay it")
	plan := fs.Bool("plan", false, "show what the run would prove, without contacting the control plane")
	maxCost := fs.Float64("max-cost-usd", 0, "also approve the run with this spend cap")
	expiresIn := fs.Duration("expires-in", 3*time.Hour, "approval expiry, from 1m through 24h (with --max-cost-usd)")
	wait := fs.Duration("wait", 0, "also wait up to this long for the verdict (with --max-cost-usd)")
	yes := fs.Bool("yes", false, "approve without the confirmation prompt")
	idempotencyKey := fs.String("idempotency-key", "", "stable safe-retry key; defaults to one derived from both setups")
	output := fs.String("output", "human", "human or json")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return errors.New(optimizeUpgradeUsage)
	}
	if err := validateOutput(*output); err != nil {
		return err
	}
	flagged := strings.TrimSpace(*engineVersion) != "" || strings.TrimSpace(*image) != "" || strings.TrimSpace(*model) != ""
	switch {
	case upgradedPath != "" && flagged:
		return errors.New("name the upgrade once: in UPGRADED.yaml, or with --engine-version, --image, or --model")
	case upgradedPath == "" && !flagged:
		return errors.New("name the upgrade to prove: --engine-version VERSION, --image IMAGE, or --model OWNER/NAME@COMMIT, or the upgraded spec as UPGRADED.yaml")
	case *wait < 0 || *wait > 0 && *maxCost <= 0:
		return errors.New("--wait needs --max-cost-usd: a run starts only once its spend is approved")
	case *maxCost < 0 || *maxCost > 0 && (*expiresIn < time.Minute || *expiresIn > 24*time.Hour):
		return errors.New("--max-cost-usd must be greater than zero, and --expires-in between 1m and 24h")
	case *output == "json" && *maxCost > 0 && !*plan:
		return errors.New("with --output json, approve and read the verdict with optimize approve and optimize gate, as the proof gate does")
	}
	current, err := spec.Load(currentPath)
	if err != nil {
		return fmt.Errorf("current setup %s: %w", currentPath, err)
	}
	upgraded := current
	if upgradedPath != "" {
		if upgraded, err = spec.Load(upgradedPath); err != nil {
			return fmt.Errorf("upgraded setup %s: %w", upgradedPath, err)
		}
	} else if upgraded, err = optimizer.Upgraded(current, *engineVersion, *image, *model); err != nil {
		return err
	}
	upgrade, err := optimizer.UpgradeOf(optimizer.DraftFromSpec(current), optimizer.DraftFromSpec(upgraded))
	if *plan && (errors.Is(err, optimizer.ErrNothingToUpgrade) || errors.Is(err, optimizer.ErrNotAnUpgrade)) {
		// The proof gate asks first, so a pull request that upgrades nothing
		// costs nothing: none changes nothing, same_image names a new release
		// on the same image, other changes something else.
		change := "none"
		switch {
		case errors.Is(err, optimizer.ErrSameImage):
			change = "same_image"
		case errors.Is(err, optimizer.ErrNotAnUpgrade):
			change = "other"
		}
		if *output == "json" {
			return printJSON(map[string]any{"change": change, "reason": err.Error()})
		}
		fmt.Printf("Nothing to prove as an upgrade: %s.\n", err)
		return nil
	}
	if err != nil {
		return err
	}
	digest, err := upgradeEvalSet(*evalSet, upgrade)
	if err != nil {
		return err
	}
	proposal, err := optimizer.UpgradeSetups(optimizer.UpgradeComparison{Current: current, Proposed: upgraded, Endpoint: strings.TrimSpace(*endpoint),
		Objective: *objective, WorkloadProfile: *profile, WorkloadFingerprint: *fingerprint, QualityEvalSet: digest})
	if err != nil {
		return err
	}
	if *plan {
		if *output == "json" {
			return printJSON(map[string]any{"change": upgrade.Kind, "upgrade": upgrade, "proposal": proposal})
		}
		printUpgradePlan(proposal, *endpoint)
		fmt.Println("\nNothing was created. Run the same command without --plan to create the run.")
		return nil
	}
	if *idempotencyKey == "" {
		sum := sha256.Sum256([]byte(proposal.InputDigest + "\x00" + proposal.Candidates[1].ID))
		*idempotencyKey = "upgrade-" + hex.EncodeToString(sum[:])[:24]
	}
	cfg, err := config.LoadClient()
	if err != nil {
		return err
	}
	body := map[string]any{"proposal": proposal, "intent": "new_endpoint"}
	if proposal.Input.StartingSetup != nil {
		body["intent"], body["target_endpoint"] = "evolve_endpoint", proposal.Input.StartingSetup.Endpoint
	}
	var response struct {
		Campaign optimizationCampaignView `json:"campaign"`
		Created  bool                     `json:"created"`
	}
	if err = controlJSON(ctx, cfg, http.MethodPost, "/api/v1/optimization/campaigns", *idempotencyKey, body, &response); err != nil {
		return err
	}
	if *output == "json" {
		return printJSON(response)
	}
	fmt.Printf("Upgrade Proof %s · %s\n", response.Campaign.ID, response.Campaign.State)
	printUpgradePlan(proposal, *endpoint)
	printResourceLink(cfg, "run", response.Campaign.ID)
	id := response.Campaign.ID
	if *maxCost <= 0 {
		fmt.Printf("\nNext: infercrane optimize approve %s --max-cost-usd AMOUNT --expires-in 3h\n", id)
		fmt.Printf("Then: infercrane optimize gate %s --wait 3h\n", id)
		return nil
	}
	fmt.Println()
	approve := []string{"approve", id, "--max-cost-usd", strconv.FormatFloat(*maxCost, 'f', -1, 64), "--expires-in", expiresIn.String()}
	if *yes {
		approve = append(approve, "--yes")
	}
	if err = optimizeCampaignCommand(ctx, approve); err != nil {
		return err
	}
	if *wait <= 0 {
		fmt.Printf("\nNext: infercrane optimize gate %s --wait 3h\n", id)
		return nil
	}
	fmt.Fprintf(os.Stderr, "\nWaiting up to %s for the verdict. Closing this command does not stop the run; read it later with: infercrane optimize gate %s\n", *wait, id)
	return optimizeGateCommand(ctx, []string{id, "--wait", wait.String()})
}

// upgradeEvalSet resolves --eval-set to a digest. A file is read here, so a
// model change is refused at once when its set is not a task set or has too
// few items to resolve its rule; the file is not uploaded. A digest is checked by the control plane, or by the
// agent that keeps the set.
func upgradeEvalSet(value string, upgrade optimizer.Upgrade) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		if upgrade.Kind == optimizer.UpgradeModel {
			return "", optimizer.ErrModelChangeNeedsTaskSet
		}
		return "", nil
	}
	if qualitycheck.ValidDigest(value) {
		return value, nil
	}
	body, err := os.ReadFile(value)
	if err != nil {
		return "", fmt.Errorf("--eval-set is neither a digest (sha256:...) nor a readable file: %w", err)
	}
	set, err := qualitycheck.DecodeEvalSet(body)
	if err != nil {
		return "", fmt.Errorf("eval set %s: %w", value, err)
	}
	if upgrade.Kind == optimizer.UpgradeModel {
		if !set.Task() {
			return "", fmt.Errorf("eval set %s is not a task set (grading %q): %w", value, set.Grading, optimizer.ErrModelChangeNeedsTaskSet)
		}
		if err = optimizer.ModelChangeTaskSetSize(len(set.Prompts)); err != nil {
			return "", fmt.Errorf("task set %s: %w", value, err)
		}
	}
	return set.Digest, nil
}

func printUpgradePlan(proposal optimizer.Proposal, endpoint string) {
	upgrade := proposal.Upgrade
	fmt.Printf("Upgrade    %s: %s → %s\n", upgrade.Kind, upgrade.From, upgrade.To)
	fmt.Printf("Objective  %s · %s load\n", proposal.Input.Objective, proposal.Input.WorkloadProfile)
	current := "a fresh server of the current setup"
	if proposal.Input.StartingSetup != nil {
		current = "endpoint " + strings.TrimSpace(endpoint) + "'s own server, as you declared it; it keeps serving and is never restarted"
	}
	fmt.Printf("Current    %s\n", current)
	fmt.Printf("Upgraded   its own server, measured in the same window on the same traffic; a gain is measured again on a fresh server\n")
	switch {
	case upgrade.Kind == optimizer.UpgradeModel:
		fmt.Printf("Answers    task set %s: the new model's answers must hold within 1 point of the current model's\n", proposal.Input.QualityEvalSet)
	case proposal.Input.QualityEvalSet != "":
		fmt.Printf("Answers    eval set %s, compared with the current setup's answers\n", proposal.Input.QualityEvalSet)
	default:
		fmt.Printf("Answers    the built-in check, compared with the current setup's answers\n")
	}
	fmt.Printf("Mutation   none: nothing that serves production changes until you roll out a passing upgrade\n")
}
