# Fast-track map (development only)

Measures four ways to serve `Qwen/Qwen3.8-27B-FP8` on one NVIDIA H200, on Modal, with real-text
prompts at three load levels. It is the first slice of a map of which setup wins on which
traffic. Modal is not an InferCrane provider and nothing here is a way to run one: this is a
measurement harness, and the product's planner is not involved.

The protocol is [rules-2026-11-23.md](rules-2026-11-23.md). It is committed before the measured
run and fixes the setups, the traffic, the metrics and the two questions the run answers.

| Setup | What it is |
|---|---|
| 1. `vllm-publisher` | The publisher's command: vLLM's recipe for this checkpoint, on vLLM 0.34.0 |
| 2. `vllm-publisher-mtp` | The same command plus the speculation option the recipe page documents |
| 3. `sglang-fp8` | SGLang 0.5.20, FP8, no speculation (September's control) |
| 4. `sglang-mtp-bounded-graphs` | September's chosen setup: SGLang with multi-token prediction and bounded CUDA graphs |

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

- `setups.py`: the model, the engine images by digest, and each setup's command.
- `prompts.py`: builds the prompt set from two open-licence datasets with a fixed seed.
  `prompts-manifest.json` holds the built file's sha256.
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

## Spend

- Every GPU function has a pinned GPU type, `retries=0`, one call per container, and a
  35-minute timeout.
- A run refuses to start when its containers, at their time limit and Modal's list prices, could
  cost more than `--budget-usd`.
- The caller cancels a call that has no GPU after 15 minutes (30 for the measured run), a call
  that outlives its limit, and every call still open when the caller exits. A container that
  fails while it starts is otherwise retried without end.
- With `--track-cap-usd` and `--already-billed-usd`, a batch does not start when it could take
  the track's total past the cap.
- A container that does not see exactly one H200 stops before it loads the model.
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
