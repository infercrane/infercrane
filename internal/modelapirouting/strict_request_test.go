package modelapirouting

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/supplieradapter"
)

// Request bodies captured byte for byte from real clients pointed at a local
// server on 30 Nov 2026 (only the base URL and key were set).
var openAIClientBodies = map[string]string{
	// openai 3.60.0: client.chat.completions.create(..., stream=True,
	// stream_options={"include_usage": True}, max_tokens=64, temperature=0.7)
	"openai-python": `{"model": "glm-5.3-flash", "stream": true, "messages": [{"role": "system", "content": "Be brief."}, {"role": "user", "content": "Hello"}], "max_tokens": 64, "stream_options": {"include_usage": true}, "temperature": 0.7}`,
	// langchain-openai 1.8.5: ChatOpenAI(max_tokens=64, temperature=0.7,
	// stream_usage=True).stream(...). LangChain renames max_tokens.
	"langchain-openai": `{"model": "glm-5.3-flash", "stream": true, "messages": [{"content": "Be brief.", "role": "system"}, {"content": "Hello", "role": "user"}], "max_completion_tokens": 64, "stream_options": {"include_usage": true}, "temperature": 0.7}`,
	// ai 7.0.185 with @ai-sdk/openai-compatible 3.0.97 (includeUsage: true):
	// streamText({system, prompt, maxOutputTokens: 64, temperature: 0.7}).
	"vercel-ai-sdk-openai-compatible": `{"model": "glm-5.3-flash", "max_tokens": 64, "temperature": 0.7, "messages": [{"role": "system", "content": "Be brief."}, {"role": "user", "content": "Hello"}], "stream": true, "stream_options": {"include_usage": true}}`,
	// ai 7.0.185 with @ai-sdk/openai 4.0.126: createOpenAI({baseURL}).chat(...).
	"vercel-ai-sdk-openai": `{"model": "glm-5.3-flash", "max_tokens": 64, "temperature": 0.7, "messages": [{"role": "system", "content": "Be brief."}, {"role": "user", "content": "Hello"}], "stream": true, "stream_options": {"include_usage": true}}`,
}

func decodedPayload(t *testing.T, body string) map[string]any {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal([]byte(body), &payload); err != nil {
		t.Fatal(err)
	}
	return payload
}

func zaiProxyRequest(t *testing.T, body string) ProxyRequest {
	t.Helper()
	return ProxyRequest{
		TenantID: "customer", ProductID: "glm-5.3-flash", Operation: "chat", Resource: "chat/completions",
		RequestID: "req_7ef48db2aa0f2a23", TraceParent: "00-12345678901234567890123456789012-1234567890123456-01",
		Payload: decodedPayload(t, body),
	}
}

func zaiStrictRuntimeFixture(t *testing.T, billing *billingFake, transport http.RoundTripper) *Runtime {
	t.Helper()
	now := time.Date(2026, 9, 2, 10, 0, 0, 0, time.UTC)
	route := routeFixture(now, "customer")
	route.Entitlement.ProductID = "glm-5.3-flash"
	route.Publication.ProductID = "glm-5.3-flash"
	route.Rate.ProductID = "glm-5.3-flash"
	route.Candidates[0].ProductID = "glm-5.3-flash"
	route.Candidates[0].Supplier = supplieradapter.ZAISupplier
	route.Candidates[0].SupplierModelID = supplieradapter.ZAIGLM53FlashModelID
	route.Candidates[0].Endpoint = supplieradapter.ZAIBaseURL
	route.Candidates[0].Credential = ""
	route.Candidates[0].Adapter = supplieradapter.ZAIAdapterName
	route.Candidates[0].CredentialReference = "zai-secret-reference"
	directory := NewDirectory()
	directory.now = func() time.Time { return now }
	if err := directory.Publish([]PublishedRoute{route}); err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: transport}
	registry, err := supplieradapter.NewRegistry(supplieradapter.NewZAIAdapter(client))
	if err != nil {
		t.Fatal(err)
	}
	return &Runtime{Routes: directory, Billing: billing, Client: client, Adapters: registry, Credentials: &hostedCredentialFake{credential: []byte("zai-secret")}, now: func() time.Time { return now }}
}

// zaiSupplierStream answers like Z.ai: usage rides on the finish chunk.
func zaiSupplierStream(request *http.Request) *http.Response {
	stream := "data: {\"id\":\"zai-response\",\"model\":\"glm-5.3-flash\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Hi\"},\"finish_reason\":null}]}\n\n" +
		"data: {\"id\":\"zai-response\",\"model\":\"glm-5.3-flash\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"!\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":11,\"completion_tokens\":2}}\n\n" +
		"data: [DONE]\n\n"
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(stream)), Request: request}
}

