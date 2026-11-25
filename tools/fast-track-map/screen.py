#!/usr/bin/env python3
"""Ranks the setups of a screen: several setups measured in turn on one machine.

    python3 tools/fast-track-map/screen.py SCREEN.json [--tasks QUALITY.json] [--limit-ms 1000]

SCREEN.json is what runner.run_screen wrote. The machine is the same for every setup, so the
difference between two machines cancels. What is left is what the machine and the time
change by themselves, and the screen measures that: the current setup runs first and last,
and the two runs differ by some share. Per cell:

- the current setup's value is the mean of its two runs;
- a setup is "ahead" only when it beats that by more than the two runs differ, in output
  tokens per second, and separately in output of requests whose first token came within the
  limit (useful output);
- with the task set, each setup's answers are scored against the current setup's first run
  item by item (quality.py's rule).

A setup ahead in a cell is a finalist there. A finalist is not a result: the screen ran one
machine and one window per cell, and the proof on fresh servers decides.
"""

from __future__ import annotations

import argparse
import json
import sys
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
import loadgen  # noqa: E402
import quality  # noqa: E402

LIMIT_MS = 1000.0


def useful_output(cell: dict, limit_ms: float) -> float | None:
    """Output tokens per second, inside the window, of requests whose first token came
    within the limit. None when the cell kept no rows."""
    summary, packed = cell.get("summary") or {}, cell.get("rows")
    if not packed or not summary.get("window_seconds"):
        return None
    rows = loadgen.unpack(packed)
    start = summary.get("warmup_seconds") or 0.0
    end = start + summary["window_seconds"]
    within = [row for row in rows if not row.get("aborted") and row["ok"] and row["first"] is not None and (row["first"] - row["sent"]) * 1000 <= limit_ms]
    return sum(loadgen.tokens_in_window(row, start, end) for row in within) / summary["window_seconds"]


def rank(screen: dict, items: list[dict] | None = None, limit_ms: float = LIMIT_MS) -> dict:
    runs = screen.get("runs") or []
    if not runs:
        return {"cells": {}, "finalists": {}, "error": screen.get("error") or "no setup ran"}
    current_id = runs[0]["setup"]["id"]
    current_runs = [run for run in runs if run["setup"]["id"] == current_id]
    others = [run for run in runs if run["setup"]["id"] != current_id]
    by_cell = lambda run: {cell["key"]: cell for cell in run.get("cells") or []}  # noqa: E731
    keys = [cell["key"] for cell in runs[0].get("cells") or []]
    out: dict = {"current": current_id, "limit_ms": limit_ms, "cells": {}, "finalists": {}, "tasks": {}, "errors": {}}
    for run in runs:
        if run.get("error"):
            out["errors"][f"{run['setup']['id']}@{run['position']}"] = run["error"][:300]
    for key in keys:
        entry: dict = {"setups": {}}
        for column, value in (("output", lambda cell: (cell.get("summary") or {}).get("output_tokens_per_second")),
                              ("useful_output", lambda cell: useful_output(cell, limit_ms))):
            reference = [value(by_cell(run)[key]) for run in current_runs if key in by_cell(run)]
            reference = [number for number in reference if number is not None]
            if not reference:
                entry[column] = {"current": None, "noise": None, "reason": "the current setup has no value in this cell"}
                continue
            mean = sum(reference) / len(reference)
            noise = abs(reference[0] - reference[-1]) / mean if len(reference) == 2 and mean > 0 else None
            entry[column] = {"current": round(mean, 1), "current_runs": [round(number, 1) for number in reference], "noise": None if noise is None else round(noise, 4),
                             "noise_known": noise is not None}
            for run in others:
                cell = by_cell(run).get(key)
                measured = value(cell) if cell else None
                row = entry["setups"].setdefault(run["setup"]["id"], {})
                if measured is None or mean <= 0:
                    row[column] = {"value": measured, "gain": None, "ahead": False, "reason": "not measured" if measured is None else "the current setup delivered nothing"}
                    continue
                gain = measured / mean - 1
                ahead = noise is not None and gain > noise
                row[column] = {"value": round(measured, 1), "gain": round(gain, 4), "ahead": ahead}
                if ahead:
                    out["finalists"].setdefault(run["setup"]["id"], []).append(f"{key} ({column.replace('_', ' ')})")
        out["cells"][key] = entry
    if items:
        reference = next((run for run in current_runs if run.get("quality")), None)
        if reference:
            base = quality.marks(items, reference["quality"]["items"])
            for run in others:
                if run.get("quality"):
                    out["tasks"][run["setup"]["id"]] = quality.paired([base], [quality.marks(items, run["quality"]["items"])])
        # A setup worse on the task set, or not settled there, is no finalist whatever its speed.
        out["held_back"] = {}
        for setup, score in out["tasks"].items():
            if score["verdict"] in ("worse", "not settled") and setup in out["finalists"]:
                out["held_back"][setup] = f"task set {score['verdict']}"
                del out["finalists"][setup]
    return out


def table(ranking: dict) -> str:
    lines = [f"Current setup: {ranking.get('current')}. A setup is ahead only by more than the current setup's own two runs differ.", ""]
    for key, entry in ranking["cells"].items():
        lines.append(f"{key}")
        for column in ("output", "useful_output"):
            reference = entry.get(column) or {}
            noise = "unknown" if reference.get("noise") is None else f"{reference['noise'] * 100:.1f}%"
            lines.append(f"  {column.replace('_', ' ')}: current {reference.get('current')} (runs {reference.get('current_runs')}, differ by {noise})")
            for setup, row in entry["setups"].items():
                item = row.get(column) or {}
                gain = "-" if item.get("gain") is None else f"{item['gain'] * 100:+.1f}%"
                lines.append(f"    {setup}: {item.get('value')} {gain}{' AHEAD' if item.get('ahead') else ''}")
    lines.append("")
    for setup, score in ranking.get("tasks", {}).items():
        lines.append(f"Task set, {setup} against the current setup: {score['setup_score']:.1%} against {score['baseline_score']:.1%}, "
                     f"difference {score['difference'] * 100:+.2f} points ({score['low'] * 100:+.2f} to {score['high'] * 100:+.2f}): {score['verdict']}")
    lines.append("Finalists: " + ("; ".join(f"{setup} in {', '.join(cells)}" for setup, cells in ranking["finalists"].items()) or "none"))
    for setup, why in (ranking.get("held_back") or {}).items():
        lines.append(f"Held back: {setup}, {why}")
    for name, error in ranking.get("errors", {}).items():
        lines.append(f"Error, {name}: {error}")
    return "\n".join(lines)


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("screen", type=Path)
    parser.add_argument("--tasks", type=Path, help="the task set file (fast-track-quality-v1.json) to score answers against")
    parser.add_argument("--limit-ms", type=float, default=LIMIT_MS)
    parser.add_argument("--json", type=Path, help="also write the ranking as JSON")
    args = parser.parse_args()
    items = json.loads(args.tasks.read_text())["items"] if args.tasks else None
    ranking = rank(json.loads(args.screen.read_text()), items, args.limit_ms)
    if args.json:
        args.json.write_text(json.dumps(ranking, indent=1) + "\n")
    print(table(ranking))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
