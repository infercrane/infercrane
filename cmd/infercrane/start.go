package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/infercrane/infercrane/internal/config"
	"github.com/infercrane/infercrane/internal/curatedrecipe"
	"github.com/infercrane/infercrane/internal/intentplan"
	"github.com/infercrane/infercrane/internal/modelcheck"
)

const startUsage = "usage: infercrane start [MODEL] [--kind chat|agent|rag|batch] [--peak N] [--input-tokens N] [--output-tokens N] [--ttft-p95-ms N] [--tpot-p95-ms N] [--budget USD] [--closed-model NAME] [--cloud PROVIDER] [--region REGION] [--gpu GPU] [--spec FILE] [--output human|json]"

// startCommand asks the control plane for a starting setup: a team that has
// never served a model says what its traffic looks like, what it can spend,
// and which closed model it uses today, and gets one suggested setup and up
// to two alternatives, each figure with its source. With --spec it writes the
// suggested setup as a DeploymentSpec for `infercrane deploy FILE`.
func startCommand(ctx context.Context, cfg config.Config, args []string) error {
	model := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		model, args = args[0], args[1:]
	}
	fs := newFlagSet("start")
	kind := fs.String("kind", "", "traffic: chat, agent, rag, or batch (default chat)")
	peak := fs.Int("peak", 0, "most requests in flight at once (default 8)")
	input := fs.Int("input-tokens", 0, "typical prompt length in tokens (default 1024)")
	output := fs.Int("output-tokens", 0, "typical answer length in tokens (default 256)")
	ttft := fs.Int("ttft-p95-ms", 0, "latency target: p95 time to first token, in ms")
	tpot := fs.Int("tpot-p95-ms", 0, "latency target: p95 time between tokens, in ms")
	budget := fs.Float64("budget", 0, "monthly budget in US dollars")
	closed := fs.String("closed-model", "", "the closed model you use today, such as gpt-4o-mini")
	cloud := fs.String("cloud", "", "cloud you deploy to: aws, gcp, runpod, or kubernetes")
	region := fs.String("region", "", "region in that cloud")
	gpu := fs.String("gpu", "", "only setups on this GPU")
	specPath := fs.String("spec", "", "write the suggested setup as a new DeploymentSpec file")
	format := fs.String("output", "human", "human or json")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New(startUsage)
	}
	if err := validateOutput(*format); err != nil {
		return err
	}
	if *peak < 0 || *input < 0 || *output < 0 {
		return errors.New("--peak, --input-tokens, and --output-tokens must be positive\n" + startUsage)
	}
	request := intentplan.Request{Model: model, Provider: *cloud, Region: *region, GPU: *gpu, CurrentClosedModel: *closed}
	// Like the dashboard's Start form, a workload value left out takes its
	// default: 8 requests at once, 1,024 tokens in, 256 out. With only a
	// --budget or --closed-model the control plane applies the same defaults.
	var filled []string
	if *peak != 0 || *input != 0 || *output != 0 || *kind != "" || *ttft != 0 || *tpot != 0 || (*closed == "" && *budget == 0) {
		workload := intentplan.Workload{Kind: *kind, PeakConcurrentRequests: *peak, InputTokens: *input, OutputTokens: *output}
		if workload.PeakConcurrentRequests == 0 {
			workload.PeakConcurrentRequests = modelcheck.DefaultConcurrency
			filled = append(filled, "peak_concurrent_requests")
		}
		if workload.InputTokens == 0 {
			workload.InputTokens = intentplan.DefaultInputTokens
			filled = append(filled, "input_tokens")
		}
		if workload.OutputTokens == 0 {
			workload.OutputTokens = intentplan.DefaultOutputTokens
			filled = append(filled, "output_tokens")
		}
		if *ttft != 0 || *tpot != 0 {
			workload.LatencyTarget = &intentplan.LatencyTarget{TTFTP95MS: *ttft, TPOTP95MS: *tpot}
		}
		request.Workload = &workload
	}
	if *budget != 0 {
		request.MonthlyBudgetUSD = budget
	}
	var envelope intentplan.Envelope
	if err := controlJSON(ctx, cfg, http.MethodPost, "/api/v1/planning/intents", "", request, &envelope); err != nil {
		return err
	}
	start := envelope.Plan.Start
	if start != nil && len(filled) > 0 {
		start.Workload.DefaultsApplied = mergeStartDefaults(start.Workload.DefaultsApplied, filled)
	}
	if *specPath != "" {
		if start == nil || start.Suggested == nil || start.Suggested.DeploymentDraft == nil {
			return errors.New("no suggested setup is ready to deploy yet; run without --spec to see what is missing")
		}
		if err := writeDraftSpec(*specPath, *start.Suggested.DeploymentDraft); err != nil {
			return err
		}
	}
	if *format == "json" {
		return printJSON(envelope)
	}
	printStart(start)
	switch {
	case *specPath != "":
		fmt.Printf("\nDeploymentSpec: %s\n%s\n", *specPath, deployNextStep(ctx, cfg, *specPath, start.Suggested.DeploymentDraft.Cloud).lines(""))
	case start != nil && start.Suggested != nil && start.Suggested.DeploymentDraft != nil:
		fmt.Printf("\n%s\n", deployNextStep(ctx, cfg, "start.yaml", start.Suggested.DeploymentDraft.Cloud).lines("add --spec start.yaml"))
	case start != nil && start.Suggested == nil && model != "" && !intentplan.HasStartingSetup(model):
		fmt.Printf("\n%s\n", withoutStartingSetup(model))
	}
	return nil
}

