package qualitycheck

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/infercrane/infercrane/internal/openaicompat"
)

const (
	// Seed is sent with every request. Greedy decoding already fixes the
	// output; the seed keeps servers that sample anyway reproducible.
	Seed             = 17
	maxResponseBytes = 1 << 20
	requestTimeout   = 3 * time.Minute
	// RateLimitTries bounds how often one prompt is sent to a server that
	// answers HTTP 429: the first request and three retries. Each retry
	// waits the response's Retry-After, or rateLimitWaits without one (long
	// enough to outlast a one-minute rate window), and only while the check's
	// deadline leaves time for the wait.
	RateLimitTries = 4
	// maxRetryAfter is the longest Retry-After waited out. A longer one ends
	// the prompt with ErrRetryAfterTooLong instead of retrying early.
	maxRetryAfter = time.Minute
)

// rateLimitWaits are the waits before the second, third and fourth tries when
// a 429 names no Retry-After.
var rateLimitWaits = [RateLimitTries - 1]time.Duration{5 * time.Second, 20 * time.Second, time.Minute}

var (
	// ErrRateLimited means the server still answered HTTP 429 after the
	// completer's retries were spent. It stops a check: it is never scored as
	// a wrong answer.
	ErrRateLimited = errors.New("rate limited (HTTP 429) after every retry")
	// ErrRetryAfterTooLong means the server answered HTTP 429 with a
	// Retry-After longer than maxRetryAfter, so that prompt was not sent again
	// (it may have been retried before, after a shorter Retry-After). A
	// 429 whose wait the check's deadline does not leave time for is neither
	// of these: it is an ordinary failure, tried again with the check.
	ErrRetryAfterTooLong = errors.New("rate limited (HTTP 429) with a Retry-After longer than the check waits")
	// ErrCredentialRefused means the server refused the request's credential
	// with HTTP 401 or 403. Asking again with the same credential cannot help.
	ErrCredentialRefused = errors.New("credential refused (HTTP 401 or 403)")
)

// Target is one directly addressed OpenAI-compatible server. SubjectID names
// exactly what answers: a deployment revision ID, or binding:<id> for a closed
// API behind an endpoint's external binding. Dialect says how it reads a
// chat request.
type Target struct {
	Endpoint, APIKey, Model, SubjectID string
	Dialect                            Dialect
	// AtOnce is how many of a set's items a check sends this target at once.
	// Zero is the check's default of 32, for servers InferCrane runs; a
	// closed API is asked ClosedAPIAtOnce at a time.
	AtOnce int
	// Tokenizer names what the server reads text with: "model:ID@REVISION"
	// when it serves that exact model, or the sha256 of the model's
	// tokenizer files (modelcheck.TokenizerDigest). Empty is unknown. A
	// divergence compares token IDs, so it is read only between two targets
	// whose Tokenizer is set and equal.
	Tokenizer string
	// reasoningOff, set by askAll, records that reasoning_effort "none"
	// turned this target's reasoning off (see HTTPCompleter.Complete).
	reasoningOff *atomic.Bool
}

// Dialect is how a target reads a chat completion request.
type Dialect string

const (
	// DialectModelServer is a model server InferCrane runs (vLLM, SGLang,
	// llama.cpp): max_tokens, and chat_template_kwargs to turn hybrid
	// reasoning off.
	DialectModelServer Dialect = ""
	// DialectOpenAI is OpenAI's API: max_completion_tokens, and no
	// chat_template_kwargs, which it rejects.
	DialectOpenAI Dialect = "openai"
	// DialectOpenAICompatible is another closed OpenAI-compatible API:
	// max_tokens, and no chat_template_kwargs.
	DialectOpenAICompatible Dialect = "openai-compatible"
)

// BindingSubject is the SubjectID of a closed API behind an external binding.
func BindingSubject(bindingID string) string { return "binding:" + bindingID }

// Completer returns one greedy answer for one prompt: its text and any tool
// calls.
type Completer interface {
	Complete(context.Context, Target, EvalSet, Prompt) (Answer, error)
}

// HTTPCompleter calls POST /v1/chat/completions with greedy decoding. It never
// follows redirects or uses a proxy, and it bounds every response.
type HTTPCompleter struct {
	Client *http.Client
	// wait sleeps between tries after an HTTP 429; nil waits on a timer. A
	// test replaces it so no time passes.
	wait func(context.Context, time.Duration) error
}

