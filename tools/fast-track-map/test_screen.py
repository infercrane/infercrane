"""Offline tests of the screen: several setups in turn on one machine (runner.run_screen)
and their ranking (screen.py). Stand-in servers on this machine; nothing remote."""

from __future__ import annotations

import json
import sys
import tempfile
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import runner  # noqa: E402
import screen  # noqa: E402
import setups  # noqa: E402

PLAN = setups.PLANS["l4-qwen3-8b"]


class ScreenOrderTest(unittest.TestCase):
    def test_the_current_setup_runs_first_and_last(self) -> None:
        self.assertEqual(runner.screen_order(PLAN, list(PLAN.setups)), [*PLAN.setups, PLAN.setups[0]])
        for bad in ([PLAN.setups[0]], [PLAN.setups[0], PLAN.setups[0]], [PLAN.setups[0], "h100-vllm-publisher"]):
            with self.subTest(bad=bad), self.assertRaises(ValueError):
                runner.screen_order(PLAN, bad)


class L4PlanTest(unittest.TestCase):
    def test_the_plan_serves_qwen3_8b_with_one_change_per_setup(self) -> None:
        self.assertEqual((PLAN.gpu, PLAN.model.id, PLAN.baseline), ("L4", "Qwen/Qwen3-8B", "l4-8b-defaults"))
        base = setups.SETUPS["l4-8b-defaults"].command
        self.assertEqual(base[:2], ["serve", "/weights/qwen3-8b-b968826d9c46"])
        self.assertIn("--max-model-len", base)
        for name in PLAN.setups[1:]:
            extra = [token for token in setups.SETUPS[name].command if token not in base]
            self.assertTrue(extra, name)
        self.assertIn('"method":"ngram"', " ".join(setups.SETUPS["l4-8b-ngram"].command))

    def test_no_two_cells_read_the_same_requests(self) -> None:
        seen = set()
        for cell in PLAN.cells:
            for path in cell.paths:
                key = (cell.file, path, cell.slice)
                self.assertNotIn(key, seen, cell.key)
                seen.add(key)


class DryScreenTest(unittest.TestCase):
    """Five setups on stand-in servers that write at different paces, then the ranking."""

    def test_a_dry_screen_ranks_five_setups(self) -> None:
        with tempfile.TemporaryDirectory() as folder:
            result = runner.run_screen(list(PLAN.setups), "dry", {}, PLAN.id, dry=True, results_dir=folder, window=1.5, warmup=0.5, tasks=4)
            stored = json.loads((Path(folder) / "dry" / "screen.json").read_text())
        self.assertIsNone(result.get("error"))
        self.assertEqual([run["setup"]["id"] for run in stored["runs"]], [*PLAN.setups, PLAN.setups[0]])
        self.assertTrue(all(not run.get("error") and len(run["cells"]) == len(PLAN.cells) for run in stored["runs"]))
        self.assertIsNone(stored["runs"][-1].get("quality"))  # the current setup's second run measures cells only
        ranking = screen.rank(stored)
        self.assertEqual(ranking["current"], "l4-8b-defaults")
        for key, entry in ranking["cells"].items():
            self.assertEqual(set(entry["setups"]), set(PLAN.setups[1:]), key)
            self.assertIsNotNone(entry["output"]["noise"], key)
        # The stand-ins of later setups write faster, so the ranking puts the last one ahead.
        self.assertIn("l4-8b-ngram", ranking["finalists"])
        self.assertIn("Finalists:", screen.table(ranking))


class RankTest(unittest.TestCase):
    def cell(self, key: str, output: float) -> dict:
        return {"key": key, "summary": {"output_tokens_per_second": output}}

    def test_ahead_only_by_more_than_the_current_setup_differs_from_itself(self) -> None:
        runs = [{"setup": {"id": "current"}, "position": 0, "cells": [self.cell("a", 100)]},
                {"setup": {"id": "small"}, "position": 1, "cells": [self.cell("a", 104)]},
                {"setup": {"id": "large"}, "position": 2, "cells": [self.cell("a", 112)]},
                {"setup": {"id": "current"}, "position": 3, "cells": [self.cell("a", 106)]}]
        ranking = screen.rank({"runs": runs})
        output = ranking["cells"]["a"]["output"]
        self.assertEqual((output["current"], output["noise"]), (103.0, 0.0583))
        self.assertFalse(ranking["cells"]["a"]["setups"]["small"]["output"]["ahead"])
        self.assertTrue(ranking["cells"]["a"]["setups"]["large"]["output"]["ahead"])
        self.assertEqual(list(ranking["finalists"]), ["large"])
        # Without the second run of the current setup the noise is unknown, and nothing is ahead.
        self.assertEqual(screen.rank({"runs": runs[:3]})["finalists"], {})
        # A finalist that is worse on the task set is held back.
        items = [{"id": f"t{index}", "kind": "number", "gold": "1"} for index in range(40)]
        answers = lambda right: [{"id": f"t{index}", "ok": True, "text": f"Answer: {1 if index < right else 2}"} for index in range(40)]  # noqa: E731
        runs[0]["quality"], runs[2]["quality"] = {"items": answers(40)}, {"items": answers(20)}
        ranking = screen.rank({"runs": runs}, items)
        self.assertEqual((ranking["finalists"], ranking["held_back"]), ({}, {"large": "task set worse"}))


if __name__ == "__main__":
    unittest.main()
