# Fast-track map (development only)

Measures ways to serve `Qwen/Qwen3.8-27B-FP8` on one GPU, on Modal, with real-text prompts at
several loads: a map of which setup wins on which traffic. Modal is not an InferCrane provider
and nothing here is a way to run one: this is a measurement harness, and the product's planner
is not involved.

A plan fixes the GPU, the setups and the traffic. Each has its protocol, committed before its
measured run:

| Plan | GPU | Protocol | Traffic |
|---|---|---|---|
| `h200-fast-track` (default) | H200 | [rules-2026-11-23.md](rules-2026-11-23.md), measured 2026-11-23 | short chat and long context at 4, 12 and 32 at once |
| `h100-map` | H100 | [rules-h100-map-2026-11-23.md](rules-h100-map-2026-11-23.md) | short chat, sessions with a shared prefix, long context, long output at 4, 32 and 128 at once; 1,000 scored task items |
| `h100-crossover` | H100 | [rules-h100-crossover-2026-11-23.md](rules-h100-crossover-2026-11-23.md) | short chat at 48, 64 and 96 at once, the map's three vLLM setups: where the documented option stops paying off |

`FAST_TRACK_PLAN=h100-map` in front of a command picks the map (`h100-crossover` its three extra loads); without it every command below
runs the H200 plan.