// Complete asks once, and again after an HTTP 429 (see RateLimitTries).
//
// A model server whose answer carries reasoning ignored chat_template_kwargs
// (Ollama's OpenAI endpoint does), so the answer was written with reasoning
// on, unlike the other side's. Complete then asks once more with
// reasoning_effort "none", which Ollama honors, and returns that answer.
// Servers that honor chat_template_kwargs (vLLM, SGLang, llama.cpp) answer
// without reasoning and never see that field. If the second request fails for
// any reason other than a rate limit or a refused credential, the first
// answer stands. Once the field turned reasoning off for a target that askAll
// asks, its later prompts carry it from the first request.
func (c HTTPCompleter) Complete(ctx context.Context, target Target, set EvalSet, prompt Prompt) (Answer, error) {
	off := target.reasoningOff != nil && target.reasoningOff.Load()
	answer, reasoned, err := c.ask(ctx, target, set, prompt, off)
	if err != nil || !reasoned || target.Dialect != DialectModelServer {
		return answer, err
	}
	if off {
		return answer.markReasoningOnly(), nil
	}
	direct, stillReasoned, err := c.ask(ctx, target, set, prompt, true)
	switch {
	case errors.Is(err, ErrRateLimited), errors.Is(err, ErrRetryAfterTooLong), errors.Is(err, ErrCredentialRefused):
		return Answer{}, err
	case err != nil:
		return answer.markReasoningOnly(), nil
	}
	if !stillReasoned {
		if target.reasoningOff != nil {
			target.reasoningOff.Store(true)
		}
		return direct, nil
	}
	return direct.markReasoningOnly(), nil
}

// markReasoningOnly marks an answer that carried reasoning as reasoning only
// when it holds no text and no tool call.
func (a Answer) markReasoningOnly() Answer {
	a.reasoningOnly = strings.TrimSpace(a.Content) == "" && len(a.ToolCalls) == 0
	return a
}

// ask sends one prompt until it is not answered HTTP 429 (see
// RateLimitTries). It also reports whether the answer carried reasoning.
func (c HTTPCompleter) ask(ctx context.Context, target Target, set EvalSet, prompt Prompt, reasoningOff bool) (Answer, bool, error) {
	for try := 1; ; try++ {
		answer, reasoned, retryAfter, err := c.complete(ctx, target, set, prompt, reasoningOff)
		if !errors.Is(err, errHTTP429) {
			return answer, reasoned, err
		}
		if try == RateLimitTries {
			return Answer{}, false, fmt.Errorf("prompt %s: server returned HTTP 429 to %d tries: %w", prompt.ID, try, ErrRateLimited)
		}
		wait := rateLimitWaits[try-1]
		if retryAfter >= 0 {
			wait = retryAfter
		}
		if wait > maxRetryAfter {
			return Answer{}, false, fmt.Errorf("prompt %s: server returned HTTP 429 asking for a wait of %s, longer than the %s the check waits: %w", prompt.ID, wait.Round(time.Second), maxRetryAfter, ErrRetryAfterTooLong)
		}
		if deadline, bounded := ctx.Deadline(); bounded && time.Until(deadline) <= wait {
			// Not a lasting refusal: the check itself is out of time, and
			// is tried again as any other failure.
			return Answer{}, false, fmt.Errorf("prompt %s: server returned HTTP 429 asking for a wait of %s, more than the check has left", prompt.ID, wait.Round(time.Second))
		}
		sleep := c.wait
		if sleep == nil {
			sleep = sleepFor
		}
		if err := sleep(ctx, wait); err != nil {
			return Answer{}, false, fmt.Errorf("prompt %s: %w", prompt.ID, err)
		}
	}
}

// errHTTP429 marks one request answered with HTTP 429; Complete decides what
// it becomes.
var errHTTP429 = errors.New("server returned HTTP 429")

