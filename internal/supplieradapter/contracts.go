// Package supplieradapter defines the private boundary between InferCrane and
// an inference supplier. It owns provider-specific wire translation while the
// gateway, billing, and public model contracts remain supplier-neutral.
package supplieradapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	OperationChatCompletions = "chat.completions"
	OperationResponses       = "responses"

	UsageComplete = "complete"
	UsagePartial  = "partial"
	UsageAbsent   = "absent"

	BillingNotTransmitted    = "not_transmitted"
	BillingNoChargeConfirmed = "no_charge_confirmed"
	BillingChargeKnown       = "charge_known"
	BillingAmbiguous         = "ambiguous"

	RetryNever      = "never"
	RetrySameOffer  = "same_offer"
	RetryOtherOffer = "other_offer"

	ErrorInvalidRequest = "invalid_request"
	ErrorAuthentication = "authentication_failed"
	ErrorAuthorization  = "authorization_failed"
	ErrorRateLimited    = "rate_limited"
	ErrorUnavailable    = "unavailable"
	ErrorTimeout        = "timeout"
	ErrorTransport      = "transport"
	ErrorProtocol       = "protocol_error"
	ErrorCancelled      = "cancelled"
	ErrorInternal       = "internal"
)

// Target is an operator-owned supplier route. CredentialReference names a
// secret-manager entry; it must never contain the secret itself.
type Target struct {
	Supplier            string
	BaseURL             string
	SupplierModelID     string
	Region              string
	CredentialReference string
}

// CredentialResolver resolves a reference only inside the trusted adapter
// boundary. The returned bytes must not be persisted or included in errors.
type CredentialResolver interface {
	Resolve(ctx context.Context, reference string) ([]byte, error)
}

type ContentPart struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	ImageURL string `json:"image_url,omitempty"`
}

type Message struct {
	Role    string        `json:"role"`
	Name    string        `json:"name,omitempty"`
	Content []ContentPart `json:"content"`
}

type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"`
}

// MaxStopSequences matches the OpenAI Chat Completions limit for stop.
const MaxStopSequences = 4

// Request is the normalized inference request. Supplier-specific parameters
// belong in an adapter implementation, not in the public or planner contract.
//
// The sampling fields are optional. An adapter either sends a set field to its
// supplier or refuses the request with a *FieldError; it drops a field only
// when the value cannot change what is generated or billed (Seed, which the
// OpenAI contract defines as best effort, and penalties equal to zero).
type Request struct {
	ID               string
	Operation        string
	ModelID          string
	Messages         []Message
	Tools            []Tool
	ResponseFormat   json.RawMessage
	MaxOutputTokens  *int
	Temperature      *float64
	TopP             *float64
	Stop             []string
	Seed             *int64
	PresencePenalty  *float64
	FrequencyPenalty *float64
	Stream           bool
}

// FieldError names the public request field that a request is refused for.
// Field uses the OpenAI request names (for example "top_p" or
// "messages[2].role") and Reason completes a sentence such as "is not
// supported". Both are safe to return to the caller: they never name a
// supplier.
type FieldError struct {
	Field  string
	Reason string
}

func (e *FieldError) Error() string {
	if e == nil {
		return ""
	}
	return "field " + e.Field + " " + e.Reason
}

func fieldError(field, reason string, arguments ...any) *FieldError {
	return &FieldError{Field: field, Reason: fmt.Sprintf(reason, arguments...)}
}

func (r Request) Validate() error {
	if strings.TrimSpace(r.ID) == "" || strings.TrimSpace(r.ModelID) == "" {
		return errors.New("request id and model id are required")
	}
	if r.Operation != OperationChatCompletions && r.Operation != OperationResponses {
		return fmt.Errorf("unsupported normalized operation %q", r.Operation)
	}
	if len(r.Messages) == 0 {
		return fieldError("messages", "must contain at least one message")
	}
	if r.MaxOutputTokens != nil && *r.MaxOutputTokens <= 0 {
		return fieldError("max_tokens", "must be a positive integer")
	}
	if r.Temperature != nil && (*r.Temperature < 0 || *r.Temperature > 2) {
		return fieldError("temperature", "must be between 0 and 2")
	}
	if r.TopP != nil && (*r.TopP <= 0 || *r.TopP > 1) {
		return fieldError("top_p", "must be greater than 0 and at most 1")
	}
	if r.PresencePenalty != nil && (*r.PresencePenalty < -2 || *r.PresencePenalty > 2) {
		return fieldError("presence_penalty", "must be between -2 and 2")
	}
	if r.FrequencyPenalty != nil && (*r.FrequencyPenalty < -2 || *r.FrequencyPenalty > 2) {
		return fieldError("frequency_penalty", "must be between -2 and 2")
	}
	if len(r.Stop) > MaxStopSequences {
		return fieldError("stop", "accepts at most %d sequences", MaxStopSequences)
	}
	for _, stop := range r.Stop {
		if stop == "" {
			return fieldError("stop", "must contain non-empty strings")
		}
	}
	for index, message := range r.Messages {
		if strings.TrimSpace(message.Role) == "" {
			return fieldError(fmt.Sprintf("messages[%d].role", index), "is required")
		}
		if len(message.Content) == 0 {
			return fieldError(fmt.Sprintf("messages[%d].content", index), "is required")
		}
	}
	for index, tool := range r.Tools {
		if strings.TrimSpace(tool.Name) == "" || len(tool.InputSchema) == 0 || !json.Valid(tool.InputSchema) {
			return fieldError(fmt.Sprintf("tools[%d]", index), "requires a name and a valid input schema")
		}
	}
	if len(r.ResponseFormat) > 0 && !json.Valid(r.ResponseFormat) {
		return fieldError("response_format", "must be valid JSON")
	}
	return nil
}

