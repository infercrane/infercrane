-- Data area: evaluation and training sets, registered by their manifests
-- (internal/dataset). A manifest holds names, counts, digests, a licence,
-- and dates, never text: the sets themselves stay in the customer's
-- environment, beside their agent, on their volume, or in their bucket.
-- manifest_digest is the sha256 of the manifest without its creation and
-- expiry times: the same set rebuilt registers as its first registration,
-- and a different manifest for the same content is refused instead of
-- replacing the first. Retention counts from created_at, the control
-- plane's time at registration.
CREATE TABLE datasets (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    content_digest TEXT NOT NULL CHECK (content_digest ~ '^sha256:[a-f0-9]{64}$'),
    name TEXT NOT NULL CHECK (octet_length(name) BETWEEN 1 AND 64),
    kind TEXT NOT NULL CHECK (kind IN ('capture','prompt_set','pairs_set','graded_eval_set','task_set')),
    records INTEGER NOT NULL CHECK (records BETWEEN 1 AND 10000000),
    manifest_json JSONB NOT NULL,
    manifest_digest TEXT NOT NULL CHECK (manifest_digest ~ '^sha256:[a-f0-9]{64}$'),
    expires_at TIMESTAMPTZ,
    created_by TEXT NOT NULL DEFAULT '' CHECK (octet_length(created_by) <= 256),
    created_at TIMESTAMPTZ NOT NULL,
    UNIQUE (tenant_id, content_digest)
);
CREATE INDEX idx_datasets_tenant ON datasets(tenant_id, created_at DESC);