| Setup (H200 plan) | What it is |
|---|---|
| 1. `vllm-publisher` | The publisher's command: vLLM's recipe for this checkpoint, on vLLM 0.34.0 |
| 2. `vllm-publisher-mtp` | The same command plus the speculation option the recipe page documents |
| 3. `sglang-fp8` | SGLang 0.5.20, FP8, no speculation (September's control) |
| 4. `sglang-mtp-bounded-graphs` | September's chosen setup: SGLang with multi-token prediction and bounded CUDA graphs |

| Setup (H100 plan) | What it is |
|---|---|
| 1. `h100-vllm-publisher` | The publisher's command with `--max-num-seqs 512`, without which it does not start on one H100 |
| 2. `h100-vllm-publisher-mtp3` | Setup 1 plus the documented speculation option, 3 draft tokens |
| 3. `h100-vllm-publisher-mtp1` | The same option with 1 draft token |
| 4. `h100-sglang-docs-mtp` | SGLang 0.5.23 with speculation as its own page for this model recommends |
| 5, 6. `h100-planner-1`, `-2` | What the product's planner proposed under load (`planner_setups.py`); measured only as the rules say |

## How it works

```text
laptop: modal run fast_track.py --action measure
   |  spawns one call per server, three at a time, and cancels each at a wall-clock limit
   v
Modal container (one H200):  engine server  <--127.0.0.1-->  loadgen.py (same container)
   |  result JSON returned and also written to the volume after every level
   v
laptop: report.py  ->  tables per shape and load, the two answers, the answer comparison
```

- `setups.py`: the model, the engine images by digest, each setup's command, and the plans
  with their cells. `python3 tools/fast-track-map/setups.py --cells h100-map` prints the map's
  cells for another harness.
- `prompts.py`: builds the prompt set from two open-licence datasets with a fixed seed.
  `prompts-manifest.json` holds the built file's sha256.
- `prompts_v2.py`: builds what the map adds (sessions with a shared prefix, long-output prompts,
  more short prompts) and the task set. `prompts-v2-manifest.json` holds both files' sha256.
- `quality.py`: scores the task set and compares a setup with the publisher's command, item by
  item.
- `planner_setups.py`: the planner's proposals for the map's setups 5 and 6, each with the
  record it comes from.
- `loadgen.py`: closed-loop load generator, standard library only. The Modal function runs on
  its own Python and starts the engine with the image's own executable, so the measuring code
  never imports the engine's packages.
- `runner.py`: one container's life: check the GPU, the weights and the prompt file, start the
  server, run the serving check or the measured run, stop the server.
- `fast_track.py`: the Modal app and the spend guards.
- `report.py`: applies the rules to the per-server results.
- `evidence.py`: packs a run into one evidence file, without request rows or answer texts.
- `fake_server.py`: a stand-in server for the offline tests and the CPU dry run.

## Run

Requirements: `uv`, and a Modal login the developer made (`modal token new`). Nothing here
creates, reads or prints a token. The weights must be on the Modal volume
`infercrane-poc-modal-weights` (`tools/poc-modal/modal_gpu.py`, action `download`).

Every step from the repository root. The first four cost no GPU time.

```bash
python3 -m unittest discover -s tools/fast-track-map -p 'test_*.py'
```

```bash
uv run --no-project --with modal==1.6.4 modal run tools/fast-track-map/fast_track.py --action preflight
```

```bash
uv run --no-project --with modal==1.6.4 modal run tools/fast-track-map/fast_track.py --action build-prompts
```

```bash
uv run --no-project --with modal==1.6.4 modal run tools/fast-track-map/fast_track.py --action dry
```

`build-prompts-v2` and the map's other steps take the same commands with `FAST_TRACK_PLAN=h100-map`
in front. The map's measured run starts twelve servers of about 38 minutes; its serving check
also holds 128 requests at once of each kind for a few seconds, about ten minutes a setup:

```bash
FAST_TRACK_PLAN=h100-map uv run --no-project --with modal==1.6.4 modal run tools/fast-track-map/fast_track.py --action build-prompts-v2
```

```bash
FAST_TRACK_PLAN=h100-map uv run --no-project --with modal==1.6.4 modal run tools/fast-track-map/fast_track.py --action check --setups-csv h100-vllm-publisher,h100-vllm-publisher-mtp1,h100-sglang-docs-mtp,h100-planner-1 --budget-usd 7.40 --track-cap-usd 55 --already-billed-usd <billed>
```

```bash
FAST_TRACK_PLAN=h100-map uv run --no-project --with modal==1.6.4 modal run tools/fast-track-map/fast_track.py --action measure --budget-usd 46.20 --track-cap-usd 55 --already-billed-usd <billed>
```

The map (2026-11-23, twelve servers in parts A and B) is in
`docs/testing/evidence/qwen38-27b-fp8-h100-map-2026-11-23.json`, written from `map_report.py`'s summary.
The same file holds the crossover run under `crossover`: nine more servers on short chat at 48, 64
and 96 requests at once, with its own rules (`rules-h100-crossover-2026-11-23.md`):

```bash
FAST_TRACK_PLAN=h100-crossover uv run --no-project --with modal==1.6.4 modal run tools/fast-track-map/fast_track.py --action measure --budget-usd 14.20 --track-cap-usd 58 --already-billed-usd <billed>
```

The SGLang setup of the map keeps SGLang's compiled-kernel folder as one file on the volume
(`kernel-cache/`): its first serving check starts cold, which takes much longer than a vLLM
start, saves the file and starts again from it; every later server restores it first.

A serving check starts one setup on a real H200, sends a chat request, a streamed request and a
tool call, lists the engine's metrics, and runs twelve seconds of each traffic shape through
the load generator. About six and a half minutes and $0.57 per setup when it serves. The
2026-11-23 checks are in
`docs/testing/evidence/qwen38-27b-fp8-h200-serving-checks-2026-11-23.json`:

```bash
uv run --no-project --with modal==1.6.4 modal run tools/fast-track-map/fast_track.py --action check --setups-csv vllm-publisher,sglang-fp8 --budget-usd 2.50
```

The measured run starts twelve servers, three at a time, about 26 minutes each:

```bash
uv run --no-project --with modal==1.6.4 modal run tools/fast-track-map/fast_track.py --action measure --budget-usd 40
```

```bash
python3 tools/fast-track-map/report.py .infercrane/fast-track-map/<run id>
```

```bash
python3 tools/fast-track-map/evidence.py .infercrane/fast-track-map/<run id> --out evidence.json --billed-usd <billed> --rules-commit <commit>
```

The 2026-11-23 run is in `docs/testing/evidence/qwen38-27b-fp8-h200-fast-track-map-2026-11-23.json`.
A server that failed and was started again keeps its failed attempt: move that file into
`failed-attempts/` inside the results folder and put the rerun's file in its place.

`preflight` reports what each image holds and whether its engine knows every flag a setup
passes. `build-prompts` writes the prompt file to the Modal volume `infercrane-fast-track-map`
and the manifest into this folder; with the same dataset revisions, tokenizer and seed it
produces the same sha256. `dry` runs the same images and code path on CPU against the stand-in
server; its numbers mean nothing.

## Screen: several setups on one machine

A measured run starts one server per setup and container, so two servers of one setup differ
by their machines as well as by chance (3% to 15% on short chat at high load on H100). A
screen runs every setup in turn on one machine instead (`runner.run_screen`):

- one container, one GPU; each setup's server starts, takes its first unmeasured requests,
  runs every cell of the plan for the screen window (60 s) and the task set, and stops;
- the first setup named is the current setup. It runs first and again last, cells only, so
  the screen measures what the machine and the time change by themselves;
- `screen.py` ranks the others per cell against the mean of the current setup's two runs:
  a setup is ahead only by more than those two runs differ, in all output and in output of
  requests whose first token came within one second. With `--tasks` it scores each setup's
  answers against the current setup's item by item (`quality.py`).

A setup ahead in a cell is a finalist, not a result: one machine, one window per cell. The
proof on fresh servers decides.

```bash
FAST_TRACK_PLAN=l4-qwen3-8b uv run --no-project --with modal==1.6.4 modal run tools/fast-track-map/fast_track.py --action dry-screen
FAST_TRACK_PLAN=l4-qwen3-8b uv run --no-project --with modal==1.6.4 modal run tools/fast-track-map/fast_track.py --action screen --budget-usd 3.20
python3 tools/fast-track-map/screen.py .infercrane/fast-track-map/<run id>/screen.json --tasks reports/real-results/corpus/fast-track-quality-v1.json
```

`dry-screen` runs the same screen on a CPU container with stand-in servers and short windows:
the path, no numbers. The offline test `test_screen.py` runs it on this machine.

### Plan `l4-qwen3-8b`

`Qwen/Qwen3-8B` in BF16 on one L4 (24 GB), vLLM 0.34.0: an ordinary transformer, no recurrent
state, no draft head, which none of the planner's rules was written from. Five setups: vLLM's
defaults (the current setup), FP8 weights, an FP8 KV cache, both, and prompt-lookup
speculation. Every setup adds `--max-model-len 8192`: the model's own 40,960-token context
needs more cache than one L4 holds next to the weights. Cells: short chat at 16 and 64, long
context at 4 and 16, long output at 16, and the 1,000-item task set. `--action
download-weights` stages the weights at the pinned commit on the weights volume (CPU only).
The prompt files were sized with the 27B model's tokenizer; token counts for this model differ
a little, and every request's own counts are what the run records. Rules:
`rules-l4-qwen3-8b-2026-11-25.md`.

### Plan `l4-qwen3-8b-confirm`

The confirmation of the screen's finalists: the current setup, FP8 weights and both, each on
three fresh L4s (`--action measure`), with the screen's cells and the task set on every server.
The long cells measure for 180 seconds (a cell's own `window_seconds`), so the current setup
sends 20 or more requests inside each window. `confirm_report.py` gives each cell's verdict by
non-overlapping server ranges and scores the task set over each setup's three servers. The
offline test `test_confirm_report.py` covers the plan and the report. Rules:
`rules-l4-qwen3-8b-confirm-2026-11-25.md`.

## Spend

- Every GPU function has a pinned GPU type, `retries=0`, one call per container, and a
  timeout (35 minutes on the H200 plan, 49 on the map).
- A run refuses to start when its containers, at their time limit and Modal's list prices, could
  cost more than `--budget-usd`.
- The caller cancels a call that has no GPU after 15 minutes (30 for the measured run), a call
  that outlives its limit, and every call still open when the caller exits. A container that
  fails while it starts is otherwise retried without end.
- With `--track-cap-usd` and `--already-billed-usd`, a batch does not start when it could take
  the track's total past the cap.
- A container that does not see exactly one GPU of the plan's type stops before it loads the
  model.
- Do not run with `--detach`: the cancel lives in the calling process.

The estimate a run prints is container seconds at list prices. Modal's billing report is the
authority:

```bash
modal billing report --for today --show-resources
```

## What the numbers mean

- They are H200 numbers for one model, measured next to the server. A user across a network
  sees more latency.
- Three servers per setup show how much machines differ. A gain smaller than that spread is
  reported as inside it.
- The prompts are real text, so speculation is accepted as often as it is on text of this
  kind, and no more. Other traffic gives other acceptance.
- The answer check compares texts at temperature 0. It is not a quality score.
