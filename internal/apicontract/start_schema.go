package apicontract

// startSchemas describe the starting-setup answer of POST /planning/intents.
// Every figure is a measurement from a public receipt, a current provider
// price, InferCrane's model check, or derived from those, and says which;
// otherwise its state is unknown and a reason says why.
func startSchemas() map[string]any {
	text, integer, number := map[string]any{"type": "string"}, map[string]any{"type": "integer"}, map[string]any{"type": "number"}
	texts := map[string]any{"type": "array", "items": text}
	timestamp := map[string]any{"type": "string", "format": "date-time"}
	state := func(description string, values ...string) map[string]any {
		return map[string]any{"type": "string", "enum": values, "description": description}
	}
	object := func(required []string, properties map[string]any) map[string]any {
		return map[string]any{"type": "object", "additionalProperties": false, "required": required, "properties": properties}
	}
	latencyTarget := object([]string{}, map[string]any{
		"ttft_p95_ms": map[string]any{"type": "integer", "minimum": 1, "maximum": 600000, "description": "p95 time to first token, in milliseconds."},
		"tpot_p95_ms": map[string]any{"type": "integer", "minimum": 1, "maximum": 60000, "description": "p95 time between output tokens, in milliseconds."},
	})
	kind := map[string]any{"type": "string", "enum": []string{"chat", "agent", "rag", "batch"}}
	measuredAt := object([]string{"cell", "concurrency", "input_tokens", "output_tokens"}, map[string]any{
		"cell": text, "concurrency": integer, "input_tokens": integer, "output_tokens": integer,
	})
	return map[string]any{
		"StartWorkloadRequest": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"peak_concurrent_requests", "input_tokens", "output_tokens"}, "description": "The traffic a team expects before it has served a model.", "properties": map[string]any{
			"kind":                     map[string]any{"type": "string", "enum": []string{"chat", "agent", "rag", "batch"}, "default": "chat", "description": "agent traffic needs tool calling; batch plans for throughput."},
			"peak_concurrent_requests": map[string]any{"type": "integer", "minimum": 1, "maximum": 1024},
			"input_tokens":             map[string]any{"type": "integer", "minimum": 1, "maximum": 1048576, "description": "Typical prompt length. input_tokens + output_tokens is at most 1,048,576."},
			"output_tokens":            map[string]any{"type": "integer", "minimum": 1, "maximum": 1048576, "description": "Typical answer length."},
			"latency_target":           map[string]any{"allOf": []any{ref("StartLatencyTarget")}, "description": "Set ttft_p95_ms, tpot_p95_ms, or both."},
		}},
		"StartLatencyTarget": latencyTarget,
		"StartReference": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"measured_at", "ran_on", "measurement", "source", "statement"},
			"description": "One of InferCrane's measured runs that is comparable with the workload, on another machine: never a claim about the customer's deployment.",
			"properties": map[string]any{
				"measured_at": measuredAt, "ran_on": text, "measurement": text, "source": text,
				"ttft_p95_ms": number, "inter_token_p95_ms": number,
				"inside_target":            map[string]any{"type": "boolean", "description": "Whether that run was inside the latency target the caller set. A fact about that run, not about the caller's servers."},
				"output_tokens_per_second": map[string]any{"type": "number", "description": "That run's output speed. A cost reference gives no dollar figure."},
				"statement":                text,
			}},
		"StartAnswer": object([]string{"schema_version", "workload", "suggested", "alternatives", "not_suggested", "closed_model", "boundary"}, map[string]any{
			"schema_version": map[string]any{"type": "string", "const": "infercrane.start/v1"},
			"workload":       ref("StartWorkload"),
			"suggested":      map[string]any{"oneOf": []any{ref("StartSetup"), map[string]any{"type": "null"}}, "description": "The first setup for this workload; also the plan's configuration and deployment draft. Null when no starting setup holds the workload, or the named model has none; then the plan is needs_input, plan.configuration and the envelope's deployment_draft are absent, and reason says why."},
			"alternatives":   map[string]any{"type": "array", "maxItems": 2, "items": ref("StartSetup"), "description": "Up to two more, from other models when no model was named."},
			"not_suggested":  map[string]any{"type": "array", "items": object([]string{"id", "reason"}, map[string]any{"id": text, "reason": text})},
			"closed_model":   map[string]any{"oneOf": []any{ref("StartClosedModel"), map[string]any{"type": "null"}}},
			"reason":         map[string]any{"type": "string", "description": "Why nothing is suggested, when nothing is: what excluded the setups, or that the named model has no starting setup, with the ways forward."},
			"boundary":       text,
		}),
		"StartWorkload": object([]string{"kind", "peak_concurrent_requests", "input_tokens", "output_tokens", "defaults_applied"}, map[string]any{
			"kind": kind, "peak_concurrent_requests": integer, "input_tokens": integer, "output_tokens": integer,
			"latency_target": ref("StartLatencyTarget"), "monthly_budget_usd": number,
			"defaults_applied": map[string]any{"type": "array", "items": text, "description": "Fields the request left out and InferCrane filled with defaults: kind, peak_concurrent_requests, input_tokens, output_tokens, and provider when no cloud was named and a setup is suggested: the suggested setup's provider is the cloud InferCrane chose, the compatible cloud with the lowest current listed hourly price for its GPU or, without one, a fixed order, and that cloud may have no price or connection yet."},
		}),
		"StartClosedModel": object([]string{"named", "open_equivalent", "next_step", "reason", "docs_path"}, map[string]any{
			"named": text, "open_equivalent": map[string]any{"type": "string", "const": "unknown", "description": "InferCrane does not guess an open model for a closed one."},
			"next_step": map[string]any{"type": "string", "const": "migration_proof"}, "reason": text, "docs_path": text,
		}),
		"StartSetup": object([]string{"id", "model", "engine", "gpu", "gpu_count", "replicas", "replicas_reason", "provider", "region", "source", "fit", "cost", "deployment_draft", "missing", "limitations"}, map[string]any{
			"id": text,
			"model": object([]string{"name", "display_name", "publisher", "repository", "revision", "license", "license_url", "license_note"}, map[string]any{
				"name": text, "display_name": text, "publisher": text, "repository": text, "revision": map[string]any{"type": "string", "pattern": "^[0-9a-f]{40}$"},
				"license": text, "license_url": text, "license_note": map[string]any{"type": "string", "description": "Whether the license allows serving the model in your own account, and when it was read."},
			}),
			"engine": object([]string{"runtime", "version", "image", "args", "env"}, map[string]any{
				"runtime": text, "version": text, "image": map[string]any{"type": "string", "description": "The runtime release's image, pinned by digest."}, "args": texts,
				"env": map[string]any{"type": "object", "additionalProperties": text},
			}),
			"gpu": text, "gpu_count": integer,
			"replicas":        map[string]any{"type": "integer", "minimum": 1, "description": "Replicas that hold the peak's KV cache in memory. Throughput is not claimed."},
			"replicas_reason": text, "provider": text, "region": text,
			"source": object([]string{"kind", "label", "date", "publisher_command_url", "differences"}, map[string]any{
				"kind":  state("", "publisher_documented", "measured_by_infercrane"),
				"label": text, "date": map[string]any{"type": "string", "format": "date"},
				"receipt_url":           map[string]any{"type": "string", "description": "The public receipt of a measured setup."},
				"measured_image":        map[string]any{"type": "string", "description": "The image digest the receipt ran."},
				"measured_image_note":   map[string]any{"type": "string", "description": "How that image relates to the one this setup deploys, for example the amd64 image of the pinned list."},
				"evidence_url":          map[string]any{"type": "string", "description": "The published evidence its measured figures are read from."},
				"publisher_command_url": text,
				"differences":           map[string]any{"type": "array", "items": text, "description": "Every change from the publisher's command, in words."},
			}),
			"fit": object([]string{"memory", "budget", "latency"}, map[string]any{
				"memory": object([]string{"state", "context_tokens", "concurrency", "reason", "source"}, map[string]any{
					"state":          state("InferCrane's model check of one replica at the workload.", "fits", "does_not_fit", "unknown"),
					"context_tokens": integer, "concurrency": map[string]any{"type": "integer", "description": "Requests one replica holds; less than the peak when replicas is more than 1."},
					"required_gib": number, "gpu_memory_gib": number, "reason": text, "source": text,
				}),
				"budget": object([]string{"state", "reason"}, map[string]any{"state": state("", "fits", "over", "unknown"), "reason": text}),
				"latency": object([]string{"state", "reason"}, map[string]any{
					"state":     state("Always unknown: latency on your GPUs is what the Proof measures. A comparable run of InferCrane's is a reference, not a claim.", "unknown"),
					"reason":    text,
					"reference": ref("StartReference"),
				}),
			}),
			"cost": object([]string{"per_month", "per_million_output_tokens"}, map[string]any{
				"per_month": object([]string{"state", "hours", "replicas", "reason"}, map[string]any{
					"state": state("current: a provider's listed price for the whole machine, still within its validity. not_shown: the setup runs on InferCrane's compute, whose price is not shown.", "current", "not_shown", "unknown"),
					"usd":   number, "hourly_usd": number, "hours": map[string]any{"type": "integer", "const": 730}, "replicas": integer,
					"provider": text, "region": text, "source": text, "observed_at": timestamp, "valid_until": timestamp, "reason": text,
				}),
				"per_million_output_tokens": object([]string{"state", "reason"}, map[string]any{
					"state":     state("unknown: the cost on your GPUs needs their speed, which the Proof measures. not_shown: the price is InferCrane's rate. A comparable run of InferCrane's is a reference, not a bound.", "not_shown", "unknown"),
					"reason":    text,
					"reference": ref("StartReference"),
				}),
			}),
			"deployment_draft": map[string]any{"oneOf": []any{ref("DeploymentCreate"), map[string]any{"type": "null"}}, "description": "Ready to POST to /deployments once nothing is missing."},
			"missing":          map[string]any{"type": "array", "items": object([]string{"field", "reason"}, map[string]any{"field": text, "reason": text})},
			"limitations":      texts,
		}),
	}
}
