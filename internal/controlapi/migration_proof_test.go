package controlapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/apibaseline"
	"github.com/infercrane/infercrane/internal/authz"
	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/optimizer"
	"github.com/infercrane/infercrane/internal/passport"
	"github.com/infercrane/infercrane/internal/qualitycheck"
	"github.com/infercrane/infercrane/internal/qualityevidence"
	"github.com/infercrane/infercrane/internal/store"
)

// fakeMigrationStore holds one endpoint, support-bot, whose binding
// "primary" routes a closed API and whose binding "qwen-32b" routes a
// deployment it already serves.
type fakeMigrationStore struct {
	*fakeStore
	ownership string
	// The deployment binding: its ownership (default lifecycle-managed),
	// whether it has an active revision, and the endpoint's residency.
	deploymentOwnership string
	notServing          bool
	// noReadyReplica: the baseline deployment has no ready replica;
	// readyErr: reading its replicas fails.
	noReadyReplica bool
	readyErr       error
	residency      string
	captured       []string
	card           *apibaseline.RateCard
	evidence       []domain.BindingQualityEvidence
	trace          domain.ReplayTrace
	evalSet        string
	stage          store.MigrationStage
	stageErr       error
	stagedWith     []string
	recordedRows   []domain.InferenceRecord
}

func (f *fakeMigrationStore) ResolveEndpointForTenant(_ context.Context, tenant, name string) (domain.ResolvedEndpoint, error) {
	if tenant != "tenant-a" || name != "support-bot" {
		return domain.ResolvedEndpoint{}, domain.ErrNotFound
	}
	deploymentOwnership := f.deploymentOwnership
	if deploymentOwnership == "" {
		deploymentOwnership = "lifecycle-managed"
	}
	return domain.ResolvedEndpoint{Endpoint: domain.Endpoint{ID: "endpoint-1", Name: name, LogicalModelID: "model-1", EnvironmentID: "env-1", Residency: f.residency}, Bindings: []domain.BackendBinding{
		{ID: "binding-1", Name: "primary", Kind: "external", TargetID: "target-1", OwnershipMode: f.ownership},
		{ID: "binding-2", Name: "qwen-32b", Kind: "deployment", DeploymentID: "dep-big", OwnershipMode: deploymentOwnership},
	}}, nil
}

func (f *fakeMigrationStore) MigrationBaseline(ctx context.Context, tenant, endpoint, binding string) (domain.MigrationBaseline, error) {
	resolved, err := f.ResolveEndpointForTenant(ctx, tenant, endpoint)
	if err != nil {
		return domain.MigrationBaseline{}, err
	}
	for _, found := range resolved.Bindings {
		if found.Name != binding && found.ID != binding {
			continue
		}
		baseline := domain.MigrationBaseline{Endpoint: resolved, Binding: found}
		if found.Kind == "external" {
			baseline.Target = domain.Target{ID: "target-1", UpstreamModel: "gpt-4.1-mini"}
			return baseline, nil
		}
		baseline.Deployment = domain.Deployment{ID: "dep-big", Name: "qwen-32b", ActiveRevisionID: "rev-big"}
		baseline.Spec = domain.DeploymentRevisionSpec{Model: "Qwen/Qwen3-32B"}
		if f.notServing {
			baseline.Deployment.ActiveRevisionID, baseline.Spec = "", domain.DeploymentRevisionSpec{}
		}
		return baseline, nil
	}
	return domain.MigrationBaseline{}, domain.ErrNotFound
}

func (f *fakeMigrationStore) ExternalBindingTarget(ctx context.Context, tenant, endpoint, binding string) (domain.ResolvedEndpoint, domain.BackendBinding, domain.Target, error) {
	resolved, err := f.ResolveEndpointForTenant(ctx, tenant, endpoint)
	if err != nil || (binding != "primary" && binding != "binding-1") {
		return resolved, domain.BackendBinding{}, domain.Target{}, domain.ErrNotFound
	}
	return resolved, resolved.Bindings[0], domain.Target{ID: "target-1", UpstreamModel: "gpt-4.1-mini"}, nil
}

func (f *fakeMigrationStore) CaptureEndpointReplayTrace(_ context.Context, tenant, endpoint, binding string, window time.Duration, limit int) (domain.ReplayTrace, error) {
	f.captured = append(f.captured, fmt.Sprintf("%s/%s/%s/%s/%d", tenant, endpoint, binding, window, limit))
	if endpoint != "support-bot" {
		return domain.ReplayTrace{}, domain.ErrNotFound
	}
	return domain.ReplayTrace{ID: "trace-1", EndpointID: "endpoint-1", EndpointName: endpoint, BindingID: "binding-1", ShapeJSON: "[]", SummaryJSON: "{}", ShapeDigest: strings.Repeat("a", 64)}, nil
}

func (f *fakeMigrationStore) EndpointReplayTraces(context.Context, string, string, int) ([]domain.ReplayTrace, error) {
	return []domain.ReplayTrace{f.trace}, nil
}

