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

	"github.com/infercrane/infercrane/internal/authz"
	"github.com/infercrane/infercrane/internal/curatedrecipe"
	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/integration"
	"github.com/infercrane/infercrane/internal/optimizationcampaign"
	"github.com/infercrane/infercrane/internal/optimizer"
)

type datasetFakeStore struct {
	*fakeStore
	mu    sync.Mutex
	items map[string]domain.Dataset
	// uploads are the copies uploaded to InferCrane, by tenant and digest.
	uploads map[string]bool
}

func (s *datasetFakeStore) RecordDataset(_ context.Context, item domain.Dataset) (domain.Dataset, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if item.ManifestDigest == "" {
		sum := sha256.Sum256(item.Manifest)
		item.ManifestDigest = "sha256:" + hex.EncodeToString(sum[:])
	}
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

func (s *datasetFakeStore) DeleteDatasetWithUpload(_ context.Context, tenant, digest string) (domain.DatasetReferences, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.items[tenant+"|"+digest]; !ok {
		return domain.DatasetReferences{}, domain.ErrNotFound
	}
	if !s.uploads[tenant+"|"+digest] {
		return domain.DatasetReferences{}, domain.ErrDatasetNoUpload
	}
	delete(s.items, tenant+"|"+digest)
	delete(s.uploads, tenant+"|"+digest)
	return domain.DatasetReferences{RunsAwaitingApproval: 1, RunsInProgress: 2, StayOptimizedPolicies: 1}, nil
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
	return datedTaskSetManifest("2026-11-28T09:00:00Z", expires)
}

func datedTaskSetManifest(created, expires string) string {
	return `{"schema":"infercrane.dev/dataset/v1","name":"support-tasks","version":"2026-11-28","kind":"task_set","source":"customer_file","uses":["evaluation"],
		"location":{"kind":"agent-local","uri":"local:support-tasks"},"content_digest":"` + taskDigest + `","records":120,"bytes":40960,
		"license":{"spdx":"LicenseRef-Customer-Owned"},"authorship":{"written_by":"people"},"created_at":"` + created + `","expires_at":"` + expires + `"}`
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
	// The same set rebuilt an hour later has new dates: it is the first
	// registration, which keeps its expiry.
	rebuilt := datasetCall(t, api, http.MethodPost, "/api/v1/datasets", datedTaskSetManifest("2026-11-28T10:00:00Z", "2027-01-26T10:00:00Z"))
	if rebuilt.Code != http.StatusOK || !strings.Contains(rebuilt.Body.String(), `"created":false`) || !strings.Contains(rebuilt.Body.String(), `"expires_at":"2027-02-26T09:00:00Z"`) {
		t.Fatalf("register a rebuilt set: %d %s", rebuilt.Code, rebuilt.Body.String())
	}
	// --expires-days 365 on a laptop whose clock runs 4 minutes ahead.
	if ahead := datasetCall(t, api, http.MethodPost, "/api/v1/datasets", datedTaskSetManifest("2026-11-28T12:04:00Z", "2027-11-28T12:04:00Z")); ahead.Code != http.StatusOK {
		t.Fatalf("a year from a clock a little ahead: %d %s", ahead.Code, ahead.Body.String())
	}
	moved := strings.Replace(taskSetManifest("2027-02-26T09:00:00Z"), "local:support-tasks", "s3://acme-ml/support-tasks", 1)
	moved = strings.Replace(moved, `"kind":"agent-local"`, `"kind":"customer-bucket"`, 1)
	if conflict := datasetCall(t, api, http.MethodPost, "/api/v1/datasets", moved); conflict.Code != http.StatusConflict {
		t.Fatalf("another manifest for the same content: %d %s", conflict.Code, conflict.Body.String())
	}

	for name, body := range map[string]string{
		"text in the manifest":  strings.Replace(taskSetManifest("2027-02-26T09:00:00Z"), `"records":120`, `"records":120,"prompts":["My invoice shows two charges."]`, 1),
		"no expiry":             strings.Replace(taskSetManifest("2027-02-26T09:00:00Z"), `,"expires_at":"2027-02-26T09:00:00Z"`, "", 1),
		"kept longer than year": taskSetManifest("2028-02-26T09:00:00Z"),
		"evaluation set trains": strings.Replace(taskSetManifest("2027-02-26T09:00:00Z"), `"uses":["evaluation"]`, `"uses":["training"]`, 1),
		"not json":              "prompts",
		// Retention counts from the control plane's clock (12:00 on 28 Nov).
		"made in the future": datedTaskSetManifest("2099-01-01T00:00:00Z", "2099-03-01T00:00:00Z"),
		"already expired":    datedTaskSetManifest("2001-01-01T00:00:00Z", "2001-12-01T00:00:00Z"),
		"text in a bucket path": strings.Replace(strings.Replace(taskSetManifest("2027-02-26T09:00:00Z"), `"kind":"agent-local"`, `"kind":"customer-bucket"`, 1),
			"local:support-tasks", "s3://acme-ml/"+strings.Repeat("TXkgaW52b2ljZSBzaG93cyB0d28gY2hhcmdlcy4", 14)+"/set.json", 1),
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

func TestAViewerReadsOnlyItsTenantsDatasetsAndChangesNone(t *testing.T) {
	viewer := domain.Principal{ID: "viewer-b", TenantID: "tenant-b", Name: "viewer", Role: string(authz.Viewer), Kind: "api_key", Scopes: authz.DefaultScopeNames(authz.Viewer)}
	store := &datasetFakeStore{fakeStore: &fakeStore{principal: viewer}, items: map[string]domain.Dataset{}}
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	api := API{Store: store, Authenticator: store.fakeStore, APIKey: "secret", Now: func() time.Time { return now }}
	if created := datasetCall(t, api, http.MethodPost, "/api/v1/datasets", taskSetManifest("2027-02-26T09:00:00Z")); created.Code != http.StatusCreated {
		t.Fatalf("the admin registers a set in its tenant: %d %s", created.Code, created.Body.String())
	}
	call := func(method, path, body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer viewer-token")
		response := httptest.NewRecorder()
		api.Handler().ServeHTTP(response, request)
		return response
	}
	if response := call(http.MethodPost, "/api/v1/datasets", taskSetManifest("2027-02-26T09:00:00Z")); response.Code != http.StatusForbidden {
		t.Fatalf("a viewer registered a set: %d %s", response.Code, response.Body.String())
	}
	if response := call(http.MethodDelete, "/api/v1/datasets/"+taskDigest, ""); response.Code != http.StatusForbidden {
		t.Fatalf("a viewer deleted a set: %d %s", response.Code, response.Body.String())
	}
	if response := call(http.MethodGet, "/api/v1/datasets", ""); response.Code != http.StatusOK || strings.Contains(response.Body.String(), taskDigest) {
		t.Fatalf("a viewer in another tenant listed it: %d %s", response.Code, response.Body.String())
	}
	if response := call(http.MethodGet, "/api/v1/datasets/"+taskDigest, ""); response.Code != http.StatusNotFound {
		t.Fatalf("a viewer in another tenant read it: %d %s", response.Code, response.Body.String())
	}
	if len(store.items) != 1 {
		t.Fatalf("items = %d", len(store.items))
	}
}

// Deleting a registration with with_upload=true also removes the copy
// uploaded to InferCrane under the same digest, audits both, and says what
// was removed. Asked for a copy that does not exist, it deletes nothing and
// says why. Without the flag the copy stays and the answer is empty. Any
// other value is refused before anything is deleted.
func TestDeletingADatasetCanRemoveItsUploadedCopy(t *testing.T) {
	for name, test := range map[string]struct {
		query         string
		uploaded      bool
		status        int
		body          string
		registered    bool
		uploadRemains bool
		audits        []string
	}{
		"with the upload":         {"?with_upload=true", true, http.StatusOK, `{"removed":{"registration":true,"uploaded_copy":true},"still_referenced_by":{"runs_awaiting_approval":1,"runs_in_progress":2,"stay_optimized_policies":1}}`, false, false, []string{"dataset.delete", "quality_eval_set.delete"}},
		"asked for a missing one": {"?with_upload=true", false, http.StatusConflict, "dataset_upload_not_found", true, false, nil},
		"the default":             {"", true, http.StatusNoContent, "", false, true, []string{"dataset.delete"}},
		"with_upload=false":       {"?with_upload=false", true, http.StatusNoContent, "", false, true, []string{"dataset.delete"}},
		"an unreadable flag":      {"?with_upload=maybe", true, http.StatusUnprocessableEntity, "validation_failed", true, true, nil},
		"one for true":            {"?with_upload=1", true, http.StatusUnprocessableEntity, "validation_failed", true, true, nil},
		"t for true":              {"?with_upload=t", true, http.StatusUnprocessableEntity, "validation_failed", true, true, nil},
		"an empty value":          {"?with_upload=", true, http.StatusUnprocessableEntity, "validation_failed", true, true, nil},
		"twice":                   {"?with_upload=true&with_upload=false", true, http.StatusUnprocessableEntity, "validation_failed", true, true, nil},
	} {
		t.Run(name, func(t *testing.T) {
			store := &datasetFakeStore{fakeStore: &fakeStore{}, items: map[string]domain.Dataset{}, uploads: map[string]bool{"global|" + taskDigest: test.uploaded}}
			now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
			api := API{Store: store, APIKey: "secret", Now: func() time.Time { return now }}
			if created := datasetCall(t, api, http.MethodPost, "/api/v1/datasets", taskSetManifest("2027-02-26T09:00:00Z")); created.Code != http.StatusCreated {
				t.Fatalf("register: %d %s", created.Code, created.Body.String())
			}
			before := len(store.audited)
			response := datasetCall(t, api, http.MethodDelete, "/api/v1/datasets/"+taskDigest+test.query, "")
			_, registered := store.items["global|"+taskDigest]
			if response.Code != test.status || !strings.Contains(response.Body.String(), test.body) || registered != test.registered || store.uploads["global|"+taskDigest] != test.uploadRemains {
				t.Fatalf("status %d (%s), registered %v, upload %v", response.Code, response.Body.String(), registered, store.uploads["global|"+taskDigest])
			}
			var actions []string
			for _, event := range store.audited[before:] {
				actions = append(actions, event.Action)
			}
			if strings.Join(actions, ",") != strings.Join(test.audits, ",") {
				t.Fatalf("audited %v, want %v", actions, test.audits)
			}
		})
	}
}

// registeredSetsCampaignStore is a run store that also reads Data
// registrations.
type registeredSetsCampaignStore struct {
	*fakeOptimizationCampaignStore
	sets map[string]domain.Dataset
}

// CreateOptimizationCampaign answers a key reused for another input with a
// conflict, as the store does.
func (s *registeredSetsCampaignStore) CreateOptimizationCampaign(ctx context.Context, campaign domain.OptimizationCampaign, candidates []domain.OptimizationCandidateRun) (domain.OptimizationCampaign, bool, error) {
	if s.campaign.ID != "" && s.campaign.IdempotencyKey == campaign.IdempotencyKey && s.campaign.InputDigest != campaign.InputDigest {
		return s.campaign, false, domain.ErrConflict
	}
	return s.fakeOptimizationCampaignStore.CreateOptimizationCampaign(ctx, campaign, candidates)
}

func (s *registeredSetsCampaignStore) RetriedOptimizationCampaign(_ context.Context, requested domain.OptimizationCampaign, setups int) (domain.OptimizationCampaign, bool, error) {
	if s.campaign.ID == "" || s.campaign.TenantID != requested.TenantID || s.campaign.IdempotencyKey != requested.IdempotencyKey {
		return domain.OptimizationCampaign{}, false, nil
	}
	if !optimizationcampaign.SameRequest(s.campaign, requested, setups) {
		return s.campaign, false, domain.ErrConflict
	}
	return s.campaign, true, nil
}

func (s *registeredSetsCampaignStore) Dataset(_ context.Context, tenant, digest string) (domain.Dataset, error) {
	item, ok := s.sets[tenant+"|"+digest]
	if !ok {
		return domain.Dataset{}, domain.ErrNotFound
	}
	return item, nil
}

// A registered eval set is checked when a plan or a run names it: past its
// expiry, registered for training only, or, for a run that needs graded
// answers, of a kind that holds none, it is refused with its own code. A
// digest that is not registered is not checked here.
func TestARegisteredEvalSetMustBeKeptForEvaluationAndGradedWhereNeeded(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	past, future := now.Add(-time.Hour), now.Add(30*24*time.Hour)
	digest := func(n int) string { return "sha256:" + strings.Repeat(string(rune('a'+n)), 64) }
	set := func(n int, kind string, uses string, expires *time.Time) domain.Dataset {
		return domain.Dataset{TenantID: "global", ContentDigest: digest(n), Name: "set-" + kind, Kind: kind, Records: 40, ExpiresAt: expires, Manifest: json.RawMessage(`{"kind":"` + kind + `","uses":[` + uses + `]}`)}
	}
	sets := map[string]domain.Dataset{}
	for index, item := range []domain.Dataset{
		set(0, "graded_eval_set", `"evaluation"`, &future),
		set(1, "graded_eval_set", `"evaluation"`, &past),
		set(2, "pairs_set", `"training"`, &future),
		set(3, "prompt_set", `"evaluation"`, &future),
		set(4, "task_set", `"evaluation"`, nil),
		set(5, "graded_eval_set", `"evaluation"`, &now),
	} {
		sets["global|"+digest(index)] = item
	}
	api := API{Store: &registeredSetsCampaignStore{fakeOptimizationCampaignStore: &fakeOptimizationCampaignStore{fakeStore: &fakeStore{}}, sets: sets}, Now: func() time.Time { return now }}
	for name, test := range map[string]struct {
		digest, stored string
		graded         bool
		code           string
	}{
		"a kept graded set":                    {digest(0), digest(0), true, ""},
		"an expired set":                       {digest(1), digest(1), false, "quality_eval_set_expired"},
		"upper case, padded, expired":          {"  " + strings.ToUpper(digest(1)) + " ", digest(1), false, "quality_eval_set_expired"},
		"expiring this instant":                {digest(5), digest(5), false, "quality_eval_set_expired"},
		"a training set":                       {digest(2), digest(2), false, "quality_eval_set_training_only"},
		"held-out prompts for a plain check":   {digest(3), digest(3), false, ""},
		"held-out prompts where graded needed": {digest(3), digest(3), true, "quality_eval_set_not_graded"},
		"a task set without an expiry":         {digest(4), digest(4), true, ""},
		"an upload that is not registered":     {"sha256:" + strings.Repeat("0", 64), "sha256:" + strings.Repeat("0", 64), true, ""},
		"not a digest":                         {"sha256:xyz", "sha256:xyz", false, "invalid_quality_eval_set"},
		"no eval set":                          {"", "", true, ""},
	} {
		value := test.digest
		refusal := api.checkEvalSet(context.Background(), "global", &value, test.graded)
		code := ""
		if refusal != nil {
			code = refusal.Code
		}
		if code != test.code || value != test.stored || (refusal != nil && refusal.Status != http.StatusUnprocessableEntity) {
			t.Errorf("%s: code=%q stored=%q, want %q %q (%+v)", name, code, value, test.code, test.stored, refusal)
		}
	}
	// A second before it expires, the set is kept.
	justBefore := API{Store: api.Store, Now: func() time.Time { return now.Add(-time.Second) }}
	if value := digest(5); justBefore.checkEvalSet(context.Background(), "global", &value, false) != nil {
		t.Fatal("a set a second before its expiry was refused")
	}
	// The expired set's advice says what works: delete the registration first.
	value := digest(1)
	if refusal := api.checkEvalSet(context.Background(), "global", &value, false); refusal == nil || !strings.Contains(refusal.Message, "delete its registration (infercrane data delete "+digest(1)+"), then register it again") {
		t.Fatalf("the expired advice: %+v", refusal)
	}

	// The plan and the run both refuse an expired registered set.
	registry, err := integration.V1Catalog()
	if err != nil {
		t.Fatal(err)
	}
	handler := (API{Store: api.Store, APIKey: "secret", OptimizationCosts: fakeOptimizationCosts{}, Integrations: registry.Snapshot(), Now: func() time.Time { return now }}).Handler()
	plan := httptest.NewRequest(http.MethodPost, "/api/v1/optimization/proposals", strings.NewReader(`{"model_identity":"llama-3.1-8b-instruct","provider":"aws","region":"eu-central-1","gpu":"L40S","objective":"interactive","max_candidates":2,"quality_eval_set":"`+strings.ToUpper(digest(1))+`"}`))
	plan.Header.Set("Authorization", "Bearer secret")
	planned := httptest.NewRecorder()
	handler.ServeHTTP(planned, plan)
	if planned.Code != http.StatusUnprocessableEntity || !strings.Contains(planned.Body.String(), "quality_eval_set_expired") {
		t.Fatalf("a plan naming an expired set: %d %s", planned.Code, planned.Body.String())
	}
	proposal, proposeErr := optimizer.NewCatalogSource(curatedrecipe.All(), registry.Snapshot()).Propose(context.Background(), optimizer.Request{ModelIdentity: "llama-3.1-8b-instruct", Provider: "aws", Region: "eu-central-1", GPU: "L40S", Objective: "interactive", MaxCandidates: 2, QualityEvalSet: digest(1)})
	if proposeErr != nil {
		t.Fatal(proposeErr)
	}
	encoded, _ := json.Marshal(map[string]any{"proposal": proposal})
	run := httptest.NewRequest(http.MethodPost, "/api/v1/optimization/campaigns", strings.NewReader(string(encoded)))
	run.Header.Set("Authorization", "Bearer secret")
	run.Header.Set("Idempotency-Key", "expired-set-run")
	created := httptest.NewRecorder()
	handler.ServeHTTP(created, run)
	if created.Code != http.StatusUnprocessableEntity || !strings.Contains(created.Body.String(), "quality_eval_set_expired") {
		t.Fatalf("a run naming an expired set: %d %s", created.Code, created.Body.String())
	}

	// A run made before its set expired still reads, and a retried create of
	// it returns it: the set is checked once, when a run is made.
	earlier := (API{Store: api.Store, APIKey: "secret", OptimizationCosts: fakeOptimizationCosts{}, Integrations: registry.Snapshot(), Now: func() time.Time { return past.Add(-time.Hour) }}).Handler()
	first := httptest.NewRequest(http.MethodPost, "/api/v1/optimization/campaigns", strings.NewReader(string(encoded)))
	first.Header.Set("Authorization", "Bearer secret")
	first.Header.Set("Idempotency-Key", "made-before-it-expired")
	made := httptest.NewRecorder()
	earlier.ServeHTTP(made, first)
	if made.Code != http.StatusCreated || !strings.Contains(made.Body.String(), `"id":"campaign-1"`) {
		t.Fatalf("the run made before its set expired: %d %s", made.Code, made.Body.String())
	}
	read := httptest.NewRequest(http.MethodGet, "/api/v1/optimization/campaigns/campaign-1", nil)
	read.Header.Set("Authorization", "Bearer secret")
	shown := httptest.NewRecorder()
	handler.ServeHTTP(shown, read)
	if shown.Code != http.StatusOK || !strings.Contains(shown.Body.String(), `"id":"campaign-1"`) {
		t.Fatalf("reading a run whose set expired since: %d %s", shown.Code, shown.Body.String())
	}
	retry := httptest.NewRequest(http.MethodPost, "/api/v1/optimization/campaigns", strings.NewReader(string(encoded)))
	retry.Header.Set("Authorization", "Bearer secret")
	retry.Header.Set("Idempotency-Key", "made-before-it-expired")
	retried := httptest.NewRecorder()
	handler.ServeHTTP(retried, retry)
	if retried.Code != http.StatusOK || !strings.Contains(retried.Body.String(), `"id":"campaign-1"`) || !strings.Contains(retried.Body.String(), `"created":false`) {
		t.Fatalf("a retried create of a run whose set expired since: %d %s", retried.Code, retried.Body.String())
	}
	// The same key with another input is not a retry: it never returns the
	// old run.
	other, otherErr := optimizer.NewCatalogSource(curatedrecipe.All(), registry.Snapshot()).Propose(context.Background(), optimizer.Request{ModelIdentity: "llama-3.1-8b-instruct", Provider: "aws", Region: "eu-central-1", GPU: "L40S", Objective: "interactive", MaxCandidates: 1, QualityEvalSet: digest(0)})
	if otherErr != nil {
		t.Fatal(otherErr)
	}
	otherBody, _ := json.Marshal(map[string]any{"proposal": other})
	reuse := httptest.NewRequest(http.MethodPost, "/api/v1/optimization/campaigns", strings.NewReader(string(otherBody)))
	reuse.Header.Set("Authorization", "Bearer secret")
	reuse.Header.Set("Idempotency-Key", "made-before-it-expired")
	reused := httptest.NewRecorder()
	handler.ServeHTTP(reused, reuse)
	if reused.Code != http.StatusConflict || !strings.Contains(reused.Body.String(), "idempotency_conflict") || strings.Contains(reused.Body.String(), `"id":"campaign-1"`) {
		t.Fatalf("the key reused for another input: %d %s", reused.Code, reused.Body.String())
	}
	// The same key, input and setup IDs with one setup's content edited is
	// not a retry either: the whole proposal counts, as in the store.
	edited := proposal
	edited.Candidates = append([]optimizer.Candidate(nil), proposal.Candidates...)
	edited.Candidates[0].Deployment.Scaling.MaxReplicas++
	editedBody, _ := json.Marshal(map[string]any{"proposal": edited})
	tampered := httptest.NewRequest(http.MethodPost, "/api/v1/optimization/campaigns", strings.NewReader(string(editedBody)))
	tampered.Header.Set("Authorization", "Bearer secret")
	tampered.Header.Set("Idempotency-Key", "made-before-it-expired")
	conflicted := httptest.NewRecorder()
	handler.ServeHTTP(conflicted, tampered)
	if conflicted.Code != http.StatusConflict || !strings.Contains(conflicted.Body.String(), "idempotency_conflict") {
		t.Fatalf("a setup edited under the same key and IDs: %d %s", conflicted.Code, conflicted.Body.String())
	}
}
