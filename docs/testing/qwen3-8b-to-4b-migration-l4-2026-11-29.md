# Qwen3-8B to Qwen3-4B on 500 GSM8K items: the migration Proof's PASS, and what it does not show

On 29 November 2026, InferCrane's migration Proof compared `Qwen/Qwen3-4B` with `Qwen/Qwen3-8B`, the
model an endpoint served, on 500 GSM8K test items. The 4B answered 456 right (91.2%) and the 8B 461
(92.2%). The 4B's drop was 1.08% of the 8B's score, with a 95% interval of −1.53% to +3.65% (paired
bootstrap, 10,000 resamples). The interval's upper end is inside the product's default 5% margin, so
the signed verdict is PASS. The switch then behaved as its rules ask. A canary sending at most 5% of
the endpoint's traffic to the 4B was admitted on that verdict, and rollback returned all traffic to
the 8B. The run compared answer quality only: it did not compare the two models' speed or cost.

This page is the receipt. The run's rules were committed before any server started, at commit
`d1e6c65e`. The harness that ran it (`tools/poc-modal`, command `migrate`), the rules and the run's
inputs with their record are in this repository. Unlike the other receipts here, the run went
through the product itself: a control plane at core `0d489d12`, its migration Proof, its graded
check, and its staged switch. Commit `d1e6c65e` is core `0d489d12` plus the harness files under
`tools/poc-modal`; it changes no product code.

## What ran