func (f *fakeMigrationStore) ReplayTraceByDigest(_ context.Context, _, digest string) (domain.ReplayTrace, error) {
	if digest != f.trace.ShapeDigest {
		return domain.ReplayTrace{}, domain.ErrNotFound
	}
	return f.trace, nil
}

func (f *fakeMigrationStore) RecordBindingRateCard(_ context.Context, _, _, _ string, card apibaseline.RateCard) (apibaseline.RateCard, error) {
	if err := card.Validate(time.Now()); err != nil {
		return card, err
	}
	card.ID, card.BindingID = "card-1", "binding-1"
	f.card = &card
	return card, nil
}

func (f *fakeMigrationStore) BindingRateCard(context.Context, string, string) (*apibaseline.RateCard, error) {
	return f.card, nil
}

func (f *fakeMigrationStore) RecordBindingQualityEvidence(_ context.Context, _, _, _ string, row domain.BindingQualityEvidence) (domain.BindingQualityEvidence, bool, error) {
	row.ID = "closed-evidence-1"
	f.evidence = append(f.evidence, row)
	return row, true, nil
}

func (f *fakeMigrationStore) BindingQualityEvidence(context.Context, string, string, int) ([]domain.BindingQualityEvidence, error) {
	return f.evidence, nil
}

func (f *fakeMigrationStore) MigrationVerdictsForCampaign(context.Context, string, string) ([]domain.MigrationQualityVerdict, error) {
	return []domain.MigrationQualityVerdict{{ID: "verdict-1", CandidateRunID: "fast", Verdict: "PASS", PayloadJSON: `{"candidate_score":0.95}`}}, nil
}

func (f *fakeMigrationStore) MigrationBaselineAnswers(_ context.Context, tenant, deployment, revision string) (bool, error) {
	if tenant != "tenant-a" {
		return false, nil
	}
	return !f.noReadyReplica, f.readyErr
}

func (f *fakeMigrationStore) StageMigration(_ context.Context, tenant, endpoint, step, verdict string, canary int, window time.Duration, expectedPlan string) (store.MigrationStage, error) {
	f.stagedWith = append(f.stagedWith, fmt.Sprintf("%s/%s/%s/%s/%d/%s/%s", tenant, endpoint, step, verdict, canary, window, expectedPlan))
	return f.stage, f.stageErr
}

func (f *fakeMigrationStore) QualityEvalSet(_ context.Context, _, digest string) (domain.QualityEvalSet, error) {
	if f.evalSet == "" {
		return domain.QualityEvalSet{}, domain.ErrNotFound
	}
	return domain.QualityEvalSet{Digest: digest, Body: f.evalSet}, nil
}

func (f *fakeMigrationStore) RecordRequest(_ context.Context, record domain.InferenceRecord) error {
	f.recordedRows = append(f.recordedRows, record)
	return nil
}

func migrationAPI(t *testing.T) (*fakeMigrationStore, http.Handler) {
	t.Helper()
	proofStore := &fakeMigrationStore{fakeStore: &fakeStore{principal: domain.Principal{ID: "operator", TenantID: "tenant-a", Name: "operator", Role: string(authz.Operator), Scopes: authz.DefaultScopeNames(authz.Operator)}}, ownership: "traffic-managed"}
	proofStore.trace = domain.ReplayTrace{ID: "trace-1", EndpointID: "endpoint-1", EndpointName: "support-bot", BindingID: "binding-1", ShapeDigest: strings.Repeat("b", 64), ShapeJSON: `[{"operation":"chat","arrival_ms":1,"duration_ms":10,"input_tokens":5,"output_tokens":3}]`}
	return proofStore, (API{Store: proofStore, Authenticator: proofStore}).Handler()
}

