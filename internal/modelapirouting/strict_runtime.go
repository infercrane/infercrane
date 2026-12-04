package modelapirouting

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/infercrane/infercrane/internal/supplieradapter"
)

type scopedCredentialResolver struct {
	resolver RuntimeCredentialResolver
	operator string
}

func (r scopedCredentialResolver) Resolve(ctx context.Context, reference string) ([]byte, error) {
	if r.resolver == nil {
		return nil, errors.New("hosted supplier credential resolver is unavailable")
	}
	return r.resolver.ResolveHostedModelCredential(ctx, r.operator, reference)
}

func (rt *Runtime) serveStrictCandidate(w http.ResponseWriter, r *http.Request, request ProxyRequest, lease Lease, candidate Candidate, reservation Reservation, adapter supplieradapter.Adapter, strict strictRequest, now func() time.Time) {
	normalized := strict.adapter
	target := supplieradapter.Target{
		Supplier: candidate.Supplier, BaseURL: candidate.Endpoint, SupplierModelID: candidate.SupplierModelID,
		Region: "global", CredentialReference: candidate.CredentialReference,
	}
	// The supplier call may outlive the caller by the drain window, so a
	// caller that disconnects is charged the supplier's own usage instead of
	// leaving a hold nobody can resolve.
	upstreamCtx, stopUpstream := detachFromCaller(r.Context(), rt.clientGoneDrain())
	defer stopUpstream()
	upstream, err := adapter.BuildRequest(upstreamCtx, target, normalized, scopedCredentialResolver{resolver: rt.Credentials, operator: lease.Publication.OperatorTenantID})
	if err != nil {
		if tripsCandidateCircuit(err) {
			rt.observeCandidate(candidate.ID, false)
		}
		_ = rt.Billing.ReleaseUnsent(context.WithoutCancel(r.Context()), request.TenantID, reservation.ID, "strict supplier request failed before transmission")
		rt.writeStrictError(w, request, reservation.ID, err)
		return
	}
	upstream.Header.Set("traceparent", request.TraceParent)
	upstream.Header.Set("X-InferCrane-Attempt", "1")

	transmittedAt := now().UTC()
	if err = rt.Billing.MarkTransmitted(r.Context(), request.TenantID, reservation.ID, transmittedAt); err != nil {
		_ = rt.Billing.ReleaseUnsent(context.WithoutCancel(r.Context()), request.TenantID, reservation.ID, "billing transmission fence failed")
		writeError(w, http.StatusServiceUnavailable, "Usage authorization could not be fenced", "billing_error")
		return
	}
	client := rt.Client
	if client == nil {
		client = &http.Client{Transport: &http.Transport{MaxIdleConns: 512, MaxIdleConnsPerHost: 128, IdleConnTimeout: 90 * time.Second, ResponseHeaderTimeout: 5 * time.Minute}}
	}
	strictClient := *client
	strictClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := strictClient.Do(upstream)
	if err != nil {
		if upstreamCtx.Err() == nil && tripsCandidateCircuit(err) {
			rt.observeCandidate(candidate.ID, false)
		}
		rt.settleStrict(request, reservation.ID, Usage{})
		rt.releaseUndelivered(request, reservation.ID, adapter.Name(), err)
		code, _ := failureIdentity(err)
		rt.Telemetry.supplierError(code)
		if rt.Logger != nil {
			rt.Logger.Warn("strict hosted model API supplier call failed before a response", "request_id", request.RequestID, "workspace", request.TenantID, "reservation_id", reservation.ID, "error", err)
		}
		writeError(w, http.StatusServiceUnavailable, "Inference upstream is unavailable", "server_error")
		return
	}

	if err = rt.Billing.MarkResponseStarted(context.WithoutCancel(r.Context()), request.TenantID, reservation.ID, now().UTC()); err != nil && rt.Logger != nil {
		rt.Logger.Error("mark strict hosted response start", "request_id", request.RequestID, "reservation_id", reservation.ID, "error", err)
	}
	if normalized.Stream {
		rt.serveStrictStream(w, r, upstreamCtx, request, reservation.ID, candidate.ID, response, adapter, strict.includeUsage)
		return
	}
	rt.serveStrictBuffered(w, r, upstreamCtx, request, reservation.ID, candidate.ID, response, adapter)
}

