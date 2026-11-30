package controlapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/infercrane/infercrane/internal/domain"
)

type workspaceSuspensionStore interface {
	SuspendWorkspace(context.Context, string, string, string, time.Time) (domain.WorkspaceSuspension, bool, error)
	LiftWorkspaceSuspension(context.Context, string) (bool, error)
	WorkspaceSuspensions(context.Context) ([]domain.WorkspaceSuspension, error)
}

// workspaceSuspensionOperator admits only the bootstrap administrator, the
// same authority that posts operator credits.
func (a API) workspaceSuspensionOperator(w http.ResponseWriter, r *http.Request) (workspaceSuspensionStore, domain.Principal, bool) {
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	if actor.ID != "bootstrap" {
		writeError(w, http.StatusForbidden, "forbidden", "only the bootstrap administrator can suspend workspaces")
		return nil, domain.Principal{}, false
	}
	store, ok := a.Store.(workspaceSuspensionStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "workspace suspension storage is unavailable")
		return nil, domain.Principal{}, false
	}
	return store, actor, true
}

func (a API) listWorkspaceSuspensions(w http.ResponseWriter, r *http.Request) {
	store, _, ok := a.workspaceSuspensionOperator(w, r)
	if !ok {
		return
	}
	items, err := store.WorkspaceSuspensions(r.Context())
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "suspension_lookup_failed", "suspended workspaces could not be read")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": items})
}

// suspendWorkspace blocks a workspace's API keys, dashboard sessions, and
// model calls until the suspension is lifted. Requests already running are
// not cut.
func (a API) suspendWorkspace(w http.ResponseWriter, r *http.Request) {
	store, actor, ok := a.workspaceSuspensionOperator(w, r)
	if !ok {
		return
	}
	tenant, reason, ok := a.suspensionRequest(w, r)
	if !ok {
		return
	}
	if tenant == "global" || tenant == actor.TenantID || (a.ModelAPIOperatorTenantID != "" && tenant == a.ModelAPIOperatorTenantID) {
		writeError(w, http.StatusUnprocessableEntity, "validation_failed", "the operator's own workspace cannot be suspended")
		return
	}
	item, created, err := store.SuspendWorkspace(r.Context(), tenant, reason, actor.Name, time.Now().UTC())
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "workspace was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "suspension_failed", "the workspace could not be suspended")
		return
	}
	refreshErr := a.refreshSuspensions(r.Context())
	a.auditSuspension(r.Context(), actor, tenant, "workspace.suspend", reason, created)
	status := http.StatusCreated
	if !created {
		status = http.StatusOK
	}
	writeJSON(w, status, map[string]any{"data": item, "created": created, "in_effect": refreshErr == nil})
}

func (a API) liftWorkspaceSuspension(w http.ResponseWriter, r *http.Request) {
	store, actor, ok := a.workspaceSuspensionOperator(w, r)
	if !ok {
		return
	}
	tenant, reason, ok := a.suspensionRequest(w, r)
	if !ok {
		return
	}
	removed, err := store.LiftWorkspaceSuspension(r.Context(), tenant)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "suspension_failed", "the suspension could not be lifted")
		return
	}
	refreshErr := a.refreshSuspensions(r.Context())
	a.auditSuspension(r.Context(), actor, tenant, "workspace.suspension_lift", reason, removed)
	writeJSON(w, http.StatusOK, map[string]any{"workspace_id": tenant, "lifted": removed, "in_effect": refreshErr == nil})
}

func (a API) suspensionRequest(w http.ResponseWriter, r *http.Request) (string, string, bool) {
	var request struct {
		Reason string `json:"reason"`
	}
	if !decodeMutationBody(w, r, &request) {
		return "", "", false
	}
	tenant, reason := strings.TrimSpace(r.PathValue("id")), strings.TrimSpace(request.Reason)
	if tenant == "" || reason == "" || len(reason) > 400 {
		writeError(w, http.StatusUnprocessableEntity, "validation_failed", "workspace id and a reason of at most 400 characters are required")
		return "", "", false
	}
	return tenant, reason, true
}

func (a API) refreshSuspensions(ctx context.Context) error {
	if a.SuspensionRefresh == nil {
		return nil
	}
	refreshContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return a.SuspensionRefresh(refreshContext)
}

func (a API) auditSuspension(ctx context.Context, actor domain.Principal, tenant, action, reason string, changed bool) {
	payload, _ := json.Marshal(map[string]any{"reason": reason, "changed": changed})
	_ = a.Store.Audit(context.WithoutCancel(ctx), domain.AuditEvent{TenantID: tenant, Actor: actor.Name, Action: action, ResourceType: "workspace", ResourceName: tenant, Outcome: "accepted", Payload: string(payload)})
	slog.Default().Warn("workspace suspension changed", "action", action, "workspace", tenant, "changed", changed, "actor", actor.Name)
}