type capturedUpstream struct {
	mu     sync.Mutex
	bodies []map[string]any
}

func (c *capturedUpstream) transport(t *testing.T) http.RoundTripper {
	return routingRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			t.Error(err)
		}
		var payload map[string]any
		if err = json.Unmarshal(body, &payload); err != nil {
			t.Error(err)
		}
		c.mu.Lock()
		c.bodies = append(c.bodies, payload)
		c.mu.Unlock()
		return zaiSupplierStream(request), nil
	})
}

func sseChunks(t *testing.T, body string) ([]map[string]any, bool) {
	t.Helper()
	var chunks []map[string]any
	done := false
	for _, event := range strings.Split(strings.TrimSpace(body), "\n\n") {
		data := strings.TrimPrefix(event, "data: ")
		if data == "[DONE]" {
			done = true
			continue
		}
		if done {
			t.Fatalf("event after [DONE]: %q", event)
		}
		var chunk map[string]any
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			t.Fatalf("chunk %q: %v", data, err)
		}
		chunks = append(chunks, chunk)
	}
	return chunks, done
}

func TestStrictRouteServesMainstreamOpenAIClientStreams(t *testing.T) {
	for client, body := range openAIClientBodies {
		t.Run(client, func(t *testing.T) {
			billing := &billingFake{}
			upstream := &capturedUpstream{}
			runtime := zaiStrictRuntimeFixture(t, billing, upstream.transport(t))
			recorder := &flushingRecorder{ResponseRecorder: httptest.NewRecorder()}
			runtime.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil), zaiProxyRequest(t, body))
			if recorder.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
			}

			// The supplier receives the caller's bound and sampling, and its
			// own wire shape: no stream_options for Z.ai.
			if len(upstream.bodies) != 1 {
				t.Fatalf("supplier calls=%d", len(upstream.bodies))
			}
			sent := upstream.bodies[0]
			if sent["max_tokens"] != float64(64) || sent["temperature"] != 0.7 || sent["stream"] != true || sent["model"] != "glm-5.3-flash" {
				t.Fatalf("supplier body=%v", sent)
			}
			for _, field := range []string{"stream_options", "max_completion_tokens"} {
				if _, exists := sent[field]; exists {
					t.Fatalf("supplier body carries %s: %v", field, sent)
				}
			}

			// The stream ends with a usage chunk that has no choices, and no
			// earlier chunk repeats the usage.
			chunks, done := sseChunks(t, recorder.Body.String())
			if !done || len(chunks) != 3 {
				t.Fatalf("done=%v chunks=%v", done, chunks)
			}
			for _, chunk := range chunks[:2] {
				if _, exists := chunk["usage"]; exists {
					t.Fatalf("usage before the final chunk: %v", chunk)
				}
			}
			final := chunks[2]
			choices, _ := final["choices"].([]any)
			usage, _ := final["usage"].(map[string]any)
			if choices == nil || len(choices) != 0 || usage["prompt_tokens"] != float64(11) || usage["completion_tokens"] != float64(2) || usage["total_tokens"] != float64(13) || final["model"] != "glm-5.3-flash" {
				t.Fatalf("final chunk=%v", final)
			}

			// Settlement uses the supplier's usage, once.
			if len(billing.requests) != 1 || billing.transmitted != 1 || len(billing.settlements) != 1 || *billing.settlements[0].InputTokens != 11 || *billing.settlements[0].OutputTokens != 2 {
				t.Fatalf("reservations=%d transmitted=%d settlements=%#v", len(billing.requests), billing.transmitted, billing.settlements)
			}
		})
	}
}