func (rt *Runtime) serveStrictBuffered(w http.ResponseWriter, r *http.Request, upstreamCtx context.Context, request ProxyRequest, reservationID, candidateID string, upstream *http.Response, adapter supplieradapter.Adapter) {
	status := upstream.StatusCode
	response, err := adapter.DecodeResponse(upstreamCtx, upstream)
	if err != nil {
		if upstreamCtx.Err() == nil && tripsCandidateCircuit(err) {
			rt.observeCandidate(candidateID, false)
		}
		// Nothing of a buffered answer reaches the caller until it decodes.
		rt.settleStrict(request, reservationID, Usage{StatusCode: status})
		rt.releaseUndelivered(request, reservationID, adapter.Name(), err)
		rt.writeStrictError(w, request, reservationID, err)
		return
	}
	usage := routingUsage(status, response.Usage)
	body, err := publicBufferedResponse(request.publicModelID(), response)
	if err != nil {
		// The answer cannot be shown to the caller, so it is not charged.
		rt.observeCandidate(candidateID, false)
		rt.settleStrict(request, reservationID, Usage{StatusCode: status})
		rt.releaseUndelivered(request, reservationID, adapter.Name(), &supplieradapter.Error{Code: supplieradapter.ErrorProtocol, SupplierRequestID: response.SupplierRequestID})
		writeError(w, http.StatusBadGateway, "Inference supplier returned an invalid response", "upstream_error")
		return
	}
	rt.observeCandidate(candidateID, true)
	copyResponseHeaders(w.Header(), upstream.Header)
	w.Header().Set("X-Request-ID", request.RequestID)
	w.Header().Set("traceparent", request.TraceParent)
	w.WriteHeader(http.StatusOK)
	_, copyErr := w.Write(body)
	rt.settleStrict(request, reservationID, usage)
	if copyErr != nil && rt.Logger != nil {
		rt.Logger.Error("write strict hosted model API response", "request_id", request.RequestID, "reservation_id", reservationID, "error", copyErr)
	}
}

// serveStrictStream relays the supplier stream. Settlement always uses the
// supplier's own usage. The caller sees usage only when it set
// stream_options.include_usage, and then as OpenAI defines it: one last chunk
// with no choices, before [DONE]. A stream that ends without supplier usage
// then ends without [DONE], so the caller does not mistake it for complete.
//
// When the caller disconnects, the supplier stream is still read, within the
// drain window, so its usage settles the request. A stream that ends without
// usage is charged only for the output chunks observed, or released when none
// arrived.
func (rt *Runtime) serveStrictStream(w http.ResponseWriter, r *http.Request, upstreamCtx context.Context, request ProxyRequest, reservationID, candidateID string, upstream *http.Response, adapter supplieradapter.Adapter, includeUsage bool) {
	status := upstream.StatusCode
	stream, err := adapter.OpenStream(upstreamCtx, upstream)
	if err != nil {
		if upstreamCtx.Err() == nil && tripsCandidateCircuit(err) {
			rt.observeCandidate(candidateID, false)
		}
		rt.settleStrict(request, reservationID, Usage{StatusCode: status})
		rt.releaseUndelivered(request, reservationID, adapter.Name(), err)
		rt.writeStrictError(w, request, reservationID, err)
		return
	}
	defer stream.Close()
	copyResponseHeaders(w.Header(), upstream.Header)
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("X-Request-ID", request.RequestID)
	w.Header().Set("traceparent", request.TraceParent)
	w.WriteHeader(http.StatusOK)
	controller := http.NewResponseController(w)
	usage := Usage{StatusCode: status}
	var finalUsage *supplieradapter.Usage
	var supplierErr, deliveryErr error
	outputChunks := 0
	// deliver writes to the caller until the first failure or disconnect.
	deliver := func(write func() error) {
		if deliveryErr == nil {
			if deliveryErr = r.Context().Err(); deliveryErr == nil {
				deliveryErr = write()
			}
		}
	}
	for {
		event, nextErr := stream.Next(upstreamCtx)
		if errors.Is(nextErr, io.EOF) {
			if includeUsage {
				if finalUsage == nil {
					supplierErr = errors.New("supplier stream ended without usage")
					break
				}
				deliver(func() error {
					return writeStreamEvent(w, request, supplieradapter.StreamEvent{Type: supplieradapter.StreamEventUsage, Usage: finalUsage})
				})
			}
			deliver(func() error {
				_, writeErr := io.WriteString(w, "data: [DONE]\n\n")
				return writeErr
			})
			deliver(controller.Flush)
			break
		}
		if nextErr != nil {
			supplierErr = nextErr
			break
		}
		if event.Usage != nil {
			usage = routingUsage(status, *event.Usage)
			held := *event.Usage
			finalUsage, event.Usage = &held, nil
		}
		if event.TextDelta != "" {
			outputChunks++
		}
		if event.Type == supplieradapter.StreamEventUsage {
			continue
		}
		deliver(func() error { return writeStreamEvent(w, request, event) })
		deliver(controller.Flush)
	}
	if supplierErr == nil {
		rt.observeCandidate(candidateID, true)
	} else if upstreamCtx.Err() == nil && tripsCandidateCircuit(supplierErr) {
		rt.observeCandidate(candidateID, false)
		code, _ := failureIdentity(supplierErr)
		rt.Telemetry.supplierError(code)
	}
	rt.settleStrict(request, reservationID, usage)
	if usage.InputTokens == nil || usage.OutputTokens == nil {
		cause := supplierErr
		if cause == nil {
			cause = errors.New("supplier stream ended without usage")
		}
		if outputChunks == 0 {
			rt.releaseUndelivered(request, reservationID, adapter.Name(), cause)
		} else {
			rt.chargeObservedOutput(request, reservationID, adapter.Name(), outputChunks, cause)
		}
	}
	if (supplierErr != nil || deliveryErr != nil) && rt.Logger != nil {
		rt.Logger.Warn("strict hosted model API stream incomplete", "request_id", request.RequestID, "workspace", request.TenantID, "reservation_id", reservationID,
			"supplier_error", errorText(supplierErr), "caller_error", errorText(deliveryErr), "usage_observed", usage.InputTokens != nil && usage.OutputTokens != nil, "output_chunks", outputChunks)
	}
}