func TestMigrationRoutesCaptureAndPriceTheClosedAPI(t *testing.T) {
	proofStore, handler := migrationAPI(t)
	response := serve(handler, http.MethodPost, "/api/v1/endpoints/support-bot/replays", "token", `{"binding":"primary","window_seconds":7200}`)
	if response.Code != http.StatusCreated || !strings.Contains(response.Body.String(), `"endpoint_name":"support-bot"`) || proofStore.captured[0] != "tenant-a/support-bot/primary/2h0m0s/1000" {
		t.Fatalf("capture status=%d body=%s captured=%v", response.Code, response.Body.String(), proofStore.captured)
	}
	if response := serve(handler, http.MethodGet, "/api/v1/endpoints/support-bot/bindings/primary/rate-card", "token", ""); response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"rate_card":null`) {
		t.Fatalf("missing rate card status=%d body=%s", response.Code, response.Body.String())
	}
	if response := serve(handler, http.MethodPut, "/api/v1/endpoints/support-bot/bindings/primary/rate-card", "token", `{"authority":"guess","currency":"USD","input_microusd_per_million":1,"output_microusd_per_million":1,"valid_until":"2099-01-01T00:00:00Z"}`); response.Code != http.StatusUnprocessableEntity {
		t.Fatalf("rate card without authority status=%d", response.Code)
	}
	valid := time.Now().Add(30 * 24 * time.Hour).UTC().Format(time.RFC3339)
	if response := serve(handler, http.MethodPut, "/api/v1/endpoints/support-bot/bindings/primary/rate-card", "token", `{"authority":"contract","currency":"usd","input_microusd_per_million":320000,"cached_input_microusd_per_million":80000,"output_microusd_per_million":1280000,"valid_until":"`+valid+`"}`); response.Code != http.StatusCreated || proofStore.card == nil || proofStore.card.RecordedBy != "operator" || *proofStore.card.Pricing.CachedInputMicrousdPerMillion != 80000 {
		t.Fatalf("rate card status=%d body=%s card=%+v", response.Code, response.Body.String(), proofStore.card)
	}
	import_ := `{"source":"openai","schema_version":"infercrane.traffic-observations/v1","binding":"primary","observations":[{"source_request_id":"r1","started_at":"` + time.Now().UTC().Format(time.RFC3339) + `","latency_ms":200,"input_tokens":100,"cached_input_tokens":40,"output_tokens":20,"status_code":200,"operation":"chat","streaming":false}]}`
	if response := serve(handler, http.MethodPost, "/api/v1/endpoints/support-bot/traffic-observations", "token", import_); response.Code != http.StatusCreated || len(proofStore.recordedRows) != 1 || proofStore.recordedRows[0].BindingID != "binding-1" || proofStore.recordedRows[0].DeploymentID != "" || *proofStore.recordedRows[0].CachedInputTokens != 40 {
		t.Fatalf("import status=%d body=%s rows=%+v", response.Code, response.Body.String(), proofStore.recordedRows)
	}
	tooMany := strings.Replace(import_, `"cached_input_tokens":40`, `"cached_input_tokens":400`, 1)
	if response := serve(handler, http.MethodPost, "/api/v1/endpoints/support-bot/traffic-observations", "token", tooMany); response.Code != http.StatusUnprocessableEntity {
		t.Fatalf("cached tokens above input accepted: %d", response.Code)
	}
}

func TestMigrationStepNeedsAVerdictAndReportsGuardRefusal(t *testing.T) {
	proofStore, handler := migrationAPI(t)
	if response := serve(handler, http.MethodPost, "/api/v1/endpoints/support-bot/migration", "token", `{"step":"canary"}`); response.Code != http.StatusUnprocessableEntity {
		t.Fatalf("canary without a verdict status=%d", response.Code)
	}
	proofStore.stage = store.MigrationStage{Step: "canary", Activated: true, Plan: domain.ServingPlan{ID: "plan-2", RoutingPolicy: "weighted", MigrationVerdictID: "verdict-1"}, Evaluation: domain.EndpointReleaseGuardEvaluation{Decision: "PASS", ReasonCodesJSON: `["migration_canary_admitted_on_quality_verdict"]`}}
	response := serve(handler, http.MethodPost, "/api/v1/endpoints/support-bot/migration", "token", `{"step":"canary","verdict_id":"verdict-1","canary_basis_points":250,"expected_plan_id":" plan-1 "}`)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"migration_verdict_id":"verdict-1"`) || proofStore.stagedWith[0] != "tenant-a/support-bot/canary/verdict-1/250/1h0m0s/plan-1" {
		t.Fatalf("canary status=%d body=%s staged=%v", response.Code, response.Body.String(), proofStore.stagedWith)
	}
	proofStore.stage = store.MigrationStage{Step: "primary", Evaluation: domain.EndpointReleaseGuardEvaluation{Decision: "REJECT", ReasonCodesJSON: `["ttft_regression"]`}}
	if response := serve(handler, http.MethodPost, "/api/v1/endpoints/support-bot/migration", "token", `{"step":"primary"}`); response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), `"activated":false`) || !strings.Contains(response.Body.String(), "ttft_regression") {
		t.Fatalf("refused primary status=%d body=%s", response.Code, response.Body.String())
	}
	proofStore.stageErr = fmt.Errorf("%w: the migration verdict is BLOCK, not PASS", domain.ErrConflict)
	if response := serve(handler, http.MethodPost, "/api/v1/endpoints/support-bot/migration", "token", `{"step":"canary","verdict_id":"blocked"}`); response.Code != http.StatusConflict {
		t.Fatalf("blocked verdict status=%d", response.Code)
	}
	// A verdict that cannot be read is a server error, never a refusal.
	proofStore.stageErr = fmt.Errorf("%w: read the migration verdict: connection reset", store.ErrMigrationRead)
	if response := serve(handler, http.MethodPost, "/api/v1/endpoints/support-bot/migration", "token", `{"step":"rollback"}`); response.Code != http.StatusInternalServerError || strings.Contains(response.Body.String(), "connection reset") {
		t.Fatalf("an unreadable verdict status=%d body=%s", response.Code, response.Body.String())
	}
	proofStore.stageErr = nil
	proofStore.stage = store.MigrationStage{Step: "finish", Activated: true}
	if response := serve(handler, http.MethodPost, "/api/v1/endpoints/support-bot/migration", "token", `{"step":"finish"}`); response.Code != http.StatusOK || proofStore.stagedWith[len(proofStore.stagedWith)-1] != "tenant-a/support-bot/finish//0/1h0m0s/" {
		t.Fatalf("finish status=%d body=%s staged=%v", response.Code, response.Body.String(), proofStore.stagedWith)
	}
}

