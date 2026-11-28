package controlapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/domain"
)

type datasetFakeStore struct {
	*fakeStore
	mu    sync.Mutex
	items map[string]domain.Dataset
}

func (s *datasetFakeStore) RecordDataset(_ context.Context, item domain.Dataset) (domain.Dataset, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sum := sha256.Sum256(item.Manifest)
	item.ManifestDigest = "sha256:" + hex.EncodeToString(sum[:])
	key := item.TenantID + "|" + item.ContentDigest
	if stored, ok := s.items[key]; ok {
		if stored.ManifestDigest != item.ManifestDigest {
			return stored, false, domain.ErrConflict
		}
		return stored, false, nil
	}
	item.ID, item.CreatedAt = "ds-1", time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	s.items[key] = item
	return item, true, nil
}

func (s *datasetFakeStore) Dataset(_ context.Context, tenant, digest string) (domain.Dataset, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	item, ok := s.items[tenant+"|"+digest]
	if !ok {
		return domain.Dataset{}, domain.ErrNotFound
	}
	return item, nil
}

func (s *datasetFakeStore) DatasetsForTenant(_ context.Context, tenant string, _ int) ([]domain.Dataset, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []domain.Dataset{}
	for _, item := range s.items {
		if item.TenantID == tenant {
			out = append(out, item)
		}
	}
	return out, nil
}

func (s *datasetFakeStore) DeleteDataset(_ context.Context, tenant, digest string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.items[tenant+"|"+digest]; !ok {
		return domain.ErrNotFound
	}
	delete(s.items, tenant+"|"+digest)
	return nil
}

func datasetCall(t *testing.T, api API, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer secret")
	response := httptest.NewRecorder()
	api.Handler().ServeHTTP(response, request)
	return response
}

const taskDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"

func taskSetManifest(expires string) string {
	return `{"schema":"infercrane.dev/dataset/v1","name":"support-tasks","version":"2026-11-28","kind":"task_set","source":"customer_file","uses":["evaluation"],
		"location":{"kind":"agent-local","uri":"local:support-tasks"},"content_digest":"` + taskDigest + `","records":120,"bytes":40960,
		"license":{"spdx":"LicenseRef-Customer-Owned"},"authorship":{"written_by":"people"},"created_at":"2026-11-28T09:00:00Z","expires_at":"` + expires + `"}`
}

