package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/infercrane/infercrane/internal/domain"
	"github.com/infercrane/infercrane/internal/releaseguard"
)

// later moves a verdict's record time, so a test does not depend on two
// inserts landing at different instants.
func later(t *testing.T, ctx context.Context, s *Store, verdict domain.MigrationQualityVerdict, by time.Duration) domain.MigrationQualityVerdict {
	t.Helper()
	verdict.CreatedAt = verdict.CreatedAt.Add(by)
	if _, err := s.ExecContext(ctx, `UPDATE migration_quality_verdicts SET created_at=? WHERE id=?`, verdict.CreatedAt, verdict.ID); err != nil {
		t.Fatal(err)
	}
	return verdict
}

// at records a verdict at another's instant, to the microsecond.
func at(t *testing.T, ctx context.Context, s *Store, verdict domain.MigrationQualityVerdict, instant time.Time) {
	t.Helper()
	if _, err := s.ExecContext(ctx, `UPDATE migration_quality_verdicts SET created_at=? WHERE id=?`, instant, verdict.ID); err != nil {
		t.Fatal(err)
	}
}

// refusedFor reports whether a step was refused, without an error, because
// a verdict superseded its PASS, and names that verdict.
func refusedFor(stage MigrationStage, err error, by domain.MigrationQualityVerdict) bool {
	return err == nil && !stage.Activated && stage.Evaluation.Decision == "REJECT" && strings.Contains(stage.Evaluation.ReasonCodesJSON, `"migration_verdict_superseded"`) && strings.Contains(stage.Evaluation.MetricsJSON, by.ID)
}

// A cited PASS is superseded by any BLOCK or UNKNOWN for the same run and
// revision that is not strictly older: a newer one, or one recorded at the
// same instant. The guard refuses the canary with migration_verdict_superseded,
// naming that verdict, and the endpoint stays where it was. A PASS recorded
// later does not lift the refusal of the older PASS; the newer PASS is the
// one to cite.
func TestMigrationCanaryRefusesASupersededPass(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	for name, test := range map[string]struct {
		verdict string
		tie     bool
	}{"a newer UNKNOWN": {releaseguard.QualityUnknown, false}, "a newer BLOCK": {releaseguard.QualityBlock, false}, "a BLOCK at the same instant": {releaseguard.QualityBlock, true}} {
		t.Run(name, func(t *testing.T) {
			f := newMigrationFixture(t, ctx, s)
			before := activePlan(t, ctx, s, f.endpoint.Name)
			pass := f.verdict(t, ctx, s, releaseguard.QualityPass, f.deployment.ActiveRevisionID)
			replaced := f.verdict(t, ctx, s, test.verdict, f.deployment.ActiveRevisionID)
			if test.tie {
				at(t, ctx, s, replaced, pass.CreatedAt)
			} else {
				replaced = later(t, ctx, s, replaced, time.Second)
			}
			activated, _, err := s.StartMigrationCanary(ctx, "global", f.endpoint.Name, pass.ID)
			if activated || !errors.Is(err, domain.ErrMigrationVerdictSuperseded) {
				t.Fatalf("a superseded PASS: activated=%v err=%v", activated, err)
			}
			stage, err := s.StageMigration(ctx, "global", f.endpoint.Name, MigrationStepCanary, pass.ID, 0, time.Hour, "")
			if !refusedFor(stage, err, replaced) {
				t.Fatalf("the refusal does not say why: %+v %v", stage.Evaluation, err)
			}
			if now := activePlan(t, ctx, s, f.endpoint.Name); now.ID != before.ID {
				t.Fatalf("the endpoint moved: %s -> %s", before.ID, now.ID)
			}
			again := later(t, ctx, s, f.verdict(t, ctx, s, releaseguard.QualityPass, f.deployment.ActiveRevisionID), 2*time.Second)
			if stage, err = s.StageMigration(ctx, "global", f.endpoint.Name, MigrationStepCanary, pass.ID, 0, time.Hour, ""); !refusedFor(stage, err, replaced) {
				t.Fatalf("a later PASS lifted the older PASS's refusal: %+v %v", stage.Evaluation, err)
			}
			if activated, _, err = s.StartMigrationCanary(ctx, "global", f.endpoint.Name, again.ID); err != nil || !activated {
				t.Fatalf("the newer PASS's canary: activated=%v err=%v", activated, err)
			}
		})
	}
}