// A step refused before it changed anything carries a code a client can act
// on: the endpoint serves another plan than the caller decided from (or
// another step landed first), or abandon from primary would commit to the new
// model. Other refusals stay a plain conflict.
func TestMigrationStepRefusalsCarryTheirCode(t *testing.T) {
	proofStore, handler := migrationAPI(t)
	for code, err := range map[string]error{
		"migration_plan_changed":         fmt.Errorf("%w: %w: the endpoint no longer serves the plan this step was taken from", domain.ErrConflict, domain.ErrMigrationPlanChanged),
		"migration_abandon_would_commit": fmt.Errorf("%w: %w; run infercrane migrate finish support-bot", domain.ErrConflict, domain.ErrMigrationAbandonWouldCommit),
		"conflict":                       fmt.Errorf("%w: the endpoint is not on a migration plan", domain.ErrConflict),
	} {
		proofStore.stageErr = err
		response := serve(handler, http.MethodPost, "/api/v1/endpoints/support-bot/migration", "token", `{"step":"abandon","expected_plan_id":"plan-1"}`)
		var body struct {
			Error struct {
				Code, Category, Message string
			} `json:"error"`
		}
		if decodeErr := json.Unmarshal(response.Body.Bytes(), &body); decodeErr != nil || response.Code != http.StatusConflict || body.Error.Code != code || body.Error.Category != "conflict" || body.Error.Message != err.Error() {
			t.Fatalf("%s: status=%d body=%s", code, response.Code, response.Body.String())
		}
	}
}

func TestClosedAPIEvidenceMustNameTheBindingSubject(t *testing.T) {
	proofStore, handler := migrationAPI(t)
	_, key, _ := passport.GenerateKey()
	envelope := func(evaluator, revision string) string {
		payload := qualityevidence.Payload{Schema: qualityevidence.Schema, Deployment: "support-bot", RevisionID: revision, Suite: "support", SuiteVersion: "3", Evaluator: evaluator, EvaluatorVersion: "1", Score: 0.9, Passed: true, SampleCount: 1, ArtifactDigest: "sha256:" + strings.Repeat("c", 64), EvaluatedAt: time.Now().UTC().Add(-time.Minute).Truncate(time.Second), Distribution: &qualityevidence.Distribution{Schema: qualityevidence.DistributionSchema, Kind: "paired_scores", PairingDigest: "sha256:" + strings.Repeat("d", 64), Scores: []float64{0.9}}}
		signed, err := passport.Sign(payload, key)
		if err != nil {
			t.Fatal(err)
		}
		encoded, _ := json.Marshal(signed)
		return string(encoded)
	}
	const path = "/api/v1/endpoints/support-bot/bindings/primary/quality-evidence"
	for _, evaluator := range []string{qualitycheck.Evaluator, qualitycheck.GradedEvaluator} {
		if response := serve(handler, http.MethodPost, path, "token", envelope(evaluator, "binding:binding-1")); response.Code != http.StatusUnprocessableEntity {
			t.Fatalf("reserved evaluator %s status=%d", evaluator, response.Code)
		}
	}
	if response := serve(handler, http.MethodPost, path, "token", envelope("acme-eval", "rev-1")); response.Code != http.StatusUnprocessableEntity || !strings.Contains(response.Body.String(), "binding:binding-1") {
		t.Fatalf("revision subject accepted: %d %s", response.Code, response.Body.String())
	}
	response := serve(handler, http.MethodPost, path, "token", envelope("acme-eval", "binding:binding-1"))
	if response.Code != http.StatusCreated || len(proofStore.evidence) != 1 || proofStore.evidence[0].Source != domain.QualityEvidenceSourceCustomer || proofStore.evidence[0].PairingDigest == "" {
		t.Fatalf("closed API evidence status=%d body=%s rows=%+v", response.Code, response.Body.String(), proofStore.evidence)
	}
}

