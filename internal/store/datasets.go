package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"

	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/optimizationcampaign"
)

const datasetColumns = `d.id,d.tenant_id,d.content_digest,d.name,d.kind,d.records,d.manifest_json,d.manifest_digest,d.expires_at,d.created_by,d.created_at,
	EXISTS(SELECT 1 FROM quality_eval_sets q WHERE q.tenant_id=d.tenant_id AND q.digest=d.content_digest)`

// RecordDataset registers a set by its validated manifest. ManifestDigest,
// when the caller sets it, is the manifest's identity without its dates
// (dataset.Manifest.Identity); otherwise it is the manifest's sha256.
// Registering the same manifest again returns the existing record; a
// different manifest for the same content is a conflict.
func (s *Store) RecordDataset(ctx context.Context, item domain.Dataset) (domain.Dataset, bool, error) {
	if item.TenantID == "" {
		item.TenantID = "global"
	}
	if item.ContentDigest == "" || item.Name == "" || item.Kind == "" || item.Records < 1 || len(item.Manifest) == 0 {
		return domain.Dataset{}, false, errors.New("a dataset needs its content digest, name, kind, records, and manifest")
	}
	if item.ManifestDigest == "" {
		sum := sha256.Sum256(item.Manifest)
		item.ManifestDigest = "sha256:" + hex.EncodeToString(sum[:])
	}
	id, err := newID()
	if err != nil {
		return domain.Dataset{}, false, err
	}
	result, err := s.ExecContext(ctx, `INSERT INTO datasets(id,tenant_id,content_digest,name,kind,records,manifest_json,manifest_digest,expires_at,created_by,created_at) VALUES(?,?,?,?,?,?,?::jsonb,?,?,?,?) ON CONFLICT(tenant_id,content_digest) DO NOTHING`,
		id, item.TenantID, item.ContentDigest, item.Name, item.Kind, item.Records, string(item.Manifest), item.ManifestDigest, nullableTime(item.ExpiresAt), item.CreatedBy, now())
	if err != nil {
		return domain.Dataset{}, false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return domain.Dataset{}, false, err
	}
	stored, err := s.Dataset(ctx, item.TenantID, item.ContentDigest)
	if err != nil {
		return domain.Dataset{}, false, err
	}
	if affected == 0 && stored.ManifestDigest != item.ManifestDigest {
		return stored, false, domain.ErrConflict
	}
	return stored, affected == 1, nil
}

// Dataset returns one tenant's registered set.
func (s *Store) Dataset(ctx context.Context, tenant, digest string) (domain.Dataset, error) {
	if tenant == "" {
		tenant = "global"
	}
	return scanDataset(s.QueryRowContext(ctx, `SELECT `+datasetColumns+` FROM datasets d WHERE d.tenant_id=? AND d.content_digest=?`, tenant, digest))
}

// DatasetsForTenant lists a tenant's registered sets, newest first.
func (s *Store) DatasetsForTenant(ctx context.Context, tenant string, limit int) ([]domain.Dataset, error) {
	if tenant == "" {
		tenant = "global"
	}
	if limit < 1 || limit > 500 {
		limit = 200
	}
	rows, err := s.QueryContext(ctx, `SELECT `+datasetColumns+` FROM datasets d WHERE d.tenant_id=? ORDER BY d.created_at DESC, d.id LIMIT ?`, tenant, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []domain.Dataset{}
	for rows.Next() {
		item, scanErr := scanDataset(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// DeleteDataset removes a registration. The set's files are the customer's
// and are deleted where they live.
func (s *Store) DeleteDataset(ctx context.Context, tenant, digest string) error {
	if tenant == "" {
		tenant = "global"
	}
	result, err := s.ExecContext(ctx, `DELETE FROM datasets WHERE tenant_id=? AND content_digest=?`, tenant, digest)
	if err != nil {
		return err
	}
	if affected, _ := result.RowsAffected(); affected == 0 {
		return domain.ErrNotFound
	}
	return nil
}

// DeleteDatasetWithUpload removes a registration and, in the same
// transaction, the copy of the set uploaded to InferCrane under the same
// digest (quality_eval_sets). Both go or neither: a set that is not
// registered is ErrNotFound, and one without an uploaded copy is
// domain.ErrDatasetNoUpload. It returns what still names the set: those runs
// and policies wait until it is uploaded again, as after
// DeleteQualityEvalSet. A finished run keeps its verdicts.
func (s *Store) DeleteDatasetWithUpload(ctx context.Context, tenant, digest string) (domain.DatasetReferences, error) {
	var references domain.DatasetReferences
	if tenant == "" {
		tenant = "global"
	}
	tx, err := s.beginTx(ctx)
	if err != nil {
		return references, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `DELETE FROM datasets WHERE tenant_id=? AND content_digest=?`, tenant, digest)
	if err != nil {
		return references, err
	}
	if affected, _ := result.RowsAffected(); affected == 0 {
		return references, domain.ErrNotFound
	}
	uploaded, err := tx.ExecContext(ctx, `DELETE FROM quality_eval_sets WHERE tenant_id=? AND digest=?`, tenant, digest)
	if err != nil {
		return references, err
	}
	if removed, _ := uploaded.RowsAffected(); removed == 0 {
		return references, domain.ErrDatasetNoUpload
	}
	if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FILTER (WHERE state=?),COUNT(*) FILTER (WHERE state IN (?,?,?)) FROM optimization_campaigns WHERE tenant_id=? AND proposal_json->'input'->>'quality_eval_set'=?`,
		optimizationcampaign.CampaignAwaitingApproval, optimizationcampaign.CampaignApproved, optimizationcampaign.CampaignRunning, optimizationcampaign.CampaignRanked, tenant, digest).Scan(&references.RunsAwaitingApproval, &references.RunsInProgress); err != nil {
		return references, err
	}
	if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM continual_optimization_policies WHERE tenant_id=? AND policy_json->>'quality_eval_set'=?`, tenant, digest).Scan(&references.StayOptimizedPolicies); err != nil {
		return references, err
	}
	return references, tx.Commit()
}

func scanDataset(row interface{ Scan(...any) error }) (domain.Dataset, error) {
	var item domain.Dataset
	var manifest, created string
	var expires sql.NullTime
	err := row.Scan(&item.ID, &item.TenantID, &item.ContentDigest, &item.Name, &item.Kind, &item.Records, &manifest, &item.ManifestDigest, &expires, &item.CreatedBy, &created, &item.StoredByInferCrane)
	if errors.Is(err, sql.ErrNoRows) {
		return item, domain.ErrNotFound
	}
	if err != nil {
		return item, err
	}
	item.Manifest, item.ExpiresAt, item.CreatedAt = []byte(manifest), optionalTime(expires), parseTime(created)
	return item, nil
}
