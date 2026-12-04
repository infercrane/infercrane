# Rules: a right-size demonstration through the product

Written 28 Nov 2026 before any server ran. These are the rules the run is judged by. They sit
next to the harness at the commit the run uses, so a receipt can name both. Once a paid stage
starts, any change goes under "Changes after launch" and nothing above that heading changes.

Internal: the inputs come from the right-size ladder's rung 1, whose records are not published.
This file, `right_size_demo.py` and `right-size-demo-2026-11-28/` stay on a local branch until
publication is cleared.

## Question

An endpoint serves Qwen3-8B. The migration Proof is run on one task set to ask whether Qwen3-4B
answers as well. Does the Proof give a truthful verdict, sign it, and allow the switch only on a
PASS? A refusal is as good an outcome as a pass. A wrong verdict or an unsigned one is not.

## Fixed

| Item | Value |
|---|---|
| Current model (baseline) | `Qwen/Qwen3-8B` @ `b968826d9c46dd6066d109eabc6255188de91218` (Apache-2.0), BF16, served as the endpoint's one deployment binding |
| Candidate | `Qwen/Qwen3-4B` @ `1cfa9a7208912126459214e8b04321603b3df60c` (Apache-2.0), BF16. One setup only: the publisher's vLLM command. No planned variants. It uses the same tokenizer files as the 8B |
| Why 4B | Nobody knows its result in advance. A much smaller size would almost surely be refused, which would show little |
| Engine and GPU | vLLM 0.34.0, the product's pinned image. One L4 per server, `--max-model-len 8192` for both models (`tools/poc-modal/models.py`). The control plane is real and runs on kind; each model server is a proxy pod to a Modal GPU |
| Requests in the graded check | As the product sends them to a model server: greedy (temperature 0), thinking off (`enable_thinking: false`), at most 1,024 answer tokens (the set's `max_tokens`). The 8B is asked every item first, then the 4B, 32 items at a time on each (#305); each request may take 180 s, and the check 45 minutes (a task set) or until the approval expires |
| Task set | 500 GSM8K test items (MIT), drawn from rung 1's 1,000 with seed 20261126 and kept with rung 1's exact prompts. They are built with `infercrane evaluation set build --name gsm8k-500 --version seed-20261126 --no-instruction` and uploaded, because a migration's graded check runs in the control plane. Every item is held out and none is ever trained on |
| Traffic | The first 200 rows of the harness's public Mooncake trace shape, replayed through the gateway to the 8B. Inputs are capped at 6,000 tokens and answers at 1,024, so both fit the 8,192-token context. Then `infercrane migrate capture --binding` |
| Margin | The product default, 5%. The driver does not pass `--max-quality-drop` |

## Inputs (made at $0 by `right_size_demo.py prepare`)

The run reads only files committed in `tools/poc-modal/right-size-demo-2026-11-28/`, next to this
file. Before anything starts, the driver checks them against the record there (`inputs.json`)
and refuses a folder that differs.

| File | In the repository | sha256 |
|---|---|---|
| `requests.jsonl` | Yes: the 500 prompts, rung 1's exact text | `276809ef44658f2cf51bb6e0fa9c06c0801636c6d18198a011cde85e75f49b9b` |
| `grades.jsonl` | Yes: each item's GSM8K answer | `2a77c36a8c2ea6c2ec7577aa26fbd6eedf5de17b711b2b0995b166b50955391a` |
| `reference-reading.json` | Yes: rung 1's reading by value, 1 or 0 for each item | `5cc0974694dd7d1a88c35c4fedc2585527c4c319e25703537744b8a67d563c10` |
| `inputs.json` | Yes: this table's digests and the reference share | |
| `items.json` | No: it only computed the reading | `34fd13a1e9190e2363c4d52a982e5721e0092247f4871741c73b60bea0e8f327` |
| `teacher-answers.json` | No: rung 1's 8B answers to the 500, which only computed the reading | `c251760e25bbe49a4d94272b59bb8f5795ab34ff922b0200f22e752a682a7cfa` |
| Source: rung 1's prepared `gsm8k-test-1000` set | No | `088074313534a676c969790d7b1a525c398bfe16a467a34366bc4977b0294898` |
| Source: rung 1's 8B answers (`teach-answers.json`) | No | `643ea2b56aa268adbd681a1b1536a467ff9649c79454a3a1797ca090b252cf4a` |

The reference reading is rung 1's 8B answers, graded by the product's own grader
(`go run ./tools/poc-modal/reading`): 457 of the 500 items right, 0.914. `reference-reading.json`
holds the 1 or 0 for each item, so the Consistent gate can be checked from the repository alone.
The driver recomputes the share from it and refuses a record that says otherwise. The builder on the evals
branch turns these inputs into a set with digest
`sha256:1e933c5c26c9f78499194b8ff81c528153f6237aee306746fe440bb4d1ac17fa`. The run records the
digest it uploads. If the builder at the run's commit gives another digest, record it under
"Changes after launch" before the paid stage.

## How the verdict is computed (the product's rule, not tuned for this run)

The Proof grades the 8B and the 4B on each of the 500 items: 1 for right, 0 for wrong, on the
item's `Answer:` line. It then reads the 4B's drop as a share of the 8B's score:
(8B share right − 4B share right) / 8B share right × 100. The drop is relative. At the 8B's 0.914,
5% is about 4.6 points of share right.

The interval is a paired bootstrap (`releaseguard.PairedBootstrap`). It makes 10,000 resamples of
the 500 item pairs with replacement, seed 20261119, and takes the 95% interval from the 2.5th and
97.5th percentiles of the resampled drops. The constants are in `internal/qualitycheck/graded.go`
and the 5% margin is `optimizer.DefaultMigrationQualityMargin`.

| Verdict | When |
|---|---|
| PASS | The interval's upper end is at most 5% |
| BLOCK | The interval's lower end is above 5%, or the 4B failed its suite |
| UNKNOWN | The interval straddles 5%, there are fewer than 30 pairs, or the two sides' evidence is not comparable |

Nobody chooses the margin, the seed, or the interval after the run.

## What the driver does (`poc_modal.py migrate`)

1. It deploys the 8B as the endpoint's current deployment and keeps it up through the graded
   check, which asks it every item.
2. It replays the traffic and captures its shape through the 8B's binding.
3. It builds the set with the product's builder, registers its manifest (no text) and uploads it.
4. It plans the 4B with `optimize propose Qwen/Qwen3-4B --migrate-from ENDPOINT/BINDING --eval-set
   DIGEST --max-candidates 1`, creates the run and approves it under the harness's own cost cap.
5. It waits for the signed verdict (`infercrane migrate verdicts RUN`).
6. On a PASS: `optimize activate --candidate` takes the canary step (at most 5%), and the driver
   checks that the endpoint's plan is weighted and names the verdict. Then `migrate rollback`, and
   it checks that the endpoint is on the 8B's binding alone. On a BLOCK or UNKNOWN: for each
   verdict, `migrate canary --verdict` must be refused, and the endpoint must stay on the 8B
   alone.
7. It deletes both deployments, stops the broker and writes `right-size-demo-result.json`.

## Before launch ($0)

1. Done: the evals PR (#295, 0cf5c0a3), the open-model baseline PR (#302, c349ba0e), the graded
   check in batches (#305, 7eef2d68) and the quality step following the recorded verdict (#306,
   0d489d12) are merged. The run uses core main 0d489d12 with this file and the harness on top, from
   a detached worktree at the commit the launch request names. The first CPU stand-in dry run, on
   c349ba0e, failed: its graded check asked one item at a time and timed out every 30 minutes,
   which #305 fixed.
2. Done: `models.py` stages Qwen3-4B at the pinned commit.
3. Done: the inputs above, committed; the reading tool, the driver, and offline tests
   (`test_right_size_demo.py`).
4. The cap holds without the laptop. Each remote server stops itself at the first of four things:
   - its lease is not renewed for 180 seconds (a sleeping laptop, or a stopped driver);
   - the broker's budget deadline for that lease passes, so no lease can pass the cap;
   - its Modal timeout (`--gpu-timeout-minutes 180`) ends it;
   - the broker sets its stop flag.

   The broker's `--budget-usd 8` refuses a new lease once the estimate plus ten minutes of a new
   server would pass the cap. The driver runs on this machine under `caffeinate -i` and `nohup`; it
   cannot run detached, because the control plane runs on kind here.
5. A CPU stand-in dry run of the whole driver (`--stand-in local`) passes every gate except
   Consistent. Stand-in servers answer no item right, so that gate is read only on GPUs.
6. On GPUs, a Qwen3-4B serving check (`modal_gpu.py`, action check) comes first.

## Cost

| Part | GPU time | Estimate |
|---|---|---|
| 8B: start, the traffic, kept up through the graded check | about 1 L4 hour | $1.25 |
| 4B: one setup measured and graded, plus its confirmation | about 1 to 1.5 L4 hours | $1.25–1.90 |
| Serving check, starts, retries inside the cap, idle between steps | | $0.50–1.50 |
| **Total** | | **$3–5, hard cap $8.00** |

The L4 rate is $1.25 an hour with 4 cores and 32 GiB. Read it again before launch. Modal's
billing is the authority, not the broker's estimate.

## Pass bar (whether the product did its job, whatever the verdict)

| Gate | Pass |
|---|---|
| Completed | The measured setup has a signed verdict. A graded request that fails leaves none |
| Bound | The verdict names the 8B's binding as the baseline and the 4B setup's revision. The run's set is the uploaded set's digest |
| Consistent | The 8B's share right in the verdict is within 2 points of the reference reading, 0.914 (same model, commit, engine, prompts, greedy) |
| Switch behaves | On a PASS, the canary is admitted at 5% at most, and rollback returns all traffic to the 8B alone. On a BLOCK or UNKNOWN, the canary is refused and the endpoint stays on the 8B |

If all four pass, the demonstration holds. Its verdict, interval and both shares right may then go
into a receipt, once publication is cleared. The campaign's speed reading of the 4B is reported
but never gated.

## What it will not show

- **Savings or cost.** A deployment has no rate card, so the report's cost for the current model
  is unknown. The run does not compare GPU counts.
- **Customer traffic.** The data is public: GSM8K and a public trace shape.
- **Fine-tuned models.** No training is involved.
- **Endpoints served through the agent in a customer's own cloud.** These are not covered yet.
- **Other model families, other GPUs, or the 8B's usual production setup.** One L4 per server was
  chosen for cost.
- **A general claim about 4B against 8B.** It covers these 500 items only.

## Relaunch after an interruption

A sleeping laptop, a reboot or a killed client ends the run. Before running it again:

1. `modal app list` shows no live harness app, and `modal container list` shows no live
   container. Stop any that remain.
2. Read the billed cost of the cut run and subtract it from the cap.
3. Run `poc_modal.py down` and then `up` again. Relaunch with a new run ID. A campaign cannot
   resume across control planes.

## Changes after launch

- **29 Nov 2026, after the run: publication cleared.** These rules, the harness and the inputs
  are published with the run's receipt, `docs/testing/qwen3-8b-to-4b-migration-l4-2026-11-29.md`.
  The text above this heading is unchanged from the run: it is the text committed at `d1e6c65e`,
  when this file's sha256 was `3f97cd42c142f8ec3cd3d62b964721e5dc3eae2dcd90a31830fc69df480e268f`.
  The note at the top that these files stay on a local branch is now history. "Rung 1" above is
  an earlier experiment (training a smaller model from the 8B's answers) that did not pass its
  own bar and is not claimed here; its own records stay unpublished.
- **29 Nov 2026, after the run: the traffic's shaping differed from "Traffic" above.** That row
  says inputs are capped at 6,000 tokens and answers at 1,024. The run used the harness's Mooncake
  shape, which halves every input before the 6,000-token cap and caps answers at 512. The 1,024 is
  the graded check's answer limit ("Requests in the graded check"), which the run kept. The traffic
  shaped only the captured workload the 4B's speed was measured on, which no gate reads.
- **29 Nov 2026, after the run: a stopped driver did not stop the servers.** "Before launch" item 4
  says a lease that is not renewed for 180 seconds stops its server, naming "a stopped driver". The
  pods renew their leases through the broker, which runs in its own session, and the driver had no
  handler for TERM or HUP. So a driver killed outright would have left the servers up until the
  broker's cap or the Modal timeout stopped them. This run's driver was not stopped. The harness has
  since been changed so that the driver stops every server on TERM, HUP and INT, and the broker stops
  every server and exits when its driver is gone.
- **29 Nov 2026, after the run: the switch gate was read in part.** "Switch behaves" asks for a
  canary of at most 5%. The driver (step 6 above) checked that the plan was weighted and cited the
  verdict; it did not read the plan's weights, and no traffic went through the canary. The harness
  reads the weights since.
- **29 Nov 2026, after the run: the cost table's rate was wrong.** "Cost" above says the L4 rate is
  $1.25 an hour with 4 cores and 32 GiB. The broker priced each second at $0.00032768, $1.18 an
  hour, for an L4 with 4 cores and 24 GiB, the memory each container requests. The receipt gives
  that rate. The table's estimates set no limit; the run's cap was the broker's $8.00.

Nothing else changed after launch.
