# Where the documented option stops paying off: rules for the crossover run

Written 2026-11-23, after part A of the map on one H100 and before any server of this run.
Maintainer test protocol; not part of the published documentation. It adds three loads to the
map and changes nothing else: everything not said here is as in
`rules-h100-map-2026-11-23.md`. The code is the plan `h100-crossover` in `setups.py`.

## Why it exists, and what it was decided on

Part A measured short chat at 4, 32 and 128 requests at once. The publisher's documented
speculation option (setup 2, three draft tokens) was the fastest at 4 and 32 and the slowest at
128, where one draft token (setup 3) was the fastest. Between 32 and 128 nothing was measured, so
the map cannot say at which load the documented option stops being the right choice.

This run was decided after those results were known. It cannot change them and does not replace
any cell of the map; it adds points between two of them. It was chosen with the money left over
(the coordinator's decision, 2026-11-23 at about 15:35 CET) in place of more setups.

## What it answers

For short chat on one H100, at 48, 64 and 96 requests at once:

1. Which of the three setups delivers the most output tokens per second?
2. At which of these loads is setup 2 still clearly ahead of setup 1 (the plain command), and at
   which is it clearly behind?
3. At which is setup 3 clearly ahead of setup 2?

"Clearly" as in the map: the slower setup's fastest server is below the faster setup's slowest.
The crossover between two setups is reported as lying between the last load where one is clearly
ahead and the first where the other is; where neither is clear, the load is reported as inside the
spread between servers. Loads from part A (32 and 128) are quoted beside these as part A's, from
other servers at another time of day.

Beside the tokens per second, for each cell: requests running and waiting and cache use from the
engine's gauges, first-token time, per-request speed, cost per million output tokens, CPU and GPU
readings, as in the map.

## What is fixed

- Model, GPU, container, engine image, driver rule (620.70.06, eight restarts, no server measured
  on another driver), stagger seed, warm-up (30 s), window (90 s), metrics and the rules for
  percentiles and steadiness: as in the map.
- **Setups:** 1, 2 and 3 of the map, with their exact commands.
- **Servers:** three fresh servers per setup, nine in all, in three batches of one server per
  setup.
- **Cells:** short chat, one first-turn chat message per request, answer limit 295 tokens,
  reasoning off.

| Cell | Requests at once | Prompts |
|---|---:|---|
| `short/48` | 48 | prompt set v1, `shapes/short/levels/32` (3,000; the map's `short/32` prompts) |
| `short/64` | 64 | prompt set v2, `kinds/short/levels/128`, the first 2,500 |
| `short/96` | 96 | prompt set v2, `kinds/short/levels/128`, the other 2,500 |

  These are prompts the map's short cells use, on fresh servers; no prompt is sent twice to a
  server. Exact definitions: `python3 tools/fast-track-map/setups.py --cells h100-crossover`.
- **Order on each server:** two unmeasured requests, then the three cells in the table's order.
  No answers one at a time and no task set: part A covered both for these three setups.
- **Time limit:** a server that would pass 18 minutes stops before the next cell; the caller
  cancels at 20.

## What it cannot show

- Anything about other kinds of traffic. Long output had the same crossover in part A; it is not
  measured here for money.
- The exact load of the crossover, only the pair of measured loads it lies between.
- Whether a setup that changes the cache (a smaller state type, another draft length) moves it.
- A comparison with part A's cells closer than the spread between servers and times of day: the
  servers are different ones.

## Spend

The map's track. Its cap was raised from $55 to $58 for this run (the coordinator, 2026-11-23
15:39 CET, from the week's reserve), so that the last batch cannot be refused for the gap between
the estimate and the time limit. Estimate at list price ($4.71 an hour): a server about 12 to 13
minutes, about $1; nine servers about $9.30. At the time limit: 9 x 20 minutes, $14.13. The track
guard (`--track-cap-usd 58 --already-billed-usd <billed>`) refuses a batch that could pass the
cap. Launched by the coordinator session, after part B of the map has ended.