func TestMigrationCampaignChecksItsBaselineBeforeItIsStored(t *testing.T) {
	graded := func(prompts int) string {
		rows := make([]string, prompts)
		for i := range rows {
			rows[i] = fmt.Sprintf(`{"id":"p%d","prompt":"Say %d","expected":["%d"]}`, i, i, i)
		}
		return `{"schema":"infercrane.dev/quality-eval-set/v1","name":"s","version":"1","grading":"exact_match","prompts":[` + strings.Join(rows, ",") + `]}`
	}
	input := optimizer.Request{WorkloadSource: optimizer.WorkloadSourceCustomerObserved, WorkloadFingerprint: "sha256:" + strings.Repeat("b", 64), QualityEvalSet: "sha256:" + strings.Repeat("e", 64), Migration: &optimizer.MigrationBaseline{Endpoint: "support-bot", Binding: "primary", Dialect: optimizer.MigrationDialectOpenAI, MaxQualityRegressionPercent: 5}}
	for name, test := range map[string]struct {
		edit func(*fakeMigrationStore, *optimizer.Request)
		code string
	}{
		"valid":           {func(*fakeMigrationStore, *optimizer.Request) {}, ""},
		"observe-only":    {func(s *fakeMigrationStore, _ *optimizer.Request) { s.ownership = "observe-only" }, "migration_baseline_observe_only"},
		"unknown binding": {func(_ *fakeMigrationStore, r *optimizer.Request) { r.Migration.Binding = "other" }, "migration_baseline_not_found"},
		"other endpoint":  {func(s *fakeMigrationStore, _ *optimizer.Request) { s.trace.EndpointID = "endpoint-2" }, "migration_workload_not_captured"},
		"deployment trace": {func(s *fakeMigrationStore, _ *optimizer.Request) {
			s.trace.EndpointID, s.trace.DeploymentID = "", "dep-1"
		}, "migration_workload_not_captured"},
		"empty trace": {func(s *fakeMigrationStore, _ *optimizer.Request) { s.trace.ShapeJSON = "[]" }, "migration_workload_empty"},
		"no eval set": {func(s *fakeMigrationStore, _ *optimizer.Request) { s.evalSet = "" }, "quality_eval_set_not_found"},
		"ungraded eval set": {func(s *fakeMigrationStore, _ *optimizer.Request) {
			s.evalSet = `{"schema":"infercrane.dev/quality-eval-set/v1","name":"s","version":"1","prompts":[{"id":"a","prompt":"hi"}]}`
		}, "quality_eval_set_not_graded"},
		"too few prompts": {func(s *fakeMigrationStore, _ *optimizer.Request) { s.evalSet = graded(10) }, "quality_eval_set_too_small"},
		"task set": {func(s *fakeMigrationStore, _ *optimizer.Request) {
			s.evalSet = strings.Replace(graded(30), `"grading":"exact_match"`, `"grading":"answer_line"`, 1)
		}, ""},
		"customer evidence": {func(s *fakeMigrationStore, r *optimizer.Request) {
			s.evalSet, r.QualityCheck, r.QualityEvalSet = "", optimizer.QualityCheckCustomer, ""
		}, ""},
		"open model you serve": {func(s *fakeMigrationStore, r *optimizer.Request) {
			r.Migration.Binding, s.trace.BindingID = "qwen-32b", "binding-2"
		}, ""},
		"open model on its own route": {func(s *fakeMigrationStore, r *optimizer.Request) {
			r.Migration.Binding, s.trace.BindingID, s.deploymentOwnership = "qwen-32b", "binding-2", "traffic-managed"
		}, ""},
		"open model, trace of the closed API": {func(_ *fakeMigrationStore, r *optimizer.Request) { r.Migration.Binding = "qwen-32b" }, "migration_workload_not_captured"},
		"open model, observe-only": {func(s *fakeMigrationStore, r *optimizer.Request) {
			r.Migration.Binding, s.trace.BindingID, s.deploymentOwnership = "qwen-32b", "binding-2", "observe-only"
		}, "migration_baseline_observe_only"},
		"open model, not serving": {func(s *fakeMigrationStore, r *optimizer.Request) {
			r.Migration.Binding, s.trace.BindingID, s.notServing = "qwen-32b", "binding-2", true
		}, "migration_baseline_not_serving"},
		"open model, no ready replica": {func(s *fakeMigrationStore, r *optimizer.Request) {
			r.Migration.Binding, s.trace.BindingID, s.noReadyReplica = "qwen-32b", "binding-2", true
		}, "migration_baseline_not_serving"},
		"open model, replicas unreadable": {func(s *fakeMigrationStore, r *optimizer.Request) {
			r.Migration.Binding, s.trace.BindingID, s.readyErr = "qwen-32b", "binding-2", errors.New("connection reset")
		}, "internal"},
		"closed API, readiness not asked": {func(s *fakeMigrationStore, _ *optimizer.Request) { s.noReadyReplica = true }, ""},
		"open model, own evaluator": {func(s *fakeMigrationStore, r *optimizer.Request) {
			r.Migration.Binding, s.trace.BindingID = "qwen-32b", "binding-2"
			s.evalSet, r.QualityCheck, r.QualityEvalSet = "", optimizer.QualityCheckCustomer, ""
		}, "migration_baseline_customer_evidence"},
		"agent-managed binding": {func(s *fakeMigrationStore, r *optimizer.Request) {
			r.Migration.Binding, s.trace.BindingID, s.deploymentOwnership = "qwen-32b", "binding-2", "agent-managed"
		}, "migration_baseline_agent_served"},
		"open model, customer-cloud endpoint": {func(s *fakeMigrationStore, r *optimizer.Request) {
			r.Migration.Binding, s.trace.BindingID, s.residency = "qwen-32b", "binding-2", "customer-cloud"
		}, "migration_baseline_agent_served"},
		// A closed API is checked exactly as before an open model could be
		// a baseline: a customer-cloud endpoint is not refused here, and an
		// agent-managed binding is not traffic-managed.
		"closed API, customer-cloud endpoint": {func(s *fakeMigrationStore, _ *optimizer.Request) { s.residency = "customer-cloud" }, ""},
		"closed API, agent-managed":           {func(s *fakeMigrationStore, _ *optimizer.Request) { s.ownership = "agent-managed" }, "migration_baseline_observe_only"},
	} {
		proofStore, _ := migrationAPI(t)
		proofStore.evalSet = graded(30)
		request := input
		migration := *input.Migration
		request.Migration = &migration
		test.edit(proofStore, &request)
		response := httptest.NewRecorder()
		kind, ok := (API{Store: proofStore}).validMigrationCampaign(response, httptest.NewRequest(http.MethodPost, "/", nil).WithContext(context.Background()), "tenant-a", request)
		var body struct {
			Error struct{ Code string } `json:"error"`
		}
		_ = json.Unmarshal(response.Body.Bytes(), &body)
		if ok != (test.code == "") || body.Error.Code != test.code {
			t.Fatalf("%s: ok=%v code=%q body=%s", name, ok, body.Error.Code, response.Body.String())
		}
		// An accepted baseline returns the kind the campaign records.
		wantKind := ""
		if ok {
			wantKind = domain.MigrationBaselineClosedAPI
			if request.Migration.Binding == "qwen-32b" {
				wantKind = domain.MigrationBaselineDeployment
			}
		}
		if kind != wantKind {
			t.Fatalf("%s: baseline kind %q, want %q", name, kind, wantKind)
		}
	}
}

