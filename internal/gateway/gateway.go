package gateway

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/infercrane/infercrane/internal/admission"
	"github.com/infercrane/infercrane/internal/authz"
	"github.com/infercrane/infercrane/internal/contextpassport"
	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/modelapirouting"
	"github.com/infercrane/infercrane/internal/openaicompat"
	"github.com/infercrane/infercrane/internal/openrouterprovider"
	"github.com/infercrane/infercrane/internal/routes"
	"github.com/infercrane/infercrane/internal/runtimecontract"
)

type Recorder interface {
	RecordRequest(context.Context, domain.InferenceRecord) error
}
type CapacityObserver func(context.Context, string) (int, error)
type ExternalAuthorizer interface {
	Authorize(string) (domain.ExternalBudgetLease, error)
}
type ManagedBillingAuthorizer interface {
	AuthorizeManagedUsage(context.Context, string, string, string, string, string) (domain.ManagedUsageAuthorization, error)
	SettleManagedUsage(context.Context, string, string, domain.ManagedUsageSettlement) (domain.ManagedUsageReservation, error)
	ReleaseManagedUsage(context.Context, string, string, string) error
}
type RequestAuthorizer interface {
	Authorize(string) error
}
type AdmissionAuthorizer interface {
	Acquire(context.Context, admission.Request) (func(), error)
	RetryBudget(string) int
	RequestTimeout(string) time.Duration
}
type ContextPassportResolver interface {
	Resolve(tenant, id, subject string, now time.Time) (contextpassport.Hint, bool)
}
type Gateway struct {
	Routes    *routes.Directory
	APIKey    string
	Client    *http.Client
	Recorder  Recorder
	Logger    *slog.Logger
	Ready     func(context.Context) error
	Telemetry *Telemetry
	Control   http.Handler
	// CapacityObservers provide request-arrival evidence for provider-native
	// serverless routes. The lookup is bounded and best-effort: inference must
	// remain available when telemetry observation fails.
	CapacityObservers   map[string]CapacityObserver
	ExternalAuthorizer  ExternalAuthorizer
	ManagedBilling      ManagedBillingAuthorizer
	HostedModels        *modelapirouting.Runtime
	RequestAuthorizer   RequestAuthorizer
	AdmissionAuthorizer AdmissionAuthorizer
	ContextPassports    ContextPassportResolver
	OpenRouterCatalog   *openrouterprovider.Catalog
	// OpenRouterModelAliases maps provider-facing model slugs to durable
	// InferCrane product IDs. The public slug remains visible in responses while
	// authorization, reservations, and settlement use the existing product.
	OpenRouterModelAliases map[string]string
	Authenticator          interface {
		AuthenticatePrincipal(context.Context, string) (domain.Principal, error)
	}
	// HashKey keys the session and system-prompt hashes in request records.
	// Empty means APIKey. The InferCrane agent sets a key that never leaves
	// its machine.
	HashKey []byte
}
type principalKey struct{}

