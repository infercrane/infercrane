package qualitycheck

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/releaseguard"
)

// gradedSet builds a graded set of n arithmetic prompts whose expected answer
// is the prompt number.
func gradedSet(t *testing.T, n int, grading string) EvalSet {
	t.Helper()
	prompts := make([]map[string]any, 0, n)
	for i := range n {
		prompts = append(prompts, map[string]any{"id": fmt.Sprintf("p%d", i), "prompt": fmt.Sprintf("Say %d", i), "expected": []string{fmt.Sprint(i)}})
	}
	body, _ := json.Marshal(map[string]any{"schema": EvalSetSchemaV1, "name": "support-graded", "version": "1", "grading": grading, "prompts": prompts})
	set, err := DecodeEvalSet(body)
	if err != nil {
		t.Fatal(err)
	}
	return set
}

func TestDecodeGradedEvalSet(t *testing.T) {
	set := gradedSet(t, 3, GradingExactMatch)
	if !set.Graded() || len(set.Prompts[1].Expected) != 1 || set.Prompts[1].Expected[0] != "1" {
		t.Fatalf("graded set = %+v", set)
	}
	for name, body := range map[string]string{
		"expected without grading": `{"schema":"infercrane.dev/quality-eval-set/v1","name":"s","version":"1","prompts":[{"id":"a","prompt":"hi","expected":["x"]}]}`,
		"grading without expected": `{"schema":"infercrane.dev/quality-eval-set/v1","name":"s","version":"1","grading":"exact_match","prompts":[{"id":"a","prompt":"hi"}]}`,
		"unknown grading":          `{"schema":"infercrane.dev/quality-eval-set/v1","name":"s","version":"1","grading":"llm_judge","prompts":[{"id":"a","prompt":"hi","expected":["x"]}]}`,
		"empty expected answer":    `{"schema":"infercrane.dev/quality-eval-set/v1","name":"s","version":"1","grading":"token_f1","prompts":[{"id":"a","prompt":"hi","expected":[" .. "]}]}`,
		"too many expected":        `{"schema":"infercrane.dev/quality-eval-set/v1","name":"s","version":"1","grading":"token_f1","prompts":[{"id":"a","prompt":"hi","expected":["1","2","3","4","5","6","7","8","9"]}]}`,
	} {
		if _, err := DecodeEvalSet([]byte(body)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestGradeScoresAgainstEveryExpectedAnswer(t *testing.T) {
	prompt := Prompt{ID: "a", Expected: []string{"Paris", "Paris, France"}}
	for _, tc := range []struct {
		grading, answer string
		want            float64
	}{
		{GradingExactMatch, "paris.", 1},
		{GradingExactMatch, "Paris, France!", 1},
		{GradingExactMatch, "It is Paris", 0},
		{GradingTokenF1, "It is Paris", 0.5},
		{GradingTokenF1, "", 0},
		{GradingExactMatch, "<think>Lyon?</think>", 0},
	} {
		if got := Grade(tc.grading, prompt, tc.answer); got != tc.want {
			t.Errorf("Grade(%s, %q) = %v, want %v", tc.grading, tc.answer, got, tc.want)
		}
	}
}

func TestCompareGradedScoresBothSidesAndStopsOnFailedRequests(t *testing.T) {
	set := gradedSet(t, 4, GradingExactMatch)
	completer := &scriptedCompleter{answers: map[string]map[string]string{
		"binding:closed": {"p0": "0", "p1": "1", "p2": "2", "p3": "three"},
		"rev-open":       {"p0": "0", "p1": "", "p2": "2", "p3": "3"},
	}}
	comparison, err := CompareGraded(context.Background(), completer, set, Target{SubjectID: "binding:closed", Dialect: DialectOpenAI}, Target{SubjectID: "rev-open"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(comparison.ReferenceScores) != "[1 1 1 0]" || fmt.Sprint(comparison.CandidateScores) != "[1 0 1 1]" {
		t.Fatalf("scores reference=%v candidate=%v", comparison.ReferenceScores, comparison.CandidateScores)
	}
	reference, candidate := comparison.Payload("support-bot", true, false), comparison.Payload("qwen-opt", false, true)
	if reference.RevisionID != "binding:closed" || reference.Deployment != "support-bot" || !reference.Passed || reference.Score != 0.75 || reference.Evaluator != GradedEvaluator {
		t.Fatalf("reference payload = %+v", reference)
	}
	if candidate.RevisionID != "rev-open" || candidate.Score != 0.75 || reference.Distribution.PairingDigest != candidate.Distribution.PairingDigest || reference.ArtifactDigest != candidate.ArtifactDigest {
		t.Fatalf("candidate payload = %+v", candidate)
	}
	if err := reference.Validate(); err != nil {
		t.Fatalf("reference payload invalid: %v", err)
	}

	failing := &scriptedCompleter{answers: completer.answers, fail: "binding:closed"}
	if _, err := CompareGraded(context.Background(), failing, set, Target{SubjectID: "binding:closed"}, Target{SubjectID: "rev-open"}, nil); err == nil || !errors.Is(err, ErrGradedReference) || !strings.Contains(err.Error(), "current API") {
		t.Fatalf("a failed closed-API request was scored, or not marked the reference's: %v", err)
	}
	// The candidate is asked only after the reference answered every item.
	for _, call := range failing.calls {
		if strings.HasPrefix(call, "rev-open/") {
			t.Fatalf("the candidate was asked after the reference failed: %v", failing.calls)
		}
	}
	if _, err := CompareGraded(context.Background(), completer, testSet(t), Target{SubjectID: "binding:closed"}, Target{SubjectID: "rev-open"}, nil); err == nil {
		t.Fatal("an ungraded set was graded")
	}
}

// batchCompleter holds each answer until a subject's batch (fill, 32 unless
// named) is in flight, so a check that asks one at a time shows a peak of one.
// It gives up waiting once per subject, so such a check still ends.
type batchCompleter struct {
	mu       sync.Mutex
	fill     map[string]int
	started  []string
	inFlight map[string]int
	peak     map[string]int
	full     map[string]chan struct{}
	filled   map[string]bool
	gaveUp   map[string]bool
	wrong    map[string]bool
}

func newBatchCompleter(fill map[string]int, wrong ...string) *batchCompleter {
	c := &batchCompleter{fill: fill, inFlight: map[string]int{}, peak: map[string]int{}, full: map[string]chan struct{}{}, filled: map[string]bool{}, gaveUp: map[string]bool{}, wrong: map[string]bool{}}
	for _, id := range wrong {
		c.wrong[id] = true
	}
	return c
}

func (c *batchCompleter) Complete(ctx context.Context, target Target, _ EvalSet, prompt Prompt) (Answer, error) {
	subject := target.SubjectID
	c.mu.Lock()
	c.started = append(c.started, subject)
	if c.full[subject] == nil {
		c.full[subject] = make(chan struct{})
	}
	c.inFlight[subject]++
	c.peak[subject] = max(c.peak[subject], c.inFlight[subject])
	// Later batches fill too; the first full one releases every wait.
	batch := taskAtOnce
	if c.fill[subject] > 0 {
		batch = c.fill[subject]
	}
	if c.inFlight[subject] == batch && !c.filled[subject] {
		c.filled[subject] = true
		close(c.full[subject])
	}
	full, wait := c.full[subject], 2*time.Second
	if c.gaveUp[subject] {
		wait = 0
	}
	c.mu.Unlock()
	select {
	case <-full:
	case <-ctx.Done():
	case <-time.After(wait):
		c.mu.Lock()
		c.gaveUp[subject] = true
		c.mu.Unlock()
	}
	c.mu.Lock()
	c.inFlight[subject]--
	c.mu.Unlock()
	if subject == "rev-open" && c.wrong[prompt.ID] {
		return Answer{Content: "wrong"}, nil
	}
	return Answer{Content: prompt.Expected[0]}, nil
}

// Asked one at a time, a graded set of 500 items with worked answers outlasts
// the check's limit on a small GPU: a CPU rehearsal on 29 Nov timed out after
// 30 minutes and started again for three hours. Each side is asked in batches
// of its own concurrency, 32 for servers InferCrane runs and ClosedAPIAtOnce
// for a closed API, the reference's every item before the candidate's first,
// and each score keeps its item's place. Each row records its own side's
// concurrency.
func TestCompareGradedAsksEachSideInBatchesInItemOrder(t *testing.T) {
	for name, reference := range map[string]Target{
		"current model you serve": {SubjectID: "binding:closed"},
		"closed API":              {SubjectID: "binding:closed", Dialect: DialectOpenAI, AtOnce: ClosedAPIAtOnce},
	} {
		t.Run(name, func(t *testing.T) {
			set := gradedSet(t, 2*taskAtOnce+5, GradingExactMatch)
			referenceAtOnce := reference.atOnce()
			completer := newBatchCompleter(map[string]int{"binding:closed": referenceAtOnce}, "p3", "p40", "p68")
			comparison, err := CompareGraded(t.Context(), completer, set, reference, Target{SubjectID: "rev-open"}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if completer.peak["binding:closed"] != referenceAtOnce || completer.peak["rev-open"] != taskAtOnce {
				t.Fatalf("requests at once: reference %d (want %d), candidate %d (want %d)", completer.peak["binding:closed"], referenceAtOnce, completer.peak["rev-open"], taskAtOnce)
			}
			if len(completer.started) != 2*len(set.Prompts) {
				t.Fatalf("%d requests for %d items on two sides", len(completer.started), len(set.Prompts))
			}
			for index, subject := range completer.started {
				if want := map[bool]string{true: "binding:closed", false: "rev-open"}[index < len(set.Prompts)]; subject != want {
					t.Fatalf("request %d went to %s, want %s: the reference answers every item first", index, subject, want)
				}
			}
			for index := range set.Prompts {
				wantCandidate := 1.0
				if index == 3 || index == 40 || index == 68 {
					wantCandidate = 0
				}
				if comparison.ReferenceScores[index] != 1 || comparison.CandidateScores[index] != wantCandidate {
					t.Fatalf("item %d scored reference %v candidate %v", index, comparison.ReferenceScores[index], comparison.CandidateScores[index])
				}
			}
			for side, want := range map[bool]int{true: referenceAtOnce, false: taskAtOnce} {
				payload := comparison.Payload("support-bot", side, true)
				if payload.Distribution == nil || payload.Distribution.ItemsAtOnce != want || payload.EvaluatorVersion != GradedEvaluatorVersion {
					t.Fatalf("reference row %v: the evidence does not record %d items at once: %+v", side, want, payload)
				}
			}
		})
	}
	if GradedEvaluatorVersion == "1" {
		t.Fatal("asking in batches changed the method and the digest's inputs: version 1 rows asked one at a time")
	}
}

func scores(n int, value func(int) float64) []float64 {
	out := make([]float64, n)
	for i := range out {
		out[i] = value(i)
	}
	return out
}

func TestMigrationVerdictUsesThePairedBootstrap(t *testing.T) {
	set := gradedSet(t, 40, GradingExactMatch)
	verdict := func(reference, candidate []float64) releaseguard.QualityEval {
		comparison := GradedComparison{Set: set, ReferenceID: "binding:b", CandidateRevisionID: "rev", ReferenceScores: reference, CandidateScores: candidate, ResultDigest: set.Digest}
		return MigrationVerdict(comparison.Payload("ep", true, true), comparison.Payload("dep", false, true), 5)
	}
	allRight := scores(40, func(int) float64 { return 1 })
	if got := verdict(allRight, allRight); got.Verdict != releaseguard.QualityPass || got.Bootstrap == nil || got.Bootstrap.Status != "accept" {
		t.Fatalf("equal answers verdict = %+v", got)
	}
	worse := scores(40, func(i int) float64 { return float64(i % 2) })
	if got := verdict(allRight, worse); got.Verdict != releaseguard.QualityBlock {
		t.Fatalf("half wrong verdict = %+v", got)
	}
	// One miss in 40 straddles a 5% margin: not proven either way.
	oneMiss := scores(40, func(i int) float64 { return map[bool]float64{true: 0, false: 1}[i == 3] })
	if got := verdict(allRight, oneMiss); got.Verdict != releaseguard.QualityUnknown {
		t.Fatalf("one miss verdict = %+v", got)
	}
	small := gradedSet(t, 10, GradingExactMatch)
	comparison := GradedComparison{Set: small, ReferenceID: "binding:b", CandidateRevisionID: "rev", ReferenceScores: allRight[:10], CandidateScores: allRight[:10], ResultDigest: small.Digest}
	if got := MigrationVerdict(comparison.Payload("ep", true, true), comparison.Payload("dep", false, true), 5); got.Verdict != releaseguard.QualityUnknown {
		t.Fatalf("10 pairs verdict = %+v", got)
	}
	other := comparison.Payload("dep", false, true)
	other.Evaluator = "customer-evaluator"
	if got := MigrationVerdict(comparison.Payload("ep", true, true), other, 5); got.Verdict != releaseguard.QualityUnknown || got.Code != "quality_evidence_not_comparable" {
		t.Fatalf("different evaluators verdict = %+v", got)
	}
}

func TestDialectShapesTheRequest(t *testing.T) {
	for _, tc := range []struct {
		dialect           Dialect
		tokensField       string
		templateArguments bool
	}{
		{DialectModelServer, "max_tokens", true},
		{DialectOpenAI, "max_completion_tokens", false},
		{DialectOpenAICompatible, "max_tokens", false},
	} {
		var seen map[string]any
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &seen)
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
		}))
		if _, err := (HTTPCompleter{}).Complete(context.Background(), Target{Endpoint: server.URL, SubjectID: "s", Dialect: tc.dialect}, testSet(t), Prompt{ID: "a", Prompt: "x"}); err != nil {
			t.Fatal(err)
		}
		server.Close()
		_, hasTemplate := seen["chat_template_kwargs"]
		if seen[tc.tokensField] != float64(64) || hasTemplate != tc.templateArguments {
			t.Fatalf("dialect %q request = %v", tc.dialect, seen)
		}
		other := map[string]string{"max_tokens": "max_completion_tokens", "max_completion_tokens": "max_tokens"}[tc.tokensField]
		if _, present := seen[other]; present {
			t.Fatalf("dialect %q sent both token limits: %v", tc.dialect, seen)
		}
	}
}
