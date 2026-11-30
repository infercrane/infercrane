package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/infercrane/infercrane/internal/domain"
)

// HostedModelAPIRequestForTenant finds the billing record of the tenant's
// newest hosted Model API call with this gateway request ID. A client may
// reuse an X-Request-ID; the newest call is returned.
func (s *Store) HostedModelAPIRequestForTenant(ctx context.Context, tenant, requestID string) (domain.HostedModelAPIRequest, error) {
	if tenant == "" || requestID == "" || len(requestID) > 255 {
		return domain.HostedModelAPIRequest{}, fmt.Errorf("%w: hosted request", ErrNotFound)
	}
	var out domain.HostedModelAPIRequest
	var input, output sql.NullInt64
	var actual sql.NullInt64
	var transmitted, responseStarted sql.NullTime
	err := s.QueryRowContext(ctx, `SELECT request_id,product_id,state,input_tokens,output_tokens,actual_microusd,created_at,updated_at,transmitted_at,response_started_at FROM model_api_usage_reservations WHERE customer_tenant_id=? AND request_id=? ORDER BY created_at DESC,id DESC LIMIT 1`, tenant, requestID).
		Scan(&out.RequestID, &out.Model, &out.State, &input, &output, &actual, &out.ReservedAt, &out.UpdatedAt, &transmitted, &responseStarted)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.HostedModelAPIRequest{}, fmt.Errorf("%w: hosted request", ErrNotFound)
	}
	if err != nil {
		return domain.HostedModelAPIRequest{}, err
	}
	if input.Valid && output.Valid {
		in, outTokens := int(input.Int64), int(output.Int64)
		out.InputTokens, out.OutputTokens = &in, &outTokens
	}
	if out.State == "settled" && actual.Valid {
		charged := actual.Int64
		out.ChargedMicrousd = &charged
	}
	out.ReservedAt, out.UpdatedAt = out.ReservedAt.UTC(), out.UpdatedAt.UTC()
	if transmitted.Valid {
		at := transmitted.Time.UTC()
		out.TransmittedAt = &at
	}
	if responseStarted.Valid {
		at := responseStarted.Time.UTC()
		out.ResponseStartedAt = &at
	}
	return out, nil
}