func writeStreamEvent(w io.Writer, request ProxyRequest, event supplieradapter.StreamEvent) error {
	body, err := publicStreamEvent(request.RequestID, request.publicModelID(), event)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "data: %s\n\n", body)
	return err
}

// releaseUndelivered records that the caller received no model output and
// the supplier reported no usage, so the request costs the caller nothing.
// The reconciler applies the evidence and returns the hold. The supplier may
// still bill InferCrane for such a request; that cost is InferCrane's.
func (rt *Runtime) releaseUndelivered(request ProxyRequest, reservationID, adapterName string, cause error) {
	code, supplierRequestID := failureIdentity(cause)
	rt.recordHoldEvidence(request, reservationID, ReconciliationEvidence{
		SupplierRequestID: supplierRequestID,
		Outcome:           ReconciliationNoCharge,
		Authority:         EvidenceSupplierAdapter,
		Reference:         evidenceReference("undelivered", adapterName, code, supplierRequestID),
		RecordedBy:        "supplier-adapter:" + adapterName,
		ObservedAt:        rt.currentTime(),
	})
}

// chargeObservedOutput settles a stream that delivered output but ended
// without the supplier's usage. It charges one output token per non-empty
// output chunk observed, a lower bound because each chunk holds at least one
// token, and no input tokens. It never charges more than was produced.
func (rt *Runtime) chargeObservedOutput(request ProxyRequest, reservationID, adapterName string, chunks int, cause error) {
	code, supplierRequestID := failureIdentity(cause)
	input, output := 0, chunks
	rt.recordHoldEvidence(request, reservationID, ReconciliationEvidence{
		SupplierRequestID: supplierRequestID,
		Outcome:           ReconciliationUsage,
		Authority:         EvidenceSupplierAdapter,
		Reference:         evidenceReference("observed-output-lower-bound", adapterName, code+":"+strconv.Itoa(chunks)+"-chunks", supplierRequestID),
		RecordedBy:        "supplier-adapter:" + adapterName,
		InputTokens:       &input,
		OutputTokens:      &output,
		ObservedAt:        rt.currentTime(),
	})
}

