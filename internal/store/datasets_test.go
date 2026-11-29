package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/continualoptimizer"
	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/optimizationcampaign"
	"github.com/infercrane/infercrane/internal/qualitycheck"
)

// A dataset is registered by its manifest under its content digest, per
// tenant, and says whether an eval set with the same content was uploaded.
func TestDatasetsAreRegisteredByManifestPerTenant(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	body := []byte(fmt.Sprintf(`{"schema":"infercrane.dev/quality-eval-set/v1","name":"own-tasks-%d","version":"1","grading":"answer_line","prompts":[{"id":"a","prompt":"6 x 7? Answer:","expected":["42"]},{"id":"b","prompt":"6 x 8? Answer:","expected":["48"]}]}`, time.Now().UnixNano()))
	digest := qualitycheck.Digest(body)
	expires := time.Now().UTC().Add(90 * 24 * time.Hour).Truncate(time.Second)
	manifest := json.RawMessage(`{"schema":"infercrane.dev/dataset/v1","name":"own-tasks","content_digest":"` + digest + `"}`)
	item := domain.Dataset{TenantID: "global", ContentDigest: digest, Name: "own-tasks", Kind: "task_set", Records: 2, Manifest: manifest, CreatedBy: "operator", ExpiresAt: &expires}
	stored, created, err := s.RecordDataset(ctx, item)
	if err != nil || !created || stored.ContentDigest != digest || stored.Records != 2 || stored.CreatedBy != "operator" || stored.ExpiresAt == nil || !stored.ExpiresAt.Equal(expires) || stored.StoredByInferCrane || !strings.HasPrefix(stored.ManifestDigest, "sha256:") {
		t.Fatalf("stored=%+v created=%t err=%v", stored, created, err)
	}
	var decoded map[string]any
	if err = json.Unmarshal(stored.Manifest, &decoded); err != nil || decoded["content_digest"] != digest {
		t.Fatalf("manifest = %s err=%v", stored.Manifest, err)
	}
	again, created, err := s.RecordDataset(ctx, item)
	if err != nil || created || again.ID != stored.ID {
		t.Fatalf("the same manifest again: %+v created=%t err=%v", again, created, err)
	}
	changed := item
	changed.Manifest = json.RawMessage(`{"schema":"infercrane.dev/dataset/v1","name":"own-tasks","content_digest":"` + digest + `","records":3}`)
	if _, _, err = s.RecordDataset(ctx, changed); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("another manifest for the same content: %v", err)
	}
	// The caller's identity digest (the manifest without its dates) decides
	// whether a rebuilt set is the same registration; the first one stays.
	identity := "sha256:" + strings.Repeat("c", 64)
	otherDigest := qualitycheck.Digest([]byte(string(body) + " "))
	first := domain.Dataset{TenantID: "global", ContentDigest: otherDigest, Name: "own-tasks", Kind: "task_set", Records: 2, Manifest: manifest, ManifestDigest: identity, CreatedBy: "operator", ExpiresAt: &expires}
	if registered, created, err := s.RecordDataset(ctx, first); err != nil || !created || registered.ManifestDigest != identity {
		t.Fatalf("with an identity: %+v created=%t err=%v", registered, created, err)
	}
	rebuilt := first
	rebuilt.Manifest = json.RawMessage(`{"schema":"infercrane.dev/dataset/v1","name":"own-tasks","created_at":"2026-11-28T10:00:00Z"}`)
	later := expires.Add(24 * time.Hour)
	rebuilt.ExpiresAt = &later
	if registered, created, err := s.RecordDataset(ctx, rebuilt); err != nil || created || !registered.ExpiresAt.Equal(expires) {
		t.Fatalf("a rebuilt set: %+v created=%t err=%v", registered, created, err)
	}
	if err = s.DeleteDataset(ctx, "global", otherDigest); err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.RecordQualityEvalSet(ctx, "global", "operator", body); err != nil {
		t.Fatal(err)
	}
	uploaded, err := s.Dataset(ctx, "global", digest)
	if err != nil || !uploaded.StoredByInferCrane {
		t.Fatalf("after the upload the registration says InferCrane stores the text: %+v err=%v", uploaded, err)
	}
	listed, err := s.DatasetsForTenant(ctx, "global", 500)
	if err != nil || len(listed) == 0 || !containsDataset(listed, digest) {
		t.Fatalf("listed=%d err=%v", len(listed), err)
	}
	if other, err := s.DatasetsForTenant(ctx, "other-tenant", 10); err != nil || containsDataset(other, digest) {
		t.Fatalf("another tenant listed the dataset: %v", err)
	}
	if _, err = s.Dataset(ctx, "other-tenant", digest); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("another tenant read the dataset: %v", err)
	}
	if err = s.DeleteDataset(ctx, "other-tenant", digest); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("another tenant deleted the dataset: %v", err)
	}
	if _, err = s.Dataset(ctx, "global", digest); err != nil {
		t.Fatalf("after another tenant's delete the registration must remain: %v", err)
	}
	if err = s.DeleteDataset(ctx, "global", digest); err != nil {
		t.Fatal(err)
	}
	if err = s.DeleteDataset(ctx, "global", digest); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("second delete: %v", err)
	}
	if _, _, err = s.RecordDataset(ctx, domain.Dataset{TenantID: "global", Name: "x"}); err == nil {
		t.Fatal("a dataset without its digest was stored")
	}
	_ = s.DeleteQualityEvalSet(ctx, "global", digest)
}