// textChatLimits is what one qualified text-only chat route accepts.
type textChatLimits struct {
	maxOutputTokens int
	maxTemperature  float64
	// minTopP is the smallest accepted top_p; zero means any value above 0.
	minTopP float64
	// maxStop is the number of stop sequences the supplier honours; zero
	// means stop is not supported.
	maxStop int
	// penalties reports whether non-zero presence and frequency penalties
	// reach the supplier.
	penalties bool
}

// validateTextChatRequest applies the shared text-only chat contract. Every
// refusal of a request field is a *FieldError.
func validateTextChatRequest(request Request, limits textChatLimits) error {
	if err := request.Validate(); err != nil {
		return err
	}
	if request.Operation != OperationChatCompletions {
		return errors.New("only Chat Completions is supported")
	}
	if request.MaxOutputTokens == nil {
		return fieldError("max_tokens", "is required")
	}
	if *request.MaxOutputTokens > limits.maxOutputTokens {
		return fieldError("max_tokens", "must be at most %d", limits.maxOutputTokens)
	}
	if request.Temperature != nil && *request.Temperature > limits.maxTemperature {
		return fieldError("temperature", "must be at most %s", strconv.FormatFloat(limits.maxTemperature, 'f', -1, 64))
	}
	if request.TopP != nil && *request.TopP < limits.minTopP {
		return fieldError("top_p", "must be at least %s", strconv.FormatFloat(limits.minTopP, 'f', -1, 64))
	}
	if len(request.Stop) > limits.maxStop {
		switch limits.maxStop {
		case 0:
			return fieldError("stop", "is not supported")
		case 1:
			return fieldError("stop", "accepts at most 1 sequence")
		default:
			return fieldError("stop", "accepts at most %d sequences", limits.maxStop)
		}
	}
	if !limits.penalties {
		if request.PresencePenalty != nil && *request.PresencePenalty != 0 {
			return fieldError("presence_penalty", "is not supported")
		}
		if request.FrequencyPenalty != nil && *request.FrequencyPenalty != 0 {
			return fieldError("frequency_penalty", "is not supported")
		}
	}
	if len(request.Messages) > 256 {
		return fieldError("messages", "accepts at most 256 messages")
	}
	if len(request.Tools) != 0 {
		return fieldError("tools", "is not supported")
	}
	if len(request.ResponseFormat) != 0 {
		return fieldError("response_format", "is not supported")
	}
	for index, message := range request.Messages {
		if message.Role != "system" && message.Role != "user" && message.Role != "assistant" {
			return fieldError(fmt.Sprintf("messages[%d].role", index), "must be system, user, or assistant")
		}
		if message.Name != "" {
			return fieldError(fmt.Sprintf("messages[%d].name", index), "is not supported")
		}
		if len(message.Content) != 1 || message.Content[0].Type != "text" || message.Content[0].ImageURL != "" {
			return fieldError(fmt.Sprintf("messages[%d].content", index), "must be text")
		}
		if strings.TrimSpace(message.Content[0].Text) == "" {
			return fieldError(fmt.Sprintf("messages[%d].content", index), "must not be empty")
		}
	}
	return nil
}

// penaltyOrNil drops a zero penalty, which is the OpenAI default, so a route
// without penalty support sends nothing it would refuse.
func penaltyOrNil(value *float64) *float64 {
	if value == nil || *value == 0 {
		return nil
	}
	return value
}

// refuseRequest wraps a validation error as a not-transmitted invalid request
// and keeps any *FieldError reachable through errors.As.
func refuseRequest(err error) *Error {
	return &Error{Code: ErrorInvalidRequest, Message: err.Error(), HTTPStatus: http.StatusBadRequest, Retry: RetryNever, Billing: BillingNotTransmitted, Cause: err}
}

type Usage struct {
	State           string
	InputTokens     *int64
	OutputTokens    *int64
	CachedInput     *int64
	ReasoningTokens *int64
}

