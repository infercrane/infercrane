package qualitycheck

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/releaseguard"
)

func TestDefaultSuiteIsPinnedByDigest(t *testing.T) {
	body, err := os.ReadFile("suites/infercrane-default-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	if got := Digest(body); got != DefaultSuiteDigest {
		t.Fatalf("default suite digest = %s, pinned %s; bump the suite version and the pinned digest together", got, DefaultSuiteDigest)
	}
	set := Default()
	if set.Digest != DefaultSuiteDigest || set.Name != "infercrane-default" || set.Version != "1" || len(set.Prompts) < 20 || set.MaxTokens != 64 {
		t.Fatalf("default suite = %+v", set)
	}
	if set.SuiteVersion() != "1@"+DefaultSuiteDigest {
		t.Fatalf("suite version = %s", set.SuiteVersion())
	}
	if string(DefaultSuiteBytes()) != string(body) {
		t.Fatal("embedded bytes differ from the suite file")
	}
}

func TestDecodeEvalSetRejectsUnsafeInput(t *testing.T) {
	valid := `{"schema":"infercrane.dev/quality-eval-set/v1","name":"support","version":"3","prompts":[{"id":"a","prompt":"hi"}]}`
	set, err := DecodeEvalSet([]byte(valid))
	if err != nil || set.MaxTokens != 64 || set.Digest != Digest([]byte(valid)) {
		t.Fatalf("valid eval set: %+v %v", set, err)
	}
	for name, body := range map[string]string{
		"unknown field":   `{"schema":"infercrane.dev/quality-eval-set/v1","name":"s","version":"1","prompts":[{"id":"a","prompt":"hi","expected":"x"}]}`,
		"schema":          `{"schema":"other","name":"s","version":"1","prompts":[{"id":"a","prompt":"hi"}]}`,
		"no prompts":      `{"schema":"infercrane.dev/quality-eval-set/v1","name":"s","version":"1","prompts":[]}`,
		"duplicate id":    `{"schema":"infercrane.dev/quality-eval-set/v1","name":"s","version":"1","prompts":[{"id":"a","prompt":"hi"},{"id":"a","prompt":"yo"}]}`,
		"bad id":          `{"schema":"infercrane.dev/quality-eval-set/v1","name":"s","version":"1","prompts":[{"id":"../a","prompt":"hi"}]}`,
		"empty prompt":    `{"schema":"infercrane.dev/quality-eval-set/v1","name":"s","version":"1","prompts":[{"id":"a","prompt":"  "}]}`,
		"at in version":   `{"schema":"infercrane.dev/quality-eval-set/v1","name":"s","version":"1@x","prompts":[{"id":"a","prompt":"hi"}]}`,
		"max tokens":      `{"schema":"infercrane.dev/quality-eval-set/v1","name":"s","version":"1","max_tokens":4096,"prompts":[{"id":"a","prompt":"hi"}]}`,
		"trailing":        valid + `{}`,
		"too large":       strings.Repeat(" ", MaxEvalSetBytes+1),
		"prompt too long": `{"schema":"infercrane.dev/quality-eval-set/v1","name":"s","version":"1","prompts":[{"id":"a","prompt":"` + strings.Repeat("x", maxPromptBytes+1) + `"}]}`,
	} {
		if _, err := DecodeEvalSet([]byte(body)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestAgreementIgnoresFormattingAndReasoning(t *testing.T) {
	for _, tc := range []struct {
		reference, candidate string
		want                 float64
	}{
		{"843", "843.", 1},
		{"Tokyo", "tokyo", 1},
		{"<think>add them</think>843", "843", 1},
		{"<think>unterminated", "", 1},
		{"the template opened this reasoning</think>843", "843", 1},
		{"Paris", "Paris, France", 2.0 / 3.0},
		{"42", "41", 0},
		{"", "something", 0},
		{"red, green, blue", "blue green red", 1},
	} {
		if got := Agreement(tc.reference, tc.candidate); math.Abs(got-tc.want) > 1e-9 {
			t.Errorf("Agreement(%q, %q) = %v, want %v", tc.reference, tc.candidate, got, tc.want)
		}
	}
}

func TestClassifyUsesReleaseGuardBands(t *testing.T) {
	for score, want := range map[float64]string{1: releaseguard.QualityPass, 0.96: releaseguard.QualityPass, 0.951: releaseguard.QualityPass, 0.93: releaseguard.QualityWatch, 0.901: releaseguard.QualityWatch, 0.89: releaseguard.QualityBlock, 0: releaseguard.QualityBlock} {
		if got := VerdictForScore(score); got.Verdict != want {
			t.Errorf("score %.2f verdict = %s (%s), want %s", score, got.Verdict, got.Message, want)
		}
	}
}

type scriptedCompleter struct {
	mu      sync.Mutex
	answers map[string]map[string]string
	calls   []string
	fail    string
}

func (c *scriptedCompleter) Complete(_ context.Context, target Target, _ EvalSet, prompt Prompt) (Answer, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, target.SubjectID+"/"+prompt.ID)
	if c.fail == target.SubjectID {
		return Answer{}, errors.New("unreachable")
	}
	return Answer{Content: c.answers[target.SubjectID][prompt.ID]}, nil
}

func testSet(t *testing.T) EvalSet {
	t.Helper()
	set, err := DecodeEvalSet([]byte(`{"schema":"infercrane.dev/quality-eval-set/v1","name":"support","version":"1","prompts":[{"id":"a","prompt":"1"},{"id":"b","prompt":"2"},{"id":"c","prompt":"3"},{"id":"d","prompt":"4"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	return set
}

func TestCompareScoresCandidateAgainstReferenceInTurns(t *testing.T) {
	set := testSet(t)
	completer := &scriptedCompleter{answers: map[string]map[string]string{
		"ref":  {"a": "843", "b": "Tokyo", "c": "positive", "d": "SELECT * FROM orders;"},
		"cand": {"a": "843", "b": "Tokyo", "c": "negative", "d": "select * from orders"},
	}}
	stamp := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	comparison, err := Compare(context.Background(), completer, set, Target{SubjectID: "ref"}, Target{SubjectID: "cand"}, func() time.Time { return stamp })
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(completer.calls, ",") != "ref/a,cand/a,ref/b,cand/b,ref/c,cand/c,ref/d,cand/d" {
		t.Fatalf("calls were not interleaved: %v", completer.calls)
	}
	if comparison.Score != 0.75 || comparison.Eval.Verdict != releaseguard.QualityBlock || len(comparison.Scores) != 4 {
		t.Fatalf("comparison = %+v", comparison)
	}
	candidate := comparison.Payload("svc-opt-1", false)
	if err = candidate.Validate(); err != nil {
		t.Fatal(err)
	}
	if candidate.Passed || candidate.Score != 0.75 || candidate.RevisionID != "cand" || candidate.Evaluator != Evaluator || candidate.SuiteVersion != set.SuiteVersion() || candidate.Distribution.PairingDigest != set.PairingDigest() {
		t.Fatalf("candidate payload = %+v", candidate)
	}
	reference := comparison.Payload("svc-opt-0", true)
	if err = reference.Validate(); err != nil {
		t.Fatal(err)
	}
	if !reference.Passed || reference.Score != 1 || reference.RevisionID != "ref" || reference.ArtifactDigest != candidate.ArtifactDigest {
		t.Fatalf("reference payload = %+v", reference)
	}
	encoded, _ := json.Marshal(candidate)
	for _, answer := range []string{"Tokyo", "negative", "orders"} {
		if strings.Contains(string(encoded), answer) {
			t.Fatalf("evidence payload contains answer text %q", answer)
		}
	}
}

func TestCompareAgainstItselfAsksOnce(t *testing.T) {
	set := testSet(t)
	completer := &scriptedCompleter{answers: map[string]map[string]string{"ref": {"a": "1", "b": "2", "c": "3", "d": "4"}}}
	comparison, err := Compare(context.Background(), completer, set, Target{SubjectID: "ref"}, Target{SubjectID: "ref"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(completer.calls) != 4 || comparison.Score != 1 || comparison.Eval.Verdict != releaseguard.QualityPass {
		t.Fatalf("self comparison = %+v calls %v", comparison, completer.calls)
	}
}

func TestCompareFailsWhenARevisionDoesNotAnswer(t *testing.T) {
	set := testSet(t)
	completer := &scriptedCompleter{fail: "cand", answers: map[string]map[string]string{"ref": {"a": "1"}}}
	if _, err := Compare(context.Background(), completer, set, Target{SubjectID: "ref"}, Target{SubjectID: "cand"}, nil); err == nil || !strings.Contains(err.Error(), "candidate revision") {
		t.Fatalf("err = %v", err)
	}
}

func TestHTTPCompleterSendsGreedyBoundedRequest(t *testing.T) {
	var seen map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer worker-key" {
			http.Error(w, "wrong request", http.StatusBadRequest)
			return
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &seen)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"  843 "}}]}`))
	}))
	defer server.Close()
	set := testSet(t)
	answer, err := HTTPCompleter{}.Complete(context.Background(), Target{Endpoint: server.URL, APIKey: "worker-key", Model: "qwen", SubjectID: "r"}, set, Prompt{ID: "a", System: "be brief", Prompt: "What is 487 + 356?"})
	if err != nil || answer.Content != "843" || answer.ToolCalls != nil {
		t.Fatalf("answer = %+v, %v", answer, err)
	}
	if seen["temperature"] != float64(0) || seen["top_p"] != float64(1) || seen["seed"] != float64(Seed) || seen["max_tokens"] != float64(64) || seen["stream"] != false || seen["model"] != "qwen" {
		t.Fatalf("request = %v", seen)
	}
	if messages, _ := seen["messages"].([]any); len(messages) != 2 {
		t.Fatalf("messages = %v", seen["messages"])
	}
	if _, sent := seen["tools"]; sent {
		t.Fatalf("a case without tools sent tools: %v", seen)
	}
	if kwargs, _ := seen["chat_template_kwargs"].(map[string]any); kwargs["enable_thinking"] != false {
		t.Fatalf("chat_template_kwargs = %v, want reasoning turned off", seen["chat_template_kwargs"])
	}
	if _, sent := seen["reasoning_effort"]; sent {
		t.Fatalf("a server that answered with text was sent reasoning_effort: %v", seen)
	}
}