func (rt *Runtime) recordHoldEvidence(request ProxyRequest, reservationID string, evidence ReconciliationEvidence) {
	evidenceContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	outcome := "no_charge"
	if evidence.Outcome == ReconciliationUsage {
		outcome = "observed_output"
	}
	rt.Telemetry.holdOutcome(outcome)
	if err := rt.Billing.RecordReconciliationEvidence(evidenceContext, request.TenantID, reservationID, evidence); err != nil {
		if rt.Logger != nil {
			rt.Logger.Error("record hosted model API hold evidence", "request_id", request.RequestID, "workspace", request.TenantID, "reservation_id", reservationID, "outcome", evidence.Outcome, "error", err)
		}
		return
	}
	if rt.ReconcileNow != nil {
		rt.ReconcileNow()
	}
}

// failureIdentity names a failure for evidence and logs without its message,
// which may carry supplier text.
func failureIdentity(err error) (code, supplierRequestID string) {
	var supplierErr *supplieradapter.Error
	switch {
	case errors.As(err, &supplierErr):
		code, supplierRequestID = supplierErr.Code, strings.TrimSpace(supplierErr.SupplierRequestID)
	case errors.Is(err, context.Canceled):
		code = supplieradapter.ErrorCancelled
	case errors.Is(err, context.DeadlineExceeded):
		code = supplieradapter.ErrorTimeout
	default:
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			code = supplieradapter.ErrorTimeout
		} else {
			code = supplieradapter.ErrorTransport
		}
	}
	if code == "" {
		code = "unknown"
	}
	if len(supplierRequestID) > 256 {
		supplierRequestID = ""
	}
	return code, supplierRequestID
}