| Field | Value |
|---|---|
| Date | 2026-11-29, 14:38 to 16:06 CET. The verdict was signed at 15:51:13 CET. |
| Current model (baseline) | `Qwen/Qwen3-8B` at revision `b968826d9c46dd6066d109eabc6255188de91218`, BF16 (Apache-2.0). Served as the endpoint's one deployment binding. |
| Candidate | `Qwen/Qwen3-4B` at revision `1cfa9a7208912126459214e8b04321603b3df60c`, BF16 (Apache-2.0). One setup: the publisher's vLLM command. |
| Engine | vLLM 0.34.0, `vllm/vllm-openai@sha256:20fdb089454afbb324efa4110a2c025ff7b27cc1a086e07aa580b18df8ad1ce1`. Both models use `--max-model-len 8192`. |
| Hardware | One NVIDIA L4 (23,034 MiB) per model server on Modal; the serving check's server ran on driver 620.70.06. The control plane ran on a local Kubernetes cluster (kind); each model server was a proxy pod to its Modal GPU. |
| Product | Core `0d489d12`: the migration Proof, the graded check (evaluator `infercrane-graded`, version 2) and the staged switch, unchanged for the run. |
| Traffic | The first 200 rows of the public Mooncake trace (`kvcache-ai/Mooncake`, FAST '25, Apache-2.0), sent through the gateway to the 8B at their recorded arrival times. The trace holds token lengths, not text, so the prompts are generated words. Inputs were halved and capped at 6,000 tokens; outputs were capped at 512 tokens. The control plane captured the traffic's shape (lengths, order, shared prefixes and session history; no content) as `sha256:e3b3464a7238776894b29184114c805016c6105e2bf9df267785a1e28eebfdb0`. |
| Task set | 500 GSM8K test items (MIT), drawn with seed 20261126, built with `infercrane evaluation set build` and uploaded: `sha256:7d703425ad11a8f304ea80ceec1f87f1b081b399f6207d572cb958271f4a2029`. This run trained nothing and chose its items by seed. |
| Graded check | Each model answered every item through the product's graded check: greedy (temperature 0), reasoning off, at most 1,024 answer tokens (the set's `max_tokens`), 32 items at a time. An answer is right when its `Answer:` line gives the gold number. |
| Rules | [`tools/poc-modal/rules-right-size-demo-2026-11-28.md`](https://github.com/infercrane/infercrane/blob/d1e6c65e366f4d7fabc5521371eb86ef04a56d1a/tools/poc-modal/rules-right-size-demo-2026-11-28.md), sha256 `3f97cd42c142f8ec3cd3d62b964721e5dc3eae2dcd90a31830fc69df480e268f`, as committed at `d1e6c65e366f4d7fabc5521371eb86ef04a56d1a`. Written on 28 November before any server ran. Changes after launch: none during the run. One entry was added after it, recording that publication was cleared; the text above it is unchanged. The hash is of the file as committed at `d1e6c65e`, before that entry. |
| Inputs | [`tools/poc-modal/right-size-demo-2026-11-28/`](https://github.com/infercrane/infercrane/tree/d1e6c65e366f4d7fabc5521371eb86ef04a56d1a/tools/poc-modal/right-size-demo-2026-11-28): the run's inputs and `inputs.json`, the record of each input file's sha256 that the driver checks before it starts. |

## The verdict

| | Right of 500 | Share right |
|---|---|---|
| Qwen3-8B (baseline) | 461 | 92.2% |
| Qwen3-4B (candidate) | 456 | 91.2% |

| Field | Value |
|---|---|
| Drop | 1.08% of the 8B's share right, relative: (0.922 − 0.912) / 0.922 |
| 95% interval of the drop | −1.53% to +3.65% |
| Method | Paired bootstrap over the 500 item pairs, 10,000 resamples, seed 20261119, 2.5th and 97.5th percentiles (`releaseguard.PairedBootstrap`) |
| Margin | 5%, the product default (`optimizer.DefaultMigrationQualityMargin`); not chosen for this run |
| Rule | PASS when the interval's upper end is at most the margin; BLOCK when its lower end is above it; UNKNOWN when it straddles it |
| Verdict | PASS, code `quality_within_policy` |
| Signed verdict | ID `8261bac6f83c8488a63d6a2f87d859bc`, payload digest `sha256:2382f539ab6854330ad6f4171515024c5a65845370e0fabc95d9088a1a2a0f1f`, key `sha256:e999002c7ef06e97` |

The verdict concerns these 500 items. On them, the 4B's interval allows a drop of up to 3.65%,
which is within the margin. It does not say that the 4B answers as well in general.

## The run's own gates

The rules set four gates before the run. They ask whether the product did its job, whatever the
verdict.

| Gate | Rule | Result |
|---|---|---|
| Completed | The measured setup has a signed verdict | Passed: 1 of 1 |
| Bound | The verdict names the 8B's binding as the baseline and the 4B setup's revision, and the run's eval set is the uploaded set | Passed |
| Consistent | The 8B's share right is within 2 points of an earlier reading of the same model, commit, engine, prompts and decoding | Passed: 0.922 against 0.914. The earlier reading came from an experiment (training a smaller model from the 8B's answers) that did not pass its own bar and is not claimed here. |
| Switch behaves | On a PASS, the canary is admitted at 5% at most, and rollback returns all traffic to the 8B alone | Passed: the canary was admitted on the verdict, and rollback returned to the 8B alone |

## The 4B on one L4 under the replayed trace

The campaign measured the 4B's one setup on its own server as its control. These numbers were
reported, and the rules never gated on them. Nothing was measured against them: the 8B served the
traffic and the graded check, but the campaign did not measure it. The campaign replays the
captured shape (lengths, order, shared prefixes and session history) at 32 requests at a time, not
at the trace's arrival times.

| Field | Value |
|---|---|
| Requests | 800 (four passes over the 200 captured requests, after 64 warm-up requests), 0 failed |
| Output tokens per second | 183.8 |
| Time to first token, p95 | 10.25 s |
| Time per output token, p95 | 446 ms |
| Request latency, p95 | 84.8 s |

At this load on one L4, the 4B answered slowly: one request in twenty waited 10.25 seconds or more
for its first token.

## What it does not show

- **Speed or cost against the 8B.** The run compared answer quality only. It holds no "less
  compute" number: neither model's throughput, latency nor cost was measured against the other's.
- **Quality beyond one task set.** 500 grade-school maths items, public, with one gold number each.
  Not the customer's traffic, not other tasks, and not a general claim about 4B against 8B.
- **Maths the models have not seen.** GSM8K is a public benchmark that either model may have seen
  in training, so these scores say little about maths problems new to them. It was equally public
  to both models.
- **Interactive service on this hardware.** The 4B's latency on one L4 under this trace is above.
- **Other pairs, families, precisions or GPUs.** One pair, BF16, one L4 per server, an 8,192-token
  context.
- **Fine-tuned models, or endpoints served through an InferCrane agent in a customer's cloud.**

## What the harness got wrong

- **"activation unread".** After a PASS, the harness waited up to 15 minutes for the activation
  operation's status on the campaign read, which does not return it; only the activation call does.
  It then read the endpoint's plan directly, so the gate's check stands. The wait kept two L4
  servers up, idle, for about 15 minutes. The harness now reads the operation by the ID the
  activation call returns.
- **Labels.** The run's log and record call the 4B's setup "Your current setup", the harness's name
  for a campaign's control. In a migration, the current setup is the 8B. The progress line
  "measuring against your current setup, taking turns" was also inaccurate. Both are fixed in the
  harness since; neither changed a number.

## Spend

The harness's broker estimated $2.44 over 3 GPU leases. The estimate covers GPU seconds only,
priced at Modal's L4 list rate for the GPU alone ($0.000222 a second, read 25 November); Modal also
bills CPU and memory, which it leaves out. Modal's bill was not read when this page was written, so
the run's billed cost is not stated here. The $2.44 includes the about 15 minutes in which two L4
servers stood idle while the harness waited on the activation: at that rate, about $0.40 of it. The
run's hard cap was $8.00.

## How to reproduce

From `main`, with a Modal account, Docker, kind and Python 3. These are the run's own steps, in
order; each stops the run if it fails:

```bash
export INFERCRANE_POC_ENGINE=vllm-0.34.0 INFERCRANE_POC_GPU=L4
python3 -m unittest discover -s tools/poc-modal -p 'test_right_size_demo.py'
python3 tools/poc-modal/poc_modal.py download --model Qwen/Qwen3-8B
python3 tools/poc-modal/poc_modal.py download --model Qwen/Qwen3-4B
modal run tools/poc-modal/modal_gpu.py::main --action check --model Qwen/Qwen3-4B --setup current
python3 tools/poc-modal/poc_modal.py down
python3 tools/poc-modal/poc_modal.py up
python3 tools/poc-modal/poc_modal.py migrate --engine vllm-0.34.0 --gpu L4 \
  --model Qwen/Qwen3-4B --current-model Qwen/Qwen3-8B --budget-usd 8 --gpu-timeout-minutes 180
python3 tools/poc-modal/poc_modal.py down
```

The `migrate` driver first checks its inputs against their committed record and refuses a folder
that differs. It then deploys the 8B, replays and captures the traffic, builds and uploads the task
set, plans and runs the 4B's migration Proof, tries the switch, and writes
`right-size-demo-result.json`.

The harness and the control plane are built from the same checkout. On `main` the product is newer
than the run's (core `0d489d12`; the graded check is at evaluator version 3 there), and the harness
has the fixes above, so a run from `main` is a new run under the same rules, not a replay of this
one. To run what ran, check out `d1e6c65e`. Either way, the task set and its gold answers are fixed;
answers at temperature 0 can still differ between GPU hosts and engine builds, and another run's
speed numbers will differ.