// A rate-limited server is asked again after its Retry-After, or after 5, 20
// and 60 seconds without one, a bounded number of times and only while the
// check's deadline leaves time. Each way it can end is told apart: retries
// spent (ErrRateLimited), a longer wait asked than the check waits
// (ErrRetryAfterTooLong), the check out of time (an ordinary failure), or a
// refused credential (ErrCredentialRefused). None is ever an answer. The
// waits are injected, so no time passes.
func TestHTTPCompleterRetriesARateLimitAndNamesARefusal(t *testing.T) {
	serve := func(statuses []int, retryAfter string) (*httptest.Server, *int) {
		var mu sync.Mutex
		calls := 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			mu.Lock()
			calls++
			status := statuses[min(calls, len(statuses))-1]
			mu.Unlock()
			if status == http.StatusTooManyRequests && retryAfter != "" {
				w.Header().Set("Retry-After", retryAfter)
			}
			if status != http.StatusOK {
				http.Error(w, "no", status)
				return
			}
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"843"}}]}`))
		}))
		t.Cleanup(server.Close)
		return server, &calls
	}
	var waits []time.Duration
	completer := func(during func(context.Context) error) HTTPCompleter {
		waits = nil
		return HTTPCompleter{wait: func(ctx context.Context, wait time.Duration) error {
			waits = append(waits, wait)
			if during != nil {
				return during(ctx)
			}
			return nil
		}}
	}
	ask := func(ctx context.Context, completer HTTPCompleter, server *httptest.Server) (Answer, error) {
		return completer.Complete(ctx, Target{Endpoint: server.URL, SubjectID: "binding:closed", Dialect: DialectOpenAI}, testSet(t), Prompt{ID: "a", Prompt: "x"})
	}
	server, calls := serve([]int{http.StatusTooManyRequests, http.StatusTooManyRequests, http.StatusOK}, "7")
	if answer, err := ask(t.Context(), completer(nil), server); err != nil || answer.Content != "843" || *calls != 3 || fmt.Sprint(waits) != "[7s 7s]" {
		t.Fatalf("answer %q err %v after %d requests and waits %v, want an answer on the third after two 7s waits", answer.Content, err, *calls, waits)
	}
	// Without a Retry-After the waits outlast a one-minute rate window.
	server, calls = serve([]int{http.StatusTooManyRequests}, "")
	if _, err := ask(t.Context(), completer(nil), server); !errors.Is(err, ErrRateLimited) || errors.Is(err, ErrRetryAfterTooLong) || *calls != RateLimitTries || fmt.Sprint(waits) != "[5s 20s 1m0s]" {
		t.Fatalf("err %v after %d requests and waits %v, want ErrRateLimited after %d with waits of 5s, 20s and 1m", err, *calls, waits, RateLimitTries)
	}
	// A Retry-After longer than the check waits is not cut short, and is not
	// reported as retries spent; nor is one too large to hold in a duration.
	for _, header := range []string{"120", "99999999999999999999999", "18446744073709551616"} {
		server, calls = serve([]int{http.StatusTooManyRequests}, header)
		if _, err := ask(t.Context(), completer(nil), server); !errors.Is(err, ErrRetryAfterTooLong) || errors.Is(err, ErrRateLimited) || *calls != 1 || len(waits) != 0 {
			t.Fatalf("Retry-After %s: err %v after %d requests and waits %v, want ErrRetryAfterTooLong after one", header, err, *calls, waits)
		}
	}
	// A wait the check's deadline does not leave time for ends as an ordinary
	// failure, tried again with the check: neither kind of rate limit.
	server, calls = serve([]int{http.StatusTooManyRequests}, "50")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if _, err := ask(ctx, completer(nil), server); err == nil || errors.Is(err, ErrRateLimited) || errors.Is(err, ErrRetryAfterTooLong) || *calls != 1 || len(waits) != 0 {
		t.Fatalf("err %v after %d requests and waits %v, want an ordinary failure after one", err, *calls, waits)
	}
	// A check cancelled during a wait asks nothing more.
	server, calls = serve([]int{http.StatusTooManyRequests}, "")
	cancelled, stop := context.WithCancel(t.Context())
	if _, err := ask(cancelled, completer(func(ctx context.Context) error { stop(); return ctx.Err() }), server); !errors.Is(err, context.Canceled) || *calls != 1 {
		t.Fatalf("err %v after %d requests, want the cancellation after one", err, *calls)
	}
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		server, calls = serve([]int{status}, "")
		if _, err := ask(t.Context(), completer(nil), server); !errors.Is(err, ErrCredentialRefused) || *calls != 1 || len(waits) != 0 {
			t.Fatalf("HTTP %d: err %v after %d requests, want ErrCredentialRefused after one", status, err, *calls)
		}
	}
	tooLong := maxRetryAfter + time.Second
	for header, want := range map[string]time.Duration{"": -1, "3": 3 * time.Second, "60": time.Minute, "61": tooLong, "soon": -1, "-1": -1, "-99999999999999999999999": -1,
		"99999999999999999999999": tooLong, "Wed, 21 Oct 2015 07:28:00 GMT": 0, "Fri, 31 Dec 9999 23:59:59 GMT": tooLong} {
		if got := retryAfter(header); got != want {
			t.Errorf("retryAfter(%q) = %v, want %v", header, got, want)
		}
	}
	// The real wait returns at the end of its time or at cancellation.
	if err := sleepFor(t.Context(), 0); err != nil {
		t.Fatalf("a zero wait = %v", err)
	}
	done, finish := context.WithCancel(t.Context())
	finish()
	if err := sleepFor(done, time.Hour); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled wait = %v", err)
	}
}

func TestHTTPCompleterReturnsNoTextWhenOnlyReasoningCameBack(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":null,"reasoning_content":"Let me add 487"},"finish_reason":"length"}]}`))
	}))
	defer server.Close()
	answer, err := HTTPCompleter{}.Complete(context.Background(), Target{Endpoint: server.URL, SubjectID: "r"}, testSet(t), Prompt{ID: "a", Prompt: "x"})
	if err != nil || answer.Content != "" || answer.answered() {
		t.Fatalf("answer = %+v, %v; want no text and no error", answer, err)
	}
	if calls.Load() != 2 {
		t.Fatalf("calls = %d, want the first request and one with reasoning_effort none", calls.Load())
	}
}