func TestStrictRouteWithoutIncludeUsageSendsNoUsage(t *testing.T) {
	billing := &billingFake{}
	upstream := &capturedUpstream{}
	runtime := zaiStrictRuntimeFixture(t, billing, upstream.transport(t))
	recorder := &flushingRecorder{ResponseRecorder: httptest.NewRecorder()}
	request := zaiProxyRequest(t, `{"model":"glm-5.3-flash","messages":[{"role":"user","content":"Hello"}],"stream":true,"stream_options":{"include_usage":false}}`)
	runtime.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil), request)
	chunks, done := sseChunks(t, recorder.Body.String())
	if recorder.Code != http.StatusOK || !done || len(chunks) != 2 {
		t.Fatalf("status=%d chunks=%v", recorder.Code, chunks)
	}
	for _, chunk := range chunks {
		if choices, _ := chunk["choices"].([]any); len(choices) != 1 || chunk["usage"] != nil {
			t.Fatalf("chunk=%v: usage is sent only to a caller that asks for it", chunk)
		}
	}
	if len(billing.settlements) != 1 || *billing.settlements[0].OutputTokens != 2 {
		t.Fatalf("settlements=%#v", billing.settlements)
	}
	if upstream.bodies[0]["max_tokens"] != float64(strictDefaultMaxOutputTokens) {
		t.Fatalf("omitted max_tokens was not bounded: %v", upstream.bodies[0])
	}
}

func TestStrictRoutePassesSupportedSamplingAndDropsUser(t *testing.T) {
	billing := &billingFake{}
	upstream := &capturedUpstream{}
	runtime := zaiStrictRuntimeFixture(t, billing, upstream.transport(t))
	recorder := &flushingRecorder{ResponseRecorder: httptest.NewRecorder()}
	request := zaiProxyRequest(t, `{"model":"glm-5.3-flash","messages":[{"role":"developer","content":"Be brief."},{"role":"user","content":[{"type":"text","text":"Hello"},{"type":"text","text":"again"}]}],
		"stream":true,"top_p":0.8,"stop":"END","seed":42,"presence_penalty":0,"frequency_penalty":0,"n":1,"user":"end-user-17","max_tokens":null,"tools":null}`)
	runtime.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil), request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	sent := upstream.bodies[0]
	stop, _ := sent["stop"].([]any)
	messages, _ := sent["messages"].([]any)
	system, _ := messages[0].(map[string]any)
	user, _ := messages[1].(map[string]any)
	if sent["top_p"] != 0.8 || len(stop) != 1 || stop[0] != "END" || system["role"] != "system" || user["content"] != "Hello\nagain" {
		t.Fatalf("supplier body=%v", sent)
	}
	for _, field := range []string{"seed", "user", "user_id", "presence_penalty", "frequency_penalty", "n", "tools"} {
		if _, exists := sent[field]; exists {
			t.Fatalf("supplier body carries %s: %v", field, sent)
		}
	}
}

type openAIErrorBody struct {
	Error struct {
		Message string  `json:"message"`
		Type    string  `json:"type"`
		Param   *string `json:"param"`
		Code    *string `json:"code"`
	} `json:"error"`
}

