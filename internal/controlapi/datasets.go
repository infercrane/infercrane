package controlapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/infercrane/infercrane/internal/dataset"
	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/licensereview"
	"github.com/infercrane/infercrane/internal/qualitycheck"
)

// datasetStore keeps the Data area's registrations: manifests, never text.
type datasetStore interface {
	RecordDataset(context.Context, domain.Dataset) (domain.Dataset, bool, error)
	Dataset(context.Context, string, string) (domain.Dataset, error)
	DatasetsForTenant(context.Context, string, int) ([]domain.Dataset, error)
	DeleteDataset(context.Context, string, string) error
}

func datasetResponse(item domain.Dataset, now func() time.Time) map[string]any {
	view := map[string]any{
		"content_digest": item.ContentDigest, "name": item.Name, "kind": item.Kind, "records": item.Records,
		"manifest": item.Manifest, "registered_at": item.CreatedAt, "expired": false, "stored_by_infercrane": item.StoredByInferCrane,
	}
	if item.ExpiresAt != nil {
		view["expires_at"] = *item.ExpiresAt
		view["expired"] = !item.ExpiresAt.After(now())
	}
	return view
}

// registerDataset registers an evaluation or training set by its manifest.
// The manifest names where the set lives and holds no text; the set itself
// stays where the customer keeps it.
func (a API) registerDataset(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(datasetStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "dataset registration is not configured on this control plane")
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, dataset.MaxManifestBytes))
	if err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, "dataset_manifest_too_large", "a dataset manifest is at most 64 KiB")
		return
	}
	manifest, err := dataset.DecodeManifest(raw, licensereview.Default())
	if err == nil {
		// Retention counts from the control plane's clock, not from the
		// creation time the manifest states.
		err = manifest.CheckRegistration(a.now())
	}
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "invalid_dataset_manifest", err.Error())
		return
	}
	canonical, err := json.Marshal(manifest)
	identity, identityErr := manifest.Identity()
	if err != nil || identityErr != nil {
		writeError(w, http.StatusInternalServerError, "internal", "the dataset manifest could not be stored")
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	item := domain.Dataset{TenantID: actor.TenantID, ContentDigest: manifest.ContentDigest, Name: manifest.Name, Kind: string(manifest.Kind), Records: manifest.Records, Manifest: canonical, ManifestDigest: identity, CreatedBy: actor.Name}
	if !manifest.ExpiresAt.IsZero() {
		expires := manifest.ExpiresAt.UTC()
		item.ExpiresAt = &expires
	}
	saved, created, err := store.RecordDataset(r.Context(), item)
	if errors.Is(err, domain.ErrConflict) {
		writeError(w, http.StatusConflict, "dataset_conflict", "this content is already registered with another manifest; delete that registration first")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "the dataset could not be registered")
		return
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "dataset.register", ResourceType: "dataset", ResourceName: saved.ContentDigest, Outcome: "succeeded"})
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, map[string]any{"dataset": datasetResponse(saved, a.now), "created": created})
}

func (a API) datasets(w http.ResponseWriter, r *http.Request) {
	store, ok := a.Store.(datasetStore)
	if !ok {
		writeJSON(w, http.StatusOK, map[string]any{"data": []any{}})
		return
	}
	limit := 200
	if value := r.URL.Query().Get("limit"); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed < 1 || parsed > 500 {
			writeError(w, http.StatusBadRequest, "invalid_query", "limit must be between 1 and 500")
			return
		}
		limit = parsed
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	items, err := store.DatasetsForTenant(r.Context(), actor.TenantID, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "datasets could not be listed")
		return
	}
	views := make([]map[string]any, 0, len(items))
	for _, item := range items {
		views = append(views, datasetResponse(item, a.now))
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": views})
}

func (a API) dataset(w http.ResponseWriter, r *http.Request) {
	store, digest, ok := a.datasetRequest(w, r)
	if !ok {
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	item, err := store.Dataset(r.Context(), actor.TenantID, digest)
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "dataset was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "dataset could not be loaded")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"dataset": datasetResponse(item, a.now)})
}

// deleteDataset removes a registration. The set's files are deleted where
// they live, by the customer.
func (a API) deleteDataset(w http.ResponseWriter, r *http.Request) {
	store, digest, ok := a.datasetRequest(w, r)
	if !ok {
		return
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	err := store.DeleteDataset(r.Context(), actor.TenantID, digest)
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "dataset was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "dataset could not be deleted")
		return
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "dataset.delete", ResourceType: "dataset", ResourceName: digest, Outcome: "succeeded"})
	w.WriteHeader(http.StatusNoContent)
}

func (a API) datasetRequest(w http.ResponseWriter, r *http.Request) (datasetStore, string, bool) {
	store, ok := a.Store.(datasetStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "capability_unavailable", "dataset registration is not configured on this control plane")
		return nil, "", false
	}
	digest := strings.TrimSpace(r.PathValue("digest"))
	if !qualitycheck.ValidDigest(digest) {
		writeError(w, http.StatusBadRequest, "invalid_digest", "dataset digest must be sha256:<64 lowercase hex characters>")
		return nil, "", false
	}
	return store, digest, true
}