func (g *Gateway) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", g.health)
	mux.HandleFunc("GET /livez", g.health)
	mux.HandleFunc("GET /readyz", g.ready)
	mux.HandleFunc("GET /v1/models", g.auth(g.models))
	if g.OpenRouterCatalog != nil {
		mux.HandleFunc("GET /openrouter/v1/models", g.auth(g.OpenRouterCatalog.ServeHTTP))
	}
	if g.Telemetry == nil {
		g.Telemetry = &Telemetry{}
	}
	mux.Handle("GET /metrics", g.Telemetry)
	if g.Control != nil {
		mux.Handle("/api/v1/", g.Control)
	}
	mux.HandleFunc("POST /v1/chat/completions", g.Telemetry.Observe(g.auth(g.completions)))
	mux.HandleFunc("POST /v1/chat/completions/batch", g.Telemetry.Observe(g.auth(g.chatBatch)))
	mux.HandleFunc("POST /v1/responses", g.Telemetry.Observe(g.auth(g.responses)))
	mux.HandleFunc("POST /v1/embeddings", g.Telemetry.Observe(g.auth(g.embeddings)))
	mux.HandleFunc("POST /v1/completions", g.Telemetry.Observe(g.auth(g.legacyCompletions)))
	return mux
}
func (g *Gateway) ready(w http.ResponseWriter, r *http.Request) {
	if g.Ready != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := g.Ready(ctx); err != nil {
			openAIError(w, "Service is not ready", http.StatusServiceUnavailable, "server_error")
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}
func (g *Gateway) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		actual, expected := r.Header.Get("Authorization"), "Bearer "+g.APIKey
		token := strings.TrimPrefix(actual, "Bearer ")
		var principal domain.Principal
		if g.APIKey != "" && subtle.ConstantTimeCompare([]byte(actual), []byte(expected)) == 1 {
			principal = domain.Principal{ID: "bootstrap", TenantID: "global", Name: "bootstrap", Role: string(authz.Admin), Kind: "bootstrap", Scopes: authz.DefaultScopeNames(authz.Admin)}
		} else if g.Authenticator != nil && token != "" {
			resolved, err := g.Authenticator.AuthenticatePrincipal(r.Context(), token)
			if errors.Is(err, domain.ErrWorkspaceSuspended) {
				openAIErrorCode(w, WorkspaceSuspendedMessage, http.StatusForbidden, "permission_error", "workspace_suspended")
				return
			}
			if err == nil {
				principal = resolved
			}
		}
		if principal.ID == "" {
			w.Header().Set("WWW-Authenticate", "Bearer")
			openAIError(w, "Invalid API key", http.StatusUnauthorized, "authentication_error")
			return
		}
		if principal.Kind == domain.AgentPrincipalKind {
			// An agent key only reports what a customer's own machine sees.
			openAIError(w, "InferCrane agent keys cannot invoke inference", http.StatusForbidden, "permission_error")
			return
		}
		if !authz.AllowedScoped(authz.Role(principal.Role), principal.Scopes, authz.Read) {
			openAIError(w, "API key is not allowed to invoke inference", http.StatusForbidden, "permission_error")
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, principal)))
	}
}
func (g *Gateway) health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "deployments": len(g.Routes.List())})
}
func (g *Gateway) models(w http.ResponseWriter, r *http.Request) {
	data := make([]map[string]any, 0)
	principal := r.Context().Value(principalKey{}).(domain.Principal)
	seen := make(map[string]struct{})
	for _, route := range g.Routes.ListForTenant(principal.TenantID) {
		if !principalAllowsEndpoint(principal, route.Alias) {
			continue
		}
		owner := "deployment"
		if route.EndpointID != "" {
			owner = "endpoint"
		}
		data = append(data, map[string]any{"id": route.Alias, "object": "model", "owned_by": owner, "infercrane_capabilities": route.ProtocolCapabilities})
		seen[route.Alias] = struct{}{}
	}
	if g.HostedModels != nil && g.HostedModels.Routes != nil {
		for _, productID := range g.HostedModels.Routes.ListForTenant(principal.TenantID) {
			if _, exists := seen[productID]; exists || !principalAllowsEndpoint(principal, productID) {
				continue
			}
			data = append(data, map[string]any{"id": productID, "object": "model", "owned_by": "infercrane"})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}
func (g *Gateway) completions(w http.ResponseWriter, r *http.Request) {
	g.proxyInference(w, r, "chat", "chat/completions")
}

// ServeChatAs serves one chat completion for a principal the control plane
// has already authenticated, such as a signed-in dashboard member. Only the
// proof of identity differs from POST /v1/chat/completions: routing, endpoint
// restrictions, admission, quota, billing and request recording are the same
// code path, and routing still reads no PostgreSQL.
func (g *Gateway) ServeChatAs(w http.ResponseWriter, r *http.Request, principal domain.Principal) {
	if principal.ID == "" || principal.TenantID == "" {
		w.Header().Set("WWW-Authenticate", "Bearer")
		openAIError(w, "Invalid API key", http.StatusUnauthorized, "authentication_error")
		return
	}
	if principal.Kind == domain.AgentPrincipalKind {
		openAIError(w, "InferCrane agent keys cannot invoke inference", http.StatusForbidden, "permission_error")
		return
	}
	if !authz.AllowedScoped(authz.Role(principal.Role), principal.Scopes, authz.Read) {
		openAIError(w, "API key is not allowed to invoke inference", http.StatusForbidden, "permission_error")
		return
	}
	serve := func(w http.ResponseWriter, r *http.Request) {
		g.completions(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, principal)))
	}
	if g.Telemetry != nil {
		serve = g.Telemetry.Observe(serve)
	}
	serve(w, r)
}
func (g *Gateway) chatBatch(w http.ResponseWriter, r *http.Request) {
	g.proxyInference(w, r, "batch", "chat/completions/batch")
}
func (g *Gateway) responses(w http.ResponseWriter, r *http.Request) {
	g.proxyInference(w, r, "responses", "responses")
}
func (g *Gateway) embeddings(w http.ResponseWriter, r *http.Request) {
	g.proxyInference(w, r, "embeddings", "embeddings")
}
func (g *Gateway) legacyCompletions(w http.ResponseWriter, r *http.Request) {
	g.proxyInference(w, r, "completions", "completions")
}
func (g *Gateway) proxyInference(w http.ResponseWriter, r *http.Request, operation, resource string) {
	started := time.Now()
	requestID := r.Header.Get("X-Request-ID")
	if requestID == "" || len(requestID) > 128 {
		requestID = "req_" + randomID()
	}
	traceParent := r.Header.Get("traceparent")
	if !validTraceParent.MatchString(traceParent) {
		traceParent = "00-" + randomHex(16) + "-" + randomHex(8) + "-01"
	}
	w.Header().Set("X-Request-ID", requestID)
	w.Header().Set("traceparent", traceParent)
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<20))
	if err != nil {
		var maxBytesError *http.MaxBytesError
		if errors.As(err, &maxBytesError) {
			openAIError(w, "Request body exceeds the 16 MiB gateway limit", http.StatusRequestEntityTooLarge, "request_too_large")
			return
		}
		openAIError(w, "Invalid JSON body", http.StatusBadRequest, "invalid_request_error")
		return
	}
	var payload map[string]any
	if json.Unmarshal(body, &payload) != nil {
		openAIError(w, "Invalid JSON body", http.StatusBadRequest, "invalid_request_error")
		return
	}
	publicAlias, ok := payload["model"].(string)
	if !ok || publicAlias == "" {
		openAIError(w, "The 'model' field is required", http.StatusBadRequest, "invalid_request_error")
		return
	}
	principal := r.Context().Value(principalKey{}).(domain.Principal)
	if !principalAllowsEndpoint(principal, publicAlias) {
		openAIError(w, "API key is not allowed to invoke this model alias", http.StatusForbidden, "permission_error")
		return
	}
	alias := publicAlias
	if g.Routes.ResidentForTenant(principal.TenantID, alias) {
		// The endpoint is served inside the customer's cloud by an InferCrane
		// agent. Its prompts must not be forwarded anywhere from here, not
		// even to another supply.
		openAIError(w, "Endpoint '"+alias+"' is served inside your cloud by an InferCrane agent; send this request to the agent's gateway in your cluster", http.StatusForbidden, "residency_error")
		return
	}
	replay := g.replayShape(payload, r.Header)
	passportID := strings.TrimSpace(r.Header.Get("X-InferCrane-Context-Passport"))
	preferredBinding, preferredTarget := "", ""
	if passportID != "" && len(passportID) <= 128 && g.ContextPassports != nil {
		if hint, found := g.ContextPassports.Resolve(principal.TenantID, passportID, alias, time.Now()); found {
			preferredBinding, preferredTarget = hint.PreferredBindingID, hint.PreferredTargetID
		}
	}
	route, releaseRoute, ok := g.Routes.AcquirePreferredForTenant(principal.TenantID, alias, preferredBinding, preferredTarget)
	if !ok {
		if g.HostedModels != nil {
			productID := g.hostedProductID(publicAlias)
			payload["model"] = productID
			g.HostedModels.ServeHTTP(w, r, modelapirouting.ProxyRequest{
				TenantID: principal.TenantID, ProductID: productID, PublicModelID: publicAlias, Operation: operation, Resource: resource,
				RequestID: requestID, TraceParent: traceParent, Payload: payload,
			})
			return
		}
		openAIError(w, "Unknown model alias: "+publicAlias, http.StatusNotFound, "invalid_request_error")
		return
	}
	defer releaseRoute()
	if passportID != "" {
		outcome := "fallback"
		if (preferredBinding != "" && route.BindingID == preferredBinding) || (preferredTarget != "" && route.TargetID == preferredTarget) {
			outcome = "hit"
		}
		w.Header().Set("X-InferCrane-Affinity", outcome)
	}
	capabilities := route.ProtocolCapabilities
	legacyChatRoute := operation == "chat" && capabilities == (runtimecontract.ProtocolCapabilities{})
	if !legacyChatRoute && !capabilities.Supports(operation) {
		openAIError(w, "Endpoint does not support the '"+operation+"' protocol", http.StatusUnprocessableEntity, "unsupported_protocol")
		return
	}
	payload["model"] = route.UpstreamModel
	streaming, _ := payload["stream"].(bool)
	if streaming && !capabilities.Streaming && !legacyChatRoute {
		openAIError(w, "Endpoint does not support streaming for the '"+operation+"' protocol", http.StatusUnprocessableEntity, "unsupported_protocol")
		return
	}
	stripAddedUsage := streaming && route.ComputeMode == "external" && requestStreamUsage(payload, operation)
	maxOutputTokens := integerField(payload, "max_output_tokens")
	if maxOutputTokens == 0 {
		maxOutputTokens = integerField(payload, "max_tokens")
	}
	admissionKey := principal.TenantID + "\x00" + alias
	if g.AdmissionAuthorizer != nil {
		if timeout := g.AdmissionAuthorizer.RequestTimeout(admissionKey); timeout > 0 {
			deadlineContext, cancel := context.WithDeadline(r.Context(), started.Add(timeout))
			defer cancel()
			r = r.WithContext(deadlineContext)
		}
	}
	admissionStarted := time.Now()
	if g.AdmissionAuthorizer != nil {
		releaseAdmission, admissionErr := g.AdmissionAuthorizer.Acquire(r.Context(), admission.Request{Key: admissionKey, Priority: r.Header.Get("X-InferCrane-Priority"), RequestBytes: len(body), OutputTokens: maxOutputTokens})
		if admissionErr != nil {
			status, errorType := http.StatusTooManyRequests, "admission_rejected"
			if errors.Is(admissionErr, context.DeadlineExceeded) {
				status, errorType = http.StatusGatewayTimeout, "request_deadline_exceeded"
			} else if errors.Is(admissionErr, admission.ErrRequestSize) {
				status, errorType = http.StatusRequestEntityTooLarge, "request_too_large"
			} else if errors.Is(admissionErr, admission.ErrOutputLimit) || errors.Is(admissionErr, admission.ErrPriority) {
				status, errorType = http.StatusUnprocessableEntity, "admission_policy_violation"
			}
			if status == http.StatusTooManyRequests {
				w.Header().Set("Retry-After", "1")
			}
			queueMS := float64(time.Since(admissionStarted).Microseconds()) / 1000
			g.record(context.WithoutCancel(r.Context()), requestID, route, alias, operation, started, status, errorType, streaming, responseObservation{}, capacityEvidence{}, replay, &queueMS, 0, failover{})
			openAIError(w, admissionErr.Error(), status, errorType)
			return
		}
		defer releaseAdmission()
	}
	queueMS := float64(time.Since(admissionStarted).Microseconds()) / 1000
	retryBudget := 0
	if g.AdmissionAuthorizer != nil && !streaming && route.ExternalPolicyID == "" {
		retryBudget = g.AdmissionAuthorizer.RetryBudget(admissionKey)
	}
	body, err = json.Marshal(payload)
	if err != nil {
		openAIError(w, "Invalid JSON body", http.StatusBadRequest, "invalid_request_error")
		return
	}
	if g.RequestAuthorizer != nil {
		if err := g.RequestAuthorizer.Authorize(principal.TenantID); err != nil {
			w.Header().Set("Retry-After", "1")
			g.record(context.WithoutCancel(r.Context()), requestID, route, alias, operation, started, http.StatusTooManyRequests, "tenant_request_quota_exhausted", streaming, responseObservation{}, capacityEvidence{}, replay, &queueMS, 0, failover{})
			openAIError(w, "Tenant request-rate quota is exhausted", http.StatusTooManyRequests, "rate_limit_error")
			return
		}
	}
	client := g.upstreamClient()
	call := upstreamCall{tenantID: principal.TenantID, requestID: requestID, traceParent: traceParent, resource: resource, started: started, client: client}
	attempt, refused := g.forward(r, call, route, body, retryBudget, 0)
	if refused != nil {
		if refused.errorType != "" {
			g.record(context.WithoutCancel(r.Context()), requestID, route, alias, operation, started, refused.status, refused.errorType, streaming, responseObservation{}, <-attempt.evidence, replay, &queueMS, 0, failover{})
		}
		openAIErrorCode(w, refused.message, refused.status, refused.publicType, refused.code)
		return
	}
	// A buffered request that no route answered fails over, once per route and
	// at most maxFailoverRoutes times, to the next route of a primary-fallback
	// endpoint. Only the first route spends the endpoint's retry budget; the
	// router behind a route has already retried its own workers. A paid
	// external route is never left for another, as it is never retried: the
	// supplier may have charged for the attempt.
	retries, attempts := 0, attempt.attempts
	var moved failover
	tried := []routes.Snapshot{route}
	for hop := 0; hop < maxFailoverRoutes && !streaming && route.ExternalPolicyID == "" && attempt.mayFailOver(r.Context()); hop++ {
		next, releaseNext, found := g.Routes.AcquireFallbackForTenant(principal.TenantID, alias, tried)
		if !found {
			break
		}
		defer releaseNext()
		tried = append(tried, next)
		if !next.ProtocolCapabilities.Supports(operation) && !(operation == "chat" && next.ProtocolCapabilities == (runtimecontract.ProtocolCapabilities{})) {
			continue
		}
		payload["model"] = next.UpstreamModel
		nextBody, marshalErr := json.Marshal(payload)
		if marshalErr != nil {
			continue
		}
		nextAttempt, nextRefused := g.forward(r, call, next, nextBody, 0, attempts)
		if nextRefused != nil {
			// A fallback that turns the request away before sending it, such as
			// an exhausted external budget, is skipped; the caller gets the
			// failure of the route that was actually tried.
			continue
		}
		if moved.reason == "" {
			moved = failover{reason: attempt.failoverReason(), bindingID: route.BindingID, revisionID: route.RevisionID}
		}
		retries += attempt.attempts - 1
		attempts += nextAttempt.attempts
		attempt, route = nextAttempt, next
	}
	retries += attempt.attempts - 1
	if passportID != "" && moved.reason != "" {
		w.Header().Set("X-InferCrane-Affinity", "fallback")
	}
	resp := attempt.resp
	if resp == nil {
		status, errorType, message := http.StatusServiceUnavailable, "upstream_unavailable", "Inference upstream is unavailable"
		if errors.Is(attempt.err, context.DeadlineExceeded) {
			status, errorType, message = http.StatusGatewayTimeout, "request_deadline_exceeded", "Inference request exceeded its endpoint deadline"
		}
		g.record(context.WithoutCancel(r.Context()), requestID, route, alias, operation, started, status, errorType, streaming, responseObservation{}, <-attempt.evidence, replay, &queueMS, retries, moved)
		openAIError(w, message, status, "server_error")
		return
	}
	defer resp.Body.Close()
	copyHeaders(w.Header(), resp.Header)
	w.Header().Set("X-Request-ID", requestID)
	w.Header().Set("traceparent", traceParent)
	w.WriteHeader(resp.StatusCode)
	observation := responseObservation{}
	copyErr := copyResponse(w, resp, &observation, stripAddedUsage)
	errorType := ""
	if copyErr != nil {
		if errors.Is(r.Context().Err(), context.DeadlineExceeded) {
			errorType = "request_deadline_exceeded"
		} else if r.Context().Err() != nil {
			errorType = "client_cancelled"
		} else {
			errorType = "upstream_disconnect"
		}
	}
	if attempt.billing.Required && g.ManagedBilling != nil {
		usage := observation.usage()
		inputTokens, outputTokens := usage.inputTokens, usage.outputTokens
		settleCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
		if _, settleErr := g.ManagedBilling.SettleManagedUsage(settleCtx, principal.TenantID, attempt.billing.ReservationID, domain.ManagedUsageSettlement{StatusCode: resp.StatusCode, InputTokens: inputTokens, OutputTokens: outputTokens}); settleErr != nil && g.Logger != nil {
			g.Logger.Error("settle managed model API usage", "error", settleErr, "request_id", requestID, "tenant_id", principal.TenantID)
		}
		cancel()
	}
	g.record(context.WithoutCancel(r.Context()), requestID, route, alias, operation, started, resp.StatusCode, errorType, streaming, observation, <-attempt.evidence, replay, &queueMS, retries, moved)
	if g.Logger != nil {
		attributes := []any{"request_id", requestID, "traceparent", traceParent, "tenant_id", principal.TenantID, "deployment_id", route.DeploymentID, "status", resp.StatusCode, "duration_ms", float64(time.Since(started).Microseconds()) / 1000}
		if moved.reason != "" {
			attributes = append(attributes, "binding_id", route.BindingID, "fallback_reason", moved.reason, "fallback_from_binding_id", moved.bindingID)
		}
		g.Logger.Info("inference request", attributes...)
	}
}