func TestDatasetsAreRegisteredByManifestOnly(t *testing.T) {
	store := &datasetFakeStore{fakeStore: &fakeStore{}, items: map[string]domain.Dataset{}}
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	api := API{Store: store, APIKey: "secret", Now: func() time.Time { return now }}

	created := datasetCall(t, api, http.MethodPost, "/api/v1/datasets", taskSetManifest("2027-02-26T09:00:00Z"))
	if created.Code != http.StatusCreated {
		t.Fatalf("register: %d %s", created.Code, created.Body.String())
	}
	var envelope struct {
		Dataset struct {
			ContentDigest      string          `json:"content_digest"`
			Kind               string          `json:"kind"`
			Records            int             `json:"records"`
			Manifest           json.RawMessage `json:"manifest"`
			Expired            bool            `json:"expired"`
			StoredByInferCrane bool            `json:"stored_by_infercrane"`
		} `json:"dataset"`
		Created bool `json:"created"`
	}
	if err := json.Unmarshal(created.Body.Bytes(), &envelope); err != nil || !envelope.Created || envelope.Dataset.ContentDigest != taskDigest || envelope.Dataset.Kind != "task_set" || envelope.Dataset.Records != 120 || envelope.Dataset.Expired {
		t.Fatalf("created = %s err=%v", created.Body.String(), err)
	}
	stored := store.items["global|"+taskDigest]
	if stored.CreatedBy == "" || stored.ExpiresAt == nil || !stored.ExpiresAt.Equal(time.Date(2027, 2, 26, 9, 0, 0, 0, time.UTC)) {
		t.Fatalf("stored = %+v", stored)
	}

	// The same manifest, spaced differently, is the same registration.
	again := datasetCall(t, api, http.MethodPost, "/api/v1/datasets", strings.ReplaceAll(taskSetManifest("2027-02-26T09:00:00Z"), ",", ", "))
	if again.Code != http.StatusOK || !strings.Contains(again.Body.String(), `"created":false`) {
		t.Fatalf("register again: %d %s", again.Code, again.Body.String())
	}
	if conflict := datasetCall(t, api, http.MethodPost, "/api/v1/datasets", taskSetManifest("2027-01-26T09:00:00Z")); conflict.Code != http.StatusConflict {
		t.Fatalf("another manifest for the same content: %d %s", conflict.Code, conflict.Body.String())
	}

	for name, body := range map[string]string{
		"text in the manifest":  strings.Replace(taskSetManifest("2027-02-26T09:00:00Z"), `"records":120`, `"records":120,"prompts":["My invoice shows two charges."]`, 1),
		"no expiry":             strings.Replace(taskSetManifest("2027-02-26T09:00:00Z"), `,"expires_at":"2027-02-26T09:00:00Z"`, "", 1),
		"kept longer than year": taskSetManifest("2028-02-26T09:00:00Z"),
		"evaluation set trains": strings.Replace(taskSetManifest("2027-02-26T09:00:00Z"), `"uses":["evaluation"]`, `"uses":["training"]`, 1),
		"not json":              "prompts",
	} {
		if response := datasetCall(t, api, http.MethodPost, "/api/v1/datasets", body); response.Code != http.StatusUnprocessableEntity || !strings.Contains(response.Body.String(), "invalid_dataset_manifest") {
			t.Errorf("%s: %d %s", name, response.Code, response.Body.String())
		}
	}
	if huge := datasetCall(t, api, http.MethodPost, "/api/v1/datasets", strings.Repeat(" ", 65<<10)); huge.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("an oversized manifest: %d", huge.Code)
	}

	listed := datasetCall(t, api, http.MethodGet, "/api/v1/datasets", "")
	if listed.Code != http.StatusOK || !strings.Contains(listed.Body.String(), taskDigest) {
		t.Fatalf("list: %d %s", listed.Code, listed.Body.String())
	}
	if bad := datasetCall(t, api, http.MethodGet, "/api/v1/datasets?limit=0", ""); bad.Code != http.StatusBadRequest {
		t.Fatalf("limit 0: %d", bad.Code)
	}
	now = time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)
	if inspected := datasetCall(t, api, http.MethodGet, "/api/v1/datasets/"+taskDigest, ""); inspected.Code != http.StatusOK || !strings.Contains(inspected.Body.String(), `"expired":true`) {
		t.Fatalf("an expired registration says so: %d %s", inspected.Code, inspected.Body.String())
	}
	if invalid := datasetCall(t, api, http.MethodGet, "/api/v1/datasets/support-tasks", ""); invalid.Code != http.StatusBadRequest {
		t.Fatalf("a name instead of a digest: %d", invalid.Code)
	}
	if deleted := datasetCall(t, api, http.MethodDelete, "/api/v1/datasets/"+taskDigest, ""); deleted.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", deleted.Code, deleted.Body.String())
	}
	if missing := datasetCall(t, api, http.MethodDelete, "/api/v1/datasets/"+taskDigest, ""); missing.Code != http.StatusNotFound {
		t.Fatalf("second delete: %d", missing.Code)
	}
	if missing := datasetCall(t, api, http.MethodGet, "/api/v1/datasets/"+taskDigest, ""); missing.Code != http.StatusNotFound {
		t.Fatalf("deleted registration: %d", missing.Code)
	}
	unconfigured := API{Store: &fakeStore{}, APIKey: "secret"}
	if response := datasetCall(t, unconfigured, http.MethodPost, "/api/v1/datasets", taskSetManifest("2027-02-26T09:00:00Z")); response.Code != http.StatusNotImplemented {
		t.Fatalf("no dataset store: %d", response.Code)
	}
	if response := datasetCall(t, unconfigured, http.MethodGet, "/api/v1/datasets", ""); response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"data":[]`) {
		t.Fatalf("no dataset store lists nothing: %d %s", response.Code, response.Body.String())
	}
}
