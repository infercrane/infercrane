package main

import (
	"strings"
	"testing"
)

// endpoint inspect warns when the PASS the active plan serves on was
// replaced, or could not be read; it says nothing while the PASS holds or
// when the plan cites none.
func TestEndpointInspectWarnsOnAPassThatNoLongerHolds(t *testing.T) {
	plan := map[string]any{"id": "plan-canary", "migration_verdict_id": "verdict-pass"}
	superseded := activePlanPassWarning("support-bot", map[string]any{"active_plan": plan, "active_plan_pass_read": true,
		"active_plan_pass_superseded_by": map[string]any{"verdict_id": "verdict-block", "verdict": "BLOCK", "code": "quality_drop_exceeds_margin"}})
	for _, want := range []string{"verdict-pass", "another verdict for the same run and revision that is not a PASS", "BLOCK quality_drop_exceeds_margin (verdict-block)", "infercrane migrate rollback support-bot", "run a new Proof"} {
		if !strings.Contains(superseded, want) {
			t.Fatalf("the warning %q lacks %q", superseded, want)
		}
	}
	if unread := activePlanPassWarning("support-bot", map[string]any{"active_plan": plan, "active_plan_pass_read": false}); !strings.Contains(unread, "not known") {
		t.Fatalf("an unread PASS: %q", unread)
	}
	for name, response := range map[string]map[string]any{
		"holds":       {"active_plan": plan, "active_plan_pass_read": true},
		"no verdict":  {"active_plan": map[string]any{"id": "plan-single"}},
		"older plane": {"active_plan": plan},
	} {
		if warning := activePlanPassWarning("support-bot", response); warning != "" {
			t.Fatalf("%s: unexpected warning %q", name, warning)
		}
	}
}
