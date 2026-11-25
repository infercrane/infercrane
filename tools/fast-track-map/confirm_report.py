"""Turns the per-server results of step 2's confirmation into its verdicts.

    python3 tools/fast-track-map/confirm_report.py RESULTS_DIR [--tasks QUALITY.json] [--out DIR]

It applies rules-l4-qwen3-8b-confirm-2026-11-25.md and nothing else. Each setup runs on three
fresh servers. In a cell one setup is clearly ahead of another only when its slowest server is
faster than the other's fastest, and clearly behind in the mirror case; anything else is not
separated. A cell where a setup has fewer than three measured servers is unknown for it. The
task set is scored item by item over each setup's servers against the current setup's.
"""

from __future__ import annotations

import argparse
import json
import statistics
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import quality  # noqa: E402
import screen  # noqa: E402
import setups  # noqa: E402

PLAN = setups.L4_8B_CONFIRM_PLAN
SERVERS = setups.SERVERS_PER_SETUP
LIMIT_MS = 1000.0  # the first-token limit of "useful output", as in the screen
READY_REQUESTS = 20  # what the product's readiness check needs inside a window
# Modal list price read on 2026-11-25 02:57 CET: L4 with 4 cores and 32 GiB.
USD_PER_SECOND = 0.000222 + 4 * 0.0000131 + 32 * 0.00000222
COLUMNS = ("output", "useful_output")


def load(directory: Path) -> dict[str, list[dict]]:
    """Measured servers of this plan by setup, in server order. A server that ended with an
    error, or ran on another plan or dry, is left out."""
    found: dict[str, list[dict]] = {}
    for path in sorted(directory.glob("*-s*.json")):
        result = json.loads(path.read_text())
        if result.get("mode") != "measure" or result.get("dry") or result.get("plan") != PLAN.id or result.get("error"):
            continue
        found.setdefault(result["setup"]["id"], []).append(result)
    return {setup: sorted(rows, key=lambda row: row.get("server_index") or 0) for setup, rows in found.items()}


def server_values(result: dict, key: str) -> dict | None:
    cell = next((cell for cell in result.get("cells") or [] if cell["key"] == key), None)
    if cell is None:
        return None
    summary = cell["summary"]
    return {"server": result.get("server_index"), "output": summary.get("output_tokens_per_second"), "useful_output": screen.useful_output(cell, LIMIT_MS),
            "requests_in_window": summary.get("requests_sent_in_window"), "ttft_p95_ms": summary.get("ttft_p95_ms"), "errors": summary.get("errors"),
            "driver": (result.get("facts") or {}).get("driver_version")}


def spread(values: list[float | None]) -> dict:
    known = [value for value in values if value is not None]
    if len(known) < SERVERS:
        return {"servers": len(known), "min": None, "median": None, "max": None}
    return {"servers": len(known), "min": round(min(known), 1), "median": round(statistics.median(known), 1), "max": round(max(known), 1)}


def compare(left: dict, right: dict) -> str:
    """`left` against `right` by the rule of non-overlapping ranges."""
    if left["min"] is None or right["min"] is None:
        return "unknown"
    if left["min"] > right["max"]:
        return "clearly ahead"
    if left["max"] < right["min"]:
        return "clearly behind"
    return "not separated"


def gain(left: dict, right: dict) -> float | None:
    if left["median"] is None or not right["median"]:
        return None
    return round(left["median"] / right["median"] - 1, 4)


def task_set(found: dict[str, list[dict]], items: list[dict]) -> dict:
    """Each setup's servers against the current setup's, item by item. Unknown unless every
    server of both answered the task set."""
    def marks(setup: str) -> list[list[bool]] | None:
        servers = found.get(setup) or []
        if len(servers) < SERVERS or any(not (server.get("quality") or {}).get("items") for server in servers):
            return None
        return [quality.marks(items, server["quality"]["items"]) for server in servers]

    base = marks(PLAN.baseline)
    out = {}
    for setup in PLAN.setups[1:]:
        other = marks(setup)
        out[setup] = quality.paired(base, other) if base and other else {"verdict": "unknown", "reason": "a server of this setup or of the current setup has no task answers"}
    return out


