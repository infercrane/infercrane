package endpointproof

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/infercrane/infercrane/internal/benchmark"
	"github.com/infercrane/infercrane/internal/optimizationcampaign"
	"github.com/infercrane/infercrane/internal/qualitycheck"
)

// Run measures a plan and returns its report, unsigned. A server that fails
// a run does not stop the proof: the window is void and the verdict unknown,
// with the reason. Only a broken plan or a cancelled context is an error.
func Run(ctx context.Context, plan Plan, deps Deps) (Report, error) {
	if err := plan.Check(); err != nil {
		return Report{}, err
	}
	for _, endpoint := range []*Endpoint{&plan.Baseline, &plan.Candidate, plan.Copy} {
		if endpoint == nil {
			continue
		}
		base, err := BaseURL(endpoint.URL)
		if err != nil {
			return Report{}, err
		}
		endpoint.URL = base
	}
	if deps.Now == nil {
		deps.Now = time.Now
	}
	if deps.Progress == nil {
		deps.Progress = func(string) {}
	}
	rulesJSON, _ := json.Marshal(plan.Rules)
	rulesSum := sha256.Sum256(rulesJSON)
	report := Report{
		SchemaVersion: SchemaVersion, Attestation: AttestationSelfMeasured, MeasuredBy: "infercrane CLI " + deps.Version,
		MeasuredAt: deps.Now().UTC().Truncate(time.Second), Rules: plan.Rules, RulesDigest: "sha256:" + hex.EncodeToString(rulesSum[:]),
		Rerun: plan.Rerun,
	}
	if plan.Rules.CheckSpeed {
		report.Load = plan.Load
	}

	deps.Progress("reading what each server says about itself")
	report.Baseline = probe(ctx, deps, "baseline", plan.Baseline)
	report.Candidate = probe(ctx, deps, "candidate", plan.Candidate)
	if plan.Copy != nil {
		copySetup := probe(ctx, deps, "copy", *plan.Copy)
		report.Copy = &copySetup
	}
	if err := ctx.Err(); err != nil {
		return Report{}, err
	}

	if plan.Rules.CheckSpeed {
		speed, err := measureSpeed(ctx, plan, deps)
		if err != nil {
			return Report{}, err
		}
		report.Speed = speed
	}
	if plan.Rules.CheckAnswers {
		deps.Progress("checking answers")
		answers, err := checkAnswers(ctx, plan, deps)
		if err != nil {
			return Report{}, err
		}
		report.Answers = answers
	}
	report.Verdict, report.Reasons = Decide(plan.Rules, plan.Load, report.Speed, report.Answers)
	report.NotControlled = notControlled(plan, report.Speed)
	return report, nil
}

// measureSpeed runs the paired window, and the copy's window when there is a
// copy, then judges both by the campaign's rules.
func measureSpeed(ctx context.Context, plan Plan, deps Deps) (*Speed, error) {
	if deps.Load == nil {
		return nil, errors.New("no load runner")
	}
	seed := deps.SeedBase
	if seed == 0 {
		seed = 17
	}
	comparisons := 1
	if plan.Copy != nil {
		comparisons = 2
	}
	speed := &Speed{Objective: plan.Rules.Objective, MachineDifference: machineDifferenceFloor, AllowanceSource: "floor"}
	deps.Progress("measuring the baseline and the new setup")
	runs, failure, tool, version, err := window(ctx, plan, deps, plan.Candidate, &seed)
	if err != nil {
		return nil, err
	}
	speed.Tool, speed.ToolVersion = tool, version
	speed.Window = judge(runs, comparisons, failure)
	if plan.Copy != nil {
		deps.Progress("measuring the baseline against its copy")
		copyRuns, copyFailure, _, _, err := window(ctx, plan, deps, *plan.Copy, &seed)
		if err != nil {
			return nil, err
		}
		copyWindow := judge(copyRuns, comparisons, copyFailure)
		speed.CopyWindow = &copyWindow
		widenByCopy(speed)
	}
	if speed.Window.Void == "" {
		if comparison, ok := speed.Window.Comparison[plan.Rules.Objective]; ok {
			speed.Decision = comparison.Decision
		}
		if check, ok := optimizationcampaign.WindowGuards(speed.Window.Runs); ok {
			speed.Guards = &check
		}
		speed.LimitsMissed = limitsMissed(plan.Load, speed.Window.Runs)
	}
	return speed, nil
}

