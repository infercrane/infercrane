-- The customer billing ledger lists hosted Model API settlements together
-- with wallet credits, refunds, and other settlements, newest first. The
-- index keeps that listing from sorting every hosted settlement of the tenant.
CREATE INDEX model_api_usage_ledger_customer_created_idx
    ON model_api_usage_ledger (customer_tenant_id, created_at DESC, id DESC);
