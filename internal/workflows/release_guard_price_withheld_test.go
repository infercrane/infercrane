package workflows

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/domain"
)

type recordedGuardEvaluation struct{ evaluation domain.ReleaseGuardEvaluation }

func (s recordedGuardEvaluation) EvaluateReleaseGuard(context.Context, string, string, time.Duration) (domain.ReleaseGuardEvaluation, error) {
	return s.evaluation, nil
}

func (recordedGuardEvaluation) Audit(context.Context, domain.AuditEvent) error { return nil }

// The evaluate operation's stored result, which the operations API serves,
// leaves out InferCrane's rate, and the cost percentage that would give it
// away, on a control plane that sells managed compute. It keeps the tenant's
// own price and the decision.
func TestReleaseGuardResultWithholdsInferCranesRate(t *testing.T) {
	evaluation := domain.ReleaseGuardEvaluation{ID: "guard-1", Decision: "REJECT", PolicyJSON: `{}`,
		MetricsJSON:     `{"active":{"sourced_hourly_cost":0.44,"sourced_hourly_cost_origin":"tenant_recorded"},"candidate":{"sourced_hourly_cost":0.83,"sourced_hourly_cost_origin":"operator_catalog"}}`,
		ReasonCodesJSON: `[{"code":"cost_regression","metric":"sourced_hourly_cost","active":0.44,"candidate":0.83,"limit":10,"message":"Candidate sourced cost regression 88.6% exceeds policy"}]`}
	for _, managed := range []bool{false, true} {
		result, err := ReleaseGuardHandlers(recordedGuardEvaluation{evaluation}, managed)[ReleaseGuardEvaluateKind](context.Background(), domain.Operation{RequestJSON: `{"name":"qwen","tenant_id":"tenant-a"}`})
		if err != nil || strings.Contains(result, "0.83") == managed || strings.Contains(result, "88.6%") == managed || !strings.Contains(result, `"sourced_hourly_cost":0.44`) || !strings.Contains(result, `"decision":"REJECT"`) {
			t.Fatalf("managed=%v: %v %s", managed, err, result)
		}
	}
}