// window measures baseline, other, baseline, ... baseline after warming both
// servers. A run that fails ends the window there, and failure says which and
// why: the window is then void. err is set only when ctx ended.
func window(ctx context.Context, plan Plan, deps Deps, other Endpoint, seed *int64) (runs []optimizationcampaign.RunSummary, failure, tool, version string, err error) {
	invoke := func(endpoint Endpoint, requests int) (benchmark.Result, error) {
		used := *seed
		*seed = *seed + 1
		tokenizer := plan.Load.Tokenizer
		if tokenizer == "" {
			tokenizer = endpoint.Model
		}
		streaming := plan.Load.Streaming
		result, err := deps.Load(ctx, benchmark.Config{
			Binary: deps.AIPerf, Endpoint: endpoint.URL, APIKey: endpoint.APIKey, Model: endpoint.Model, Tokenizer: tokenizer,
			Requests: requests, Concurrency: plan.Load.Concurrency, InputTokens: plan.Load.InputTokens, OutputTokens: plan.Load.OutputTokens,
			RandomSeed: used, Streaming: &streaming, TTFTSLOMS: plan.Load.TTFTLimitMS, TPOTSLOMS: plan.Load.TPOTLimitMS, Timeout: deps.RunTimeout,
		})
		if err == nil && tool == "" {
			tool, version = result.Tool, result.ToolVersion
		}
		return result, err
	}
	name := map[string]string{optimizationcampaign.ArmControl: "baseline", optimizationcampaign.ArmCandidate: "new setup"}
	if plan.Copy != nil && other.URL == plan.Copy.URL {
		name[optimizationcampaign.ArmCandidate] = "copy"
	}
	turn := func(arm string, endpoint Endpoint, requests int, warm bool) bool {
		result, runErr := invoke(endpoint, requests)
		if runErr != nil {
			what := "a run"
			if warm {
				what = "the warm-up"
			}
			failure = boundedText(fmt.Sprintf("%s of the %s failed: %v", what, name[arm], runErr))
			return false
		}
		if !warm {
			runs = append(runs, summary(arm, result))
		}
		return true
	}
	warmup := min(max(minWarmupRequests, 2*plan.Load.Concurrency), maxWarmupRequests)
	ok := turn(optimizationcampaign.ArmControl, plan.Baseline, warmup, true) &&
		turn(optimizationcampaign.ArmCandidate, other, warmup, true) &&
		turn(optimizationcampaign.ArmControl, plan.Baseline, plan.Load.Requests, false)
	for pair := 0; ok && pair < plan.Load.Pairs; pair++ {
		ok = turn(optimizationcampaign.ArmCandidate, other, plan.Load.Requests, false) &&
			turn(optimizationcampaign.ArmControl, plan.Baseline, plan.Load.Requests, false)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, "", "", "", ctxErr
	}
	return runs, failure, tool, version, nil
}

func summary(arm string, result benchmark.Result) optimizationcampaign.RunSummary {
	return optimizationcampaign.RunSummary{
		Arm: arm, Requests: result.Requests, Failed: result.Failed, DurationSeconds: result.DurationSeconds,
		OutputTokenThroughput: result.OutputTokenThroughput, RequestThroughput: result.RequestThroughput,
		TTFTP95MS: result.TTFTP95MS, TPOTP95MS: result.TPOTP95MS, LatencyP95MS: result.LatencyP95MS, Goodput: result.Goodput,
		UsefulOutputThroughput: result.UsefulOutputThroughput, OutputTokensPerRequest: result.OutputTokensPerRequest,
	}
}

// judge reads a window by the campaign judge. A window a failed run cut
// short is void for that reason and is not judged.
func judge(runs []optimizationcampaign.RunSummary, comparisons int, failure string) Window {
	if failure != "" {
		return Window{Runs: runs, Void: failure}
	}
	compared, void := optimizationcampaign.JudgeRecordedWindow(runs, comparisons)
	return Window{Runs: runs, Comparison: compared, Void: void}
}

// widenByCopy uses the copy's measured change as the machine allowance, as a
// campaign does: a copy differs from the baseline only by its server. Per
// metric, when the copy moved further than the interval's own machine term,
// the interval is widened and an improvement decided again; a regression
// stays a regression.
func widenByCopy(speed *Speed) {
	if speed.CopyWindow == nil || speed.CopyWindow.Void != "" || speed.Window.Void != "" {
		return
	}
	for name, comparison := range speed.Window.Comparison {
		copied, ok := speed.CopyWindow.Comparison[name]
		if !ok {
			continue
		}
		difference := math.Abs(copied.Delta)
		if name == speed.Objective {
			speed.AllowanceSource = "copy"
			speed.MachineDifference = math.Max(machineDifferenceFloor, difference)
		}
		widened := optimizationcampaign.WidenForMachines(comparison, difference)
		if comparison.Decision != optimizationcampaign.DecisionImproved {
			widened.Decision = comparison.Decision
		}
		speed.Window.Comparison[name] = widened
	}
}

