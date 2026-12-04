package endpointproof

import (
	"fmt"
	"math"
	"sort"
	"strings"
)

// roleWords names a setup's role in prose.
var roleWords = map[string]string{"baseline": "baseline", "candidate": "new setup", "copy": "copy"}

// Text renders a document for a terminal or a CI log.
func Text(document Document) string {
	report := document.Report
	var b strings.Builder
	fmt.Fprintf(&b, "Verdict  %s\n", report.Verdict)
	fmt.Fprintf(&b, "         measured by you with %s, on endpoints you run (%s)\n", report.MeasuredBy, strings.ReplaceAll(report.Attestation, "_", "-"))
	fmt.Fprintf(&b, "Baseline   %s  %s\n", report.Baseline.Endpoint, report.Baseline.Model)
	fmt.Fprintf(&b, "New setup  %s  %s\n", report.Candidate.Endpoint, report.Candidate.Model)
	if report.Copy != nil {
		fmt.Fprintf(&b, "Copy       %s  %s\n", report.Copy.Endpoint, report.Copy.Model)
	}
	for _, setup := range []*Setup{&report.Baseline, &report.Candidate, report.Copy} {
		if setup == nil {
			continue
		}
		role := roleWords[setup.Role]
		if setup.EngineSays != "" {
			fmt.Fprintf(&b, "           the %s reports engine version %s\n", role, setup.EngineSays)
		}
		for _, note := range setup.ProbeNotes {
			fmt.Fprintf(&b, "           %s: %s\n", role, note)
		}
	}
	if speed := report.Speed; speed != nil {
		l := report.Load
		fmt.Fprintf(&b, "\nSpeed  %d paired runs of %d requests at %d at once (%d input, %d output tokens), %s %s\n",
			l.Pairs, l.Requests, l.Concurrency, l.InputTokens, l.OutputTokens, speed.Tool, speed.ToolVersion)
		if speed.Window.Void != "" {
			fmt.Fprintf(&b, "       not judged: %s\n", speed.Window.Void)
		}
		names := make([]string, 0, len(speed.Window.Comparison))
		for name := range speed.Window.Comparison {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			comparison := speed.Window.Comparison[name]
			marker := " "
			if name == speed.Objective {
				marker = "*"
			}
			fmt.Fprintf(&b, "     %s %-26s %+7.1f%%  noise ±%.1f%%  %s\n", marker, metricWords(name), 100*comparison.Delta, 100*math.Abs(comparison.NoiseFloor), strings.ReplaceAll(comparison.Decision, "_", " "))
		}
		if speed.CopyWindow != nil {
			if speed.CopyWindow.Void != "" {
				fmt.Fprintf(&b, "       copy window not judged: %s\n", speed.CopyWindow.Void)
			} else if copied, ok := speed.CopyWindow.Comparison[speed.Objective]; ok {
				fmt.Fprintf(&b, "       the copy measured %+.1f%% from the baseline on %s\n", 100*copied.Delta, metricWords(speed.Objective))
			}
		}
		fmt.Fprintf(&b, "       machine allowance %.2f%% (%s); * is the objective\n", 100*speed.MachineDifference, map[string]string{"floor": "the judge's fixed floor", "copy": "measured by the copy"}[speed.AllowanceSource])
	}
	if answers := report.Answers; answers != nil {
		fmt.Fprintf(&b, "\nAnswers  %s (%s), %d items, rule: %s\n", answers.EvalSet, answers.EvalSetSource, answers.Items, strings.ReplaceAll(answers.Rule, "_", " "))
		switch {
		case answers.Failure != "":
			fmt.Fprintf(&b, "         not compared: %s\n", answers.Failure)
		case answers.ReasoningOnly != nil:
			fmt.Fprintf(&b, "         not compared: %s\n", answers.ReasoningOnly.Words())
		case answers.Eval != nil:
			fmt.Fprintf(&b, "         %s %s\n", answers.Eval.Verdict, answers.Eval.Message)
		}
		if d := answers.Divergence; d != nil {
			fmt.Fprintf(&b, "         divergence: answer mean KL %.6f over %d positions (%d prompts); evidence only, no threshold\n", d.GenerationMeanKL, d.GenerationTokens, d.Prompts)
		} else if answers.DivergenceUnknown != "" {
			fmt.Fprintf(&b, "         divergence unknown: %s\n", answers.DivergenceUnknown)
		}
	}
	b.WriteString("\nWhy\n")
	for _, reason := range report.Reasons {
		fmt.Fprintf(&b, "  - %s\n", reason)
	}
	b.WriteString("\nWhat this proof could not control\n")
	for _, line := range report.NotControlled {
		fmt.Fprintf(&b, "  - %s\n", line)
	}
	fmt.Fprintf(&b, "\nRules  %s (fixed before measuring)\n", report.RulesDigest)
	fmt.Fprintf(&b, "Measure it again  %s\n", report.Rerun)
	if document.Signature != nil {
		fmt.Fprintf(&b, "Signed by key %s. Verify with infercrane proof verify FILE.\n", document.Signature.KeyID)
	} else {
		b.WriteString("Not signed: pass --key FILE (infercrane evaluation keygen makes one) to sign it.\n")
	}
	return b.String()
}