// mergeStartDefaults adds the workload fields the CLI filled in to those the
// control plane reports, in the order the flags appear in help.
func mergeStartDefaults(reported, filled []string) []string {
	seen := map[string]bool{}
	for _, field := range reported {
		seen[field] = true
	}
	for _, field := range filled {
		seen[field] = true
	}
	order := []string{"kind", "peak_concurrent_requests", "input_tokens", "output_tokens"}
	merged := make([]string, 0, len(seen))
	for _, field := range order {
		if seen[field] {
			merged = append(merged, field)
			delete(seen, field)
		}
	}
	for _, field := range reported {
		if seen[field] {
			merged = append(merged, field)
			delete(seen, field)
		}
	}
	return merged
}

// withoutStartingSetup is the command for a model Start does not size: its
// reviewed configuration, or the automatic check of a Hugging Face model.
func withoutStartingSetup(model string) string {
	for _, entry := range curatedrecipe.All() {
		if strings.EqualFold(model, entry.Name) || strings.EqualFold(model, entry.Model) || strings.EqualFold(model, entry.DisplayName) {
			return "Next: `infercrane models inspect " + entry.Name + "` shows its reviewed configuration, or run `infercrane start` with one of the models above."
		}
	}
	if modelcheck.ValidRepository(model) {
		return "Next: `infercrane models check " + model + "` checks it and proposes a setup, or run `infercrane start` with one of the models above."
	}
	return "Next: run `infercrane start` with one of the models above, or `infercrane models` to find a model."
}

func printStart(start *intentplan.StartAnswer) {
	if start == nil {
		fmt.Println("The control plane did not return a starting setup.")
		return
	}
	workload := start.Workload
	requests := "requests"
	if workload.PeakConcurrentRequests == 1 {
		requests = "request"
	}
	fmt.Printf("For %s traffic: up to %s %s at once, about %s tokens in and %s out", workload.Kind, thousands(workload.PeakConcurrentRequests), requests, thousands(workload.InputTokens), thousands(workload.OutputTokens))
	if workload.MonthlyBudgetUSD != nil {
		fmt.Printf(", %s a month", intentplan.USD(*workload.MonthlyBudgetUSD))
	}
	fmt.Println(".")
	if defaults := startDefaults(start); len(defaults) > 0 {
		fmt.Printf("Defaults used: %s. Pass other values to change the answer.\n", strings.Join(defaults, ", "))
	}
	if closed := start.ClosedModel; closed != nil {
		fmt.Printf("\nYou use %s today. %s\nSee https://docs.infercrane.com%s and `infercrane migrate`.\n", closed.Named, closed.Reason, closed.DocsPath)
	}
	if start.Suggested == nil {
		fmt.Printf("\nNo setup suggested. %s\n", start.Reason)
	} else {
		fmt.Println("\nSuggested starting setup")
		printSetup(*start.Suggested, true)
	}
	for index, setup := range start.Alternatives {
		if index == 0 {
			fmt.Println("\nAlternatives")
		}
		printSetup(setup, false)
	}
	if len(start.NotSuggested) > 0 {
		fmt.Println("\nNot suggested")
		for _, exclusion := range start.NotSuggested {
			fmt.Printf("  %s: %s\n", exclusion.ID, exclusion.Reason)
		}
	}
	fmt.Printf("\n%s\n", start.Boundary)
}