// Verdicts for another candidate run, or another revision of the setup, do
// not supersede a PASS.
func TestMigrationVerdictsOfAnotherRunOrRevisionSupersedeNothing(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	f := newMigrationFixture(t, ctx, s)
	pass := f.verdict(t, ctx, s, releaseguard.QualityPass, f.deployment.ActiveRevisionID)
	otherRevision := f.verdict(t, ctx, s, releaseguard.QualityBlock, "another-revision")
	later(t, ctx, s, otherRevision, time.Second)
	otherRun := f.verdict(t, ctx, s, releaseguard.QualityBlock, f.deployment.ActiveRevisionID)
	if _, err := s.ExecContext(ctx, `UPDATE migration_quality_verdicts SET candidate_run_id='another-run',created_at=? WHERE id=?`, pass.CreatedAt.Add(time.Second), otherRun.ID); err != nil {
		t.Fatal(err)
	}
	if activated, _, err := s.StartMigrationCanary(ctx, "global", f.endpoint.Name, pass.ID); err != nil || !activated {
		t.Fatalf("another run's or revision's BLOCK refused the canary: activated=%v err=%v", activated, err)
	}
}

// A canary serving on a PASS that a BLOCK supersedes afterwards goes no
// further: primary is refused, naming the BLOCK. Rollback cites no verdict
// and is taken.
func TestMigrationPrimaryRefusesASupersededPassAndRollbackStaysOpen(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	f := newMigrationFixture(t, ctx, s)
	pass := f.verdict(t, ctx, s, releaseguard.QualityPass, f.deployment.ActiveRevisionID)
	if activated, _, err := s.StartMigrationCanary(ctx, "global", f.endpoint.Name, pass.ID); err != nil || !activated {
		t.Fatalf("canary: activated=%v err=%v", activated, err)
	}
	canary := activePlan(t, ctx, s, f.endpoint.Name)
	block := later(t, ctx, s, f.verdict(t, ctx, s, releaseguard.QualityBlock, f.deployment.ActiveRevisionID), time.Second)
	stage, err := s.StageMigration(ctx, "global", f.endpoint.Name, MigrationStepPrimary, "", 0, time.Hour, "")
	if !refusedFor(stage, err, block) {
		t.Fatalf("primary on a superseded PASS: %+v %v", stage.Evaluation, err)
	}
	if now := activePlan(t, ctx, s, f.endpoint.Name); now.ID != canary.ID {
		t.Fatalf("a refused primary moved the endpoint: %+v", now)
	}
	rollback, err := s.StageMigration(ctx, "global", f.endpoint.Name, MigrationStepRollback, "", 0, time.Hour, "")
	if err != nil || !rollback.Activated {
		t.Fatalf("rollback under a superseded PASS: %+v %v", rollback.Evaluation, err)
	}
	if now := activePlan(t, ctx, s, f.endpoint.Name); now.MigrationVerdictID != "" || len(now.Bindings) != 1 || now.Bindings[0].BindingID != f.closedAPI.ID {
		t.Fatalf("after the rollback: %+v", now)
	}
}

