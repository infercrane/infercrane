"""Turns the RTX 4090 run's per-server results into its verdicts.

    python3 tools/fast-track-map/rtx4090_report.py RESULTS_DIR --tasks QUALITY.json [--usd-per-hour RATE] [--out DIR] [--include-dry]

It applies rules-rtx4090-qwen3-8b-2026-12-03.md and nothing else. It is confirm_report.py
(the L4 confirmation's report) with this plan, two servers per setup instead of three, and
the task set compared with whatever servers of each side answered it, at least one each:

- Speed: in a cell one setup is clearly ahead of another only when its slowest server is
  faster than the other's fastest; clearly behind in the mirror case; anything else is not
  separated. A setup with fewer than two measured servers in a cell is unknown there.
- Task set: quality.paired over each side's servers, item by item (the L4 run's code).
- A setup that is worse, or not settled, on the task set is confirmed nowhere.
"""

from __future__ import annotations

import argparse
import json
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import confirm_report  # noqa: E402
import quality  # noqa: E402
import setups  # noqa: E402

PLAN = setups.RTX4090_8B_PLAN
SPEED_SERVERS = 2
TASK_SERVERS = 1


def load(directory: Path, include_dry: bool) -> dict[str, list[dict]]:
    found: dict[str, list[dict]] = {}
    for path in sorted(directory.glob("*-s*.json")):
        result = json.loads(path.read_text())
        if result.get("mode") != "measure" or (result.get("dry") and not include_dry) or result.get("plan") != PLAN.id or result.get("error"):
            continue
        found.setdefault(result["setup"]["id"], []).append(result)
    return {setup: sorted(rows, key=lambda row: row.get("server_index") or 0) for setup, rows in found.items()}


def task_set(found: dict[str, list[dict]], items: list[dict]) -> dict:
    def marks(setup: str) -> list[list[bool]] | None:
        servers = [server for server in found.get(setup) or [] if len((server.get("quality") or {}).get("items") or []) == len(items)]
        return [quality.marks(items, server["quality"]["items"]) for server in servers] if len(servers) >= TASK_SERVERS else None

    base = marks(PLAN.baseline)
    out = {}
    for setup in PLAN.setups[1:]:
        other = marks(setup)
        out[setup] = quality.paired(base, other) if base and other else {"verdict": "unknown", "reason": "no server of this setup or of the current setup answered the whole task set"}
        if base and other:
            out[setup]["servers_right"] = {"current": [round(sum(server) / len(items), 4) for server in base], "setup": [round(sum(server) / len(items), 4) for server in other]}
    return out


def build(directory: Path, items: list[dict], usd_per_hour: float | None, include_dry: bool) -> dict:
    confirm_report.PLAN = PLAN
    # Every measured server's numbers are shown (spread needs one); the speed verdicts below
    # still need SPEED_SERVERS per setup, as the rules say, and read "unknown" with fewer.
    confirm_report.SERVERS = 1
    found = load(directory, include_dry)
    cells = {}
    for cell in PLAN.cells:
        entry: dict = {"window_seconds": cell.window_seconds or PLAN.window_seconds, "setups": {}}
        for setup in PLAN.setups:
            servers = [value for value in (confirm_report.server_values(result, cell.key) for result in found.get(setup, [])) if value]
            entry["setups"][setup] = {"servers": servers, **{column: confirm_report.spread([server[column] for server in servers]) for column in confirm_report.COLUMNS}}
        current = entry["setups"][PLAN.baseline]["servers"]
        entry["current_ready"] = len(current) >= 1 and all((server["requests_in_window"] or 0) >= confirm_report.READY_REQUESTS for server in current)
        entry["verdicts"] = {}
        for left, right in [(setup, PLAN.baseline) for setup in PLAN.setups[1:]] + [(PLAN.setups[2], PLAN.setups[1])]:
            enough = min(len(entry["setups"][left]["servers"]), len(entry["setups"][right]["servers"])) >= SPEED_SERVERS
            entry["verdicts"][f"{left} vs {right}"] = {column: {"verdict": confirm_report.compare(entry["setups"][left][column], entry["setups"][right][column])
                                                                if enough else "unknown",
                                                               "median_gain": confirm_report.gain(entry["setups"][left][column], entry["setups"][right][column])}
                                                      for column in confirm_report.COLUMNS}
        entry["usd_per_million_output_tokens"] = {setup: (round(usd_per_hour / 3600 / entry["setups"][setup]["output"]["median"] * 1e6, 3)
                                                          if usd_per_hour and entry["setups"][setup]["output"]["median"] else None) for setup in PLAN.setups}
        cells[cell.key] = entry
    tasks = task_set(found, items)
    confirmed = {}
    for setup in PLAN.setups[1:]:
        held_back = tasks[setup].get("verdict") in ("worse", "not settled", "unknown")
        confirmed[setup] = {"task_set": tasks[setup].get("verdict"),
                            "cells": {key: (not held_back) and entry["verdicts"][f"{setup} vs {PLAN.baseline}"]["output"]["verdict"] == "clearly ahead"
                                      for key, entry in cells.items()}}
    return {"schema": "infercrane.fast-track-rtx4090-summary/v1", "plan": PLAN.id, "rules": PLAN.rules, "source": "<evidence>",
            "usd_per_hour": usd_per_hour, "servers": {setup: [result.get("server_index") for result in found.get(setup, [])] for setup in PLAN.setups},
            "cells": cells, "tasks": tasks, "confirmed": confirmed}


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("results", type=Path)
    parser.add_argument("--tasks", type=Path, required=True)
    parser.add_argument("--usd-per-hour", type=float)
    parser.add_argument("--out", type=Path)
    parser.add_argument("--include-dry", action="store_true", help="smoke tests only")
    args = parser.parse_args()
    summary = build(args.results, json.loads(args.tasks.read_text())["items"], args.usd_per_hour, args.include_dry)
    out = args.out or args.results
    out.mkdir(parents=True, exist_ok=True)
    (out / "summary.json").write_text(json.dumps(summary, indent=1) + "\n")
    print(confirm_report.render(summary))
    for setup, verdict in summary["confirmed"].items():
        print(f"Confirmed, {setup}: task set {verdict['task_set']}; cells {[key for key, yes in verdict['cells'].items() if yes] or 'none'}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