// reasoningServer answers like Ollama's OpenAI endpoint: it ignores
// chat_template_kwargs and returns reasoning with empty content, unless the
// request sets reasoning_effort, which it answers with second.
func reasoningServer(t *testing.T, second func(http.ResponseWriter)) (*httptest.Server, *[]map[string]any) {
	t.Helper()
	var mu sync.Mutex
	var seen []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		data, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(data, &body)
		mu.Lock()
		seen = append(seen, body)
		mu.Unlock()
		if _, set := body["reasoning_effort"]; set {
			second(w)
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"","reasoning":"Okay, let's see. 17 plus"},"finish_reason":"length"}]}`))
	}))
	t.Cleanup(server.Close)
	return server, &seen
}

// Ollama ignores chat_template_kwargs on /v1 and honors reasoning_effort
// "none". The completer asks again with it only after an answer that was
// reasoning with no text, so vLLM, SGLang and llama.cpp never see the field.
func TestHTTPCompleterAsksAgainWithReasoningOffAfterReasoningOnly(t *testing.T) {
	server, seen := reasoningServer(t, func(w http.ResponseWriter) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"17 + 25 = 42"},"finish_reason":"stop"}]}`))
	})
	answer, err := HTTPCompleter{}.Complete(context.Background(), Target{Endpoint: server.URL, Model: "qwen3:0.6b", SubjectID: "r"}, testSet(t), Prompt{ID: "a", Prompt: "What is 17 + 25?"})
	if err != nil || answer.Content != "17 + 25 = 42" {
		t.Fatalf("answer = %+v, %v", answer, err)
	}
	if len(*seen) != 2 {
		t.Fatalf("requests = %d, want 2", len(*seen))
	}
	if _, sent := (*seen)[0]["reasoning_effort"]; sent {
		t.Fatalf("first request sent reasoning_effort: %v", (*seen)[0])
	}
	second := (*seen)[1]
	if second["reasoning_effort"] != "none" || second["max_tokens"] != float64(64) || second["temperature"] != float64(0) {
		t.Fatalf("second request = %v", second)
	}
	if kwargs, _ := second["chat_template_kwargs"].(map[string]any); kwargs["enable_thinking"] != false {
		t.Fatalf("second request dropped chat_template_kwargs: %v", second)
	}
}