// limitsMissed names each limit the candidate's mean p95 missed.
func limitsMissed(load Load, runs []optimizationcampaign.RunSummary) []string {
	mean := func(value func(optimizationcampaign.RunSummary) *float64) (float64, bool) {
		total, count := 0.0, 0
		for _, run := range runs {
			if run.Arm != optimizationcampaign.ArmCandidate {
				continue
			}
			measured := value(run)
			if measured == nil {
				return 0, false
			}
			total += *measured
			count++
		}
		return total / float64(max(count, 1)), count > 0
	}
	var out []string
	if load.TTFTLimitMS > 0 {
		if value, ok := mean(func(r optimizationcampaign.RunSummary) *float64 { return r.TTFTP95MS }); ok && value > load.TTFTLimitMS {
			out = append(out, fmt.Sprintf("p95 first token %.0f ms is above the %.0f ms limit", value, load.TTFTLimitMS))
		}
	}
	if load.TPOTLimitMS > 0 {
		if value, ok := mean(func(r optimizationcampaign.RunSummary) *float64 { return r.TPOTP95MS }); ok && value > load.TPOTLimitMS {
			out = append(out, fmt.Sprintf("p95 time per output token %.1f ms is above the %.1f ms limit", value, load.TPOTLimitMS))
		}
	}
	return out
}

// checkAnswers asks both endpoints the eval set and, when asked, reads the
// divergence. A check that cannot compare records why; it is not an error.
func checkAnswers(ctx context.Context, plan Plan, deps Deps) (*Answers, error) {
	set := plan.EvalSet
	answers := &Answers{EvalSet: set.Name + " v" + set.Version, EvalSetSource: plan.EvalSetSource, EvalSetDigest: set.Digest, Items: len(set.Prompts), Rule: RuleAgreement}
	var options []qualitycheck.CompareOption
	switch {
	case set.Task() && plan.Rules.ChangesAnswers:
		answers.Rule = RuleTaskHeld
		options = append(options, qualitycheck.RequireAnswersHeld())
	case set.Task():
		answers.Rule = RuleTask
	}
	tokenizer := func(endpoint Endpoint) string {
		if endpoint.Model == plan.Baseline.Model && endpoint.Model == plan.Candidate.Model {
			return "model:" + endpoint.Model
		}
		return ""
	}
	reference := qualitycheck.Target{Endpoint: plan.Baseline.URL, APIKey: plan.Baseline.APIKey, Model: plan.Baseline.Model, SubjectID: "baseline", Tokenizer: tokenizer(plan.Baseline)}
	candidate := qualitycheck.Target{Endpoint: plan.Candidate.URL, APIKey: plan.Candidate.APIKey, Model: plan.Candidate.Model, SubjectID: "candidate", Tokenizer: tokenizer(plan.Candidate)}
	comparison, err := qualitycheck.Compare(ctx, deps.Completer, set, reference, candidate, deps.Now, options...)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		answers.Failure = boundedText(err.Error())
	} else {
		eval := comparison.Eval
		answers.Eval, answers.Task, answers.ToolCalls, answers.ResultDigest = &eval, comparison.Task, comparison.ToolCalls, comparison.ResultDigest
		if comparison.ReasoningOnly.Any() {
			counted := comparison.ReasoningOnly
			answers.ReasoningOnly = &counted
		}
	}
	if plan.Rules.Divergence {
		deps.Progress("reading the divergence")
		divergence, divergenceErr := qualitycheck.MeasureDivergence(ctx, deps.Completer, deps.Scorer, qualitycheck.DivergencePrompts(set), reference, candidate)
		switch {
		case divergenceErr == nil:
			answers.Divergence = divergence
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case errors.Is(divergenceErr, qualitycheck.ErrDifferentTokenizers):
			answers.DivergenceUnknown = "the two endpoints serve different model names, so they are not known to read text with the same tokenizer"
		default:
			answers.DivergenceUnknown = boundedText(divergenceErr.Error())
		}
	}
	return answers, nil
}

func boundedText(text string) string {
	if len(text) > 300 {
		return text[:300]
	}
	return text
}