func containsDataset(items []domain.Dataset, digest string) bool {
	for _, item := range items {
		if item.ContentDigest == digest {
			return true
		}
	}
	return false
}

// Deleting a registration with its upload removes both rows in one
// transaction, or neither: a registration without a copy is refused and
// stays, and a digest that is not registered deletes nothing, not even its
// upload.
func TestDeletingADatasetWithItsUploadRemovesBoth(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	set := func() (string, []byte) {
		body := []byte(fmt.Sprintf(`{"schema":"infercrane.dev/quality-eval-set/v1","name":"own-tasks-%d","version":"1","grading":"answer_line","prompts":[{"id":"a","prompt":"6 x 7? Answer:","expected":["42"]}]}`, time.Now().UnixNano()))
		return qualitycheck.Digest(body), body
	}
	register := func(digest string) {
		t.Helper()
		expires := time.Now().UTC().Add(24 * time.Hour).Truncate(time.Second)
		if _, _, err := s.RecordDataset(ctx, domain.Dataset{TenantID: "global", ContentDigest: digest, Name: "own-tasks", Kind: "task_set", Records: 1, Manifest: json.RawMessage(`{"content_digest":"` + digest + `"}`), CreatedBy: "operator", ExpiresAt: &expires}); err != nil {
			t.Fatal(err)
		}
	}
	upload := func(body []byte) {
		t.Helper()
		if _, _, err := s.RecordQualityEvalSet(ctx, "global", "operator", body); err != nil {
			t.Fatal(err)
		}
	}

	stored, body := set()
	register(stored)
	upload(body)
	if registered, err := s.Dataset(ctx, "global", stored); err != nil || !registered.StoredByInferCrane {
		t.Fatalf("before: %+v %v", registered, err)
	}
	if references, err := s.DeleteDatasetWithUpload(ctx, "global", stored); err != nil || references != (domain.DatasetReferences{}) {
		t.Fatalf("delete with the upload: %+v %v", references, err)
	}
	if _, err := s.Dataset(ctx, "global", stored); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("the registration stayed: %v", err)
	}
	if _, err := s.QualityEvalSet(ctx, "global", stored); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("the upload stayed: %v", err)
	}

	alone, _ := set()
	register(alone)
	if _, err := s.DeleteDatasetWithUpload(ctx, "global", alone); !errors.Is(err, domain.ErrDatasetNoUpload) {
		t.Fatalf("a registration without a copy: %v", err)
	}
	if _, err := s.Dataset(ctx, "global", alone); err != nil {
		t.Fatalf("a refused delete removed the registration: %v", err)
	}

	unregistered, unregisteredBody := set()
	upload(unregisteredBody)
	if _, err := s.DeleteDatasetWithUpload(ctx, "global", unregistered); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("an unregistered digest: %v", err)
	}
	if _, err := s.QualityEvalSet(ctx, "global", unregistered); err != nil {
		t.Fatalf("an upload without a registration was deleted: %v", err)
	}
}

