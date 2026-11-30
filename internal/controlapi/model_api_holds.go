package controlapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/modelapirouting"
)

type modelAPIUsageHoldStore interface {
	OperatorModelAPIUsageHolds(context.Context, string, time.Time, int) ([]modelapirouting.UsageHold, error)
	OperatorModelAPIUsageReservation(context.Context, string, string) (modelapirouting.UsageHold, error)
	ResolveOperatorModelAPIUsageHold(context.Context, string, string, string, modelapirouting.HoldResolution) (modelapirouting.Reservation, error)
}

func (a API) modelAPIUsageHolds(w http.ResponseWriter, r *http.Request) (modelAPIUsageHoldStore, domain.Principal, bool) {
	operatorStore, actor, ok := a.modelAPIOperator(w, r)
	if !ok {
		return nil, domain.Principal{}, false
	}
	store, ok := operatorStore.(modelAPIUsageHoldStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "Model API hold storage is unavailable")
		return nil, domain.Principal{}, false
	}
	return store, actor, true
}

// listModelAPIUsageHolds lists hosted requests that still hold customer
// balance, for the operator workspace only.
func (a API) listModelAPIUsageHolds(w http.ResponseWriter, r *http.Request) {
	store, actor, ok := a.modelAPIUsageHolds(w, r)
	if !ok {
		return
	}
	olderThan, ok := boundedQueryInt(w, r, "older_than_minutes", 0, 0, 525_600)
	if !ok {
		return
	}
	limit, ok := boundedQueryInt(w, r, "limit", 100, 1, 500)
	if !ok {
		return
	}
	holds, err := store.OperatorModelAPIUsageHolds(r.Context(), actor.TenantID, time.Now().UTC().Add(-time.Duration(olderThan)*time.Minute), limit)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "hold_lookup_failed", "open holds could not be read")
		return
	}
	data := make([]map[string]any, 0, len(holds))
	for _, hold := range holds {
		data = append(data, modelAPIUsageHoldJSON(hold.Reservation, hold.HasEvidence))
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data, "older_than_minutes": olderThan})
}

// resolveModelAPIUsageHold releases or settles one open hold. It is the
// operator's way to end a hold before its automatic expiry; every call is
// audited in the customer's workspace.
func (a API) resolveModelAPIUsageHold(w http.ResponseWriter, r *http.Request) {
	store, actor, ok := a.modelAPIUsageHolds(w, r)
	if !ok {
		return
	}
	var request struct {
		Action            string `json:"action"`
		Reason            string `json:"reason"`
		InputTokens       *int   `json:"input_tokens"`
		CachedInputTokens *int   `json:"cached_input_tokens"`
		OutputTokens      *int   `json:"output_tokens"`
	}
	if !decodeMutationBody(w, r, &request) {
		return
	}
	decision := modelapirouting.HoldResolution{
		Action: strings.TrimSpace(request.Action), Reason: strings.TrimSpace(request.Reason),
		InputTokens: request.InputTokens, CachedInputTokens: request.CachedInputTokens, OutputTokens: request.OutputTokens,
	}
	if decision.Action != modelapirouting.HoldActionRelease && decision.Action != modelapirouting.HoldActionSettle {
		writeError(w, http.StatusUnprocessableEntity, "validation_failed", "action must be release or settle")
		return
	}
	if decision.Reason == "" || len(decision.Reason) > 400 {
		writeError(w, http.StatusUnprocessableEntity, "validation_failed", "reason is required, at most 400 characters")
		return
	}
	for _, value := range []*int{decision.InputTokens, decision.CachedInputTokens, decision.OutputTokens} {
		if value != nil && *value < 0 {
			writeError(w, http.StatusUnprocessableEntity, "validation_failed", "token counts cannot be negative")
			return
		}
	}
	if decision.Action == modelapirouting.HoldActionSettle && (decision.InputTokens == nil || decision.OutputTokens == nil) {
		writeError(w, http.StatusUnprocessableEntity, "validation_failed", "settle needs input_tokens and output_tokens")
		return
	}
	if decision.Action == modelapirouting.HoldActionRelease && (decision.InputTokens != nil || decision.CachedInputTokens != nil || decision.OutputTokens != nil) {
		writeError(w, http.StatusUnprocessableEntity, "validation_failed", "release takes no token counts")
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	before, err := store.OperatorModelAPIUsageReservation(r.Context(), actor.TenantID, id)
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "no hosted hold with that id belongs to this operator")
		return
	}
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "hold_lookup_failed", "the hold could not be read")
		return
	}
	after, err := store.ResolveOperatorModelAPIUsageHold(r.Context(), actor.TenantID, actor.ID, id, decision)
	outcome := "accepted"
	if err != nil {
		outcome = "refused"
	}
	payload, _ := json.Marshal(map[string]any{"action": decision.Action, "reason": decision.Reason, "previous_state": before.State, "state": after.State, "reserved_microusd": before.ReservedMicrousd, "actual_microusd": after.ActualMicrousd, "operator_workspace": actor.TenantID})
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: before.TenantID, Actor: actor.Name, Action: "model_api_usage.hold_" + decision.Action, ResourceType: "model_api_usage_reservation", ResourceName: id, Outcome: outcome, Payload: string(payload)})
	slog.Default().Warn("hosted model API hold resolved by operator", "action", decision.Action, "outcome", outcome, "workspace", before.TenantID, "request_id", before.RequestID, "reservation_id", id, "previous_state", before.State, "actor", actor.Name)
	if errors.Is(err, domain.ErrConflict) {
		writeError(w, http.StatusConflict, "hold_conflict", err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "hold_resolution_rejected", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": modelAPIUsageHoldJSON(after, false)})
}

func modelAPIUsageHoldJSON(row modelapirouting.Reservation, hasEvidence bool) map[string]any {
	out := map[string]any{
		"id": row.ID, "request_id": row.RequestID, "customer_tenant_id": row.TenantID, "product_id": row.ProductID,
		"supplier": row.Supplier, "state": row.State, "resolution": row.Resolution, "reserved_microusd": row.ReservedMicrousd,
		"has_evidence": hasEvidence, "created_at": row.CreatedAt, "updated_at": row.UpdatedAt,
	}
	if row.State == "settled" {
		out["actual_microusd"] = row.ActualMicrousd
	}
	if row.InputTokens != nil {
		out["input_tokens"] = *row.InputTokens
	}
	if row.OutputTokens != nil {
		out["output_tokens"] = *row.OutputTokens
	}
	if row.TransmittedAt != nil {
		out["transmitted_at"] = *row.TransmittedAt
	}
	if row.ResponseStartedAt != nil {
		out["response_started_at"] = *row.ResponseStartedAt
	}
	return out
}

func boundedQueryInt(w http.ResponseWriter, r *http.Request, name string, fallback, minimum, maximum int) (int, bool) {
	raw := strings.TrimSpace(r.URL.Query().Get(name))
	if raw == "" {
		return fallback, true
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < minimum || value > maximum {
		writeError(w, http.StatusUnprocessableEntity, "validation_failed", name+" must be an integer from "+strconv.Itoa(minimum)+" to "+strconv.Itoa(maximum))
		return 0, false
	}
	return value, true
}
