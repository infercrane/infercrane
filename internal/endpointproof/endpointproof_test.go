package endpointproof

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/benchmark"
	"github.com/infercrane/infercrane/internal/optimizationcampaign"
	"github.com/infercrane/infercrane/internal/passport"
	"github.com/infercrane/infercrane/internal/qualitycheck"
	"github.com/infercrane/infercrane/internal/releaseguard"
)

// chatServer answers like an OpenAI-compatible model server. answer maps a
// prompt to the text it gives; it also lists one model and an engine version.
func chatServer(t *testing.T, model string, answer func(prompt string) string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"id": model}}})
		case "/version":
			_ = json.NewEncoder(w).Encode(map[string]any{"version": "0.22.1"})
		case "/v1/chat/completions":
			var body struct {
				Messages []struct {
					Content string `json:"content"`
				} `json:"messages"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			last := body.Messages[len(body.Messages)-1].Content
			_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": answer(last)}}}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func echo(prompt string) string { return "answer to " + prompt }

// fakeLoad stands in for AIPerf: each server has a throughput, and every run
// varies by a small amount that depends on its seed. It records every call.
type fakeLoad struct {
	mu       sync.Mutex
	speed    map[string]float64
	fail     map[string]bool
	calls    []benchmark.Config
	duration float64
}

func (f *fakeLoad) run(_ context.Context, cfg benchmark.Config) (benchmark.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, cfg)
	if f.fail[cfg.Endpoint] {
		return benchmark.Result{}, errors.New("aiperf exited 1")
	}
	jitter := 1 + 0.002*float64(cfg.RandomSeed%3-1)
	throughput := f.speed[cfg.Endpoint] * jitter
	ttft := 1000 / throughput
	tokens := 128.0
	return benchmark.Result{Tool: "aiperf", ToolVersion: benchmark.AIPerfVersion, Requests: cfg.Requests, Succeeded: cfg.Requests,
		DurationSeconds: 10, OutputTokenThroughput: &throughput, TTFTP95MS: &ttft, OutputTokensPerRequest: &tokens}, nil
}

func basePlan(baseline, candidate string) Plan {
	return Plan{
		Baseline:  Endpoint{URL: baseline, Model: "Qwen/Qwen3-8B"},
		Candidate: Endpoint{URL: candidate, Model: "Qwen/Qwen3-8B"},
		Load:      Load{Requests: 64, Concurrency: 8, InputTokens: 256, OutputTokens: 128, Streaming: true, Pairs: DefaultPairs},
		Rules:     Rules{Objective: "output_token_throughput", CheckSpeed: true, CheckAnswers: true},
		EvalSet:   qualitycheck.Default(), EvalSetSource: "built-in",
		Rerun: "infercrane proof compare ...",
	}
}

func deps(load *fakeLoad) Deps {
	return Deps{Load: load.run, Completer: qualitycheck.HTTPCompleter{}, Scorer: qualitycheck.HTTPCompleter{}, Version: "test",
		Now: func() time.Time { return time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC) }}
}

func TestRunPassesAFasterCandidateWithTheSameAnswersAndRunsInPairs(t *testing.T) {
	baseline, candidate := chatServer(t, "Qwen/Qwen3-8B", echo), chatServer(t, "Qwen/Qwen3-8B", echo)
	load := &fakeLoad{speed: map[string]float64{baseline.URL: 1000, candidate.URL: 1100}}
	report, err := Run(context.Background(), basePlan(baseline.URL+"/v1/", candidate.URL), deps(load))
	if err != nil {
		t.Fatal(err)
	}
	if report.Verdict != VerdictPass || report.Speed.Decision != optimizationcampaign.DecisionImproved {
		t.Fatalf("verdict %s decision %s reasons %v", report.Verdict, report.Speed.Decision, report.Reasons)
	}
	// Warm-up of each, then baseline around every candidate run: B C B C B C B C B.
	var order []string
	seeds := map[int64]bool{}
	for _, call := range load.calls {
		if seeds[call.RandomSeed] {
			t.Fatalf("seed %d sent twice", call.RandomSeed)
		}
		seeds[call.RandomSeed] = true
		order = append(order, map[string]string{baseline.URL: "B", candidate.URL: "C"}[call.Endpoint])
	}
	if got := strings.Join(order, ""); got != "BCBCBCBCB"[0:2]+"BCBCBCBCB" {
		t.Fatalf("order %s", got)
	}
	if load.calls[0].Requests != 16 || load.calls[2].Requests != 64 {
		t.Fatalf("warm-up %d, run %d requests", load.calls[0].Requests, load.calls[2].Requests)
	}
	if report.Baseline.Endpoint != baseline.URL || report.Baseline.EngineSays != "0.22.1" || len(report.Baseline.ServedModels) != 1 {
		t.Fatalf("baseline setup %+v", report.Baseline)
	}
	if report.Answers.Eval == nil || report.Answers.Eval.Verdict != "PASS" || report.Answers.Rule != RuleAgreement {
		t.Fatalf("answers %+v", report.Answers)
	}
	if report.Speed.AllowanceSource != "floor" || !containsLine(report.NotControlled, "Machine difference: not measured") {
		t.Fatalf("allowance %s, not controlled %v", report.Speed.AllowanceSource, report.NotControlled)
	}
}

func TestRunBlocksWorseAnswersAndASlowerCandidate(t *testing.T) {
	baseline := chatServer(t, "m", echo)
	wrong := chatServer(t, "m", func(string) string { return "something else entirely" })
	load := &fakeLoad{speed: map[string]float64{baseline.URL: 1000, wrong.URL: 800}}
	plan := basePlan(baseline.URL, wrong.URL)
	plan.Baseline.Model, plan.Candidate.Model = "m", "m"
	report, err := Run(context.Background(), plan, deps(load))
	if err != nil {
		t.Fatal(err)
	}
	if report.Verdict != VerdictBlock || report.Answers.Eval.Verdict != "BLOCK" || report.Speed.Decision != optimizationcampaign.DecisionRegressed {
		t.Fatalf("verdict %s answers %+v speed %s", report.Verdict, report.Answers.Eval, report.Speed.Decision)
	}
	if !strings.HasPrefix(report.Reasons[0], "speed:") || !strings.HasPrefix(report.Reasons[1], "answers:") {
		t.Fatalf("reasons %v", report.Reasons)
	}
}

func TestACopyThatDiffersWidensTheAllowanceAndDemotesAGain(t *testing.T) {
	baseline, candidate, copied := chatServer(t, "m", echo), chatServer(t, "m", echo), chatServer(t, "m", echo)
	// The candidate looks 5% faster, but a second server of the baseline
	// itself measured 8% apart: the gain is within what servers differ by.
	load := &fakeLoad{speed: map[string]float64{baseline.URL: 1000, candidate.URL: 1050, copied.URL: 1080}}
	plan := basePlan(baseline.URL, candidate.URL)
	plan.Baseline.Model, plan.Candidate.Model = "m", "m"
	plan.Copy = &Endpoint{URL: copied.URL, Model: "m"}
	plan.Rules.CheckAnswers = false
	report, err := Run(context.Background(), plan, deps(load))
	if err != nil {
		t.Fatal(err)
	}
	if report.Speed.AllowanceSource != "copy" || report.Speed.MachineDifference < 0.07 {
		t.Fatalf("allowance %s %.3f", report.Speed.AllowanceSource, report.Speed.MachineDifference)
	}
	if report.Speed.Decision != optimizationcampaign.DecisionNoMeasurableDifference || report.Verdict != VerdictPass {
		t.Fatalf("decision %s verdict %s %v", report.Speed.Decision, report.Verdict, report.Reasons)
	}
	if containsLine(report.NotControlled, "Machine difference") || report.Copy == nil {
		t.Fatalf("not controlled %v", report.NotControlled)
	}
	if len(load.calls) != 2*(2+2*DefaultPairs+1) {
		t.Fatalf("%d calls", len(load.calls))
	}
}

func TestAFailedRunVoidsTheWindowAndTheVerdictIsUnknown(t *testing.T) {
	baseline, candidate := chatServer(t, "m", echo), chatServer(t, "m", echo)
	load := &fakeLoad{speed: map[string]float64{baseline.URL: 1000}, fail: map[string]bool{candidate.URL: true}}
	plan := basePlan(baseline.URL, candidate.URL)
	plan.Baseline.Model, plan.Candidate.Model = "m", "m"
	report, err := Run(context.Background(), plan, deps(load))
	if err != nil {
		t.Fatal(err)
	}
	if report.Verdict != VerdictUnknown || !strings.Contains(report.Speed.Window.Void, "the warm-up of the new setup failed: aiperf exited 1") {
		t.Fatalf("verdict %s void %q", report.Verdict, report.Speed.Window.Void)
	}
}

func TestATaskSetForASetupThatChangesAnswersNeedsThemHeld(t *testing.T) {
	set := taskSet(t, 40)
	right := func(prompt string) string { return "Answer: " + strings.TrimPrefix(strings.Fields(prompt)[0], "q") }
	// The candidate gets every fourth item wrong: worse beyond any doubt.
	wrongSome := func(prompt string) string {
		number := strings.TrimPrefix(strings.Fields(prompt)[0], "q")
		if number[len(number)-1]%4 == 0 {
			return "Answer: -1"
		}
		return "Answer: " + number
	}
	baseline, candidate := chatServer(t, "m", right), chatServer(t, "m-fp8", wrongSome)
	plan := basePlan(baseline.URL, candidate.URL)
	plan.Baseline.Model, plan.Candidate.Model = "m", "m-fp8"
	plan.Rules = Rules{Objective: "output_token_throughput", CheckAnswers: true, ChangesAnswers: true, Divergence: true}
	plan.EvalSet = set
	report, err := Run(context.Background(), plan, deps(&fakeLoad{}))
	if err != nil {
		t.Fatal(err)
	}
	if report.Answers.Rule != RuleTaskHeld || report.Answers.Task == nil || report.Verdict != VerdictBlock {
		t.Fatalf("answers %+v verdict %s %v", report.Answers, report.Verdict, report.Reasons)
	}
	if !strings.Contains(report.Answers.DivergenceUnknown, "different model names") || report.Speed != nil {
		t.Fatalf("divergence %q speed %+v", report.Answers.DivergenceUnknown, report.Speed)
	}
}

func taskSet(t *testing.T, items int) qualitycheck.EvalSet {
	t.Helper()
	prompts := make([]map[string]any, 0, items)
	for index := range items {
		number := 10 + index
		prompts = append(prompts, map[string]any{"id": "item-" + strconv.Itoa(number), "prompt": "q" + strconv.Itoa(number) + " what is this number?", "expected": []string{strconv.Itoa(number)}})
	}
	body, _ := json.Marshal(map[string]any{"schema": qualitycheck.EvalSetSchemaV1, "name": "numbers", "version": "1", "grading": qualitycheck.GradingAnswerLine, "prompts": prompts})
	set, err := qualitycheck.DecodeEvalSet(body)
	if err != nil {
		t.Fatal(err)
	}
	set.Digest = qualitycheck.Digest(body)
	return set
}

func TestCheckRefusesPlansThatCannotBeRead(t *testing.T) {
	for name, change := range map[string]func(*Plan){
		"same server": func(p *Plan) { p.Candidate.URL = "http://localhost:8000/v1" },
		"copy model":  func(p *Plan) { p.Copy = &Endpoint{URL: "http://10.0.0.3:8000", Model: "other"} },
		"objective":   func(p *Plan) { p.Rules.Objective = "cheapness" },
		"pairs":       func(p *Plan) { p.Load.Pairs = 1 },
		"nothing":     func(p *Plan) { p.Rules.CheckSpeed, p.Rules.CheckAnswers = false, false },
		"credentials": func(p *Plan) { p.Candidate.URL = "http://user:pass@10.0.0.2:8000" },
		"held rule":   func(p *Plan) { p.Rules.ChangesAnswers = true },
		"copy needed": func(p *Plan) { p.Rules.RequireCopy = true },
	} {
		t.Run(name, func(t *testing.T) {
			plan := basePlan("http://127.0.0.1:8000", "http://10.0.0.2:8000")
			change(&plan)
			if err := plan.Check(); err == nil {
				t.Fatal("accepted")
			}
		})
	}
	if err := basePlan("http://127.0.0.1:8000", "http://127.0.0.1:8001").Check(); err != nil {
		t.Fatal(err)
	}
}

func TestBaseURLStripsTheAPIPath(t *testing.T) {
	for input, want := range map[string]string{
		"http://gpu-a:8000/v1/": "http://gpu-a:8000",
		"https://host/proxy/v1": "https://host/proxy",
		"http://gpu-a:8000":     "http://gpu-a:8000",
	} {
		if got, err := BaseURL(input); err != nil || got != want {
			t.Errorf("BaseURL(%q) = %q, %v", input, got, err)
		}
	}
}

func TestDecideReadsUnknownAboveWatchAndBlockAboveUnknown(t *testing.T) {
	rules := Rules{Objective: "output_token_throughput", CheckSpeed: true, CheckAnswers: true}
	if verdict, reasons := Decide(rules, Load{}, nil, nil); verdict != VerdictUnknown || len(reasons) != 2 {
		t.Fatalf("%s %v", verdict, reasons)
	}
	void := &Speed{Window: Window{Void: "control runs were not clean"}}
	if verdict, _ := Decide(rules, Load{}, void, &Answers{Failure: "x"}); verdict != VerdictUnknown {
		t.Fatal(verdict)
	}
	// Answers that were reasoning with no text measure the server's reasoning
	// switch, not the setup: unknown, even with a verdict that would block.
	reasoning := &Answers{Eval: &releaseguard.QualityEval{Verdict: releaseguard.QualityBlock, Message: "dropped"}, ReasoningOnly: &qualitycheck.ReasoningOnly{Candidate: 3}}
	if verdict, reasons := Decide(Rules{CheckAnswers: true}, Load{}, nil, reasoning); verdict != VerdictUnknown || !strings.Contains(strings.Join(reasons, "; "), "3 of the candidate's answers were reasoning with no text") {
		t.Fatalf("%s %v", verdict, reasons)
	}
	regressed := &Speed{Window: Window{Comparison: map[string]optimizationcampaign.MetricComparison{"output_token_throughput": {Delta: -0.2, NoiseFloor: 0.02, Decision: optimizationcampaign.DecisionRegressed}}}}
	if verdict, reasons := Decide(rules, Load{}, regressed, nil); verdict != VerdictBlock || !strings.Contains(reasons[0], "-20.0% (noise ±2.0%), worse") {
		t.Fatalf("%s %v", verdict, reasons)
	}
}

func TestSealAndVerify(t *testing.T) {
	public, private, err := passport.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	report := Report{SchemaVersion: SchemaVersion, Attestation: AttestationSelfMeasured, Verdict: VerdictPass, Reasons: []string{"speed: a < b & c"}, NotControlled: []string{"x"}}
	document, err := Seal(report, private)
	if err != nil {
		t.Fatal(err)
	}
	saved, _ := json.MarshalIndent(document, "", "  ")
	verified, err := Verify(saved, public)
	if err != nil || !verified.Pinned || verified.Verdict != VerdictPass {
		t.Fatalf("verified %+v err %v", verified, err)
	}
	tampered := []byte(strings.Replace(string(saved), `"PASS"`, `"BLOCK"`, 1))
	if _, err = Verify(tampered, nil); err == nil || !strings.Contains(err.Error(), "was changed") {
		t.Fatalf("tampered: %v", err)
	}
	other, _, _ := passport.GenerateKey()
	if _, err = Verify(saved, other); err == nil {
		t.Fatal("verified against another key")
	}
	unsigned, err := Seal(report, ed25519.PrivateKey(nil))
	if err != nil || unsigned.UnsignedReason != UnsignedNoKey {
		t.Fatalf("unsigned %+v %v", unsigned, err)
	}
	body, _ := json.Marshal(unsigned)
	if _, err = Verify(body, nil); err == nil || !strings.Contains(err.Error(), "not signed") {
		t.Fatalf("unsigned verify: %v", err)
	}
	if _, err = Verify([]byte(`{"report":{}}`), nil); err == nil {
		t.Fatal("accepted an empty report")
	}
}

func TestTextNamesTheVerdictAndWhatWasNotControlled(t *testing.T) {
	baseline, candidate := chatServer(t, "m", echo), chatServer(t, "m", echo)
	load := &fakeLoad{speed: map[string]float64{baseline.URL: 1000, candidate.URL: 1000}}
	plan := basePlan(baseline.URL, candidate.URL)
	plan.Baseline.Model, plan.Candidate.Model = "m", "m"
	report, err := Run(context.Background(), plan, deps(load))
	if err != nil {
		t.Fatal(err)
	}
	document, _ := Seal(report, nil)
	text := Text(document)
	for _, want := range []string{"Verdict  PASS", "self-measured", "What this proof could not control", "Each setup on its own server: declared by you", "Not signed"} {
		if !strings.Contains(text, want) {
			t.Errorf("text lacks %q:\n%s", want, text)
		}
	}
}

func containsLine(lines []string, part string) bool {
	for _, line := range lines {
		if strings.Contains(line, part) {
			return true
		}
	}
	return false
}
