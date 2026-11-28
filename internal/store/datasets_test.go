package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/domain"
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