// startDefaults names each default that shaped the answer as the flag that
// sets it, with the value used: the workload's and, when no --cloud was
// given, the cloud the suggested setup is priced on.
func startDefaults(start *intentplan.StartAnswer) []string {
	workload := start.Workload
	defaults := make([]string, 0, len(workload.DefaultsApplied))
	for _, field := range workload.DefaultsApplied {
		switch field {
		case "kind":
			defaults = append(defaults, "--kind "+workload.Kind)
		case "peak_concurrent_requests":
			defaults = append(defaults, fmt.Sprintf("--peak %d", workload.PeakConcurrentRequests))
		case "input_tokens":
			defaults = append(defaults, fmt.Sprintf("--input-tokens %d", workload.InputTokens))
		case "output_tokens":
			defaults = append(defaults, fmt.Sprintf("--output-tokens %d", workload.OutputTokens))
		case "provider":
			if start.Suggested != nil {
				defaults = append(defaults, "--cloud "+start.Suggested.Provider)
			}
		default:
			defaults = append(defaults, field)
		}
	}
	return defaults
}

func printSetup(setup intentplan.Setup, detail bool) {
	gpus := "one " + setup.GPU
	if setup.GPUCount > 1 {
		gpus = fmt.Sprintf("%d × %s", setup.GPUCount, setup.GPU)
	}
	if setup.Replicas > 1 {
		gpus = fmt.Sprintf("%d replicas of %s", setup.Replicas, gpus)
	}
	fmt.Printf("  %s on %s · %s %s\n", setup.Model.DisplayName, gpus, setup.Engine.Runtime, setup.Engine.Version)
	source := setup.Source.Label + " (" + setup.Source.Date + ")"
	if setup.Source.ReceiptURL != "" {
		source += ": " + setup.Source.ReceiptURL
	}
	fmt.Printf("    Source      %s\n", source)
	fmt.Printf("    Per month   %s\n", monthly(setup.Cost.PerMonth))
	fmt.Printf("    Per 1M out  %s\n", perMillion(setup.Cost.PerMillionOutputTokens))
	if reference := setup.Cost.PerMillionOutputTokens.Reference; reference != nil && detail {
		fmt.Printf("                %s\n", reference.Statement)
	}
	fmt.Printf("    Budget      %s: %s\n", setup.Fit.Budget.State, setup.Fit.Budget.Reason)
	if !detail {
		return
	}
	fmt.Printf("    Memory      %s: %s\n", setup.Fit.Memory.State, setup.Fit.Memory.Reason)
	fmt.Printf("    Latency     %s: %s\n", setup.Fit.Latency.State, setup.Fit.Latency.Reason)
	if reference := setup.Fit.Latency.Reference; reference != nil {
		fmt.Printf("                %s\n                %s\n", reference.Statement, reference.Measurement)
	}
	fmt.Printf("    License     %s\n", setup.Model.LicenseNote)
	command := "vllm serve " + setup.Model.Repository + " --revision " + setup.Model.Revision
	if len(setup.Engine.Args) > 0 {
		command += " " + strings.Join(setup.Engine.Args, " ")
	}
	for name, value := range setup.Engine.Env {
		command = name + "=" + value + " " + command
	}
	fmt.Printf("    Command     %s\n", command)
	if len(setup.Source.Differences) > 0 {
		fmt.Println("    Changes from the publisher's command:")
		for _, difference := range setup.Source.Differences {
			fmt.Printf("      - %s\n", difference)
		}
	}
	for _, missing := range setup.Missing {
		fmt.Printf("    Needs       %s: %s\n", missing.Field, missing.Reason)
	}
}

func monthly(cost intentplan.MonthlyCost) string {
	if cost.State == intentplan.CostNotShown {
		return cost.Reason
	}
	if cost.State != intentplan.CostCurrent || cost.USD == nil {
		return "unknown: " + cost.Reason
	}
	return fmt.Sprintf("%s on %s (%s)", intentplan.USD(*cost.USD), cost.Provider, cost.Reason)
}

func perMillion(cost intentplan.TokenCost) string {
	if cost.State == intentplan.CostNotShown {
		return cost.Reason
	}
	return "unknown: " + cost.Reason
}

// thousands formats a count with thousands separators.
func thousands(value int) string {
	digits := fmt.Sprint(value)
	var grouped strings.Builder
	for index, digit := range digits {
		if index > 0 && digit != '-' && (len(digits)-index)%3 == 0 {
			grouped.WriteByte(',')
		}
		grouped.WriteRune(digit)
	}
	return grouped.String()
}
