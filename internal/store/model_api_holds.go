package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/infercrane/infercrane/internal/modelapirouting"
)

// openModelAPIUsageStates are the reservation states that still hold customer
// balance.
const openModelAPIUsageStates = `('reserved','transmitted','response_started','pending_reconciliation')`

const modelAPIUsageHasEvidence = `EXISTS(SELECT 1 FROM model_api_usage_reconciliation_evidence e WHERE e.customer_tenant_id=model_api_usage_reservations.customer_tenant_id AND e.reservation_id=model_api_usage_reservations.id)`

// OperatorModelAPIUsageHolds lists the operator's hosted reservations that
// still hold customer balance and were created at or before createdBefore,
// oldest first.
func (s *Store) OperatorModelAPIUsageHolds(ctx context.Context, operatorTenant string, createdBefore time.Time, limit int) ([]modelapirouting.UsageHold, error) {
	if strings.TrimSpace(operatorTenant) == "" || createdBefore.IsZero() {
		return nil, errors.New("operator tenant and cutoff are required")
	}
	if limit < 1 || limit > 500 {
		limit = 100
	}
	rows, err := s.QueryContext(ctx, `SELECT `+modelAPIReservationColumns+`,`+modelAPIUsageHasEvidence+` FROM model_api_usage_reservations WHERE operator_tenant_id=? AND state IN `+openModelAPIUsageStates+` AND created_at<=? ORDER BY created_at,id LIMIT ?`, operatorTenant, createdBefore.UTC(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]modelapirouting.UsageHold, 0)
	for rows.Next() {
		var hold modelapirouting.UsageHold
		if hold.Reservation, err = scanModelAPIUsageReservation(rows, &hold.HasEvidence); err != nil {
			return nil, err
		}
		result = append(result, hold)
	}
	return result, rows.Err()
}

// OperatorModelAPIUsageReservation reads one reservation by id inside the
// operator's scope. Another operator's reservation is not found.
func (s *Store) OperatorModelAPIUsageReservation(ctx context.Context, operatorTenant, reservationID string) (modelapirouting.UsageHold, error) {
	var hold modelapirouting.UsageHold
	var err error
	hold.Reservation, err = scanModelAPIUsageReservation(s.QueryRowContext(ctx, `SELECT `+modelAPIReservationColumns+`,`+modelAPIUsageHasEvidence+` FROM model_api_usage_reservations WHERE operator_tenant_id=? AND id=?`, operatorTenant, reservationID), &hold.HasEvidence)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return modelapirouting.UsageHold{}, ErrNotFound
		}
		return modelapirouting.UsageHold{}, err
	}
	return hold, nil
}

// ModelAPIHoldOperatorGrace is how old a hold must be before an operator may
// resolve it. A younger request may still be streaming or draining, and its
// own settlement must win.
const ModelAPIHoldOperatorGrace = 30 * time.Minute

