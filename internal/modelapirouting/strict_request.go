package modelapirouting

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/infercrane/infercrane/internal/supplieradapter"
)

// strictDefaultMaxOutputTokens keeps an omitted OpenAI-compatible max_tokens
// request bounded before reservation and supplier transmission. It matches the
// smallest currently qualified hosted route limit (the provisional Qwen
// serverless recipe), so the public default remains portable across targets.
const strictDefaultMaxOutputTokens = 512

// strictRequest is a hosted chat request normalized for a supplier adapter,
// plus the response options the gateway honours itself.
type strictRequest struct {
	adapter supplieradapter.Request
	// includeUsage is stream_options.include_usage: the stream ends with a
	// chunk that has no choices and the supplier's own usage.
	includeUsage bool
}

// strictAcceptedFields are the OpenAI Chat Completions fields a strict hosted
// route accepts. Every other field is refused by name. Fields the qualification
// did not cover (tools, tool_choice, response_format, logprobs, ...) stay
// refused so a request never silently loses behaviour the caller asked for.
var strictAcceptedFields = map[string]bool{
	"model": true, "messages": true, "max_tokens": true, "max_completion_tokens": true,
	"temperature": true, "top_p": true, "stop": true, "seed": true,
	"presence_penalty": true, "frequency_penalty": true, "n": true,
	"stream": true, "stream_options": true, "user": true,
}

var errStrictRouteMismatch = errors.New("request operation or public model does not match the strict route")

// maxExactJSONInteger is the largest integer a JSON number decoded as float64
// represents exactly.
const maxExactJSONInteger = 1<<53 - 1

func refuseField(field, reason string, arguments ...any) *supplieradapter.FieldError {
	return &supplieradapter.FieldError{Field: field, Reason: fmt.Sprintf(reason, arguments...)}
}