// An answer written with reasoning on is not compared with one written with
// it off, even when the reasoning finished inside the limit: the prompt is
// asked again with reasoning_effort "none" and that answer is scored.
func TestHTTPCompleterReplacesAnAnswerWrittenWithReasoningOn(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var body map[string]any
		data, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(data, &body)
		if body["reasoning_effort"] == "none" {
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"Answer: 42"}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"17 + 25 is 42.\nAnswer: 42","reasoning":"Let me add them."}}]}`))
	}))
	defer server.Close()
	answer, err := HTTPCompleter{}.Complete(context.Background(), Target{Endpoint: server.URL, SubjectID: "r"}, testSet(t), Prompt{ID: "a", Prompt: "x"})
	if err != nil || answer.Content != "Answer: 42" || calls.Load() != 2 {
		t.Fatalf("answer = %+v, %v after %d requests; want the answer written with reasoning off", answer, err, calls.Load())
	}
}

// Once reasoning_effort turned a server's reasoning off, askAll sends it
// from the first request of each later prompt: one request per prompt.
func TestAskAllRemembersThatReasoningOffWorked(t *testing.T) {
	server, seen := reasoningServer(t, func(w http.ResponseWriter) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"42"}}]}`))
	})
	set := testSet(t)
	answers, err := askAll(context.Background(), HTTPCompleter{}, Target{Endpoint: server.URL, SubjectID: "r", AtOnce: 1}, set)
	if err != nil || len(answers) != len(set.Prompts) {
		t.Fatalf("answers = %v, %v", answers, err)
	}
	for _, answer := range answers {
		if answer.Content != "42" {
			t.Fatalf("answers = %v", answers)
		}
	}
	if len(*seen) != len(set.Prompts)+1 {
		t.Fatalf("requests = %d for %d prompts, want one extra for the first prompt only", len(*seen), len(set.Prompts))
	}
	for index, body := range (*seen)[1:] {
		if body["reasoning_effort"] != "none" {
			t.Fatalf("request %d = %v, want reasoning_effort none", index+2, body)
		}
	}
}