func sleepFor(ctx context.Context, wait time.Duration) error {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// complete sends one request, with reasoning_effort "none" when reasoningOff
// is set. It reports whether the answer carried reasoning, and after an HTTP
// 429 how long the server asked to wait, or -1 when it named no time.
func (c HTTPCompleter) complete(ctx context.Context, target Target, set EvalSet, prompt Prompt, reasoningOff bool) (Answer, bool, time.Duration, error) {
	url, err := openaicompat.Endpoint(target.Endpoint, "chat/completions")
	if err != nil {
		return Answer{}, false, -1, err
	}
	body, err := json.Marshal(requestBody(target, set, prompt, reasoningOff))
	if err != nil {
		return Answer{}, false, -1, err
	}
	requestCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	httpRequest, err := http.NewRequestWithContext(requestCtx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return Answer{}, false, -1, err
	}
	httpRequest.Header.Set("Content-Type", "application/json")
	if target.APIKey != "" {
		httpRequest.Header.Set("Authorization", "Bearer "+target.APIKey)
	}
	response, err := c.client().Do(httpRequest)
	if err != nil {
		return Answer{}, false, -1, fmt.Errorf("prompt %s: %w", prompt.ID, err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
	if err != nil {
		return Answer{}, false, -1, fmt.Errorf("prompt %s: read answer: %w", prompt.ID, err)
	}
	if len(data) > maxResponseBytes {
		return Answer{}, false, -1, fmt.Errorf("prompt %s: answer exceeds 1 MiB", prompt.ID)
	}
	switch response.StatusCode {
	case http.StatusTooManyRequests:
		return Answer{}, false, retryAfter(response.Header.Get("Retry-After")), fmt.Errorf("prompt %s: %w", prompt.ID, errHTTP429)
	case http.StatusUnauthorized, http.StatusForbidden:
		return Answer{}, false, -1, fmt.Errorf("prompt %s: server returned HTTP %d: %w", prompt.ID, response.StatusCode, ErrCredentialRefused)
	}
	if response.StatusCode == http.StatusBadRequest && prompt.HasTools() {
		// vLLM refuses tools unless it was started with
		// --enable-auto-tool-choice and a --tool-call-parser.
		return Answer{}, false, -1, fmt.Errorf("prompt %s: server returned HTTP 400 to a request with tools; the server may not accept tool calls", prompt.ID)
	}
	if response.StatusCode != http.StatusOK {
		return Answer{}, false, -1, fmt.Errorf("prompt %s: server returned HTTP %d", prompt.ID, response.StatusCode)
	}
	var decoded struct {
		Choices []struct {
			Message struct {
				Content *string `json:"content"`
				// vLLM and SGLang name the split-out reasoning
				// reasoning_content; Ollama and newer vLLM name it reasoning.
				Reasoning        string `json:"reasoning"`
				ReasoningContent string `json:"reasoning_content"`
				ToolCalls        []struct {
					ID       string `json:"id"`
					Type     string `json:"type"`
					Function struct {
						Name      string          `json:"name"`
						Arguments json.RawMessage `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err = json.Unmarshal(data, &decoded); err != nil || len(decoded.Choices) == 0 {
		return Answer{}, false, -1, fmt.Errorf("prompt %s: server returned no answer", prompt.ID)
	}
	message := decoded.Choices[0].Message
	var answer Answer
	// A server that splits out reasoning returns no content when the
	// reasoning did not finish inside the token limit. That is an answer with
	// no text, which Compare reports, not a transient failure.
	if message.Content != nil {
		answer.Content = strings.TrimSpace(*message.Content)
	}
	for _, made := range message.ToolCalls {
		answer.ToolCalls = append(answer.ToolCalls, ToolCall{ID: made.ID, Type: made.Type, Function: ToolCallFunction{Name: made.Function.Name, Arguments: argumentText(made.Function.Arguments)}})
	}
	reasoned := strings.TrimSpace(message.Reasoning) != "" || strings.TrimSpace(message.ReasoningContent) != ""
	return answer, reasoned, -1, nil
}

// retryAfter reads a Retry-After header: seconds, or an HTTP date. It
// returns -1 when the header names no time. A wait past maxRetryAfter,
// however large, comes back as more than maxRetryAfter.
func retryAfter(header string) time.Duration {
	header = strings.TrimSpace(header)
	if header == "" || strings.HasPrefix(header, "-") {
		return -1
	}
	tooLong := maxRetryAfter + time.Second
	if seconds, err := strconv.ParseUint(header, 10, 64); err == nil || errors.Is(err, strconv.ErrRange) {
		if err != nil || seconds > uint64(maxRetryAfter/time.Second) {
			return tooLong
		}
		return time.Duration(seconds) * time.Second
	}
	if at, err := http.ParseTime(header); err == nil {
		return min(max(0, time.Until(at)), tooLong)
	}
	return -1
}

// argumentText returns a call's arguments as the JSON text the model wrote.
// The OpenAI format sends them as a string; a server that sends a JSON value
// instead is read as that value's text.
func argumentText(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	return string(raw)
}

func requestBody(target Target, set EvalSet, prompt Prompt, reasoningOff bool) map[string]any {
	body := map[string]any{
		"model": target.Model, "messages": prompt.requestMessages(), "temperature": 0, "top_p": 1,
		"seed": Seed, "n": 1, "stream": false,
	}
	if prompt.HasTools() {
		body["tools"] = prompt.Tools
		if prompt.ToolChoice != nil {
			body["tool_choice"] = prompt.ToolChoice
		}
	}
	switch target.Dialect {
	case DialectOpenAI:
		body["max_completion_tokens"] = set.MaxTokens
	case DialectOpenAICompatible:
		body["max_tokens"] = set.MaxTokens
	default:
		body["max_tokens"] = set.MaxTokens
		// Hybrid reasoning models (Qwen3, GLM) answer directly when their chat
		// template supports this switch; templates without it ignore it. A
		// reasoning trace rarely finishes inside the check's token limit.
		body["chat_template_kwargs"] = map[string]any{"enable_thinking": false}
		if reasoningOff {
			body["reasoning_effort"] = "none"
		}
	}
	return body
}

func (c HTTPCompleter) client() *http.Client {
	if c.Client != nil {
		return c.Client
	}
	return defaultClient
}

var defaultClient = &http.Client{
	Transport: &http.Transport{
		Proxy:                 nil,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: requestTimeout,
		MaxIdleConnsPerHost:   2,
	},
	CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("redirects are not followed") },
}