// normalizeStrictRequest turns a decoded OpenAI Chat Completions body into the
// adapter request. A refused field is returned as *supplieradapter.FieldError.
//
// JSON null is treated as an omitted field. user is accepted and not sent to
// any supplier: it is an end-user label for abuse monitoring, it cannot change
// what is generated or billed, and InferCrane does not pass caller identifiers
// to suppliers.
func normalizeStrictRequest(request ProxyRequest) (strictRequest, error) {
	if request.Operation != "chat" {
		return strictRequest{}, errStrictRouteMismatch
	}
	if model, _ := request.Payload["model"].(string); model != request.ProductID {
		return strictRequest{}, errStrictRouteMismatch
	}
	keys := make([]string, 0, len(request.Payload))
	for key, value := range request.Payload {
		if value != nil {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	// Refuse unsupported fields before reading values, so the caller learns
	// about the field they must remove (tools) rather than a symptom of it
	// (a message with the tool role).
	for _, key := range keys {
		if !strictAcceptedFields[key] {
			return strictRequest{}, refuseField(key, "is not supported")
		}
	}
	normalized := strictRequest{adapter: supplieradapter.Request{
		ID: request.RequestID, Operation: supplieradapter.OperationChatCompletions, ModelID: request.ProductID,
	}}
	var maxTokens, maxCompletionTokens *int
	for _, key := range keys {
		value := request.Payload[key]
		var err error
		switch key {
		case "messages":
			normalized.adapter.Messages, err = strictMessages(value)
		case "max_tokens":
			maxTokens, err = strictPositiveInt(key, value)
		case "max_completion_tokens":
			maxCompletionTokens, err = strictPositiveInt(key, value)
		case "temperature":
			normalized.adapter.Temperature, err = strictNumber(key, value)
		case "top_p":
			normalized.adapter.TopP, err = strictNumber(key, value)
		case "presence_penalty":
			normalized.adapter.PresencePenalty, err = strictNumber(key, value)
		case "frequency_penalty":
			normalized.adapter.FrequencyPenalty, err = strictNumber(key, value)
		case "seed":
			normalized.adapter.Seed, err = strictInteger(key, value)
		case "stop":
			normalized.adapter.Stop, err = strictStop(value)
		case "n":
			if number, ok := value.(float64); !ok || number != 1 {
				err = refuseField(key, "must be 1")
			}
		case "stream":
			stream, ok := value.(bool)
			if !ok {
				err = refuseField(key, "must be a boolean")
			}
			normalized.adapter.Stream = stream
		case "stream_options":
			normalized.includeUsage, err = strictStreamOptions(value)
		case "user":
			if _, ok := value.(string); !ok {
				err = refuseField(key, "must be a string")
			}
		}
		if err != nil {
			return strictRequest{}, err
		}
	}
	switch {
	case maxTokens != nil && maxCompletionTokens != nil && *maxTokens != *maxCompletionTokens:
		return strictRequest{}, refuseField("max_completion_tokens", "must equal max_tokens when both are set")
	case maxTokens != nil:
		normalized.adapter.MaxOutputTokens = maxTokens
	case maxCompletionTokens != nil:
		normalized.adapter.MaxOutputTokens = maxCompletionTokens
	default:
		maximum := strictDefaultMaxOutputTokens
		normalized.adapter.MaxOutputTokens = &maximum
	}
	return normalized, normalized.adapter.Validate()
}

func strictMessages(value any) ([]supplieradapter.Message, error) {
	items, ok := value.([]any)
	if !ok {
		return nil, refuseField("messages", "must be an array")
	}
	messages := make([]supplieradapter.Message, 0, len(items))
	for index, item := range items {
		field := fmt.Sprintf("messages[%d]", index)
		object, ok := item.(map[string]any)
		if !ok {
			return nil, refuseField(field, "must be an object")
		}
		keys := make([]string, 0, len(object))
		for key, value := range object {
			if value != nil && key != "role" && key != "content" {
				keys = append(keys, key)
			}
		}
		if len(keys) != 0 {
			// name, tool_calls, tool_call_id, refusal, audio, ... carry
			// behaviour the qualified text contract does not cover.
			sort.Strings(keys)
			return nil, refuseField(field+"."+keys[0], "is not supported")
		}
		role, _ := object["role"].(string)
		switch role {
		case "system", "user", "assistant":
		case "developer":
			// OpenAI's newer name for the system role.
			role = "system"
		default:
			return nil, refuseField(field+".role", "must be system, developer, user, or assistant")
		}
		text, err := strictMessageText(field+".content", object["content"])
		if err != nil {
			return nil, err
		}
		messages = append(messages, supplieradapter.Message{Role: role, Content: []supplieradapter.ContentPart{{Type: "text", Text: text}}})
	}
	return messages, nil
}

// strictMessageText accepts a string or an array of text parts. Text parts are
// joined with a newline, as vLLM and SGLang join them. Any other part type,
// such as image_url or input_audio, is refused: hosted routes are text only.
func strictMessageText(field string, value any) (string, error) {
	switch content := value.(type) {
	case string:
		return content, nil
	case []any:
		if len(content) == 0 {
			return "", refuseField(field, "must not be empty")
		}
		texts := make([]string, 0, len(content))
		for index, item := range content {
			partField := fmt.Sprintf("%s[%d]", field, index)
			part, ok := item.(map[string]any)
			if !ok {
				return "", refuseField(partField, "must be an object")
			}
			if partType, _ := part["type"].(string); partType != "text" {
				return "", refuseField(partField+".type", "must be text")
			}
			for key, partValue := range part {
				if partValue != nil && key != "type" && key != "text" {
					return "", refuseField(partField+"."+key, "is not supported")
				}
			}
			text, ok := part["text"].(string)
			if !ok {
				return "", refuseField(partField+".text", "must be a string")
			}
			texts = append(texts, text)
		}
		return strings.Join(texts, "\n"), nil
	default:
		return "", refuseField(field, "must be text")
	}
}

func strictNumber(field string, value any) (*float64, error) {
	number, ok := value.(float64)
	if !ok || math.IsNaN(number) || math.IsInf(number, 0) {
		return nil, refuseField(field, "must be a number")
	}
	return &number, nil
}

func strictPositiveInt(field string, value any) (*int, error) {
	number, ok := value.(float64)
	if !ok || number != math.Trunc(number) || number < 1 || number > math.MaxInt32 {
		return nil, refuseField(field, "must be a positive integer up to %d", math.MaxInt32)
	}
	converted := int(number)
	return &converted, nil
}

func strictInteger(field string, value any) (*int64, error) {
	number, ok := value.(float64)
	if !ok || number != math.Trunc(number) || math.Abs(number) > maxExactJSONInteger {
		return nil, refuseField(field, "must be an integer between -%d and %d", int64(maxExactJSONInteger), int64(maxExactJSONInteger))
	}
	converted := int64(number)
	return &converted, nil
}

func strictStop(value any) ([]string, error) {
	switch stop := value.(type) {
	case string:
		return []string{stop}, nil
	case []any:
		sequences := make([]string, 0, len(stop))
		for _, item := range stop {
			sequence, ok := item.(string)
			if !ok {
				return nil, refuseField("stop", "must be a string or an array of strings")
			}
			sequences = append(sequences, sequence)
		}
		return sequences, nil
	default:
		return nil, refuseField("stop", "must be a string or an array of strings")
	}
}

// strictStreamOptions accepts include_usage only. It is ignored on a
// non-streaming request, whose response always carries usage.
func strictStreamOptions(value any) (bool, error) {
	options, ok := value.(map[string]any)
	if !ok {
		return false, refuseField("stream_options", "must be an object")
	}
	includeUsage := false
	keys := make([]string, 0, len(options))
	for key := range options {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		option := options[key]
		if option == nil {
			continue
		}
		if key != "include_usage" {
			return false, refuseField("stream_options."+key, "is not supported")
		}
		if includeUsage, ok = option.(bool); !ok {
			return false, refuseField("stream_options.include_usage", "must be a boolean")
		}
	}
	return includeUsage, nil
}

// strictRefusal renders a refused request field as an OpenAI-shaped message,
// for example "Field 'tools' is not supported for glm-5.3-flash". Adapters
// name the output bound max_tokens; a caller that sent only
// max_completion_tokens is told about the field it sent.
func strictRefusal(err error, request ProxyRequest) (message, param string, ok bool) {
	var fieldErr *supplieradapter.FieldError
	if !errors.As(err, &fieldErr) || fieldErr.Field == "" {
		return "", "", false
	}
	field := fieldErr.Field
	if field == "max_tokens" && request.Payload["max_tokens"] == nil && request.Payload["max_completion_tokens"] != nil {
		field = "max_completion_tokens"
	}
	return fmt.Sprintf("Field '%s' %s for %s", field, fieldErr.Reason, request.publicModelID()), field, true
}
