"""Offline tests of step 2's confirmation: its plan, the cell clock and confirm_report.py's
verdicts. Synthetic per-server results; nothing remote."""

from __future__ import annotations

import json
import sys
import tempfile
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import confirm_report  # noqa: E402
import loadgen  # noqa: E402
import runner  # noqa: E402
import setups  # noqa: E402

PLAN = setups.L4_8B_CONFIRM_PLAN
SCREEN = setups.L4_8B_PLAN


class ConfirmPlanTest(unittest.TestCase):
    def test_the_current_setup_and_the_two_finalists_on_the_screens_cells(self) -> None:
        self.assertEqual(PLAN.setups, ("l4-8b-defaults", "l4-8b-fp8-weights", "l4-8b-fp8-both"))
        self.assertEqual((PLAN.gpu, PLAN.model, PLAN.baseline, PLAN.quality_at_once), (SCREEN.gpu, SCREEN.model, SCREEN.baseline, SCREEN.quality_at_once))
        self.assertEqual([(cell.key, cell.file, cell.paths, cell.slice) for cell in PLAN.cells], [(cell.key, cell.file, cell.paths, cell.slice) for cell in SCREEN.cells])
        self.assertEqual(setups.PLANS[PLAN.id], PLAN)

    def test_the_long_cells_measure_long_enough_for_twenty_requests(self) -> None:
        windows = {cell.key: runner.cell_clock(PLAN, cell, PLAN.warmup_seconds, PLAN.window_seconds)[1] for cell in PLAN.cells}
        self.assertEqual(windows, {"short/16": 90.0, "short/64": 90.0, "long/4": 180.0, "long/16": 180.0, "output/16": 180.0})
        # A dry run keeps its own short clock.
        self.assertEqual(runner.cell_clock(PLAN, PLAN.cells[2], 2.0, 5.0), (2.0, 5.0))

    def test_three_servers_of_each_setup_in_rotating_batches(self) -> None:
        batches = setups.measure_schedule(order=PLAN.setups)
        self.assertEqual(len(batches), 3)
        for index, batch in enumerate(batches, start=1):
            self.assertEqual(batch, [(setup, index) for setup in PLAN.setups])

    def test_every_server_fits_its_cells_and_task_set_in_its_limit(self) -> None:
        # The screen's slowest setup on this GPU: about 180 s to start, 700 s for the task set.
        cells = sum(runner.cell_clock(PLAN, cell, PLAN.warmup_seconds, PLAN.window_seconds)[1] + (cell.warmup_seconds or PLAN.warmup_seconds) + cell.cooldown_max_seconds
                    for cell in PLAN.cells)
        self.assertLess(180 + 60 + cells + 700, PLAN.limit_seconds["measure"])
        self.assertGreater(PLAN.function_timeout_seconds, PLAN.limit_seconds["measure"])


def result(setup: str, server: int, outputs: dict, requests: int = 25, slow_share: float = 0.0, tasks: list[bool] | None = None, items: list[dict] | None = None) -> dict:
    """A per-server result whose cells deliver `outputs[key]` tokens a second over a 100 s
    window; `slow_share` of them come from a request whose first token took 2 s."""
    cells = []
    for key, value in outputs.items():
        fast, slow = value * (1 - slow_share), value * slow_share
        # Inside the 100 s window: the fast request's tokens all, the slow one's 98 of its 100 s.
        rows = [{"index": 0, "sent": 0.0, "first": 0.1, "last": 100.0, "end": 100.0, "ok": True, "aborted": False, "completion_tokens": fast * 100.0},
                {"index": 1, "sent": 0.0, "first": 2.0, "last": 102.0, "end": 102.0, "ok": True, "aborted": False, "completion_tokens": slow * 100.0 * 100.0 / 98.0}]
        cells.append({"key": key, "summary": {"output_tokens_per_second": value, "requests_sent_in_window": requests, "ttft_p95_ms": 100.0, "errors": 0,
                                               "warmup_seconds": 0.0, "window_seconds": 100.0},
                      "rows": loadgen.pack(rows)})
    out = {"mode": "measure", "dry": False, "plan": PLAN.id, "setup": {"id": setup}, "server_index": server, "cells": cells, "error": None,
           "facts": {"driver_version": "610.57.04"}}
    if tasks is not None:
        out["quality"] = {"items": [{"id": item["id"], "ok": True, "text": f"Answer: {item['gold'] if right else 'none'}"} for item, right in zip(items, tasks)]}
    return out


