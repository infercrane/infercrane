# Rules: confirming step 2's finalists on fresh servers (Qwen3-8B on L4)

Written 2026-11-25 07:19 CET, before any server of this run. Internal; nothing here is
published. It follows `rules-l4-qwen3-8b-2026-11-25.md` and its screen (`l4-8b-screen-1`, 25 Nov
04:09 to 06:29 CET), whose result page is `reports/real-results/l4-qwen3-8b-result.md` (outside
this repository).

## Say this first

- **This run confirms finalists chosen from a screen.** FP8 weights and FP8 weights with an FP8
  KV cache ("both") are measured because the screen put them ahead of the current setup in
  every cell. The choice was made after that screen was seen, so it is not a prediction, and
  this run cannot score the planner. The planner's score on this model stays the screen's: 0 of
  5.
- FP8 weights is also the planner's first proposal in four of the five cells (`short/16`,
  `short/64`, `long/4`, `output/16`). "Both" was the best setup the screen measured in all five.
- A screen measures each setup once, on one machine, in one 60-second window per cell. This run
  is the step that can turn a finalist into a measured gain, or show that it is not one.

## What is asked

Plan `l4-qwen3-8b-confirm` in `setups.py`:

- **Setups:** `l4-8b-defaults` (vLLM 0.34.0's defaults, the current setup),
  `l4-8b-fp8-weights` (`--quantization fp8`) and `l4-8b-fp8-both` (`--quantization fp8
  --kv-cache-dtype fp8`). The commands are the screen's, byte for byte, with the forced
  `--max-model-len 8192` on all three alike. Model `Qwen/Qwen3-8B` at `b968826d`, BF16 weights
  from the run's volume; FP8 weights are quantized by vLLM at load.
- **Servers:** three fresh servers for each setup, nine in all, each on its own L4. They start
  in three batches, each holding one server of every setup, so no setup has all its servers at
  one time of day.
- **Cells:** the screen's five, on the same requests: short chat at 16 and 64 at once, long
  context (3,900-token prompts) at 4 and 16, long output at 16. Warm-up 30 seconds (45 at
  `long/16`). The window is 90 seconds for the two short cells and **180 seconds for `long/4`,
  `long/16` and `output/16`**. There the current setup sent 14, 18 and 13 requests in phase B's
  90-second windows and 9, 12 and 12 in the screen's 60, under the 20 the product's readiness
  check needs. At phase B's rate 180 seconds holds about 28, 36 and 26.
- **Task set:** the 1,000 items (GSM8K and MMLU), 32 at once, reasoning off, on every server.
- **Driver:** NVIDIA 610.57.04, the driver of phases B and C. A server that lands on a host with
  another driver is stopped before the model loads and started again, up to twice; after that
  it is taken on the host it got, and the report names it.

## What counts

- **A setup's value in a cell** is each server's output tokens per second inside the window. A
  second column counts only the requests whose first token came within one second ("useful
  output", as in the screen).
- **Clearly ahead:** the setup's slowest server is faster than the other setup's fastest.
  **Clearly behind:** the mirror case. Anything else is **not separated**. A setup with fewer
  than three measured servers in a cell is **unknown** there. Compared: FP8 weights against the
  current setup, both against the current setup, and both against FP8 weights.
- **Task set:** each setup's three servers against the current setup's three, item by item
  (`quality.py`: the share of servers right on each item, the 95% interval of the paired
  difference, a 3-point margin). A setup that is worse, or not settled, on the task set is
  confirmed nowhere, whatever its speed.
- **Confirmed:** a setup is confirmed in a cell when it is clearly ahead of the current setup
  there and the task set does not hold it back. The gain reported is the median server against
  the median server, with each setup's slowest and fastest server beside it.
- **Ready:** the current setup is ready in a cell when each of its three servers sent 20 or more
  requests inside the window. Each cell says whether it was. A cell that is not ready changes no
  verdict; it is named, because the planner cannot be asked from it.
- **Cost per million output tokens:** the container's list price, $0.00034544 a second (L4 $0.000222,
  4 cores, 32 GiB, read 2026-11-25 02:57 CET), divided by the median server's output in the cell.
  Idle time is not in it.

`confirm_report.py` applies these rules and nothing else.

## What it cannot show

- **The planner's skill.** The setups were chosen from a measurement, not predicted.
- **Other models, GPUs or engines.** One model, one GPU type, vLLM 0.34.0.
- **A published FP8 checkpoint.** FP8 weights here are quantized at load.
- **Exact token counts.** The prompt files were sized with the 27B model's tokenizer; every
  request's own counts are recorded.
- **Traffic other than these five cells,** and a server that sits idle part of the day.

## Commands

From a clean worktree at the commit that holds this file, with `FAST_TRACK_PLAN=l4-qwen3-8b-confirm`
in front of each and `uv run --no-project --with modal==1.6.4 modal run tools/fast-track-map/fast_track.py`
as the command:

```bash
... --action dry --setups-csv l4-8b-defaults,l4-8b-fp8-weights,l4-8b-fp8-both --run-id l4-8b-confirm-dry
```

```bash
... --action measure --run-id l4-8b-confirm-1 --budget-usd 7.84
```

After it, no GPU:

```bash
python3 tools/fast-track-map/confirm_report.py .infercrane/fast-track-map/l4-8b-confirm-1 --tasks reports/real-results/corpus/fast-track-quality-v1.json
```

## Money

- **Dry run:** CPU containers with a stand-in server, a few cents.
- **Measured run:** nine L4 servers. From the screen's own times, a server takes about 180
  seconds to start, about 1,180 seconds for the five cells with the longer windows, and 700
  seconds (defaults), 440 (FP8 weights) or 400 (both) for the task set: about 2,090, 1,800 and
  1,755 seconds, 16,900 seconds for the nine. At $0.00034544 a second that is about $5.85, and
  billing has run about 3% above the estimate: **about $6.00**.
- **Hard cap in code:** the measure action refuses to start unless `--budget-usd` covers every
  container running to its cancel: each container stops itself at its 40-minute limit, and the
  caller cancels it 2 minutes later, so 9 x 2,520 s x $0.00034544 = **$7.83**. A GPU that is not
  scheduled within 30 minutes is cancelled before it is billed. With `--track-cap-usd` and
  `--already-billed-usd` a batch does not start when it would pass a track's cap.
