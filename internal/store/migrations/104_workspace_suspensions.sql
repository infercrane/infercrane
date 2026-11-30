-- An operator can suspend a workspace that abuses the service. While a row
-- exists, the workspace's API keys and dashboard sessions are refused and it
-- cannot call any model. Lifting the suspension deletes the row; the audit log
-- keeps the history.
CREATE TABLE workspace_suspensions (
  tenant_id TEXT PRIMARY KEY REFERENCES tenants(id) ON DELETE CASCADE,
  reason TEXT NOT NULL CHECK(reason<>'' AND length(reason)<=400),
  suspended_by TEXT NOT NULL CHECK(suspended_by<>'' AND length(suspended_by)<=255),
  suspended_at TIMESTAMPTZ NOT NULL
);
