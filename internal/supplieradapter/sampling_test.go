package supplieradapter

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"testing"
)

func samplingRequest(base Request) Request {
	topP, seed, presence, frequency := 0.9, int64(7), 0.5, -0.25
	base.TopP, base.Seed, base.PresencePenalty, base.FrequencyPenalty = &topP, &seed, &presence, &frequency
	base.Stop = []string{"END"}
	return base
}

func builtWireBody(t *testing.T, adapter Adapter, target Target, request Request) map[string]any {
	t.Helper()
	upstream, err := adapter.BuildRequest(context.Background(), target, request, credentialResolverFunc(func(context.Context, string) ([]byte, error) {
		return []byte("secret"), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(upstream.Body)
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]any
	if err = json.Unmarshal(body, &payload); err != nil {
		t.Fatal(err)
	}
	return payload
}

func refusedField(t *testing.T, adapter Adapter, target Target, request Request) string {
	t.Helper()
	_, err := adapter.BuildRequest(context.Background(), target, request, credentialResolverFunc(func(context.Context, string) ([]byte, error) {
		return []byte("secret"), nil
	}))
	var supplierErr *Error
	var fieldErr *FieldError
	if !errors.As(err, &supplierErr) || supplierErr.Code != ErrorInvalidRequest || supplierErr.Billing != BillingNotTransmitted || !errors.As(err, &fieldErr) {
		t.Fatalf("want a not-transmitted field refusal, got %#v", err)
	}
	return fieldErr.Field
}

func TestZAISendsDocumentedSamplingFieldsAndDropsOnlyBillingNeutralOnes(t *testing.T) {
	request := samplingRequest(zaiRequest(true))
	zero := 0.0
	request.PresencePenalty, request.FrequencyPenalty = &zero, &zero
	payload := builtWireBody(t, NewZAIAdapter(nil), zaiTarget(ZAIGLM53FlashModelID), request)
	stop, _ := payload["stop"].([]any)
	if payload["top_p"] != 0.9 || len(stop) != 1 || stop[0] != "END" {
		t.Fatalf("Z.ai wire body lost a supported field: %v", payload)
	}
	for _, field := range []string{"seed", "presence_penalty", "frequency_penalty", "user", "stream_options"} {
		if _, exists := payload[field]; exists {
			t.Fatalf("Z.ai wire body carries undocumented %s: %v", field, payload)
		}
	}
}

func TestZAIRefusesSamplingItCannotHonourByFieldName(t *testing.T) {
	tests := map[string]func(*Request){
		"presence_penalty": func(request *Request) { value := 0.5; request.PresencePenalty = &value },
		"frequency_penalty": func(request *Request) {
			value := -1.0
			request.FrequencyPenalty = &value
		},
		"stop":        func(request *Request) { request.Stop = []string{"a", "b"} },
		"top_p":       func(request *Request) { value := 0.001; request.TopP = &value },
		"temperature": func(request *Request) { value := 1.5; request.Temperature = &value },
		"max_tokens":  func(request *Request) { value := ZAIMVPMaxOutputTokens + 1; request.MaxOutputTokens = &value },
		"tools": func(request *Request) {
			request.Tools = []Tool{{Name: "search", InputSchema: json.RawMessage(`{"type":"object"}`)}}
		},
		"response_format": func(request *Request) { request.ResponseFormat = json.RawMessage(`{"type":"json_object"}`) },
		"messages[0].content": func(request *Request) {
			request.Messages[0].Content = []ContentPart{{Type: "image", ImageURL: "https://example.test/a.png"}}
		},
		"messages[1].role": func(request *Request) { request.Messages[1].Role = "tool" },
	}
	for want, mutate := range tests {
		t.Run(want, func(t *testing.T) {
			request := zaiRequest(false)
			request.Messages = append([]Message(nil), request.Messages...)
			mutate(&request)
			if field := refusedField(t, NewZAIAdapter(nil), zaiTarget(ZAIGLM53FlashModelID), request); field != want {
				t.Fatalf("refused field=%q, want %q", field, want)
			}
		})
	}
}

func TestDeepSeekSendsSamplingFieldsExceptBestEffortSeed(t *testing.T) {
	payload := builtWireBody(t, NewDeepSeekAdapter(nil), deepSeekTarget(), samplingRequest(deepSeekRequest()))
	stop, _ := payload["stop"].([]any)
	if payload["top_p"] != 0.9 || len(stop) != 1 || payload["presence_penalty"] != 0.5 || payload["frequency_penalty"] != -0.25 {
		t.Fatalf("DeepSeek wire body lost a supported field: %v", payload)
	}
	if _, exists := payload["seed"]; exists {
		t.Fatalf("DeepSeek wire body carries undocumented seed: %v", payload)
	}
}

func TestRunPodEnginesSendEveryOpenAISamplingField(t *testing.T) {
	for name, build := range map[string]func() (Adapter, Target, Request){
		"vllm": func() (Adapter, Target, Request) { return NewRunPodVLLMAdapter(nil), runPodTarget(), runPodRequest() },
		"sglang": func() (Adapter, Target, Request) {
			return NewRunPodSGLangLBAdapter(nil), runPodSGLangLBTarget(), runPodQwen38Request()
		},
	} {
		t.Run(name, func(t *testing.T) {
			adapter, target, base := build()
			payload := builtWireBody(t, adapter, target, samplingRequest(base))
			stop, _ := payload["stop"].([]any)
			if payload["top_p"] != 0.9 || payload["seed"] != float64(7) || len(stop) != 1 || payload["presence_penalty"] != 0.5 || payload["frequency_penalty"] != -0.25 {
				t.Fatalf("%s wire body lost a supported field: %v", name, payload)
			}
			if base.Stream {
				options, _ := payload["stream_options"].(map[string]any)
				if options["include_usage"] != true {
					t.Fatalf("%s stream no longer asks the engine for usage: %v", name, payload)
				}
			}
		})
	}
}

func TestRequestValidationNamesOutOfRangeSamplingFields(t *testing.T) {
	tests := map[string]func(*Request){
		"top_p":             func(request *Request) { value := 0.0; request.TopP = &value },
		"presence_penalty":  func(request *Request) { value := 2.5; request.PresencePenalty = &value },
		"frequency_penalty": func(request *Request) { value := -3.0; request.FrequencyPenalty = &value },
		"stop":              func(request *Request) { request.Stop = []string{"a", "b", "c", "d", "e"} },
		"messages":          func(request *Request) { request.Messages = nil },
	}
	for want, mutate := range tests {
		t.Run(want, func(t *testing.T) {
			request := runPodRequest()
			mutate(&request)
			var fieldErr *FieldError
			if err := request.Validate(); !errors.As(err, &fieldErr) || fieldErr.Field != want {
				t.Fatalf("error=%v, want field %q", err, want)
			}
		})
	}
	empty := runPodRequest()
	empty.Stop = []string{""}
	var fieldErr *FieldError
	if err := empty.Validate(); !errors.As(err, &fieldErr) || fieldErr.Field != "stop" {
		t.Fatalf("empty stop error=%v", err)
	}
}

var (
	_ RequestValidator = (*ZAIAdapter)(nil)
	_ RequestValidator = (*DeepSeekAdapter)(nil)
	_ RequestValidator = (*RunPodVLLMAdapter)(nil)
	_ RequestValidator = (*RunPodSGLangLBAdapter)(nil)
)