// maxFailoverRoutes bounds how many further routes of a primary-fallback
// endpoint one request may try after its first route failed. A route skipped
// before anything was sent to it, such as one out of budget, counts too.
const maxFailoverRoutes = 2

// upstreamCall is what stays the same for a request whichever route serves it.
type upstreamCall struct {
	tenantID, requestID, traceParent, resource string
	started                                    time.Time
	client                                     *http.Client
}

// routeAttempt is what one route did with a request. resp is nil when the
// route gave no usable response: err then holds the last transport or
// context error, or lastStatus the last 502, 503 or 504 the route answered.
type routeAttempt struct {
	resp       *http.Response
	err        error
	lastStatus int
	attempts   int
	billing    domain.ManagedUsageAuthorization
	evidence   <-chan capacityEvidence
}

// mayFailOver reports whether the request may move to another route: no
// response byte came back, and the caller has neither gone nor run out of
// time. A timeout does not move, since the route may still be working.
func (a routeAttempt) mayFailOver(ctx context.Context) bool {
	return a.resp == nil && ctx.Err() == nil && !errors.Is(a.err, context.DeadlineExceeded) && !errors.Is(a.err, context.Canceled)
}

// failover is how a request came to be served by a later route than the
// first one it tried: why it left that route, and the binding and revision
// it left. The request's one record carries it, so the revision it left
// counts the request as one of its errors (store.RevisionMetrics).
type failover struct {
	reason, bindingID, revisionID string
}

