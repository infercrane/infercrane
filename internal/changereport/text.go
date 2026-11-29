package changereport

import (
	"fmt"
	"strings"

	"github.com/infercrane/infercrane/internal/optimizationcampaign"
	"github.com/infercrane/infercrane/internal/optimizationreport"
)

const stampLayout = "2 Jan 2006 15:04 UTC"

// Text renders the report for a terminal: the counts, then the changes under
// their outcome, each with its reason, its measured comparison with the
// caveats that go with it, and the command that opens its evidence.
func Text(report Report) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Changes tried, %s to %s", report.Window.Since.UTC().Format(stampLayout), report.Window.Until.UTC().Format(stampLayout))
	if report.Window.Endpoint != "" {
		fmt.Fprintf(&b, ", on %s", report.Window.Endpoint)
	}
	fmt.Fprintf(&b, "\nRead at %s. Every outcome is what the records said then.\n\n%s\n", report.StandingAsOf.UTC().Format(stampLayout), report.Summary.Headline)
	for _, outcome := range []string{OutcomeKept, OutcomeRollingOut, OutcomeProvenNotRolledOut, OutcomeRefused, OutcomeNotKnown} {
		var rows []Change
		for _, change := range report.Changes {
			if change.Outcome == outcome {
				rows = append(rows, change)
			}
		}
		if len(rows) == 0 {
			continue
		}
		fmt.Fprintf(&b, "\n%s (%d)\n", outcomeWords[outcome], len(rows))
		for _, change := range rows {
			writeChange(&b, change)
		}
	}
	if len(report.InProgress) > 0 {
		fmt.Fprintf(&b, "\nStill being measured (%d)\n", len(report.InProgress))
		for _, setup := range report.InProgress {
			state := setup.StateText
			if state == "" {
				state = strings.ReplaceAll(setup.State, "_", " ")
			}
			fmt.Fprintf(&b, "  %s\n    %s · infercrane optimize watch %s\n", subject(setup.Label, setup.Endpoint, setup.Model), state, setup.Run.ID)
		}
	}
	b.WriteString("\nNot in this report\n")
	for _, item := range report.NotCovered {
		fmt.Fprintf(&b, "  - %s\n", item)
	}
	return b.String()
}

func subject(label, endpoint, model string) string {
	parts := []string{label}
	for _, part := range []string{endpoint, model} {
		if part != "" {
			parts = append(parts, part)
		}
	}
	return strings.Join(parts, " · ")
}

func writeChange(b *strings.Builder, change Change) {
	fmt.Fprintf(b, "  %s\n", subject(change.Label, change.Endpoint, change.Model))
	line := change.Reason.Text
	if change.StandingText != "" {
		line = change.StandingText + ". " + line
	}
	if change.DecidedAt != nil {
		line += " (" + change.DecidedAt.UTC().Format(stampLayout) + ")"
	}
	fmt.Fprintf(b, "    %s\n", line)
	for _, detail := range change.Reason.Detail {
		fmt.Fprintf(b, "      - %s\n", detail)
	}
	if change.Run != nil && change.Run.Purpose != "optimize" || change.Run != nil && change.Run.Source != "person" {
		fmt.Fprintf(b, "    Why it was tried: %s\n", whyTried(*change.Run))
	}
	if measured := change.Measured; measured != nil {
		fmt.Fprintf(b, "    Measured: %s\n", MeasuredText(*measured))
	}
	if change.Answers != nil {
		verdict := change.Answers.VerdictText
		if verdict == "" {
			verdict = strings.ToLower(change.Answers.Verdict)
		}
		fmt.Fprintf(b, "    Answers: %s", verdict)
		if change.Answers.Reason != "" {
			fmt.Fprintf(b, " · %s", change.Answers.Reason)
		}
		b.WriteString("\n")
	}
	switch {
	case change.Run != nil:
		fmt.Fprintf(b, "    Evidence: infercrane optimize report %s\n", change.Run.ID)
	case change.Rollout != nil:
		fmt.Fprintf(b, "    Evidence: infercrane rollout inspect %s\n", change.Rollout.Deployment)
	}
}

func whyTried(run Run) string {
	var parts []string
	switch run.Purpose {
	case "upgrade":
		parts = append(parts, "upgrade Proof ("+run.Upgrade+")")
	case "migration":
		parts = append(parts, "migration")
	}
	if run.Source != "person" {
		words := "Stay optimized proposed the run"
		var triggers []string
		for _, trigger := range run.Triggers {
			triggers = append(triggers, trigger.Text)
		}
		if len(triggers) > 0 {
			words += ": " + strings.Join(triggers, ", ")
		}
		parts = append(parts, words)
	}
	return strings.Join(parts, " · ")
}

// MeasuredText states a measured comparison in one line. The number never
// appears without its caveats.
func MeasuredText(measured Measured) string {
	var lead string
	if measured.ChangePercent == nil || measured.NoiseFloorPercent == nil {
		lead = "no comparison with the current setup."
	} else {
		// Better or worse is said only of the metric the run ranked on.
		verdict := ""
		if measured.ComparesRankingMetric {
			verdict = " (" + decisionWords(measured.Decision) + ")"
		}
		lead = fmt.Sprintf("%s changed %+.1f%% against a %.1f%% noise floor%s.", optimizationcampaign.MetricWords(measured.Metric), *measured.ChangePercent, *measured.NoiseFloorPercent, verdict)
		if window := measured.ConfirmationWindow; window != nil {
			lead += fmt.Sprintf(" On fresh servers: %+.1f%% against a %.1f%% noise floor.", window.ChangePercent, window.NoiseFloorPercent)
		}
	}
	if measured.Hardware != "" {
		lead += " Hardware: " + measured.Hardware + "."
	}
	return strings.TrimSpace(lead + " " + strings.Join(measured.Caveats, " "))
}

func decisionWords(decision string) string {
	switch decision {
	case optimizationreport.DecisionImproved:
		return "better"
	case optimizationreport.DecisionRegressed:
		return "worse"
	case optimizationreport.DecisionNoDifference:
		return "no measurable difference"
	}
	return "not known"
}