ITEMS = [{"id": f"q{index}", "kind": "number", "gold": str(index), "prompt": "?", "max_tokens": 16} for index in range(40)]


class ConfirmReportTest(unittest.TestCase):
    def write(self, folder: Path, rows: list[dict]) -> None:
        for row in rows:
            (folder / f"{row['setup']['id']}-s{row['server_index']}.json").write_text(json.dumps(row))

    def test_ahead_only_when_the_slowest_server_beats_the_fastest(self) -> None:
        spread = confirm_report.spread
        self.assertEqual(confirm_report.compare(spread([110, 112, 115]), spread([100, 104, 109])), "clearly ahead")
        self.assertEqual(confirm_report.compare(spread([110, 112, 115]), spread([100, 104, 111])), "not separated")
        self.assertEqual(confirm_report.compare(spread([90, 92, 95]), spread([100, 104, 109])), "clearly behind")
        self.assertEqual(confirm_report.compare(spread([110, 112]), spread([100, 104, 109])), "unknown")  # two servers are not three

    def test_verdicts_readiness_and_the_task_set_over_three_servers(self) -> None:
        rows = []
        right = [True] * 36 + [False] * 4
        for server in (1, 2, 3):
            rows.append(result("l4-8b-defaults", server, {"long/4": 45.0 + server}, requests=18 + server, slow_share=1.0, tasks=right, items=ITEMS))
            rows.append(result("l4-8b-fp8-weights", server, {"long/4": 68.0 + server}, tasks=right, items=ITEMS))
            rows.append(result("l4-8b-fp8-both", server, {"long/4": 70.0 + server}, tasks=right[:-1] + [True], items=ITEMS))
        with tempfile.TemporaryDirectory() as folder:
            self.write(Path(folder), rows)
            summary = confirm_report.build(Path(folder), ITEMS)
        cell = summary["cells"]["long/4"]
        self.assertFalse(cell["current_ready"])  # its first server sent 19 requests inside the window
        self.assertEqual(cell["verdicts"]["l4-8b-fp8-weights vs l4-8b-defaults"]["output"]["verdict"], "clearly ahead")
        self.assertEqual(cell["verdicts"]["l4-8b-fp8-both vs l4-8b-fp8-weights"]["output"]["verdict"], "not separated")
        self.assertEqual(cell["setups"]["l4-8b-defaults"]["useful_output"]["max"], 0.0)  # every first token over 1 s
        self.assertEqual(cell["verdicts"]["l4-8b-fp8-both vs l4-8b-defaults"]["useful_output"]["verdict"], "clearly ahead")
        self.assertEqual(summary["cells"]["short/16"]["setups"]["l4-8b-defaults"]["output"]["median"], None)  # not measured: unknown
        tasks = summary["tasks"]
        self.assertEqual((tasks["l4-8b-fp8-weights"]["setup_servers"], tasks["l4-8b-fp8-weights"]["difference"]), (3, 0.0))
        self.assertGreater(tasks["l4-8b-fp8-both"]["difference"], 0)
        self.assertIn("long/4", confirm_report.render(summary))

    def test_the_current_setup_is_ready_only_with_twenty_requests_on_every_server(self) -> None:
        for requests, ready in ((20, True), (19, False)):
            rows = [result("l4-8b-defaults", server, {"long/16": 60.0}, requests=requests if server == 2 else 30) for server in (1, 2, 3)]
            with self.subTest(requests=requests), tempfile.TemporaryDirectory() as folder:
                self.write(Path(folder), rows)
                self.assertEqual(confirm_report.build(Path(folder))["cells"]["long/16"]["current_ready"], ready)

    def test_a_server_with_an_error_or_of_another_plan_is_left_out(self) -> None:
        rows = [result("l4-8b-fp8-both", server, {"short/16": 400.0}) for server in (1, 2, 3)]
        rows[0]["error"] = "the server did not start"
        rows[1]["plan"] = SCREEN.id
        with tempfile.TemporaryDirectory() as folder:
            self.write(Path(folder), rows)
            summary = confirm_report.build(Path(folder))
        self.assertEqual(summary["servers"]["l4-8b-fp8-both"], [3])
        self.assertEqual(summary["cells"]["short/16"]["setups"]["l4-8b-fp8-both"]["output"]["median"], None)


if __name__ == "__main__":
    unittest.main()