// ResolveOperatorModelAPIUsageHold applies an operator's decision to one open
// hold. A transmitted hold first gets immutable operator-verified evidence, so
// the decision is recorded even if applying it fails; the reconciler then
// applies that evidence on its next pass. A hold that was never transmitted
// is released directly. A hold already resolved the same way is returned
// unchanged.
func (s *Store) ResolveOperatorModelAPIUsageHold(ctx context.Context, operatorTenant, actor, reservationID string, decision modelapirouting.HoldResolution) (modelapirouting.Reservation, error) {
	decision.Reason = strings.TrimSpace(decision.Reason)
	if decision.Reason == "" || len(decision.Reason) > 400 {
		return modelapirouting.Reservation{}, errors.New("a reason of at most 400 characters is required")
	}
	hold, err := s.OperatorModelAPIUsageReservation(ctx, operatorTenant, reservationID)
	if err != nil {
		return modelapirouting.Reservation{}, err
	}
	row := hold.Reservation
	open := row.State == "reserved" || row.State == "transmitted" || row.State == "response_started" || row.State == "pending_reconciliation"
	if open && time.Since(row.CreatedAt) < ModelAPIHoldOperatorGrace {
		return modelapirouting.Reservation{}, fmt.Errorf("%w: the request started less than %s ago and may still be running; it resolves itself, or retry after %s", ErrConflict, ModelAPIHoldOperatorGrace, row.CreatedAt.Add(ModelAPIHoldOperatorGrace).UTC().Format(time.RFC3339))
	}
	switch decision.Action {
	case modelapirouting.HoldActionRelease:
		if decision.InputTokens != nil || decision.CachedInputTokens != nil || decision.OutputTokens != nil {
			return modelapirouting.Reservation{}, errors.New("a release takes no token counts")
		}
		if row.State == "released" {
			return row, nil
		}
		if row.State == "settled" {
			return modelapirouting.Reservation{}, fmt.Errorf("%w: the hold was already settled", ErrConflict)
		}
		if row.State == "reserved" && row.TransmittedAt == nil {
			if err = s.ReleaseUnsentModelAPIUsage(ctx, row.TenantID, row.ID, "operator released unsent hold: "+decision.Reason); err != nil {
				return modelapirouting.Reservation{}, err
			}
			return s.ModelAPIUsageReservation(ctx, row.TenantID, row.ID)
		}
		evidence := modelapirouting.ReconciliationEvidence{
			ReservationID: row.ID, TenantID: row.TenantID, Outcome: modelapirouting.ReconciliationNoCharge,
			Authority: modelapirouting.EvidenceOperatorVerified, Reference: "operator-release:" + decision.Reason, ObservedAt: time.Now().UTC(),
		}
		if _, _, err = s.RecordOperatorModelAPIUsageReconciliationEvidence(ctx, operatorTenant, actor, evidence); err != nil {
			return modelapirouting.Reservation{}, err
		}
		if err = s.ConfirmNoChargeModelAPIUsage(ctx, row.TenantID, row.ID, modelapirouting.EvidenceOperatorVerified+":"+evidence.Reference); err != nil {
			return modelapirouting.Reservation{}, err
		}
		return s.ModelAPIUsageReservation(ctx, row.TenantID, row.ID)
	case modelapirouting.HoldActionSettle:
		if decision.InputTokens == nil || decision.OutputTokens == nil {
			return modelapirouting.Reservation{}, errors.New("a settlement needs input_tokens and output_tokens")
		}
		if row.State == "settled" {
			return row, nil
		}
		if row.State == "released" {
			return modelapirouting.Reservation{}, fmt.Errorf("%w: the hold was already released", ErrConflict)
		}
		if row.State == "reserved" {
			return modelapirouting.Reservation{}, fmt.Errorf("%w: the request never reached the supplier, so release it instead", ErrConflict)
		}
		evidence := modelapirouting.ReconciliationEvidence{
			ReservationID: row.ID, TenantID: row.TenantID, Outcome: modelapirouting.ReconciliationUsage,
			Authority: modelapirouting.EvidenceOperatorVerified, Reference: "operator-settle:" + decision.Reason, ObservedAt: time.Now().UTC(),
			InputTokens: decision.InputTokens, CachedInputTokens: decision.CachedInputTokens, OutputTokens: decision.OutputTokens,
		}
		if _, _, err = s.RecordOperatorModelAPIUsageReconciliationEvidence(ctx, operatorTenant, actor, evidence); err != nil {
			return modelapirouting.Reservation{}, err
		}
		return s.SettleModelAPIUsage(ctx, row.TenantID, row.ID, modelapirouting.Usage{InputTokens: decision.InputTokens, CachedInputTokens: decision.CachedInputTokens, OutputTokens: decision.OutputTokens})
	default:
		return modelapirouting.Reservation{}, errors.New("action must be release or settle")
	}
}

// ExpiredModelAPIUsageHolds lists open holds created at or before cutoff that
// carry no reconciliation evidence, oldest first.
func (s *Store) ExpiredModelAPIUsageHolds(ctx context.Context, cutoff time.Time, limit int) ([]modelapirouting.Reservation, error) {
	if cutoff.IsZero() {
		return nil, errors.New("hold expiry cutoff is required")
	}
	if limit < 1 || limit > 500 {
		limit = 100
	}
	rows, err := s.QueryContext(ctx, modelAPIReservationSelect+` WHERE state IN `+openModelAPIUsageStates+` AND created_at<=? AND NOT `+modelAPIUsageHasEvidence+` ORDER BY created_at,id LIMIT ?`, cutoff.UTC(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]modelapirouting.Reservation, 0)
	for rows.Next() {
		item, scanErr := scanModelAPIUsageReservation(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

// ExpireModelAPIUsageHold releases one hold that is still open, still has no
// evidence, and was created at or before cutoff. It reports whether it
// released the hold, so a concurrent settlement or evidence wins.
func (s *Store) ExpireModelAPIUsageHold(ctx context.Context, tenant, reservationID string, cutoff time.Time, resolution string) (bool, error) {
	if tenant == "" || reservationID == "" || cutoff.IsZero() || resolution == "" {
		return false, errors.New("tenant, reservation, cutoff, and resolution are required")
	}
	tx, err := s.beginTx(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	row, err := modelAPIReservationForUpdate(ctx, tx, tenant, reservationID)
	if err != nil {
		return false, err
	}
	switch row.State {
	case "reserved", "transmitted", "response_started", "pending_reconciliation":
	default:
		return false, tx.Commit()
	}
	if row.CreatedAt.After(cutoff.UTC()) {
		return false, tx.Commit()
	}
	if _, found, lookupErr := modelAPIUsageReconciliationEvidenceMaybe(ctx, tx, tenant, reservationID); lookupErr != nil {
		return false, lookupErr
	} else if found {
		return false, tx.Commit()
	}
	if err = releaseModelAPIUsageTx(ctx, tx, row, resolution); err != nil {
		return false, err
	}
	return true, tx.Commit()
}