// A server that refuses reasoning_effort (vLLM validates it for some models)
// keeps the first answer: no text, not an error. A refused credential or a
// rate limit on the second request still stops the check.
func TestHTTPCompleterKeepsTheFirstAnswerWhenReasoningOffIsRefused(t *testing.T) {
	server, _ := reasoningServer(t, func(w http.ResponseWriter) {
		http.Error(w, `{"error":{"message":"reasoning_effort: invalid value"}}`, http.StatusBadRequest)
	})
	answer, err := HTTPCompleter{}.Complete(context.Background(), Target{Endpoint: server.URL, SubjectID: "r"}, testSet(t), Prompt{ID: "a", Prompt: "x"})
	if err != nil || answer.answered() {
		t.Fatalf("answer = %+v, %v; want the first answer, with no text and no error", answer, err)
	}
	refused, _ := reasoningServer(t, func(w http.ResponseWriter) { http.Error(w, "no", http.StatusUnauthorized) })
	if _, err := (HTTPCompleter{}).Complete(context.Background(), Target{Endpoint: refused.URL, SubjectID: "r"}, testSet(t), Prompt{ID: "a", Prompt: "x"}); !errors.Is(err, ErrCredentialRefused) {
		t.Fatalf("err = %v, want ErrCredentialRefused", err)
	}
}

