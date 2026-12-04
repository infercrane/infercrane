package endpointproof

import (
	"fmt"
	"math"
	"strings"

	"github.com/infercrane/infercrane/internal/optimizationcampaign"
	"github.com/infercrane/infercrane/internal/releaseguard"
)

// Decide reads the measured parts by the rules fixed before the run. It is
// the proof gate's reading: BLOCK when anything measured is worse, UNKNOWN
// when something the rules ask for could not be shown, WATCH when the answers
// drifted within the watch band, and PASS otherwise. "No measurable
// difference" passes: this is a regression check, so a gain is reported but
// not required. Reasons list every finding, blocking ones first.
func Decide(rules Rules, load Load, speed *Speed, answers *Answers) (string, []string) {
	var block, unknown, watch, pass []string
	if rules.CheckSpeed {
		switch {
		case speed == nil:
			unknown = append(unknown, "speed was not measured")
		case speed.Window.Void != "":
			unknown = append(unknown, "the speed window could not be judged: "+speed.Window.Void)
		default:
			comparison, ok := speed.Window.Comparison[rules.Objective]
			switch {
			case !ok:
				unknown = append(unknown, fmt.Sprintf("%s was not measured on both endpoints", metricWords(rules.Objective)))
			case comparison.Decision == optimizationcampaign.DecisionRegressed:
				block = append(block, "speed: "+comparisonWords(rules.Objective, comparison)+", worse")
			case comparison.Decision == optimizationcampaign.DecisionImproved:
				pass = append(pass, "speed: "+comparisonWords(rules.Objective, comparison)+", better")
			default:
				pass = append(pass, "speed: "+comparisonWords(rules.Objective, comparison)+", no measurable difference")
			}
			if speed.Guards != nil {
				for _, guard := range speed.Guards.Guards {
					block = append(block, "guard: the new setup "+guard.Reason)
				}
			}
			for _, missed := range speed.LimitsMissed {
				block = append(block, "limit: the new setup's "+missed)
			}
		}
		if speed != nil && speed.CopyWindow != nil && speed.CopyWindow.Void != "" {
			reason := "the copy's window could not be judged (" + speed.CopyWindow.Void + "), so the machine difference was not measured"
			if rules.RequireCopy {
				unknown = append(unknown, reason)
			} else {
				pass = append(pass, reason+"; the judge used the fixed 0.75%")
			}
		}
	}
	if rules.CheckAnswers {
		switch {
		case answers == nil:
			unknown = append(unknown, "answers were not checked")
		case answers.Failure != "":
			unknown = append(unknown, "the answers could not be compared: "+answers.Failure)
		case answers.Eval == nil:
			unknown = append(unknown, "the answer check gave no verdict")
		case answers.ReasoningOnly != nil:
			// An answer with no text is scored as wrong or empty: the score
			// measures the server's reasoning switch, not the setup.
			unknown = append(unknown, "the answers were not compared: "+answers.ReasoningOnly.Words())
		default:
			message := "answers: " + strings.TrimSuffix(answers.Eval.Message, ".")
			switch answers.Eval.Verdict {
			case releaseguard.QualityBlock:
				block = append(block, message)
			case releaseguard.QualityUnknown:
				unknown = append(unknown, message)
			case releaseguard.QualityWatch:
				watch = append(watch, message)
			default:
				pass = append(pass, message)
			}
		}
	}
	reasons := append(append(append(append([]string{}, block...), unknown...), watch...), pass...)
	switch {
	case len(block) > 0:
		return VerdictBlock, reasons
	case len(unknown) > 0:
		return VerdictUnknown, reasons
	case len(watch) > 0:
		return VerdictWatch, reasons
	}
	return VerdictPass, reasons
}

// comparisonWords is a change with the noise it had to clear, for example
// "output throughput changed +4.1% (noise ±1.9%)".
func comparisonWords(metric string, comparison optimizationcampaign.MetricComparison) string {
	return fmt.Sprintf("%s changed %+.1f%% (noise ±%.1f%%)", metricWords(metric), 100*comparison.Delta, 100*math.Abs(comparison.NoiseFloor))
}

func metricWords(metric string) string {
	return optimizationcampaign.MetricWords(metric)
}