// failoverReason is recorded as request_records.fallback_reason on the
// request a later route served.
func (a routeAttempt) failoverReason() string {
	if a.err != nil || a.lastStatus == 0 {
		return "upstream_connection_failed"
	}
	return "upstream_" + strconv.Itoa(a.lastStatus)
}

// refusal is a route turning a request away before anything was sent to it.
// errorType is the recorded error; empty means the refusal is not recorded.
type refusal struct {
	status                         int
	errorType, message, publicType string
	// code is the OpenAI-style error code; empty is null.
	code string
}

// forward sends the request to one route: it reserves managed billing and
// external budget first, then makes up to 1+retryBudget attempts. A failed
// route's reservation is released before forward returns; a response's
// reservation is settled by the caller.
func (g *Gateway) forward(r *http.Request, call upstreamCall, route routes.Snapshot, body []byte, retryBudget, priorAttempts int) (routeAttempt, *refusal) {
	result := routeAttempt{evidence: g.observeCapacity(r.Context(), route, call.started)}
	var err error
	if route.ExternalPolicyID != "" {
		if g.ManagedBilling != nil {
			// Public request IDs are caller-controlled observability values. Billing
			// reservations use a fresh internal identity so replaying X-Request-ID
			// cannot reuse a settled charge for another supplier transmission.
			billingRequestID := "usage_" + randomID()
			result.billing, err = g.ManagedBilling.AuthorizeManagedUsage(r.Context(), call.tenantID, route.ExternalPolicyID, billingRequestID, route.Provider, route.UpstreamModel)
			if errors.Is(err, domain.ErrInsufficientCredits) {
				return result, &refusal{status: http.StatusPaymentRequired, errorType: "prepaid_balance_insufficient", message: modelapirouting.InsufficientBalanceMessage, publicType: "billing_error", code: modelapirouting.InsufficientBalanceCode}
			}
			if err != nil {
				// An expired rate card, a policy mismatch, or a database error:
				// adding credits would not help, so the caller is not told to.
				if g.Logger != nil {
					g.Logger.Error("authorize managed usage", "request_id", call.requestID, "error", err)
				}
				return result, &refusal{status: http.StatusServiceUnavailable, errorType: "managed_billing_unavailable", message: "Usage authorization is temporarily unavailable", publicType: "billing_error"}
			}
		}
		if g.ExternalAuthorizer == nil {
			g.releaseManagedBilling(r.Context(), call.tenantID, result.billing, "external budget unavailable before supplier transmission")
			return result, &refusal{status: http.StatusTooManyRequests, errorType: "external_budget_unavailable", message: "External fallback budget is unavailable", publicType: "rate_limit_error"}
		}
		if _, err := g.ExternalAuthorizer.Authorize(route.ExternalPolicyID); err != nil {
			g.releaseManagedBilling(r.Context(), call.tenantID, result.billing, "external hard budget exhausted before supplier transmission")
			return result, &refusal{status: http.StatusTooManyRequests, errorType: "external_budget_exhausted", message: "External fallback hard budget is exhausted", publicType: "rate_limit_error"}
		}
	}
	if route.ComputeMode == "serverless" && g.CapacityObservers[route.Provider] == nil && route.ProviderWorkers != nil && !route.ProviderObservedAt.IsZero() {
		age := call.started.Sub(route.ProviderObservedAt)
		if age >= 0 && age <= 30*time.Second {
			workers := *route.ProviderWorkers
			cold := workers == 0
			observedAt := route.ProviderObservedAt
			result.evidence = resolvedCapacityEvidence(capacityEvidence{coldStart: &cold, workers: &workers, observedAt: &observedAt})
			if cold {
				invalidated := route
				invalidated.ProviderWorkers, invalidated.ProviderObservedAt = nil, time.Time{}
				g.Routes.Put(invalidated)
			}
		}
	}
	target, err := openaicompat.Endpoint(route.RouterURL, call.resource)
	if err != nil {
		g.releaseManagedBilling(r.Context(), call.tenantID, result.billing, "invalid supplier endpoint before transmission")
		return result, &refusal{status: http.StatusServiceUnavailable, message: "Inference upstream is unavailable", publicType: "server_error"}
	}
	for attempt := 0; attempt <= retryBudget; attempt++ {
		result.attempts++
		req, requestErr := http.NewRequestWithContext(r.Context(), http.MethodPost, target, bytes.NewReader(body))
		if requestErr != nil {
			result.err = requestErr
			break
		}
		copyHeaders(req.Header, r.Header)
		// Compression is negotiated independently on each side of the gateway.
		// Forwarding the caller's Accept-Encoding makes the upstream transport
		// treat the encoding as caller-managed, so it will not transparently
		// decode the response. Some provider proxies then strip Content-Encoding,
		// leaving clients with opaque gzip bytes. Request identity here so request
		// evidence, SSE framing, and the downstream response remain observable.
		req.Header.Set("Accept-Encoding", "identity")
		if route.UpstreamAPIKey != "" {
			req.Header.Set("Authorization", "Bearer "+route.UpstreamAPIKey)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Request-ID", call.requestID)
		req.Header.Set("traceparent", call.traceParent)
		req.Header.Set("X-InferCrane-Attempt", strconv.Itoa(priorAttempts+attempt+1))
		resp, doErr := call.client.Do(req)
		result.err = doErr
		if doErr == nil && (resp.StatusCode != http.StatusBadGateway && resp.StatusCode != http.StatusServiceUnavailable && resp.StatusCode != http.StatusGatewayTimeout) {
			result.resp = resp
			break
		}
		if resp != nil {
			result.lastStatus = resp.StatusCode
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			_ = resp.Body.Close()
		}
		if attempt < retryBudget {
			select {
			case <-r.Context().Done():
				result.err = r.Context().Err()
				attempt = retryBudget
			case <-time.After(time.Duration(attempt+1) * 25 * time.Millisecond):
			}
		}
	}
	if result.resp == nil {
		reason := "supplier returned no response"
		if result.err != nil {
			reason = "supplier connection failed before a response"
		}
		g.releaseManagedBilling(r.Context(), call.tenantID, result.billing, reason)
	}
	return result, nil
}

func (g *Gateway) hostedProductID(publicAlias string) string {
	if productID := g.OpenRouterModelAliases[publicAlias]; productID != "" {
		return productID
	}
	return publicAlias
}

func (g *Gateway) releaseManagedBilling(ctx context.Context, tenant string, authorization domain.ManagedUsageAuthorization, reason string) {
	if !authorization.Required || g.ManagedBilling == nil {
		return
	}
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := g.ManagedBilling.ReleaseManagedUsage(releaseCtx, tenant, authorization.ReservationID, reason); err != nil && g.Logger != nil {
		g.Logger.Error("release managed model API reservation", "error", err, "reservation_id", authorization.ReservationID, "tenant_id", tenant)
	}
}

func principalAllowsEndpoint(principal domain.Principal, alias string) bool {
	if len(principal.EndpointNames) == 0 {
		return true
	}
	for _, allowed := range principal.EndpointNames {
		if subtle.ConstantTimeCompare([]byte(allowed), []byte(alias)) == 1 {
			return true
		}
	}
	return false
}

func integerField(payload map[string]any, name string) int {
	value, ok := payload[name].(float64)
	if !ok || value <= 0 || value > float64(^uint(0)>>1) {
		return 0
	}
	return int(value)
}

type capacityEvidence struct {
	coldStart  *bool
	workers    *int
	observedAt *time.Time
}

func resolvedCapacityEvidence(evidence capacityEvidence) <-chan capacityEvidence {
	result := make(chan capacityEvidence, 1)
	result <- evidence
	return result
}

func (g *Gateway) observeCapacity(ctx context.Context, route routes.Snapshot, started time.Time) <-chan capacityEvidence {
	observer := g.CapacityObservers[route.Provider]
	if route.ComputeMode != "serverless" || observer == nil || route.ProviderResourceID == "" {
		return resolvedCapacityEvidence(capacityEvidence{})
	}
	result := make(chan capacityEvidence, 1)
	go func() {
		observeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		workers, err := observer(observeCtx, route.ProviderResourceID)
		if err != nil {
			result <- capacityEvidence{}
			return
		}
		cold := workers == 0
		observedAt := time.Now()
		if observedAt.Before(started) {
			observedAt = started
		}
		result <- capacityEvidence{coldStart: &cold, workers: &workers, observedAt: &observedAt}
	}()
	return result
}

type replayShape struct {
	sessionIDHash, parentSessionIDHash, sharedPrefixHash string
	toolPauseMS                                          *float64
}

func (g *Gateway) replayShape(payload map[string]any, headers http.Header) replayShape {
	digest := func(value []byte) string {
		if len(value) == 0 {
			return ""
		}
		key := g.HashKey
		if len(key) == 0 {
			key = []byte(g.APIKey)
		}
		mac := hmac.New(sha256.New, key)
		_, _ = mac.Write(value)
		return hex.EncodeToString(mac.Sum(nil))
	}
	shape := replayShape{sessionIDHash: digest([]byte(headers.Get("X-InferCrane-Session-ID"))), parentSessionIDHash: digest([]byte(headers.Get("X-InferCrane-Parent-Session-ID")))}
	if messages, ok := payload["messages"].([]any); ok {
		prefix := make([]any, 0)
		for _, raw := range messages {
			message, ok := raw.(map[string]any)
			if !ok || message["role"] != "system" {
				break
			}
			prefix = append(prefix, message)
		}
		if len(prefix) > 0 {
			encoded, _ := json.Marshal(prefix)
			shape.sharedPrefixHash = digest(encoded)
		}
	}
	if text := headers.Get("X-InferCrane-Tool-Pause-MS"); text != "" {
		if value, err := strconv.ParseFloat(text, 64); err == nil && value >= 0 && value <= 24*60*60*1000 {
			shape.toolPauseMS = &value
		}
	}
	return shape
}

func (g *Gateway) record(ctx context.Context, id string, route routes.Snapshot, requestModel, operation string, started time.Time, status int, errorType string, streaming bool, observation responseObservation, evidence capacityEvidence, replay replayShape, queueMS *float64, retryCount int, moved failover) {
	if g.Recorder == nil {
		return
	}
	latency := float64(time.Since(started).Microseconds()) / 1000
	var ttft *float64
	if !observation.firstByteAt.IsZero() {
		value := float64(observation.firstByteAt.Sub(started).Microseconds()) / 1000
		ttft = &value
	}
	usage := observation.usage()
	var generationMS *float64
	if streaming && ttft != nil {
		value := latency - *ttft
		if value >= 0 {
			generationMS = &value
		}
	}
	record := domain.InferenceRecord{RequestID: id, TenantID: route.TenantID, DeploymentID: route.DeploymentID, RevisionID: route.RevisionID, TargetID: route.TargetID, LogicalModelID: route.LogicalModelID, EnvironmentID: route.EnvironmentID, EndpointID: route.EndpointID, ServingPlanID: route.ServingPlanID, BindingID: route.BindingID, Provider: route.Provider, Runtime: route.Runtime, ComputeMode: route.ComputeMode, OperationName: operation, RequestModel: requestModel, ResponseModel: usage.model, SemanticConventionSchema: "https://opentelemetry.io/schemas/gen-ai/1.42.0", StartedAt: started, StatusCode: status, LatencyMS: latency, QueueMS: queueMS, TTFTMS: ttft, GenerationMS: generationMS, InputTokens: usage.inputTokens, OutputTokens: usage.outputTokens, CachedInputTokens: usage.cachedInput, Streaming: streaming, RetryCount: retryCount, FallbackReason: moved.reason, FallbackFromBindingID: moved.bindingID, FallbackFromRevisionID: moved.revisionID, ErrorType: errorType, ColdStart: evidence.coldStart, ProviderWorkersAtArrival: evidence.workers, ProviderCapacityObservedAt: evidence.observedAt, SessionIDHash: replay.sessionIDHash, ParentSessionIDHash: replay.parentSessionIDHash, SharedPrefixHash: replay.sharedPrefixHash, ToolPauseMS: replay.toolPauseMS}
	if err := g.Recorder.RecordRequest(ctx, record); err != nil && g.Logger != nil {
		g.Logger.Error("record request", "error", err, "request_id", id)
	}
}

var hopHeaders = map[string]struct{}{"Authorization": {}, "Connection": {}, "Keep-Alive": {}, "Proxy-Authenticate": {}, "Proxy-Authorization": {}, "Te": {}, "Trailer": {}, "Transfer-Encoding": {}, "Upgrade": {}, "Content-Length": {}, "Host": {}}
var copyBuffers = sync.Pool{New: func() any { buffer := make([]byte, 32<<10); return &buffer }}

const observationLimit = 2 << 20

type responseObservation struct {
	firstByteAt time.Time
	body        []byte
}

func (o *responseObservation) observe(body []byte) {
	if len(body) > 0 && o.firstByteAt.IsZero() {
		o.firstByteAt = time.Now()
	}
	remaining := observationLimit - len(o.body)
	if remaining > len(body) {
		remaining = len(body)
	}
	if remaining > 0 {
		o.body = append(o.body, body[:remaining]...)
	}
}

// tokenUsage is the usage a response reported. CachedInputTokens is the part
// of the input the upstream served from its prompt cache; nil when the
// response did not say.
type tokenUsage struct {
	model                                  string
	inputTokens, outputTokens, cachedInput *int
}

type usageFields struct {
	PromptTokens        *int `json:"prompt_tokens"`
	CompletionTokens    *int `json:"completion_tokens"`
	InputTokens         *int `json:"input_tokens"`
	OutputTokens        *int `json:"output_tokens"`
	PromptTokensDetails *struct {
		CachedTokens *int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	InputTokensDetails *struct {
		CachedTokens *int `json:"cached_tokens"`
	} `json:"input_tokens_details"`
}

func (u usageFields) tokens(model string) tokenUsage {
	result := tokenUsage{model: model, inputTokens: u.PromptTokens, outputTokens: u.CompletionTokens}
	if result.inputTokens == nil {
		result.inputTokens = u.InputTokens
	}
	if result.outputTokens == nil {
		result.outputTokens = u.OutputTokens
	}
	if u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens != nil {
		result.cachedInput = u.PromptTokensDetails.CachedTokens
	} else if u.InputTokensDetails != nil {
		result.cachedInput = u.InputTokensDetails.CachedTokens
	}
	if result.cachedInput != nil && (*result.cachedInput < 0 || result.inputTokens == nil || *result.cachedInput > *result.inputTokens) {
		// A cached count that is not part of the reported input is not
		// evidence of anything.
		result.cachedInput = nil
	}
	return result
}

func (o responseObservation) usage() tokenUsage {
	var response struct {
		Model string      `json:"model"`
		Usage usageFields `json:"usage"`
	}
	if json.Unmarshal(o.body, &response) == nil {
		return response.Usage.tokens(response.Model)
	}
	model, usage := "", usageFields{}
	for _, line := range bytes.Split(o.body, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		value := bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
		if bytes.Equal(value, []byte("[DONE]")) {
			continue
		}
		var chunk struct {
			Model string       `json:"model"`
			Usage *usageFields `json:"usage"`
		}
		if json.Unmarshal(value, &chunk) == nil {
			if chunk.Model != "" {
				model = chunk.Model
			}
			if chunk.Usage != nil {
				usage = *chunk.Usage
			}
		}
	}
	return usage.tokens(model)
}

// requestStreamUsage asks an external OpenAI-compatible upstream to report
// token usage on a stream, which it otherwise omits, so a closed API's
// traffic is recorded with tokens like any other. It reports whether the
// usage chunk this adds must be removed again, because the caller did not ask
// for it. A caller that set stream_options itself is left as it asked.
func requestStreamUsage(payload map[string]any, operation string) bool {
	if operation != "chat" && operation != "completions" {
		// The Responses API reports usage on its completed event already.
		return false
	}
	raw, present := payload["stream_options"]
	if !present {
		payload["stream_options"] = map[string]any{"include_usage": true}
		return true
	}
	options, ok := raw.(map[string]any)
	if !ok {
		return false
	}
	if _, asked := options["include_usage"]; asked {
		return false
	}
	options["include_usage"] = true
	return true
}

// addedUsageFilter passes server-sent events through whole and drops the
// usage-only chunk (empty choices, usage set) that requestStreamUsage added,
// so the caller's stream is the one it asked for. An event that grows past
// maxPendingEvent without ending is passed through unchanged.
type addedUsageFilter struct {
	w       io.Writer
	pending []byte
}

const maxPendingEvent = 1 << 20

func (f *addedUsageFilter) Write(p []byte) (int, error) {
	f.pending = append(f.pending, p...)
	for {
		end, size := sseEventEnd(f.pending)
		if end < 0 {
			break
		}
		event := f.pending[:end+size]
		if !isAddedUsageEvent(f.pending[:end]) {
			if _, err := f.w.Write(event); err != nil {
				return 0, err
			}
		}
		f.pending = f.pending[end+size:]
	}
	if len(f.pending) > maxPendingEvent {
		if err := f.flush(); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

// flush writes what is left, such as a final event without its blank line.
func (f *addedUsageFilter) flush() error {
	if len(f.pending) == 0 {
		return nil
	}
	pending := f.pending
	f.pending = nil
	if isAddedUsageEvent(bytes.TrimRight(pending, "\r\n")) {
		return nil
	}
	_, err := f.w.Write(pending)
	return err
}

func sseEventEnd(buffer []byte) (int, int) {
	lf := bytes.Index(buffer, []byte("\n\n"))
	crlf := bytes.Index(buffer, []byte("\r\n\r\n"))
	switch {
	case lf < 0 && crlf < 0:
		return -1, 0
	case crlf >= 0 && (lf < 0 || crlf < lf):
		return crlf, 4
	default:
		return lf, 2
	}
}

func isAddedUsageEvent(event []byte) bool {
	var data []byte
	for _, line := range bytes.Split(event, []byte("\n")) {
		line = bytes.TrimRight(line, "\r")
		if !bytes.HasPrefix(line, []byte("data:")) {
			if len(bytes.TrimSpace(line)) == 0 || bytes.HasPrefix(line, []byte(":")) {
				continue
			}
			// An event with its own type or id is not the usage chunk.
			return false
		}
		data = append(data, bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))...)
	}
	var chunk struct {
		Choices *[]json.RawMessage `json:"choices"`
		Usage   json.RawMessage    `json:"usage"`
	}
	if json.Unmarshal(data, &chunk) != nil || chunk.Choices == nil {
		return false
	}
	return len(*chunk.Choices) == 0 && len(chunk.Usage) > 0 && !bytes.Equal(chunk.Usage, []byte("null"))
}

func copyResponse(w http.ResponseWriter, resp *http.Response, observation *responseObservation, stripAddedUsage bool) error {
	buffer := copyBuffers.Get().(*[]byte)
	defer copyBuffers.Put(buffer)
	streaming := strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream")
	out := io.Writer(w)
	var filter *addedUsageFilter
	if streaming && stripAddedUsage {
		filter = &addedUsageFilter{w: w}
		out = filter
	}
	finish := func() error {
		if filter == nil {
			return nil
		}
		if err := filter.flush(); err != nil {
			return err
		}
		return http.NewResponseController(w).Flush()
	}
	for {
		n, err := resp.Body.Read(*buffer)
		if n > 0 {
			observation.observe((*buffer)[:n])
			if _, writeErr := out.Write((*buffer)[:n]); writeErr != nil {
				return writeErr
			}
			if streaming {
				if flushErr := http.NewResponseController(w).Flush(); flushErr != nil {
					return flushErr
				}
				// Some provider-native OpenAI proxies keep the HTTP body open after
				// the terminal SSE marker. The protocol is complete at [DONE]; do
				// not wait for EOF and misclassify the client's normal exit as a
				// cancellation.
				if hasSSEDone(observation.body) {
					return finish()
				}
			}
		}
		if errors.Is(err, io.EOF) {
			return finish()
		}
		if err != nil {
			_ = finish()
			return err
		}
	}
}

func hasSSEDone(body []byte) bool {
	for _, line := range bytes.Split(body, []byte("\n")) {
		if bytes.Equal(bytes.TrimSpace(line), []byte("data: [DONE]")) {
			return true
		}
	}
	return false
}

func copyHeaders(dst, src http.Header) {
	for key, values := range src {
		if _, skip := hopHeaders[http.CanonicalHeaderKey(key)]; skip {
			continue
		}
		for _, value := range values {
			dst.Add(key, value)
		}
	}
}
func randomID() string {
	return randomHex(16)
}
func randomHex(size int) string {
	b := make([]byte, size)
	if _, err := rand.Read(b); err != nil {
		sum := sha256.Sum256([]byte(fmt.Sprintf("%d", time.Now().UnixNano())))
		return hex.EncodeToString(sum[:size])
	}
	return hex.EncodeToString(b)
}

var validTraceParent = regexp.MustCompile(`^[\da-f]{2}-[\da-f]{32}-[\da-f]{16}-[\da-f]{2}$`)

// WorkspaceSuspendedMessage answers every request from a suspended workspace.
const WorkspaceSuspendedMessage = "This workspace is suspended. Contact InferCrane to restore access."

func openAIError(w http.ResponseWriter, message string, status int, errorType string) {
	openAIErrorCode(w, message, status, errorType, "")
}

// openAIErrorCode writes an OpenAI-style error; an empty code is null.
func openAIErrorCode(w http.ResponseWriter, message string, status int, errorType, code string) {
	var codeValue any
	if code != "" {
		codeValue = code
	}
	writeJSON(w, status, map[string]any{"error": map[string]any{"message": message, "type": errorType, "param": nil, "code": codeValue}})
}
func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
