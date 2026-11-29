package apicontract

// Schemas of the change report (internal/changereport): every change tried
// on a workspace in a time window, by outcome, read from recorded state.

func changeReportSchemas() map[string]any {
	text := map[string]any{"type": "string"}
	count := map[string]any{"type": "integer", "minimum": 0}
	stamp := map[string]any{"type": "string", "format": "date-time"}
	maybe := map[string]any{"type": []any{"number", "null"}}
	object := func(required []string, properties map[string]any) map[string]any {
		return map[string]any{"type": "object", "additionalProperties": false, "required": required, "properties": properties}
	}
	orNull := func(schema map[string]any) map[string]any {
		return map[string]any{"oneOf": []any{schema, map[string]any{"type": "null"}}}
	}
	trigger := object([]string{"kind", "text"}, map[string]any{"kind": text, "text": text})
	run := object([]string{"id", "candidate_id", "purpose", "source"}, map[string]any{
		"id": text, "candidate_id": text,
		"purpose":  map[string]any{"type": "string", "enum": []string{"optimize", "upgrade", "migration"}},
		"upgrade":  map[string]any{"type": "string", "description": "What an upgrade Proof changed, in the proposal's words."},
		"source":   map[string]any{"type": "string", "enum": []string{"person", "stay_optimized"}, "description": "stay_optimized for a run a Stay optimized check proposed."},
		"triggers": map[string]any{"type": "array", "items": trigger, "description": "What the Stay optimized check reacted to."},
	})
	rollout := object([]string{"deployment", "revision_id"}, map[string]any{
		"deployment": text, "revision_id": text, "revision_number": map[string]any{"type": "integer"},
		"release_guard": map[string]any{"type": "string", "description": "The decision of the latest Release Guard evaluation of the revision; absent when none is recorded."},
		"watch":         map[string]any{"type": "string", "enum": []string{"observing", "accepted", "rolled_back", "failed"}, "description": "The state of Release Guard's watch after the rollout; absent when none is recorded."},
	})
	reason := object([]string{"code", "text"}, map[string]any{
		"code":   map[string]any{"type": "string", "description": "The recorded reason code: a run's failure code, or a code this report gives a rollout record."},
		"text":   map[string]any{"type": "string", "description": "The same reason in plain words."},
		"detail": map[string]any{"type": "array", "items": text, "description": "Further recorded reasons, word for word from the run report, the revision, or Release Guard."},
	})
	confirmation := object([]string{"change_percent", "noise_floor_percent", "decision"}, map[string]any{
		"change_percent": map[string]any{"type": "number"}, "noise_floor_percent": map[string]any{"type": "number"}, "decision": text})
	measured := object([]string{"change_percent", "noise_floor_percent", "decision", "basis", "confirmation", "hardware_class", "stand_in", "caveats"}, map[string]any{
		"metric":              map[string]any{"type": "string", "description": "The measured metric the run ranked on. Always a speed metric, never a price."},
		"change_percent":      map[string]any{"type": []any{"number", "null"}, "description": "The run report's own comparison of the setup with the current setup. Null when the run report holds none; not_comparable then says why."},
		"noise_floor_percent": maybe,
		"decision":            map[string]any{"type": "string", "enum": []string{"improved", "regressed", "no_measurable_difference", "unknown"}},
		"basis":               map[string]any{"type": "string", "enum": []string{"interleaved_control", "unknown"}, "description": "interleaved_control: each setup ran on its own server, in the same window."},
		"not_comparable":      text,
		"confirmation":        map[string]any{"type": "string", "enum": []string{"held", "did_not_hold", "not_measured", "not_applicable"}, "description": "Whether a gain repeated on fresh servers. not_applicable when the first window showed no gain."},
		"confirmation_window": confirmation,
		"hardware":            map[string]any{"type": "string", "description": "The accelerator the setup declares."},
		"hardware_class":      map[string]any{"type": "string", "enum": []string{"gpu", "simulated_cpu", "unknown"}},
		"stand_in":            map[string]any{"type": "boolean", "description": "True when the setup, or any setup of its run, ran on a CPU or a simulated accelerator. The comparison then proves the pipeline, never GPU speed."},
		"caveats":             map[string]any{"type": "array", "items": text, "description": "Everything that qualifies the numbers, in plain words. Show them wherever the numbers are shown."},
	})
	answers := object([]string{"verdict", "reason"}, map[string]any{
		"verdict": map[string]any{"type": "string", "enum": []string{"PASS", "WATCH", "BLOCK", "UNKNOWN"}}, "source": text, "reason": text})
	evidence := object([]string{"kind", "id"}, map[string]any{
		"kind": map[string]any{"type": "string", "enum": []string{"run_report", "benchmark", "quality_evidence", "release_guard_evaluation", "migration_verdict", "deployment_revision"}},
		"id":   text, "href": map[string]any{"type": "string", "description": "The control API path that serves the record, when one does."}})
	change := object([]string{"id", "kind", "outcome", "outcome_text", "decided_at", "label", "reason", "measured", "answers", "evidence"}, map[string]any{
		"id":               text,
		"kind":             map[string]any{"type": "string", "enum": []string{"setup", "rollout"}, "description": "setup: a setup an optimization run measured against the current one. rollout: a deployment revision rolled out or rejected outside any run."},
		"outcome":          map[string]any{"type": "string", "enum": []string{"kept", "proven_not_rolled_out", "refused", "not_known"}, "description": "kept: rolled out and not undone since, by anything recorded when the report was read. proven_not_rolled_out: it passed its Proof and was not rolled out. refused: a recorded rejection or rollback. not_known: undecided, or evidence that is missing or could not be read."},
		"outcome_text":     text,
		"standing":         map[string]any{"type": "string", "enum": []string{"serving", "watching", "replaced", "deployment_deleted", "rolled_out", "rolling_out", "waiting_for_rollout", "approval_ended", "run_cancelled", "released", "rolled_back", "rollback_pending", "not_serving"}, "description": "Where the change stands at standing_as_of; absent for a change that was never rolled out and did not pass its Proof."},
		"standing_text":    text,
		"standing_basis":   map[string]any{"type": "string", "enum": []string{"rollout_records", "endpoint_plan", "rollout_operation", "run_record"}, "description": "The record the standing was read from. rollout_records: the deployment revision, Release Guard's evaluation and watch, and rollback events. endpoint_plan: the endpoint's active plan. rollout_operation: the operation that rolls the setup out. run_record: the run's own record of the setup, which is not a read of what serves now."},
		"decided_at":       map[string]any{"type": []any{"string", "null"}, "format": "date-time", "description": "The recorded moment of the decision the outcome rests on: the rollback of a rolled-back change, the rollout of a kept one, the run's decision otherwise."},
		"proof_decided_at": stamp, "rolled_out_at": stamp, "undone_at": stamp,
		"model": text, "endpoint": text, "label": text,
		"run": run, "rollout": rollout, "reason": reason,
		"measured": orNull(measured), "answers": orNull(answers),
		"evidence": map[string]any{"type": "array", "items": evidence},
	})
	pending := object([]string{"id", "label", "state", "run"}, map[string]any{"id": text, "label": text, "state": text, "model": text, "endpoint": text, "run": run})
	return map[string]any{
		"ChangeReport": object([]string{"schema_version", "window", "standing_as_of", "summary", "changes", "in_progress", "truncated", "not_covered"}, map[string]any{
			"schema_version": map[string]any{"type": "string", "enum": []string{"infercrane.change-report/v1"}},
			"window": object([]string{"since", "until", "default"}, map[string]any{
				"since": stamp, "until": stamp, "default": map[string]any{"type": "boolean", "description": "True when the request named no window and got the last 24 hours."}, "endpoint": text}),
			"standing_as_of": map[string]any{"type": "string", "format": "date-time", "description": "When the report was read. Every outcome and standing is what the records said then, not at the window's end: a change kept inside the window and rolled back after it reads refused."},
			"summary": object([]string{"tried", "kept", "proven_not_rolled_out", "refused", "not_known", "in_progress", "headline"}, map[string]any{
				"tried": count, "kept": count, "proven_not_rolled_out": count, "refused": count, "not_known": count,
				"in_progress": map[string]any{"type": "integer", "minimum": 0, "description": "Setups still being measured or judged. Counted in none of the outcomes and not in tried."},
				"headline":    map[string]any{"type": "string", "description": "The counts in words, and nothing else."}}),
			"changes":     map[string]any{"type": "array", "items": change, "description": "The decided changes, newest decision first."},
			"in_progress": map[string]any{"type": "array", "items": pending},
			"truncated":   map[string]any{"type": "boolean", "description": "True when the window held more runs or rollout decisions than one report reads, so the report is not complete."},
			"not_covered": map[string]any{"type": "array", "items": text, "description": "What InferCrane does that this report does not read."},
		}),
	}
}

func changeReportQueryParameters() []map[string]any {
	return []map[string]any{
		{"name": "since", "in": "query", "required": false, "description": "Where the window starts: an RFC 3339 time, or how long before until, such as 24h, 90m or 7d. Defaults to 24 hours before until. The window can be at most 31 days.", "schema": map[string]any{"type": "string", "maxLength": 64}},
		{"name": "until", "in": "query", "required": false, "description": "Where the window ends, as an RFC 3339 time. Defaults to the moment of the read; a later time is read as that moment.", "schema": map[string]any{"type": "string", "format": "date-time"}},
		{"name": "endpoint", "in": "query", "required": false, "description": "Only the changes of this endpoint or deployment.", "schema": map[string]any{"type": "string", "maxLength": 253}},
	}
}