func TestStrictRouteRefusalsNameTheField(t *testing.T) {
	const user = `{"role":"user","content":"Hello"}`
	tests := []struct {
		name, body, field, message string
	}{
		{name: "tools", body: `{"model":"glm-5.3-flash","messages":[` + user + `],"tools":[{"type":"function","function":{"name":"f","parameters":{}}}]}`, field: "tools", message: "Field 'tools' is not supported for glm-5.3-flash"},
		{name: "empty tools", body: `{"model":"glm-5.3-flash","messages":[` + user + `],"tools":[]}`, field: "tools", message: "Field 'tools' is not supported for glm-5.3-flash"},
		{name: "tool choice", body: `{"model":"glm-5.3-flash","messages":[` + user + `],"tool_choice":"auto"}`, field: "tool_choice", message: "Field 'tool_choice' is not supported for glm-5.3-flash"},
		{name: "response format", body: `{"model":"glm-5.3-flash","messages":[` + user + `],"response_format":{"type":"json_object"}}`, field: "response_format", message: "Field 'response_format' is not supported for glm-5.3-flash"},
		{name: "logprobs", body: `{"model":"glm-5.3-flash","messages":[` + user + `],"logprobs":true}`, field: "logprobs", message: "Field 'logprobs' is not supported for glm-5.3-flash"},
		{name: "several choices", body: `{"model":"glm-5.3-flash","messages":[` + user + `],"n":2}`, field: "n", message: "Field 'n' must be 1 for glm-5.3-flash"},
		{name: "image", body: `{"model":"glm-5.3-flash","messages":[{"role":"user","content":[{"type":"text","text":"What is this?"},{"type":"image_url","image_url":{"url":"https://example.test/a.png"}}]}]}`, field: "messages[0].content[1].type", message: "Field 'messages[0].content[1].type' must be text for glm-5.3-flash"},
		{name: "audio", body: `{"model":"glm-5.3-flash","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"AAAA","format":"wav"}}]}]}`, field: "messages[0].content[0].type", message: "Field 'messages[0].content[0].type' must be text for glm-5.3-flash"},
		{name: "tool message", body: `{"model":"glm-5.3-flash","messages":[` + user + `,{"role":"tool","content":"42","tool_call_id":"call_1"}]}`, field: "messages[1].tool_call_id", message: "Field 'messages[1].tool_call_id' is not supported for glm-5.3-flash"},
		{name: "tool role", body: `{"model":"glm-5.3-flash","messages":[` + user + `,{"role":"tool","content":"42"}]}`, field: "messages[1].role", message: "Field 'messages[1].role' must be system, developer, user, or assistant for glm-5.3-flash"},
		{name: "message name", body: `{"model":"glm-5.3-flash","messages":[{"role":"user","content":"Hello","name":"ana"}]}`, field: "messages[0].name", message: "Field 'messages[0].name' is not supported for glm-5.3-flash"},
		{name: "stream option", body: `{"model":"glm-5.3-flash","messages":[` + user + `],"stream":true,"stream_options":{"include_usage":true,"continuous_usage_stats":true}}`, field: "stream_options.continuous_usage_stats", message: "Field 'stream_options.continuous_usage_stats' is not supported for glm-5.3-flash"},
		{name: "fractional max tokens", body: `{"model":"glm-5.3-flash","messages":[` + user + `],"max_tokens":12.5}`, field: "max_tokens", message: "Field 'max_tokens' must be a positive integer up to 2147483647 for glm-5.3-flash"},
		{name: "conflicting bounds", body: `{"model":"glm-5.3-flash","messages":[` + user + `],"max_tokens":10,"max_completion_tokens":20}`, field: "max_completion_tokens", message: "Field 'max_completion_tokens' must equal max_tokens when both are set for glm-5.3-flash"},
		{name: "top p range", body: `{"model":"glm-5.3-flash","messages":[` + user + `],"top_p":1.5}`, field: "top_p", message: "Field 'top_p' must be greater than 0 and at most 1 for glm-5.3-flash"},
		{name: "missing messages", body: `{"model":"glm-5.3-flash"}`, field: "messages", message: "Field 'messages' must contain at least one message for glm-5.3-flash"},
		{name: "model penalty", body: `{"model":"glm-5.3-flash","messages":[` + user + `],"presence_penalty":0.5}`, field: "presence_penalty", message: "Field 'presence_penalty' is not supported for glm-5.3-flash"},
		{name: "model stop count", body: `{"model":"glm-5.3-flash","messages":[` + user + `],"stop":["a","b"]}`, field: "stop", message: "Field 'stop' accepts at most 1 sequence for glm-5.3-flash"},
		{name: "model temperature", body: `{"model":"glm-5.3-flash","messages":[` + user + `],"temperature":1.5}`, field: "temperature", message: "Field 'temperature' must be at most 1 for glm-5.3-flash"},
		{name: "model top p", body: `{"model":"glm-5.3-flash","messages":[` + user + `],"top_p":0.001}`, field: "top_p", message: "Field 'top_p' must be at least 0.01 for glm-5.3-flash"},
		{name: "blank content", body: `{"model":"glm-5.3-flash","messages":[{"role":"user","content":"  "}]}`, field: "messages[0].content", message: "Field 'messages[0].content' must not be empty for glm-5.3-flash"},
		{name: "model output limit by the field sent", body: `{"model":"glm-5.3-flash","messages":[` + user + `],"max_completion_tokens":40000}`, field: "max_completion_tokens", message: "Field 'max_completion_tokens' must be at most 32768 for glm-5.3-flash"},
		{name: "model output limit", body: `{"model":"glm-5.3-flash","messages":[` + user + `],"max_tokens":40000}`, field: "max_tokens", message: "Field 'max_tokens' must be at most 32768 for glm-5.3-flash"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			billing := &billingFake{}
			runtime := zaiStrictRuntimeFixture(t, billing, routingRoundTripperFunc(func(*http.Request) (*http.Response, error) {
				t.Error("a refused request reached the supplier")
				return nil, errors.New("unreachable")
			}))
			recorder := httptest.NewRecorder()
			runtime.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil), zaiProxyRequest(t, test.body))
			var body openAIErrorBody
			if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
				t.Fatalf("body=%s err=%v", recorder.Body.String(), err)
			}
			if recorder.Code != http.StatusBadRequest || body.Error.Type != "invalid_request_error" || body.Error.Message != test.message || body.Error.Param == nil || *body.Error.Param != test.field || body.Error.Code != nil {
				t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
			}
			if strings.Contains(strings.ToLower(recorder.Body.String()), "z.ai") {
				t.Fatalf("refusal names the supplier: %s", recorder.Body.String())
			}
			if len(billing.requests) != 0 || billing.transmitted != 0 || len(billing.settlements) != 0 {
				t.Fatalf("reservations=%d released=%d transmitted=%d settlements=%d", len(billing.requests), billing.released, billing.transmitted, len(billing.settlements))
			}
		})
	}
}