// Evidence of any migration baseline can be read, the deployment the endpoint
// serves included; attaching your own evaluator's evidence stays with a closed
// API's binding.
func TestBaselineEvidenceCanBeReadForAnOpenModelBaseline(t *testing.T) {
	_, handler := migrationAPI(t)
	for _, binding := range []string{"primary", "qwen-32b"} {
		if response := serve(handler, http.MethodGet, "/api/v1/endpoints/support-bot/bindings/"+binding+"/quality-evidence", "token", ""); response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"data"`) {
			t.Fatalf("%s evidence status=%d body=%s", binding, response.Code, response.Body.String())
		}
	}
	if response := serve(handler, http.MethodGet, "/api/v1/endpoints/support-bot/bindings/missing/quality-evidence", "token", ""); response.Code != http.StatusNotFound {
		t.Fatalf("an unknown binding: %d", response.Code)
	}
	if response := serve(handler, http.MethodPost, "/api/v1/endpoints/support-bot/bindings/qwen-32b/quality-evidence", "token", `{}`); response.Code < 400 || response.Code >= 500 {
		t.Fatalf("attaching evidence to a deployment binding must stay refused: %d", response.Code)
	}
}

// A migration state that cannot be read is a server error on the guard's own
// route too, and its text stays out of the response.
func TestTheGuardRouteAnswersAnUnreadableMigrationWith500(t *testing.T) {
	base := &fakeStore{
		principal: domain.Principal{ID: "operator-1", TenantID: "global", Name: "operator", Role: "operator", Scopes: []string{"read", "deploy"}},
		err:       fmt.Errorf("%w: read the migration verdict: connection reset by peer", store.ErrMigrationRead),
	}
	endpoints := &fakeEndpointStore{fakeStore: base, resolvedEndpoint: domain.ResolvedEndpoint{Endpoint: domain.Endpoint{ID: "endpoint", TenantID: "global", Name: "support-bot"}}}
	handler := (API{Store: endpoints, Authenticator: base}).Handler()
	request := httptest.NewRequest(http.MethodPost, "/api/v1/endpoints/support-bot/release-guard/evaluate", strings.NewReader(`{}`))
	request.Header.Set("Authorization", "Bearer token")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusInternalServerError || strings.Contains(response.Body.String(), "connection reset") {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
}

// gradedRowsStore lists evidence rows and the migration verdicts behind them.
type gradedRowsStore struct {
	*fakeQualityEvidenceStore
	named     []domain.MigrationQualityVerdict
	namingErr error
	setups    map[string][]domain.MigrationQualityVerdict
}

func (s *gradedRowsStore) MigrationVerdictsNamingEvidence(_ context.Context, _ string, digests []string) ([]domain.MigrationQualityVerdict, error) {
	return s.named, s.namingErr
}

func (s *gradedRowsStore) MigrationVerdictsForSetup(_ context.Context, _, campaign, run, revision string) ([]domain.MigrationQualityVerdict, error) {
	rows, ok := s.setups[campaign+"/"+run+"/"+revision]
	if !ok {
		return nil, errors.New("connection reset")
	}
	return rows, nil
}

// A graded check row names its migration run, from the signed verdict that
// names the row (the campaign it signs, the run recorded with it), and the
// verdict that decides that setup at the row's revision, by the shared rule:
// a later BLOCK decides over the PASS recorded with the row. Every graded row
// says whether its verdicts were read: a row no verdict names reads true with
// no verdict, a setup whose verdicts cannot be read reads false, and a failed
// lookup reads false on every graded row. A verdict whose recorded campaign
// is not the one it signs names no row. Another evaluator's row carries none
// of this.
func TestAGradedRowNamesItsRunAndTheDecidingVerdict(t *testing.T) {
	_, key, err := passport.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	digest := func(n int) string { return "sha256:" + strings.Repeat(string(rune('a'+n)), 64) }
	verdict := func(id, campaign, run, revision, outcome string, evidence int, minutes int) domain.MigrationQualityVerdict {
		payload := qualityevidence.MigrationVerdict{Schema: qualityevidence.MigrationVerdictSchema, CampaignID: campaign, Endpoint: "support-bot", BindingID: "binding-1", CandidateDeployment: "qwen-small", CandidateRevisionID: revision, ReferenceEvidenceDigest: digest(5), CandidateEvidenceDigest: digest(evidence), Suite: "support", SuiteVersion: "1", Evaluator: qualitycheck.GradedEvaluator, EvaluatorVersion: qualitycheck.GradedEvaluatorVersion, MarginPercent: 5, Verdict: outcome, Code: "fixture", EvaluatedAt: at}
		envelope, signErr := passport.Sign(payload, key)
		if signErr != nil {
			t.Fatal(signErr)
		}
		return domain.MigrationQualityVerdict{ID: id, TenantID: "tenant-a", CampaignID: campaign, CandidateRunID: run, RevisionID: revision, Verdict: outcome, Code: "fixture", PayloadJSON: envelope.PayloadJSON, PayloadDigest: envelope.Digest, Signature: envelope.Signature, PublicKey: envelope.PublicKey, Algorithm: envelope.Algorithm, KeyID: envelope.KeyID, CreatedAt: at.Add(time.Duration(minutes) * time.Minute)}
	}
	row := func(id, evaluator string, evidence int) domain.QualityEvidence {
		return domain.QualityEvidence{ID: id, RevisionID: "rev-1", Suite: "support", Evaluator: evaluator, EvaluatorVersion: "3", PayloadDigest: digest(evidence)}
	}
	pass := verdict("pass", "run-1", "candidate-1", "rev-1", "PASS", 0, 1)
	block := verdict("later-block", "run-1", "candidate-1", "rev-1", "BLOCK", 1, 2)
	unread := verdict("unread", "run-2", "candidate-2", "rev-1", "PASS", 3, 1)
	forged := verdict("forged", "run-3", "candidate-3", "rev-1", "PASS", 4, 1)
	forged.CampaignID = "another-run"
	principal := domain.Principal{ID: "operator", TenantID: "tenant-a", Name: "operator", Role: string(authz.Operator), Scopes: authz.DefaultScopeNames(authz.Operator)}
	evidence := []domain.QualityEvidence{row("graded", qualitycheck.GradedEvaluator, 0), row("unnamed", qualitycheck.GradedEvaluator, 2), row("customer", "offline", 0), row("run-unread", qualitycheck.GradedEvaluator, 3), row("forged-row", qualitycheck.GradedEvaluator, 4)}
	list := func(namingErr error) map[string]map[string]any {
		t.Helper()
		store := &gradedRowsStore{
			fakeQualityEvidenceStore: &fakeQualityEvidenceStore{fakeStore: &fakeStore{principal: principal}, evidence: evidence},
			named:                    []domain.MigrationQualityVerdict{pass, unread, forged},
			namingErr:                namingErr,
			setups:                   map[string][]domain.MigrationQualityVerdict{"run-1/candidate-1/rev-1": {block, pass}},
		}
		response := serve((API{Store: store, Authenticator: store}).Handler(), http.MethodGet, "/api/v1/deployments/qwen-small/quality-evidence", "token", "")
		var body struct {
			Data []map[string]any `json:"data"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || response.Code != http.StatusOK || len(body.Data) != len(evidence) {
			t.Fatalf("status=%d body=%s err=%v", response.Code, response.Body.String(), err)
		}
		views := map[string]map[string]any{}
		for _, view := range body.Data {
			views[view["id"].(string)] = view
		}
		return views
	}
	check := func(name string, views map[string]map[string]any, want map[string]map[string]any) {
		t.Helper()
		for id, expected := range want {
			for _, field := range []string{"campaign_id", "candidate_run_id", "migration_verdict_id", "migration_verdict", "migration_verdict_read"} {
				if views[id][field] != expected[field] {
					t.Errorf("%s: %s: %s = %v, want %v", name, id, field, views[id][field], expected[field])
				}
			}
		}
	}
	check("read", list(nil), map[string]map[string]any{
		"graded":     {"campaign_id": "run-1", "candidate_run_id": "candidate-1", "migration_verdict_id": "later-block", "migration_verdict": "BLOCK", "migration_verdict_read": true},
		"unnamed":    {"migration_verdict_read": true},
		"customer":   {},
		"run-unread": {"campaign_id": "run-2", "candidate_run_id": "candidate-2", "migration_verdict_read": false},
		"forged-row": {"migration_verdict_read": true},
	})
	check("the lookup failed", list(errors.New("connection reset")), map[string]map[string]any{
		"graded":     {"migration_verdict_read": false},
		"unnamed":    {"migration_verdict_read": false},
		"customer":   {},
		"run-unread": {"migration_verdict_read": false},
		"forged-row": {"migration_verdict_read": false},
	})
}

