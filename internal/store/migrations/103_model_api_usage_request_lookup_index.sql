-- Request inspection finds a hosted Model API call by the gateway request ID
-- it returned in X-Request-ID.
CREATE INDEX model_api_usage_reservations_customer_request_idx
    ON model_api_usage_reservations (customer_tenant_id, request_id, created_at DESC);
