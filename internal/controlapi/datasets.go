package controlapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/infercrane/infercrane/internal/dataset"
	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/optimizationcampaign"
	"github.com/infercrane/infercrane/internal/optimizer"
	"github.com/infercrane/infercrane/internal/qualitycheck"
)

// datasetStore keeps the Data area's registrations: manifests, never text.
type datasetStore interface {
	RecordDataset(context.Context, domain.Dataset) (domain.Dataset, bool, error)
	Dataset(context.Context, string, string) (domain.Dataset, error)
	DatasetsForTenant(context.Context, string, int) ([]domain.Dataset, error)
	DeleteDataset(context.Context, string, string) error
	DeleteDatasetWithUpload(context.Context, string, string) (domain.DatasetReferences, error)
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
	manifest, err := dataset.DecodeManifest(raw)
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
// they live, by the customer. With with_upload=true the copy uploaded to
// InferCrane under the same digest goes too, in the same transaction, and the
// response says what was removed; a set without an uploaded copy is refused
// and nothing is deleted.
func (a API) deleteDataset(w http.ResponseWriter, r *http.Request) {
	store, digest, ok := a.datasetRequest(w, r)
	if !ok {
		return
	}
	withUpload := false
	if values, present := r.URL.Query()["with_upload"]; present {
		if len(values) != 1 || (values[0] != "true" && values[0] != "false") {
			writeError(w, http.StatusUnprocessableEntity, "validation_failed", "with_upload must be true or false")
			return
		}
		withUpload = values[0] == "true"
	}
	actor := r.Context().Value(identityKey{}).(domain.Principal)
	var err error
	var references domain.DatasetReferences
	if withUpload {
		references, err = store.DeleteDatasetWithUpload(r.Context(), actor.TenantID, digest)
	} else {
		err = store.DeleteDataset(r.Context(), actor.TenantID, digest)
	}
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "dataset was not found")
		return
	}
	if errors.Is(err, domain.ErrDatasetNoUpload) {
		writeError(w, http.StatusConflict, "dataset_upload_not_found", "this set has no copy uploaded to InferCrane, so nothing was deleted; delete the registration without with_upload")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "dataset could not be deleted")
		return
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "dataset.delete", ResourceType: "dataset", ResourceName: digest, Outcome: "succeeded"})
	if !withUpload {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	_ = a.Store.Audit(context.WithoutCancel(r.Context()), domain.AuditEvent{TenantID: actor.TenantID, Actor: actor.Name, Action: "quality_eval_set.delete", ResourceType: "quality_eval_set", ResourceName: digest, Outcome: "succeeded"})
	writeJSON(w, http.StatusOK, map[string]any{"removed": map[string]any{"registration": true, "uploaded_copy": true}, "still_referenced_by": references})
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

// registeredDatasetReader reads one registration from the Data area.
type registeredDatasetReader interface {
	Dataset(context.Context, string, string) (domain.Dataset, error)
}

// evalSetRefusal is why a plan or run may not name its eval set.
type evalSetRefusal struct {
	Status        int
	Code, Message string
}

// checkEvalSet is the one check of the eval set a plan or run names, made
// wherever one is built: the plan API, the run API, and Stay optimized's
// planner (whose run is made from the checked plan). It normalises the
// digest in place (trimmed, lower case), so what is checked is what is
// stored and later looked up, and refuses an invalid one. When the digest is
// registered in the Data area it refuses a set past its expiry, a set
// registered for training only (a set that trains a model never proves it),
// and, for a run that needs graded answers (a migration or a model change),
// a set whose kind holds none. A digest that is not registered is checked by
// its upload alone, when the run's quality step reads it.
func (a API) checkEvalSet(ctx context.Context, tenant string, digest *string, needsGraded bool) *evalSetRefusal {
	*digest = strings.ToLower(strings.TrimSpace(*digest))
	if *digest == "" {
		return nil
	}
	if !qualitycheck.ValidDigest(*digest) {
		return &evalSetRefusal{http.StatusUnprocessableEntity, "invalid_quality_eval_set", "quality_eval_set must be sha256:<64 hex characters>"}
	}
	reader, ok := a.Store.(registeredDatasetReader)
	if !ok {
		return nil
	}
	item, err := reader.Dataset(ctx, tenant, *digest)
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	if err != nil {
		return &evalSetRefusal{http.StatusInternalServerError, "internal", "the eval set's registration could not be read"}
	}
	if item.ExpiresAt != nil && !item.ExpiresAt.After(a.now()) {
		// A registration keeps its first manifest and expiry, so registering
		// again alone changes nothing: the registration goes first.
		return &evalSetRefusal{http.StatusUnprocessableEntity, "quality_eval_set_expired", fmt.Sprintf("the registered set %s expired on %s: delete its registration (infercrane data delete %s), then register it again with a new expiry, or name another set", item.Name, item.ExpiresAt.UTC().Format("2 January 2006 15:04 UTC"), item.ContentDigest)}
	}
	var manifest dataset.Manifest
	if json.Unmarshal(item.Manifest, &manifest) == nil && len(manifest.Uses) > 0 && !slices.Contains(manifest.Uses, dataset.UseEvaluation) {
		return &evalSetRefusal{http.StatusUnprocessableEntity, "quality_eval_set_training_only", fmt.Sprintf("the registered set %s is registered for training only; a set that trains a model never proves it: name an evaluation set", item.Name)}
	}
	if needsGraded && item.Kind != string(dataset.KindGraded) && item.Kind != string(dataset.KindTask) {
		return &evalSetRefusal{http.StatusUnprocessableEntity, "quality_eval_set_not_graded", fmt.Sprintf("the registered set %s is a %s, which holds no graded answers; a migration or a model change needs a graded eval set or a task set", item.Name, item.Kind)}
	}
	return nil
}

// writeEvalSetRefusal writes a refusal; it reports whether the request may
// go on.
func writeEvalSetRefusal(w http.ResponseWriter, refusal *evalSetRefusal) bool {
	if refusal == nil {
		return true
	}
	writeError(w, refusal.Status, refusal.Code, refusal.Message)
	return false
}

// retriedCampaignStore answers whether an idempotency key already made this
// run, by the store's own rule (optimizationcampaign.SameRequest).
type retriedCampaignStore interface {
	RetriedOptimizationCampaign(context.Context, domain.OptimizationCampaign, int) (domain.OptimizationCampaign, bool, error)
}

// retriedCampaign asks the store whether requested, built by campaignRecord
// as the create stores it, is a retry of the run its idempotency key made.
// The store decides by the create's own rule (optimizationcampaign.
// SameRequest): found for the same request, domain.ErrConflict for another.
func (a API) retriedCampaign(ctx context.Context, requested domain.OptimizationCampaign, setups int) (domain.OptimizationCampaign, bool, error) {
	store, ok := a.Store.(retriedCampaignStore)
	if !ok {
		return domain.OptimizationCampaign{}, false, nil
	}
	return store.RetriedOptimizationCampaign(ctx, requested, setups)
}

// campaignRecord is the run a create stores, and the request a retry is
// compared with: the one place it is built.
func campaignRecord(tenant, key string, proposal optimizer.Proposal, proposalJSON []byte, intent, targetDeployment, targetEndpoint, agentID, baselineKind string) domain.OptimizationCampaign {
	if intent == "" {
		intent = optimizationcampaign.IntentNewEndpoint
	}
	return domain.OptimizationCampaign{TenantID: tenant, IdempotencyKey: key, InputDigest: proposal.InputDigest, ModelIdentity: proposal.Input.ModelIdentity, Objective: proposal.Input.Objective, Source: proposal.AlgorithmVersion, Intent: intent,
		TargetDeployment: strings.TrimSpace(targetDeployment), TargetEndpoint: strings.TrimSpace(targetEndpoint), AgentID: agentID, ProposalJSON: string(proposalJSON), MigrationBaselineKind: baselineKind}
}