// A migration campaign's response says which kind of baseline it is compared
// with, as recorded when it was created. One created before the kind was
// recorded reads unknown, not a guess from the binding it names, which may
// have changed since. Other campaigns carry no migration.
func TestMigrationCampaignStatesItsRecordedBaselineKind(t *testing.T) {
	stored, err := json.Marshal(optimizer.Proposal{Input: optimizer.Request{Migration: &optimizer.MigrationBaseline{Endpoint: "support-bot", Binding: "qwen-32b", Dialect: optimizer.MigrationDialectOpenAICompatible, MaxQualityRegressionPercent: 5}}})
	if err != nil {
		t.Fatal(err)
	}
	for recorded, want := range map[string]string{domain.MigrationBaselineDeployment: "deployment", domain.MigrationBaselineClosedAPI: "closed_api", "": "unknown"} {
		encoded, err := json.Marshal(optimizationCampaignResponse(domain.OptimizationCampaign{ProposalJSON: string(stored), MigrationBaselineKind: recorded}, campaignQualityInputs{}))
		if err != nil {
			t.Fatal(err)
		}
		var body struct {
			Migration map[string]any `json:"migration"`
		}
		if err = json.Unmarshal(encoded, &body); err != nil {
			t.Fatal(err)
		}
		if body.Migration["baseline_kind"] != want || body.Migration["endpoint"] != "support-bot" || body.Migration["binding"] != "qwen-32b" || body.Migration["dialect"] != "openai-compatible" || body.Migration["max_quality_regression_percent"] != 5.0 || len(body.Migration) != 5 {
			t.Fatalf("recorded %q: migration %v, want baseline_kind %q", recorded, body.Migration, want)
		}
	}
	plain, err := json.Marshal(optimizationCampaignResponse(domain.OptimizationCampaign{ProposalJSON: `{"schema_version":"infercrane.optimizer.proposal/v1"}`, MigrationBaselineKind: domain.MigrationBaselineDeployment}, campaignQualityInputs{}))
	if err != nil || strings.Contains(string(plain), `"migration"`) || strings.Contains(string(plain), "baseline_kind") {
		t.Fatalf("a campaign without a migration: %s %v", plain, err)
	}
}