func evidenceReference(kind, adapterName, detail, supplierRequestID string) string {
	reference := kind + ":" + adapterName + ":" + detail
	if supplierRequestID != "" {
		reference += ":" + supplierRequestID
	}
	if len(reference) > 512 {
		reference = reference[:512]
	}
	return reference
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// detachFromCaller returns a context for a supplier call that survives the
// caller's disconnect by at most drain, and a function that ends it.
func detachFromCaller(parent context.Context, drain time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	go func() {
		select {
		case <-ctx.Done():
			return
		case <-parent.Done():
		}
		timer := time.NewTimer(drain)
		defer timer.Stop()
		select {
		case <-ctx.Done():
		case <-timer.C:
			cancel()
		}
	}()
	return ctx, cancel
}

// DefaultClientGoneDrain is how long a supplier answer is still read after the
// caller disconnects, to learn its usage. It covers a full 32,768-token answer
// at about 110 tokens a second, so a caller cannot avoid paying for input by
// hanging up early.
const DefaultClientGoneDrain = 5 * time.Minute

func (rt *Runtime) clientGoneDrain() time.Duration {
	if rt.ClientGoneDrain > 0 {
		return rt.ClientGoneDrain
	}
	return DefaultClientGoneDrain
}

func tripsCandidateCircuit(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	var supplierErr *supplieradapter.Error
	if !errors.As(err, &supplierErr) {
		return true
	}
	switch supplierErr.Code {
	case supplieradapter.ErrorInvalidRequest, supplieradapter.ErrorCancelled:
		return false
	default:
		return true
	}
}

func (rt *Runtime) settleStrict(request ProxyRequest, reservationID string, usage Usage) {
	settlementContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := rt.Billing.Settle(settlementContext, request.TenantID, reservationID, usage)
	if err != nil && rt.Logger != nil {
		rt.Logger.Error("retain strict hosted supplier request for reconciliation", "request_id", request.RequestID, "reservation_id", reservationID, "error", err)
	}
}

// strictContractMessage answers a refusal that is not about one request field,
// such as a supplier rejecting a request InferCrane accepted.
const strictContractMessage = "Request is outside the qualified model contract"

// writeStrictRefusal answers a request refused before reservation.
func writeStrictRefusal(w http.ResponseWriter, request ProxyRequest, err error) {
	if message, field, ok := strictRefusal(err, request); ok {
		writeOpenAIError(w, http.StatusBadRequest, message, "invalid_request_error", "", field)
		return
	}
	writeError(w, http.StatusBadRequest, strictContractMessage, "invalid_request_error")
}

func (rt *Runtime) writeStrictError(w http.ResponseWriter, request ProxyRequest, reservationID string, err error) {
	var supplierErr *supplieradapter.Error
	if !errors.As(err, &supplierErr) {
		writeError(w, http.StatusServiceUnavailable, "Inference upstream is unavailable", "server_error")
		return
	}
	status, errorType, message, param := http.StatusServiceUnavailable, "upstream_error", "Inference upstream is unavailable", ""
	switch supplierErr.Code {
	case supplieradapter.ErrorInvalidRequest:
		status, errorType, message = http.StatusBadRequest, "invalid_request_error", strictContractMessage
		if fieldMessage, field, ok := strictRefusal(err, request); ok {
			message, param = fieldMessage, field
		}
	case supplieradapter.ErrorRateLimited:
		status, message = http.StatusTooManyRequests, "Inference capacity is temporarily limited"
	case supplieradapter.ErrorProtocol:
		status, message = http.StatusBadGateway, "Inference supplier returned an invalid response"
	case supplieradapter.ErrorTimeout:
		status, message = http.StatusGatewayTimeout, "Inference upstream timed out"
	}
	rt.Telemetry.supplierError(supplierErr.Code)
	if rt.Logger != nil {
		rt.Logger.Warn("strict hosted model API request failed", "request_id", request.RequestID, "workspace", request.TenantID, "reservation_id", reservationID, "code", supplierErr.Code, "status", status, "supplier_request_id", supplierErr.SupplierRequestID)
	}
	writeOpenAIError(w, status, message, errorType, "", param)
}

func routingUsage(status int, usage supplieradapter.Usage) Usage {
	return Usage{StatusCode: status, InputTokens: intToken(usage.InputTokens), CachedInputTokens: intToken(usage.CachedInput), OutputTokens: intToken(usage.OutputTokens)}
}

func intToken(value *int64) *int {
	if value == nil || *value < 0 || uint64(*value) > uint64(math.MaxInt) {
		return nil
	}
	converted := int(*value)
	return &converted
}

func publicBufferedResponse(publicModel string, response supplieradapter.Response) ([]byte, error) {
	choices := make([]map[string]any, 0, len(response.Choices))
	for _, choice := range response.Choices {
		if choice.Message == nil || len(choice.Message.Content) != 1 || choice.Message.Content[0].Type != "text" {
			return nil, errors.New("normalized response choice is not public chat text")
		}
		choices = append(choices, map[string]any{
			"index": choice.Index, "message": map[string]any{"role": choice.Message.Role, "content": choice.Message.Content[0].Text},
			"finish_reason": choice.FinishReason,
		})
	}
	return json.Marshal(map[string]any{
		"id": response.ID, "object": "chat.completion", "model": publicModel, "choices": choices, "usage": publicUsage(response.Usage),
	})
}

func publicStreamEvent(requestID, publicModel string, event supplieradapter.StreamEvent) ([]byte, error) {
	choices := make([]map[string]any, 0, 1)
	if event.Type != supplieradapter.StreamEventUsage {
		delta := map[string]any{}
		finish := any(nil)
		if event.TextDelta != "" {
			delta["content"] = event.TextDelta
		}
		if event.FinishReason != "" {
			finish = event.FinishReason
		}
		choices = append(choices, map[string]any{"index": event.ChoiceIndex, "delta": delta, "finish_reason": finish})
	}
	payload := map[string]any{"id": requestID, "object": "chat.completion.chunk", "model": publicModel, "choices": choices}
	if event.Usage != nil {
		payload["usage"] = publicUsage(*event.Usage)
	}
	return json.Marshal(payload)
}

func publicUsage(usage supplieradapter.Usage) map[string]any {
	prompt, completion := int64(0), int64(0)
	if usage.InputTokens != nil {
		prompt = *usage.InputTokens
	}
	if usage.OutputTokens != nil {
		completion = *usage.OutputTokens
	}
	out := map[string]any{"prompt_tokens": prompt, "completion_tokens": completion, "total_tokens": prompt + completion}
	if usage.CachedInput != nil {
		out["prompt_tokens_details"] = map[string]any{"cached_tokens": *usage.CachedInput}
	}
	if usage.ReasoningTokens != nil {
		out["completion_tokens_details"] = map[string]any{"reasoning_tokens": *usage.ReasoningTokens}
	}
	return out
}
