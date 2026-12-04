package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/operations"
	"github.com/infercrane/infercrane/internal/pricewithheld"
)

const ReleaseGuardEvaluateKind = "release-guard.evaluate"

type ReleaseGuardStore interface {
	EvaluateReleaseGuard(context.Context, string, string, time.Duration) (domain.ReleaseGuardEvaluation, error)
	Audit(context.Context, domain.AuditEvent) error
}

// ReleaseGuardHandlers evaluate a deployment's Release Guard. On a control
// plane that sells managed compute (managed), the stored result leaves out
// InferCrane's rate (pricewithheld.GuardEvaluation).
func ReleaseGuardHandlers(store ReleaseGuardStore, managed bool) map[string]operations.Handler {
	return map[string]operations.Handler{ReleaseGuardEvaluateKind: func(ctx context.Context, operation domain.Operation) (string, error) {
		request, err := decodeRollout(operation)
		if err != nil {
			return "", err
		}
		evaluation, err := store.EvaluateReleaseGuard(ctx, request.TenantID, request.Name, 5*time.Minute)
		if err != nil {
			if errors.Is(err, domain.ErrNotFound) || errors.Is(err, domain.ErrConflict) {
				return "", operations.Permanent("release_guard_rejected", err)
			}
			return "", operations.Retryable("release_guard_evaluation_failed", err)
		}
		_ = store.Audit(context.WithoutCancel(ctx), domain.AuditEvent{TenantID: request.TenantID, Actor: request.Actor, Action: "release_guard.evaluate", ResourceType: "deployment", ResourceName: request.Name, Outcome: evaluation.Decision, Payload: operation.RequestJSON})
		metrics, reasons := pricewithheld.GuardEvaluation(managed, evaluation.MetricsJSON, evaluation.ReasonCodesJSON)
		result, _ := json.Marshal(map[string]any{"evaluation_id": evaluation.ID, "decision": evaluation.Decision, "reasons": json.RawMessage(reasons), "metrics": json.RawMessage(metrics), "policy": json.RawMessage(evaluation.PolicyJSON)})
		return string(result), nil
	}}
}