// openModelPrimary takes an open-model migration through its canary to
// primary on pass, with requests on both models for Release Guard to compare.
func openModelPrimary(t *testing.T, ctx context.Context, s *Store, m openModelMigration, pass domain.MigrationQualityVerdict) {
	t.Helper()
	if stage, err := s.StageMigration(ctx, "global", m.endpoint.Name, MigrationStepCanary, pass.ID, 0, time.Hour, ""); err != nil || !stage.Activated {
		t.Fatalf("canary: %+v %v", stage.Evaluation, err)
	}
	policy, err := s.EndpointReleaseGuardPolicy(ctx, "global", m.endpoint.Name)
	if err != nil {
		t.Fatal(err)
	}
	policy.Enabled, policy.MinimumRequests, policy.MaxTTFTRegressionPercent, policy.MaxLatencyRegressionPercent = true, 2, 300, 300
	if _, err = s.SetEndpointReleaseGuardPolicy(ctx, "global", m.endpoint.Name, policy); err != nil {
		t.Fatal(err)
	}
	for index, ttft := range []float64{300, 320} {
		input, cached, output, served := 100, 0, 20, ttft
		if err = s.RecordRequest(ctx, domain.InferenceRecord{RequestID: "big-superseded-" + string(rune('a'+index)) + m.suffix, TenantID: "global", EndpointID: m.endpoint.ID, BindingID: m.big.ID, DeploymentID: m.bigDeployment.ID, RevisionID: m.bigDeployment.ActiveRevisionID, OperationName: "chat", StartedAt: time.Now().UTC(), StatusCode: 200, LatencyMS: served * 2, TTFTMS: &served, InputTokens: &input, OutputTokens: &output, CachedInputTokens: &cached}); err != nil {
			t.Fatal(err)
		}
	}
	m.record(t, ctx, s, m.small, "small-superseded-1", 250, 100, 0, 20)
	m.record(t, ctx, s, m.small, "small-superseded-2", 260, 100, 0, 20)
	if stage, err := s.StageMigration(ctx, "global", m.endpoint.Name, MigrationStepPrimary, "", 0, time.Hour, ""); err != nil || !stage.Activated {
		t.Fatalf("primary: %+v %v", stage.Evaluation, err)
	}
}

// From an open model, finish and an abandon that would leave the new model
// serving alone rest on the PASS: a BLOCK that supersedes it refuses both,
// and traffic stays where it is. Rollback, and abandon back to the current
// model, are taken.
func TestOpenModelFinishAndAbandonRefuseASupersededPass(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	t.Run("finish", func(t *testing.T) {
		m := newOpenModelMigration(t, ctx, s)
		pass := m.verdictAgainst(t, ctx, s, m.big, releaseguard.QualityPass, m.deployment.ActiveRevisionID)
		openModelPrimary(t, ctx, s, m, pass)
		primary := activePlan(t, ctx, s, m.endpoint.Name)
		block := later(t, ctx, s, m.verdictAgainst(t, ctx, s, m.big, releaseguard.QualityBlock, m.deployment.ActiveRevisionID), time.Second)
		stage, err := s.StageMigration(ctx, "global", m.endpoint.Name, MigrationStepFinish, "", 0, time.Hour, "")
		if !refusedFor(stage, err, block) {
			t.Fatalf("finish on a superseded PASS: %+v %v", stage.Evaluation, err)
		}
		// The hint names both models and the two ways out.
		if hint := stage.Evaluation.MetricsJSON; !strings.Contains(hint, "The new model, "+m.deployment.Name) || !strings.Contains(hint, "Start the current model, "+m.bigDeployment.Name) || !strings.Contains(hint, "run a new Proof for "+m.deployment.Name) {
			t.Fatalf("the refusal's hint does not say what to do: %s", hint)
		}
		if now := activePlan(t, ctx, s, m.endpoint.Name); now.ID != primary.ID {
			t.Fatalf("a refused finish moved the endpoint: %+v", now)
		}
		if stage, err = s.StageMigration(ctx, "global", m.endpoint.Name, MigrationStepRollback, "", 0, time.Hour, ""); err != nil || !stage.Activated {
			t.Fatalf("rollback under a superseded PASS: %+v %v", stage.Evaluation, err)
		}
	})
	t.Run("abandon", func(t *testing.T) {
		m := newOpenModelMigration(t, ctx, s)
		pass := m.verdictAgainst(t, ctx, s, m.big, releaseguard.QualityPass, m.deployment.ActiveRevisionID)
		if stage, err := s.StageMigration(ctx, "global", m.endpoint.Name, MigrationStepCanary, pass.ID, 0, time.Hour, ""); err != nil || !stage.Activated {
			t.Fatalf("canary: %+v %v", stage.Evaluation, err)
		}
		canary := activePlan(t, ctx, s, m.endpoint.Name)
		block := later(t, ctx, s, m.verdictAgainst(t, ctx, s, m.big, releaseguard.QualityBlock, m.deployment.ActiveRevisionID), time.Second)
		// The large model down: abandon would leave the small model alone.
		if err := s.SetTargetHealth(ctx, m.bigTarget.ID, "unhealthy"); err != nil {
			t.Fatal(err)
		}
		stage, err := s.StageMigration(ctx, "global", m.endpoint.Name, MigrationStepAbandon, "", 0, time.Hour, "")
		if !refusedFor(stage, err, block) {
			t.Fatalf("abandon to the small model on a superseded PASS: %+v %v", stage.Evaluation, err)
		}
		if now := activePlan(t, ctx, s, m.endpoint.Name); now.ID != canary.ID {
			t.Fatalf("a refused abandon moved the endpoint: %+v", now)
		}
		// The large model back: abandon goes back to it.
		if err = s.SetTargetHealth(ctx, m.bigTarget.ID, "healthy"); err != nil {
			t.Fatal(err)
		}
		if stage, err = s.StageMigration(ctx, "global", m.endpoint.Name, MigrationStepAbandon, "", 0, time.Hour, ""); err != nil || !stage.Activated {
			t.Fatalf("abandon back to the large model: %+v %v", stage.Evaluation, err)
		}
		if now := activePlan(t, ctx, s, m.endpoint.Name); now.MigrationVerdictID != "" || len(now.Bindings) != 1 || now.Bindings[0].BindingID != m.big.ID {
			t.Fatalf("after abandoning to the large model: %+v", now)
		}
	})
}