def build(directory: Path, items: list[dict] | None = None) -> dict:
    found = load(directory)
    cells = {}
    for cell in PLAN.cells:
        entry: dict = {"window_seconds": cell.window_seconds or PLAN.window_seconds, "setups": {}}
        for setup in PLAN.setups:
            servers = [value for value in (server_values(result, cell.key) for result in found.get(setup, [])) if value]
            entry["setups"][setup] = {"servers": servers, **{column: spread([server[column] for server in servers]) for column in COLUMNS}}
        current = entry["setups"][PLAN.baseline]["servers"]
        entry["current_ready"] = len(current) == SERVERS and all((server["requests_in_window"] or 0) >= READY_REQUESTS for server in current)
        entry["verdicts"] = {}
        pairs = [(setup, PLAN.baseline) for setup in PLAN.setups[1:]] + [(PLAN.setups[2], PLAN.setups[1])]
        for left, right in pairs:
            entry["verdicts"][f"{left} vs {right}"] = {column: {"verdict": compare(entry["setups"][left][column], entry["setups"][right][column]),
                                                               "median_gain": gain(entry["setups"][left][column], entry["setups"][right][column])} for column in COLUMNS}
        cost = {}
        for setup in PLAN.setups:
            median = entry["setups"][setup]["output"]["median"]
            cost[setup] = round(USD_PER_SECOND / median * 1e6, 2) if median else None
        entry["usd_per_million_output_tokens"] = cost
        cells[cell.key] = entry
    return {"schema": "infercrane.fast-track-l4-confirm-summary/v1", "plan": PLAN.id, "rules": PLAN.rules, "source": str(directory),
            "servers": {setup: [result.get("server_index") for result in found.get(setup, [])] for setup in PLAN.setups},
            "cells": cells, "tasks": task_set(found, items) if items else {}}


def render(summary: dict) -> str:
    lines = [f"Plan {summary['plan']} ({summary['rules']}). Servers measured: "
             + "; ".join(f"{setup} {len(indexes)}" for setup, indexes in summary["servers"].items()), ""]
    for key, entry in summary["cells"].items():
        lines.append(f"{key} ({entry['window_seconds']:.0f} s window; current setup ready: {'yes' if entry['current_ready'] else 'no'})")
        for setup, row in entry["setups"].items():
            output, useful = row["output"], row["useful_output"]
            lines.append(f"  {setup}: output {output['median']} [{output['min']}-{output['max']}], within 1 s {useful['median']} [{useful['min']}-{useful['max']}], "
                         f"requests in window {[server['requests_in_window'] for server in row['servers']]}, ${entry['usd_per_million_output_tokens'][setup]}/M")
        for pair, verdict in entry["verdicts"].items():
            lines.append(f"  {pair}: all output {verdict['output']['verdict']}, within 1 s {verdict['useful_output']['verdict']}")
    for setup, score in summary["tasks"].items():
        if score.get("verdict") == "unknown":
            lines.append(f"Task set, {setup}: unknown ({score['reason']})")
            continue
        lines.append(f"Task set, {setup} against the current setup over {score['setup_servers']} and {score['baseline_servers']} servers: "
                     f"{score['setup_score']:.1%} against {score['baseline_score']:.1%}, difference {score['difference'] * 100:+.2f} points "
                     f"({score['low'] * 100:+.2f} to {score['high'] * 100:+.2f}): {score['verdict']}")
    return "\n".join(lines)


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("results", type=Path)
    parser.add_argument("--tasks", type=Path, help="the task set file (fast-track-quality-v1.json)")
    parser.add_argument("--out", type=Path, help="where to write summary.json (default: the results folder)")
    args = parser.parse_args()
    items = json.loads(args.tasks.read_text())["items"] if args.tasks else None
    summary = build(args.results, items)
    (args.out or args.results).mkdir(parents=True, exist_ok=True)
    ((args.out or args.results) / "summary.json").write_text(json.dumps(summary, indent=1) + "\n")
    print(render(summary))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