// A refused field is answered as such even when the balance is empty: every
// refusal happens before the reservation.
func TestStrictRouteRefusesFieldBeforeCheckingBalance(t *testing.T) {
	billing := &billingFake{reserveErr: ErrInsufficientPrepaidBalance}
	runtime := zaiStrictRuntimeFixture(t, billing, routingRoundTripperFunc(func(*http.Request) (*http.Response, error) {
		t.Error("a refused request reached the supplier")
		return nil, errors.New("unreachable")
	}))
	recorder := httptest.NewRecorder()
	runtime.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil), zaiProxyRequest(t, `{"model":"glm-5.3-flash","messages":[{"role":"user","content":"Hello"}],"temperature":1.5}`))
	if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), "Field 'temperature'") || len(billing.requests) != 0 {
		t.Fatalf("status=%d reservations=%d body=%s", recorder.Code, len(billing.requests), recorder.Body.String())
	}
}

func deepSeekStreamTransport(stream string) http.RoundTripper {
	return routingRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(stream)), Request: request}, nil
	})
}

// DeepSeek sends usage in its own chunk after the finish chunk.
func TestStrictRouteIncludeUsageWithSeparateSupplierUsageChunk(t *testing.T) {
	stream := "data: {\"model\":\"deepseek-v4-flash\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":null}]}\n\n" +
		"data: {\"model\":\"deepseek-v4-flash\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: {\"model\":\"deepseek-v4-flash\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":null}],\"usage\":{\"prompt_tokens\":17,\"completion_tokens\":3}}\n\n" +
		"data: [DONE]\n\n"
	billing := &billingFake{}
	runtime := strictRuntimeFixture(t, billing, deepSeekStreamTransport(stream), &hostedCredentialFake{credential: []byte("supplier-secret")})
	request := strictProxyRequest(true)
	request.Payload["stream_options"] = map[string]any{"include_usage": true}
	recorder := &flushingRecorder{ResponseRecorder: httptest.NewRecorder()}
	runtime.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil), request)
	chunks, done := sseChunks(t, recorder.Body.String())
	if recorder.Code != http.StatusOK || !done || len(chunks) != 3 {
		t.Fatalf("status=%d done=%v chunks=%v", recorder.Code, done, chunks)
	}
	usage, _ := chunks[2]["usage"].(map[string]any)
	if choices, _ := chunks[2]["choices"].([]any); len(choices) != 0 || usage["prompt_tokens"] != float64(17) || usage["completion_tokens"] != float64(3) {
		t.Fatalf("final chunk=%v", chunks[2])
	}
	if len(billing.settlements) != 1 || *billing.settlements[0].InputTokens != 17 || *billing.settlements[0].OutputTokens != 3 {
		t.Fatalf("settlements=%#v", billing.settlements)
	}
}

// A caller that asked for usage never gets a complete-looking stream without
// it; the request settles without token counts and stays for reconciliation.
func TestStrictRouteIncludeUsageStreamWithoutSupplierUsageIsIncomplete(t *testing.T) {
	stream := "data: {\"model\":\"deepseek-v4-flash\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: [DONE]\n\n"
	billing := &billingFake{}
	runtime := strictRuntimeFixture(t, billing, deepSeekStreamTransport(stream), &hostedCredentialFake{credential: []byte("supplier-secret")})
	request := strictProxyRequest(true)
	request.Payload["stream_options"] = map[string]any{"include_usage": true}
	recorder := &flushingRecorder{ResponseRecorder: httptest.NewRecorder()}
	runtime.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil), request)
	if strings.Contains(recorder.Body.String(), "[DONE]") || !strings.Contains(recorder.Body.String(), `"content":"hi"`) {
		t.Fatalf("body=%s", recorder.Body.String())
	}
	if len(billing.settlements) != 1 || billing.settlements[0].InputTokens != nil || billing.settlements[0].OutputTokens != nil {
		t.Fatalf("settlements=%#v", billing.settlements)
	}
}