func (u Usage) Validate() error {
	if u.State != UsageComplete && u.State != UsagePartial && u.State != UsageAbsent {
		return fmt.Errorf("unknown usage state %q", u.State)
	}
	values := []*int64{u.InputTokens, u.OutputTokens, u.CachedInput, u.ReasoningTokens}
	for _, value := range values {
		if value != nil && *value < 0 {
			return errors.New("usage token counts cannot be negative")
		}
	}
	if u.State == UsageComplete && (u.InputTokens == nil || u.OutputTokens == nil) {
		return errors.New("complete usage requires input and output tokens")
	}
	if u.State == UsageAbsent && (u.InputTokens != nil || u.OutputTokens != nil || u.CachedInput != nil || u.ReasoningTokens != nil) {
		return errors.New("absent usage cannot carry token counts")
	}
	return nil
}

type Choice struct {
	Index        int
	Message      *Message
	Text         string
	FinishReason string
}

type Response struct {
	ID                string
	ModelID           string
	SupplierRequestID string
	Choices           []Choice
	Usage             Usage
}

type StreamEvent struct {
	Type              string
	ChoiceIndex       int
	TextDelta         string
	FinishReason      string
	Usage             *Usage
	SupplierRequestID string
}

type Stream interface {
	Next(ctx context.Context) (StreamEvent, error)
	Close() error
}

// Error is safe to retain in operational records. Message must be sanitized;
// raw upstream bodies and credentials never belong here.
type Error struct {
	Code              string
	Message           string
	HTTPStatus        int
	SupplierRequestID string
	Retry             string
	RetryAfter        time.Duration
	Billing           string
	ResponseStarted   bool
	Cause             error
}

func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	if strings.TrimSpace(e.Message) != "" {
		return e.Code + ": " + e.Message
	}
	return e.Code
}

func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

func (e *Error) Validate() error {
	if e == nil {
		return errors.New("supplier error is required")
	}
	if !oneOf(e.Code, ErrorInvalidRequest, ErrorAuthentication, ErrorAuthorization, ErrorRateLimited, ErrorUnavailable, ErrorTimeout, ErrorTransport, ErrorProtocol, ErrorCancelled, ErrorInternal) {
		return fmt.Errorf("unknown supplier error code %q", e.Code)
	}
	if !oneOf(e.Retry, RetryNever, RetrySameOffer, RetryOtherOffer) {
		return fmt.Errorf("unknown retry hint %q", e.Retry)
	}
	if !oneOf(e.Billing, BillingNotTransmitted, BillingNoChargeConfirmed, BillingChargeKnown, BillingAmbiguous) {
		return fmt.Errorf("unknown billing outcome %q", e.Billing)
	}
	if e.RetryAfter < 0 {
		return errors.New("retry delay cannot be negative")
	}
	return nil
}

// SafeToRetry is intentionally stricter than the supplier's retry hint. A
// request is retryable only before response bytes and when double billing has
// been ruled out.
func (e *Error) SafeToRetry() bool {
	if e == nil || e.ResponseStarted || (e.Retry != RetrySameOffer && e.Retry != RetryOtherOffer) {
		return false
	}
	return e.Billing == BillingNotTransmitted || e.Billing == BillingNoChargeConfirmed
}

type RateLimit struct {
	RequestsRemaining *int64
	TokensRemaining   *int64
	ResetAt           *time.Time
}

type InventoryItem struct {
	SupplierModelID string
	Region          string
	Available       bool
}

// Observation normalizes health, access, inventory, and rate-limit signals.
// It is evidence at ObservedAt, not a durable availability promise.
type Observation struct {
	Access       string
	Availability string
	Health       string
	ObservedAt   time.Time
	RateLimit    RateLimit
	Inventory    []InventoryItem
}

// Adapter owns provider-specific authentication and wire translation. It must
// return *Error for supplier failures so billing ambiguity and retry safety are
// never inferred from an HTTP status alone.
type Adapter interface {
	Name() string
	BuildRequest(ctx context.Context, target Target, request Request, credentials CredentialResolver) (*http.Request, error)
	DecodeResponse(ctx context.Context, response *http.Response) (Response, error)
	OpenStream(ctx context.Context, response *http.Response) (Stream, error)
	Probe(ctx context.Context, target Target, credentials CredentialResolver) (Observation, error)
}

// RequestValidator is implemented by adapters that can check a request
// against their qualified contract without a target or credentials. The
// gateway calls it before reserving balance; BuildRequest still enforces the
// same contract. A refused field is reachable as *FieldError.
type RequestValidator interface {
	ValidateRequest(request Request) error
}

func oneOf(value string, allowed ...string) bool {
	for _, item := range allowed {
		if value == item {
			return true
		}
	}
	return false
}
