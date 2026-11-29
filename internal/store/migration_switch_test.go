package store

import (
	"testing"

	"github.com/infercrane/infercrane/internal/domain"
)

func TestReducedCanaryWeightsInterleave(t *testing.T) {
	for _, test := range []struct{ left, right, wantLeft, wantRight int }{{500, 9500, 1, 19}, {250, 9750, 1, 39}, {1, 9999, 1, 9999}, {300, 9700, 3, 97}} {
		left, right := reducedWeights(test.left, test.right)
		if left != test.wantLeft || right != test.wantRight {
			t.Fatalf("reducedWeights(%d, %d) = %d, %d", test.left, test.right, left, right)
		}
	}
}

func plan(policy, verdict string, bindings ...string) domain.ServingPlan {
	out := domain.ServingPlan{RoutingPolicy: policy, MigrationVerdictID: verdict}
	for index, id := range bindings {
		out.Bindings = append(out.Bindings, domain.ServingPlanBinding{BindingID: id, Priority: index, Weight: 1})
	}
	return out
}

// The baseline of a migration is the binding its verdict names, a closed
// API's or a deployment's. A change is a migration step only when it moves
// between that baseline and one owned deployment in the order canary,
// primary, then rollback or finish; anything else is not a step and gets the
// ordinary guard.
func TestMigrationTransitionFindsTheBaselineByItsVerdict(t *testing.T) {
	bindings := []domain.BackendBinding{
		{ID: "closed", Kind: "external"},
		{ID: "big", Kind: "deployment", DeploymentID: "dep-big"},
		{ID: "small", Kind: "deployment", DeploymentID: "dep-small"},
		{ID: "other", Kind: "deployment", DeploymentID: "dep-other"},
	}
	// v-closed judged the small model against the closed API; v-big against
	// the large model the endpoint already serves.
	verdicts := map[string]string{"v-closed": "closed", "v-big": "big"}
	baselineOf := func(p domain.ServingPlan) string { return verdicts[p.MigrationVerdictID] }
	cases := []struct {
		name              string
		active, candidate domain.ServingPlan
		step, owned, base string
	}{
		{"closed API canary", plan("manual", "", "closed"), plan("weighted", "v-closed", "small", "closed"), MigrationStepCanary, "small", "closed"},
		{"closed API primary", plan("weighted", "v-closed", "small", "closed"), plan("primary-fallback", "v-closed", "small", "closed"), MigrationStepPrimary, "small", "closed"},
		{"closed API rollback", plan("primary-fallback", "v-closed", "small", "closed"), plan("manual", "", "closed"), MigrationStepRollback, "small", "closed"},
		{"open model canary", plan("manual", "", "big"), plan("weighted", "v-big", "small", "big"), MigrationStepCanary, "small", "big"},
		{"open model canary, baseline listed first", plan("manual", "", "big"), plan("weighted", "v-big", "big", "small"), MigrationStepCanary, "small", "big"},
		{"open model primary", plan("weighted", "v-big", "small", "big"), plan("primary-fallback", "v-big", "small", "big"), MigrationStepPrimary, "small", "big"},
		{"open model rollback", plan("weighted", "v-big", "small", "big"), plan("manual", "", "big"), MigrationStepRollback, "small", "big"},
		// Lookalikes that must not pass as steps.
		{"canary leaving the baseline out", plan("manual", "", "big"), plan("weighted", "v-big", "small", "other"), "", "", ""},
		{"canary from another binding", plan("manual", "", "other"), plan("weighted", "v-big", "small", "big"), "", "", ""},
		{"finish on the owned model", plan("primary-fallback", "v-big", "small", "big"), plan("manual", "", "small"), MigrationStepFinish, "small", "big"},
		{"abandon from a canary", plan("weighted", "v-big", "small", "big"), plan("manual", "", "small"), MigrationStepAbandon, "small", "big"},
		// A closed API is never retired or abandoned: as before, a change to
		// the owned deployment alone is not a migration step.
		{"closed API: no finish", plan("primary-fallback", "v-closed", "small", "closed"), plan("manual", "", "small"), "", "", ""},
		{"closed API: no abandon", plan("weighted", "v-closed", "small", "closed"), plan("manual", "", "small"), "", "", ""},
		{"rollback to another deployment", plan("primary-fallback", "v-big", "small", "big"), plan("manual", "", "other"), "", "", ""},
		{"primary swapping the baseline", plan("weighted", "v-big", "small", "big"), plan("primary-fallback", "v-closed", "small", "closed"), "", "", ""},
		{"verdict without a baseline", plan("manual", "", "big"), plan("weighted", "v-unknown", "small", "big"), "", "", ""},
		{"canary to the closed API as owned", plan("manual", "", "big"), plan("weighted", "v-big", "closed", "big"), "", "", ""},
		{"three bindings", plan("manual", "", "big"), plan("weighted", "v-big", "small", "big", "other"), "", "", ""},
		{"no candidate change", plan("manual", "", "big"), domain.ServingPlan{}, "", "", ""},
	}
	for _, test := range cases {
		resolved := domain.ResolvedEndpoint{Bindings: bindings, ActivePlan: test.active}
		if test.candidate.RoutingPolicy != "" {
			candidate := test.candidate
			resolved.CandidatePlan = &candidate
		}
		step, owned, base := migrationTransition(resolved, baselineOf)
		if step != test.step || owned != test.owned || base != test.base {
			t.Errorf("%s: got (%q, %q, %q), want (%q, %q, %q)", test.name, step, owned, base, test.step, test.owned, test.base)
		}
	}
}