// The same set registered and uploaded in two tenants: one tenant's delete
// with the upload removes only its own rows, and deleting it again finds
// nothing. The answer counts what still names the set in that tenant: runs
// awaiting approval, runs in progress, and Stay optimized policies; another
// tenant's run is not counted.
func TestDeletingADatasetWithItsUploadStaysInItsTenantAndCountsWhatNamesIt(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	if err := s.CreateTenant(ctx, "other-tenant", "other"); err != nil {
		t.Fatal(err)
	}
	body := []byte(fmt.Sprintf(`{"schema":"infercrane.dev/quality-eval-set/v1","name":"shared-%d","version":"1","grading":"answer_line","prompts":[{"id":"a","prompt":"6 x 7? Answer:","expected":["42"]}]}`, time.Now().UnixNano()))
	digest := qualitycheck.Digest(body)
	expires := time.Now().UTC().Add(24 * time.Hour).Truncate(time.Second)
	for _, tenant := range []string{"global", "other-tenant"} {
		if _, _, err := s.RecordDataset(ctx, domain.Dataset{TenantID: tenant, ContentDigest: digest, Name: "shared", Kind: "task_set", Records: 1, Manifest: json.RawMessage(`{"content_digest":"` + digest + `"}`), CreatedBy: "operator", ExpiresAt: &expires}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.RecordQualityEvalSet(ctx, tenant, "operator", body); err != nil {
			t.Fatal(err)
		}
	}
	f := newMigrationFixture(t, ctx, s)
	run := func(tenant, key string) domain.OptimizationCampaign {
		t.Helper()
		campaign, _, err := s.CreateOptimizationCampaign(ctx, domain.OptimizationCampaign{TenantID: tenant, IdempotencyKey: key + "-" + f.suffix, InputDigest: strings.Repeat("4", 64), ModelIdentity: "Qwen/Qwen3-0.6B", Objective: "interactive", Source: "fixture", Intent: optimizationcampaign.IntentNewEndpoint, ProposalJSON: `{"schema_version":"infercrane.optimizer.proposal/v1","input":{"quality_eval_set":"` + digest + `"}}`},
			[]domain.OptimizationCandidateRun{{ProposalCandidateID: strings.Repeat("3", 64), Rank: 1, EvidenceState: "unmeasured", DeploymentSpecJSON: `{"name":"qwen"}`, PredictedEvidenceJSON: `{}`, ActualEvidenceJSON: `{}`}})
		if err != nil {
			t.Fatal(err)
		}
		return campaign
	}
	run("global", "awaiting")
	approved := run("global", "approved")
	if _, err := s.ExecContext(ctx, `UPDATE optimization_campaigns SET state=? WHERE id=?`, optimizationcampaign.CampaignRunning, approved.ID); err != nil {
		t.Fatal(err)
	}
	finished := run("global", "finished")
	if _, err := s.ExecContext(ctx, `UPDATE optimization_campaigns SET state=? WHERE id=?`, optimizationcampaign.CampaignQualified, finished.ID); err != nil {
		t.Fatal(err)
	}
	policy := continualoptimizer.DefaultPolicy()
	policy.QualityEvalSet = digest
	if _, err := s.SetContinualOptimizationPolicy(ctx, "global", f.deployment.Name, policy); err != nil {
		t.Fatal(err)
	}

	references, err := s.DeleteDatasetWithUpload(ctx, "global", digest)
	if err != nil || references != (domain.DatasetReferences{RunsAwaitingApproval: 1, RunsInProgress: 1, StayOptimizedPolicies: 1}) {
		t.Fatalf("references %+v err=%v", references, err)
	}
	if registered, err := s.Dataset(ctx, "other-tenant", digest); err != nil || !registered.StoredByInferCrane {
		t.Fatalf("the other tenant's registration or upload went: %+v %v", registered, err)
	}
	if _, err := s.QualityEvalSet(ctx, "other-tenant", digest); err != nil {
		t.Fatalf("the other tenant's upload went: %v", err)
	}
	if _, err := s.DeleteDatasetWithUpload(ctx, "global", digest); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("deleting it again: %v", err)
	}
}