// waitForLockWait waits until a statement matching pattern waits on a lock.
func waitForLockWait(t *testing.T, ctx context.Context, s *Store, pattern string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		var waiting int
		if err := s.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_stat_activity WHERE wait_event_type='Lock' AND query LIKE ?`, pattern).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no statement like %q waited on a lock", pattern)
}

// A BLOCK recorded after the guard read the verdicts, and before the step
// activates, is found under the endpoint's lock. The step is refused without
// an error, as the guard refuses: a REJECT recorded after the guard's PASS,
// with the reason and the BLOCK, and the endpoint stays where it was. The
// test holds the evaluations table, so the guard waits to record its PASS
// after it read the verdicts, and records the BLOCK meanwhile.
func TestMigrationActivationRefusesAPassSupersededAfterTheGuard(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	for _, step := range []string{MigrationStepCanary, MigrationStepFinish} {
		t.Run(step, func(t *testing.T) {
			var m openModelMigration
			var pass domain.MigrationQualityVerdict
			var record func() domain.MigrationQualityVerdict
			if step == MigrationStepCanary {
				m.migrationFixture = newMigrationFixture(t, ctx, s)
				pass = m.verdict(t, ctx, s, releaseguard.QualityPass, m.deployment.ActiveRevisionID)
				record = func() domain.MigrationQualityVerdict {
					return m.verdict(t, ctx, s, releaseguard.QualityUnknown, m.deployment.ActiveRevisionID)
				}
			} else {
				m = newOpenModelMigration(t, ctx, s)
				pass = m.verdictAgainst(t, ctx, s, m.big, releaseguard.QualityPass, m.deployment.ActiveRevisionID)
				openModelPrimary(t, ctx, s, m, pass)
				record = func() domain.MigrationQualityVerdict {
					return m.verdictAgainst(t, ctx, s, m.big, releaseguard.QualityUnknown, m.deployment.ActiveRevisionID)
				}
			}
			before := activePlan(t, ctx, s, m.endpoint.Name)
			hold, err := s.beginTx(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer hold.Rollback()
			if _, err = hold.ExecContext(ctx, `LOCK TABLE endpoint_release_guard_evaluations IN SHARE MODE`); err != nil {
				t.Fatal(err)
			}
			type result struct {
				stage MigrationStage
				err   error
			}
			done := make(chan result, 1)
			go func() {
				verdictID := ""
				if step == MigrationStepCanary {
					verdictID = pass.ID
				}
				stage, err := s.StageMigration(ctx, "global", m.endpoint.Name, step, verdictID, 0, time.Hour, "")
				done <- result{stage, err}
			}()
			waitForLockWait(t, ctx, s, "INSERT INTO endpoint_release_guard_evaluations%")
			replaced := record()
			if err = hold.Commit(); err != nil {
				t.Fatal(err)
			}
			got := <-done
			if !refusedFor(got.stage, got.err, replaced) || !strings.Contains(got.stage.Evaluation.MetricsJSON, `"refused_at":"activation"`) {
				t.Fatalf("an activation on a PASS superseded after the guard: %+v %v", got.stage.Evaluation, got.err)
			}
			if now := activePlan(t, ctx, s, m.endpoint.Name); now.ID != before.ID {
				t.Fatalf("the endpoint moved: %s -> %s", before.ID, now.ID)
			}
			var newest string
			if err = s.QueryRowContext(ctx, `SELECT id FROM endpoint_release_guard_evaluations WHERE endpoint_id=? AND candidate_serving_plan_id=? ORDER BY created_at DESC,id DESC LIMIT 1`, m.endpoint.ID, got.stage.Plan.ID).Scan(&newest); err != nil || newest != got.stage.Evaluation.ID {
				t.Fatalf("the newest evaluation of the step's plan is %q, not the refusal %q (%v)", newest, got.stage.Evaluation.ID, err)
			}
		})
	}
}

// A verdict write takes the endpoint row's lock, as an activation does, and
// the database stamps its created_at inside the locked insert: it waits while
// a step holds the endpoint, and its created_at is not before the database's
// clock when the step let go.
func TestMigrationVerdictWriteWaitsForTheEndpointLock(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	f := newMigrationFixture(t, ctx, s)
	hold, err := s.beginTx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Rollback()
	var locked string
	if err = hold.QueryRowContext(ctx, `SELECT id FROM endpoints WHERE id=? FOR UPDATE`, f.endpoint.ID).Scan(&locked); err != nil {
		t.Fatal(err)
	}
	type result struct {
		verdict domain.MigrationQualityVerdict
		err     error
	}
	done := make(chan result, 1)
	go func() {
		verdict, err := f.recordVerdict(t, ctx, s, f.closedAPI, releaseguard.QualityBlock, f.deployment.ActiveRevisionID)
		done <- result{verdict, err}
	}()
	waitForLockWait(t, ctx, s, "SELECT id FROM endpoints WHERE id=% FOR UPDATE")
	var released time.Time
	if err = hold.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&released); err != nil {
		t.Fatal(err)
	}
	if err = hold.Commit(); err != nil {
		t.Fatal(err)
	}
	got := <-done
	if got.err != nil || got.verdict.CreatedAt.Before(released) {
		t.Fatalf("the verdict was recorded at %s, before the endpoint was let go at %s (%v)", got.verdict.CreatedAt, released, got.err)
	}
}

// A canary and a BLOCK for its PASS taken at once: the canary is refused for
// the BLOCK (by the guard, or under the endpoint's lock), or it landed first,
// and then the BLOCK refuses primary. Either way nothing goes further on that
// PASS. That the two writes take one lock in turn is checked above
// (TestMigrationVerdictWriteWaitsForTheEndpointLock); created_at is the
// database's clock and the endpoint's updated_at the writer's, so the two are
// not compared here.
func TestMigrationActivationAndAVerdictWriteSerialize(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	for round := range 12 {
		f := newMigrationFixture(t, ctx, s)
		pass := f.verdict(t, ctx, s, releaseguard.QualityPass, f.deployment.ActiveRevisionID)
		start := make(chan struct{})
		staged := make(chan MigrationStage, 1)
		stageErr := make(chan error, 1)
		recorded := make(chan domain.MigrationQualityVerdict, 1)
		recordErr := make(chan error, 1)
		go func() {
			<-start
			stage, err := s.StageMigration(ctx, "global", f.endpoint.Name, MigrationStepCanary, pass.ID, 0, time.Hour, "")
			staged <- stage
			stageErr <- err
		}()
		go func() {
			<-start
			verdict, err := f.recordVerdict(t, ctx, s, f.closedAPI, releaseguard.QualityBlock, f.deployment.ActiveRevisionID)
			recorded <- verdict
			recordErr <- err
		}()
		close(start)
		stage, block := <-staged, <-recorded
		if err := <-stageErr; err != nil {
			t.Fatalf("round %d: the canary: %v", round, err)
		}
		if err := <-recordErr; err != nil {
			t.Fatalf("round %d: the BLOCK: %v", round, err)
		}
		if !stage.Activated {
			if !refusedFor(stage, nil, block) {
				t.Fatalf("round %d: refused for another reason: %+v", round, stage.Evaluation)
			}
			continue
		}
		if primary, err := s.StageMigration(ctx, "global", f.endpoint.Name, MigrationStepPrimary, "", 0, time.Hour, ""); !refusedFor(primary, err, block) {
			t.Fatalf("round %d: the canary landed, and primary went on despite the BLOCK: %+v %v", round, primary.Evaluation, err)
		}
	}
}

// Under the endpoint's lock, a plan rests on the active canary's PASS only
// when it serves the verdict's own deployment without the baseline (finish,
// abandon to the new model), or cites the verdict itself. The baseline alone,
// or a plan to another binding, rests on no PASS.
func TestMigrationPlanRestsOnThePassOnlyForTheJudgedDeployment(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	f := newMigrationFixture(t, ctx, s)
	pass := f.verdict(t, ctx, s, releaseguard.QualityPass, f.deployment.ActiveRevisionID)
	if activated, _, err := s.StartMigrationCanary(ctx, "global", f.endpoint.Name, pass.ID); err != nil || !activated {
		t.Fatalf("canary: activated=%v err=%v", activated, err)
	}
	canary := activePlan(t, ctx, s, f.endpoint.Name)
	owned := ""
	for _, planned := range canary.Bindings {
		if planned.BindingID != f.closedAPI.ID {
			owned = planned.BindingID
		}
	}
	other, err := s.AddTarget(ctx, domain.Target{Name: "other-api-" + f.suffix, URL: "https://other.invalid", Provider: "external", Runtime: "openai-compatible", UpstreamModel: "other-model"})
	if err != nil {
		t.Fatal(err)
	}
	third, err := s.CreateBackendBinding(ctx, "global", domain.BackendBinding{EndpointID: f.endpoint.ID, Name: "other", Kind: "external", OwnershipMode: "traffic-managed", TargetID: other.ID})
	if err != nil {
		t.Fatal(err)
	}
	spec := func(bindingID string) string {
		_, body, err := normalizePlan("manual", []domain.ServingPlanBinding{{BindingID: bindingID, Priority: 0, Weight: 100}}, "")
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	tx, err := s.beginTx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for name, test := range map[string]struct {
		planVerdict, spec string
		restsOn           bool
	}{
		"the new model alone":    {"", spec(owned), true},
		"the baseline alone":     {"", spec(f.closedAPI.ID), false},
		"another binding alone":  {"", spec(third.ID), false},
		"a plan citing the PASS": {pass.ID, canary.SpecJSON, true},
	} {
		got, err := migrationPassRestedOn(ctx, tx, "global", canary.ID, test.planVerdict, test.spec)
		if err != nil || (got != nil) != test.restsOn || (got != nil && got.ID != pass.ID) {
			t.Errorf("%s: rests on %+v (%v), want %v", name, got, err, test.restsOn)
		}
	}
}

// A graded row's verdicts are found by the evidence digest their signed
// payload names, newest first, and only in the row's tenant.
func TestMigrationVerdictsAreFoundByTheEvidenceTheyName(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	f := newMigrationFixture(t, ctx, s)
	first := f.verdict(t, ctx, s, releaseguard.QualityPass, f.deployment.ActiveRevisionID)
	second := later(t, ctx, s, f.verdict(t, ctx, s, releaseguard.QualityBlock, f.deployment.ActiveRevisionID), time.Second)
	named := "sha256:" + strings.Repeat("b", 64) // the fixture's candidate evidence digest
	found, err := s.MigrationVerdictsNamingEvidence(ctx, "global", []string{named})
	ids := map[string]int{}
	for index, verdict := range found {
		ids[verdict.ID] = index
	}
	if err != nil || ids[second.ID] > ids[first.ID] {
		t.Fatalf("verdicts naming the evidence: %+v %v", found, err)
	}
	if _, ok := ids[first.ID]; !ok {
		t.Fatalf("the first verdict was not found: %+v", found)
	}
	if _, ok := ids[second.ID]; !ok {
		t.Fatalf("the second verdict was not found: %+v", found)
	}
	for name, query := range map[string]struct {
		tenant  string
		digests []string
	}{"another digest": {"global", []string{"sha256:" + strings.Repeat("c", 64)}}, "another tenant": {"other-tenant", []string{named}}, "no digest": {"global", nil}} {
		if rows, err := s.MigrationVerdictsNamingEvidence(ctx, query.tenant, query.digests); err != nil || len(rows) != 0 {
			t.Errorf("%s: %+v %v", name, rows, err)
		}
	}
}

// The endpoint read uses the switch's rule: the PASS a canary serves on holds
// until a BLOCK or UNKNOWN for its run and revision is recorded no earlier
// than it (a tie fails closed); another run's or revision's verdict changes
// nothing. A verdict that is not found, or not a PASS, is an error, never a
// PASS that holds.
func TestMigrationPassSupersededByReadsTheSwitchRule(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, ctx)
	f := newMigrationFixture(t, ctx, s)
	pass := f.verdict(t, ctx, s, releaseguard.QualityPass, f.deployment.ActiveRevisionID)
	if activated, _, err := s.StartMigrationCanary(ctx, "global", f.endpoint.Name, pass.ID); err != nil || !activated {
		t.Fatalf("canary: activated=%v err=%v", activated, err)
	}
	cited := activePlan(t, ctx, s, f.endpoint.Name).MigrationVerdictID
	if cited != pass.ID {
		t.Fatalf("the canary cites %q, not the PASS %q", cited, pass.ID)
	}
	if by, err := s.MigrationPassSupersededBy(ctx, "global", cited); err != nil || by != nil {
		t.Fatalf("a PASS that holds: by=%+v err=%v", by, err)
	}
	otherRevision := later(t, ctx, s, f.verdict(t, ctx, s, releaseguard.QualityBlock, "another-revision"), time.Second)
	if by, err := s.MigrationPassSupersededBy(ctx, "global", cited); err != nil || by != nil {
		t.Fatalf("another revision's BLOCK %s superseded it: by=%+v err=%v", otherRevision.ID, by, err)
	}
	if by, err := s.MigrationPassSupersededBy(ctx, "another-tenant", cited); !errors.Is(err, domain.ErrNotFound) || by != nil {
		t.Fatalf("another tenant read the PASS: by=%+v err=%v", by, err)
	}
	tie := f.verdict(t, ctx, s, releaseguard.QualityUnknown, f.deployment.ActiveRevisionID)
	at(t, ctx, s, tie, pass.CreatedAt)
	if by, err := s.MigrationPassSupersededBy(ctx, "global", cited); err != nil || by == nil || by.ID != tie.ID {
		t.Fatalf("an UNKNOWN at the PASS's instant: by=%+v err=%v", by, err)
	}
	block := later(t, ctx, s, f.verdict(t, ctx, s, releaseguard.QualityBlock, f.deployment.ActiveRevisionID), 2*time.Second)
	if by, err := s.MigrationPassSupersededBy(ctx, "global", cited); err != nil || by == nil || by.ID != block.ID || by.Verdict != releaseguard.QualityBlock {
		t.Fatalf("the newest superseding verdict is the BLOCK %s: by=%+v err=%v", block.ID, by, err)
	}
	if _, err := s.MigrationPassSupersededBy(ctx, "global", "no-such-verdict"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("an unknown verdict: %v", err)
	}
	if by, err := s.MigrationPassSupersededBy(ctx, "global", block.ID); err == nil || by != nil {
		t.Fatalf("a cited BLOCK read as a PASS: by=%+v err=%v", by, err)
	}
}