// Closed APIs are asked once: the second request is for model servers only.
func TestHTTPCompleterAsksAClosedAPIOnce(t *testing.T) {
	for _, dialect := range []Dialect{DialectOpenAI, DialectOpenAICompatible} {
		server, seen := reasoningServer(t, func(w http.ResponseWriter) {
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"42"}}]}`))
		})
		answer, err := HTTPCompleter{}.Complete(context.Background(), Target{Endpoint: server.URL, SubjectID: "r", Dialect: dialect}, testSet(t), Prompt{ID: "a", Prompt: "x"})
		if err != nil || answer.answered() || len(*seen) != 1 {
			t.Fatalf("%s: answer = %+v, %v, requests = %d; want one request and no text", dialect, answer, err, len(*seen))
		}
	}
}

func TestCompareStopsWhenTheReferenceGivesNoAnswerText(t *testing.T) {
	set := testSet(t)
	completer := &scriptedCompleter{answers: map[string]map[string]string{
		"ref":  {"a": "843", "b": "<think>still adding", "c": "", "d": "4"},
		"cand": {"a": "843", "b": "<think>still adding", "c": "", "d": "4"},
	}}
	_, err := Compare(context.Background(), completer, set, Target{SubjectID: "ref"}, Target{SubjectID: "cand"}, nil)
	if !errors.Is(err, ErrReferenceUnanswered) {
		t.Fatalf("err = %v, want ErrReferenceUnanswered", err)
	}
	if !strings.Contains(err.Error(), "2 of 4 prompts within 64 tokens (b, c)") {
		t.Fatalf("err = %v, want the unanswered prompts named", err)
	}
	// Once the check cannot pass, only the reference is asked.
	if strings.Join(completer.calls, ",") != "ref/a,cand/a,ref/b,ref/c,ref/d" {
		t.Fatalf("calls = %v", completer.calls)
	}
}

func TestCompareAgainstItselfNeedsAnswerText(t *testing.T) {
	set := testSet(t)
	completer := &scriptedCompleter{answers: map[string]map[string]string{"ref": {"a": "", "b": "", "c": "", "d": ""}}}
	if _, err := Compare(context.Background(), completer, set, Target{SubjectID: "ref"}, Target{SubjectID: "ref"}, nil); !errors.Is(err, ErrReferenceUnanswered) {
		t.Fatalf("err = %v, want ErrReferenceUnanswered", err)
	}
}

func TestPromptListNamesFiveAndCountsTheRest(t *testing.T) {
	if got := promptList([]string{"a", "b", "c", "d", "e", "f", "g"}); got != "a, b, c, d, e and 2 more" {
		t.Fatalf("promptList = %q", got)
	}
}

func TestHTTPCompleterRejectsErrorsAndEmptyAnswers(t *testing.T) {
	for name, handler := range map[string]http.HandlerFunc{
		"status":   func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "busy", http.StatusServiceUnavailable) },
		"no reply": func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"choices":[]}`)) },
		"redirect": func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://example.invalid/", http.StatusFound)
		},
		"too big": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"` + strings.Repeat("x", maxResponseBytes) + `"}}]}`))
		},
	} {
		server := httptest.NewServer(handler)
		if _, err := (HTTPCompleter{}).Complete(context.Background(), Target{Endpoint: server.URL, SubjectID: "r"}, testSet(t), Prompt{ID: "a", Prompt: "x"}); err == nil {
			t.Errorf("%s accepted", name)
		}
		server.Close()
	}
}

// A server that still answers with reasoning only after reasoning_effort
// "none" is reported as such: the reference's failure says so, and a task
// set's comparison counts each side's reasoning-only answers.
func TestCompareReportsAServerThatKeepsReasoningOn(t *testing.T) {
	reasoningOnly := func(w http.ResponseWriter) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"","reasoning":"still thinking"},"finish_reason":"length"}]}`))
	}
	thinking, _ := reasoningServer(t, reasoningOnly)
	direct, _ := reasoningServer(t, func(w http.ResponseWriter) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"Answer: 1"}}]}`))
	})
	_, err := Compare(context.Background(), HTTPCompleter{}, testSet(t), Target{Endpoint: thinking.URL, SubjectID: "ref"}, Target{Endpoint: direct.URL, SubjectID: "cand"}, nil)
	if !errors.Is(err, ErrReferenceUnanswered) || !strings.Contains(err.Error(), "of the reference's answers were reasoning with no text") || !strings.Contains(err.Error(), `reasoning_effort "none"`) {
		t.Fatalf("err = %v, want the reasoning-only answers named", err)
	}
	set := taskSet(t, 6)
	comparison, err := Compare(context.Background(), HTTPCompleter{}, set, Target{Endpoint: direct.URL, SubjectID: "ref"}, Target{Endpoint: thinking.URL, SubjectID: "cand"}, nil)
	if err != nil || comparison.ReasoningOnly != (ReasoningOnly{Candidate: 6}) || !comparison.ReasoningOnly.Any() {
		t.Fatalf("reasoning only = %+v, %v; want all 6 candidate answers counted", comparison.ReasoningOnly, err)
	}
	if comparison, err = Compare(context.Background(), HTTPCompleter{}, set, Target{Endpoint: direct.URL, SubjectID: "ref"}, Target{Endpoint: direct.URL, SubjectID: "cand"}, nil); err != nil || comparison.ReasoningOnly.Any() {
		t.Fatalf("reasoning only = %+v, %v; want none", comparison.ReasoningOnly, err)
	}
}