// expected_plan_id, when sent, names a plan: an empty or blank value is
// refused rather than read as absent, and so is one over 255 characters,
// without echoing it. Nothing reaches the store.
func TestAStepsExpectedPlanMustNameAPlan(t *testing.T) {
	proofStore, handler := migrationAPI(t)
	long := strings.Repeat("p", 256)
	for name, value := range map[string]string{"empty": `""`, "blank": `"   "`, "too long": `"` + long + `"`} {
		before := len(proofStore.stagedWith)
		response := serve(handler, http.MethodPost, "/api/v1/endpoints/support-bot/migration", "token", `{"step":"rollback","expected_plan_id":`+value+`}`)
		if response.Code != http.StatusUnprocessableEntity || !strings.Contains(response.Body.String(), "validation_failed") || strings.Contains(response.Body.String(), long) || len(proofStore.stagedWith) != before {
			t.Errorf("%s: status=%d body=%s staged=%v", name, response.Code, response.Body.String(), proofStore.stagedWith[before:])
		}
	}
	proofStore.stage = store.MigrationStage{Step: "rollback", Activated: true}
	if response := serve(handler, http.MethodPost, "/api/v1/endpoints/support-bot/migration", "token", `{"step":"rollback"}`); response.Code != http.StatusOK || proofStore.stagedWith[len(proofStore.stagedWith)-1] != "tenant-a/support-bot/rollback//0/1h0m0s/" {
		t.Fatalf("without the field: status=%d staged=%v", response.Code, proofStore.stagedWith)
	}
}
