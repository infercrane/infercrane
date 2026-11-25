"""Offline tests: no Modal, no GPU, no download.

    python3 -m unittest discover -s tools/fast-track-map -p 'test_*.py'
"""

from __future__ import annotations

import dataclasses
import json
import os
import socket
import sys
import tempfile
import threading
import time
import unittest
from pathlib import Path
from unittest import mock

sys.path.insert(0, str(Path(__file__).resolve().parent))
import evidence  # noqa: E402
import fake_server  # noqa: E402
import loadgen  # noqa: E402
import map_report  # noqa: E402
import prompts  # noqa: E402
import prompts_v2  # noqa: E402
import quality  # noqa: E402
import report  # noqa: E402
import runner  # noqa: E402
import setups  # noqa: E402


def row(sent, first, last, tokens, ok=True, **extra):
    base = {"index": 0, "sent": sent, "first": first, "last": last, "end": last, "status": 200, "ok": ok, "aborted": False, "error": None if ok else "boom",
            "prompt_tokens": 100, "completion_tokens": tokens, "finish": "length", "chunks": tokens, "_gaps": []}
    return dict(base, **extra)


class SetupsTest(unittest.TestCase):
    def test_publisher_command_is_the_recipe(self):
        recipe = json.loads((Path(__file__).with_name("recipe") / "qwen38-27b-fp8-h200.json").read_text())
        one, two = setups.SETUPS["vllm-publisher"], setups.SETUPS["vllm-publisher-mtp"]
        self.assertEqual(recipe["argv"][:3], ["vllm", "serve", setups.MODEL_ID])
        self.assertEqual(list(one.args), recipe["argv"][3:])
        self.assertEqual(one.env, recipe["env"])
        self.assertEqual(one.command[:2], ["serve", setups.MODEL_DIR])
        self.assertEqual(list(two.args), recipe["argv"][3:] + ["--speculative-config", '{"method":"mtp","num_speculative_tokens":3}'])
        self.assertEqual(json.loads(two.args[-1]), {"method": "mtp", "num_speculative_tokens": 3})

    def test_h100_and_h200_recipes_are_the_same_command(self):
        folder = Path(__file__).with_name("recipe")
        h100, h200 = (json.loads((folder / f"qwen38-27b-fp8-{gpu}.json").read_text()) for gpu in ("h100", "h200"))
        self.assertEqual((h100["argv"], h100["env"]), (h200["argv"], h200["env"]))

    def test_sglang_setups_differ_only_by_the_chosen_arguments(self):
        control, chosen = setups.SETUPS["sglang-fp8"], setups.SETUPS["sglang-mtp-bounded-graphs"]
        self.assertEqual(chosen.args[:len(control.args)], control.args)
        extra = list(chosen.args[len(control.args):])
        self.assertEqual(extra[extra.index("--speculative-num-steps") + 1], "3")
        self.assertEqual(extra[extra.index("--speculative-num-draft-tokens") + 1], "4")
        self.assertIn("--cuda-graph-bs-decode", extra)
        self.assertEqual(chosen.image, control.image)

    def test_every_setup_serves_its_plans_model_and_pins_its_image(self):
        # Every plan's setups serve the plan's own model: the 27B for the H200 and H100
        # plans, Qwen3-8B for the L4 plan.
        for plan in setups.PLANS.values():
            for name in plan.setups:
                self.assertIn(plan.model.dir, setups.SETUPS[name].command, name)
        for setup in setups.SETUPS.values():
            self.assertIn(setup.model.dir, setup.command)
            self.assertRegex(setup.image, r"@sha256:[0-9a-f]{64}$")
        for name in setups.ORDER:
            self.assertEqual(setups.SETUPS[name].added_args, ())
        self.assertEqual({setups.SETUPS[name].answers_must_match for name in setups.ORDER if setups.SETUPS[name].speculation}, {"vllm-publisher", "sglang-fp8"})

    def test_h100_setups_are_the_publishers_command_with_one_forced_argument(self):
        recipe = json.loads((Path(__file__).with_name("recipe") / "qwen38-27b-fp8-h100.json").read_text())
        one, two, three = (setups.SETUPS[name] for name in setups.MAP_SETUPS[:3])
        for setup in (one, two, three):
            self.assertEqual(setup.added_args, ("--max-num-seqs", "512"))
            self.assertTrue(setup.added_because)
            self.assertEqual(setup.env, recipe["env"])
            self.assertEqual(setup.image, setups.SETUPS["vllm-publisher"].image)
        self.assertEqual(list(one.args), recipe["argv"][3:])
        self.assertEqual(one.command, setups.SETUPS["vllm-publisher"].command[:-6] + ["--max-num-seqs", "512"] + setups.SETUPS["vllm-publisher"].command[-6:])
        self.assertEqual(two.args, setups.SETUPS["vllm-publisher-mtp"].args)
        self.assertEqual([json.loads(setup.args[-1])["num_speculative_tokens"] for setup in (two, three)], [3, 1])
        self.assertEqual(two.args[:-1], three.args[:-1])
        self.assertEqual([setups.SETUPS[name].number for name in setups.MAP_SETUPS], [1, 2, 3, 4])

    def test_sglang_setup_is_the_documented_recipe(self):
        four = setups.SETUPS["h100-sglang-docs-mtp"]
        self.assertEqual((four.launcher, four.gdn_patch, four.engine_version), ("serve", False, "0.5.23"))
        command = four.command
        for flag, value in (("--mem-fraction-static", "0.85"), ("--chunked-prefill-size", "32768"), ("--max-prefill-tokens", "32768"), ("--kv-cache-dtype", "fp8_e4m3"),
                            ("--speculative-algorithm", "EAGLE"), ("--speculative-num-steps", "3"), ("--speculative-eagle-topk", "1"),
                            ("--speculative-num-draft-tokens", "4"), ("--mamba-radix-cache-strategy", "extra_buffer_lazy"), ("--mamba-ssm-dtype", "float32"),
                            ("--mamba-full-memory-ratio", "8.96")):
            self.assertEqual(command[command.index(flag) + 1], value, flag)
        # The page's calculator at its own defaults: 5 slots, no speculation, 5,120 tokens.
        self.assertEqual(setups.sglang_memory_ratio(5, 0, 5120), "4.59")
        self.assertEqual(setups.SGLANG_STATE_SLOT_BYTES, 153944064)

    def test_only_the_sglang_setup_keeps_a_kernel_cache_and_a_cold_start_allowance(self):
        four = setups.SETUPS["h100-sglang-docs-mtp"]
        self.assertEqual(four.env, {"SGLANG_CACHE_DIR": four.kernel_cache_dir})
        self.assertTrue(four.kernel_cache.endswith(".tar"))
        self.assertEqual([name for name, setup in setups.SETUPS.items() if setup.kernel_cache], ["h100-sglang-docs-mtp"])
        plan = setups.H100_PLAN
        self.assertEqual(setups.limit_seconds(plan, four.id, "check"), 36 * 60)
        self.assertEqual(setups.limit_seconds(plan, four.id, "measure"), plan.limit_seconds["measure"])
        self.assertEqual(setups.limit_seconds(plan, "h100-vllm-publisher", "check"), plan.limit_seconds["check"])
        self.assertEqual(setups.limit_seconds(setups.H200_PLAN, "vllm-publisher", "measure"), 33 * 60)

    def test_a_kernel_cache_is_saved_once_and_restored_whole(self):
        with tempfile.TemporaryDirectory() as volume, tempfile.TemporaryDirectory() as local:
            setup = dataclasses.replace(setups.SETUPS["h100-sglang-docs-mtp"], kernel_cache_dir=str(Path(local) / "cache"))
            self.assertEqual(runner.restore_kernel_cache(setup, volume), {"restored": False})
            self.assertEqual(runner.save_kernel_cache(setup, None, volume), {"saved": False, "files": 0, "already_there": False})
            (Path(setup.kernel_cache_dir) / "deep_gemm").mkdir(parents=True)
            (Path(setup.kernel_cache_dir) / "deep_gemm" / "kernel.so").write_text("compiled")
            committed = []
            saved = runner.save_kernel_cache(setup, lambda: committed.append(1), volume)
            self.assertEqual((saved["saved"], saved["files"], committed), (True, 1, [1]))
            (Path(setup.kernel_cache_dir) / "deep_gemm" / "kernel.so").write_text("changed later")
            (Path(setup.kernel_cache_dir) / "stray").write_text("x")
            self.assertEqual(runner.save_kernel_cache(setup, None, volume)["already_there"], True)
            restored = runner.restore_kernel_cache(setup, volume)
            self.assertTrue(restored["restored"])
            self.assertEqual((Path(setup.kernel_cache_dir) / "deep_gemm" / "kernel.so").read_text(), "compiled")
            self.assertFalse((Path(setup.kernel_cache_dir) / "stray").exists())

    def test_planner_setups_take_the_reserved_numbers(self):
        self.assertLessEqual(len(setups.PLANNER_SETUPS), 2)
        for position, name in enumerate(setups.PLANNER_SETUPS):
            setup = setups.SETUPS[name]
            self.assertEqual(setup.number, 5 + position)
            self.assertTrue(name.startswith("h100-planner-"))
            self.assertNotIn(setup.command, [setups.SETUPS[other].command for other in setups.MAP_SETUPS])
            self.assertNotIn(name, setups.H100_PLAN.setups)
        self.assertEqual(len({setups.SETUPS[name].command[-1] and tuple(setups.SETUPS[name].command) for name in setups.PLANNER_SETUPS}), len(setups.PLANNER_SETUPS))

    def test_the_hand_written_planner_setup_is_setup_2_plus_one_flag(self):
        two, six = setups.SETUPS["h100-vllm-publisher-mtp3"], setups.SETUPS["h100-planner-mtp3-kvfp8"]
        self.assertEqual(six.number, 6)
        # The same arguments as setup 2 (the record lists them in another order) and one more flag.
        self.assertEqual(sorted(six.command), sorted(two.command + ["--kv-cache-dtype", "fp8"]))
        self.assertEqual(six.command[six.command.index("--kv-cache-dtype") + 1], "fp8")
        self.assertEqual((six.env, six.image, six.speculation), (two.env, two.image, True))
        self.assertEqual(len(setups.H100_PLAN.cells_for(six.id)), 11)

    def test_map_cells_never_share_requests_and_tie_to_the_h200_run(self):
        plan = setups.H100_PLAN
        self.assertEqual([cell.key for cell in plan.cells], ["short/4", "short/32", "short/128", "prefix/4", "prefix/32", "prefix/128", "long/32", "long/128",
                                                             "output/4", "output/32", "output/128", "short/32/reasoning"])
        used = [(cell.file, path) for cell in plan.cells for path in cell.paths]
        self.assertEqual(len(used), len(set(used)))
        h200 = {cell.key: cell for cell in setups.H200_PLAN.cells}
        for key in ("short/4", "short/32", "long/32"):
            cell = next(cell for cell in plan.cells if cell.key == key)
            self.assertEqual((cell.file, cell.path, cell.max_tokens, cell.thinking), (h200[key].file, h200[key].path, h200[key].max_tokens, False))
        bridge = plan.cells[-1]
        self.assertTrue(bridge.thinking)
        self.assertEqual([cell.key for cell in plan.cells if cell.thinking], [bridge.key])
        self.assertEqual(len(plan.cells_for("h100-vllm-publisher")), 12)
        self.assertEqual(len(plan.cells_for("h100-vllm-publisher-mtp1")), 11)
        self.assertEqual(len(plan.cells_for("h100-sglang-docs-mtp")), 11)
        self.assertEqual(plan.limit_seconds["measure"] + 120, plan.function_timeout_seconds)
        self.assertEqual({cell.key: cell.warmup_seconds for cell in plan.cells if cell.warmup_seconds}, {"long/128": 60.0})
        self.assertEqual({cell.key for cell in setups.H200_PLAN.cells}, {f"{shape}/{level}" for shape in ("short", "long") for level in (4, 12, 32)})
        definitions = setups.cell_definitions(plan, str(Path(__file__).parent))
        self.assertEqual(len(definitions["cells"]), 12)
        self.assertEqual(definitions["files"]["v1"]["sha256"], json.loads(Path(__file__).with_name("prompts-manifest.json").read_text())["sha256"])

    def test_the_crossover_plan_sends_nothing_twice_to_a_server(self):
        plan = setups.PLANS["h100-crossover"]
        self.assertEqual([(cell.key, cell.level) for cell in plan.cells], [("short/48", 48), ("short/64", 64), ("short/96", 96)])
        self.assertEqual(plan.setups, setups.MAP_SETUPS[:3])
        self.assertEqual((plan.answers, plan.quality_at_once, plan.files), ((), 0, ("v1", "v2")))
        parts = [(cell.file, cell.path, cell.slice or (0, None)) for cell in plan.cells]
        for index, (file, path, (first, end)) in enumerate(parts):
            for other_file, other_path, (other_first, other_end) in parts[index + 1:]:
                self.assertFalse(file == other_file and path == other_path and first < (other_end or 10 ** 9) and other_first < (end or 10 ** 9))
        self.assertEqual((plan.driver, plan.driver_restarts, plan.driver_take_any, plan.stagger_seed), ("620.70.06", 8, False, setups.H100_PLAN.stagger_seed))
        self.assertEqual(plan.limit_seconds["measure"] + 120, plan.function_timeout_seconds)
        definitions = setups.cell_definitions(plan, str(Path(__file__).parent))
        self.assertEqual([cell.get("slice") for cell in definitions["cells"]], [None, [0, 2500], [2500, 5000]])
        self.assertIsNone(definitions["task_set"])
        # The map's own cell file is what it was.
        self.assertNotIn("slice", json.dumps(setups.cell_definitions(setups.H100_PLAN, str(Path(__file__).parent))))

    def test_stagger_shares_are_evenly_spread_and_repeatable(self):
        shares = setups.stagger_shares(32, "20261123:long/128")
        self.assertEqual(shares, setups.stagger_shares(32, "20261123:long/128"))
        self.assertNotEqual(shares, setups.stagger_shares(32, "20261123:short/32"))
        self.assertEqual(sorted(shares), [(position + 0.5) / 32 for position in range(32)])

    def test_two_setups_run_one_server_of_each_per_batch(self):
        batches = setups.measure_schedule(order=["a", "b"])
        self.assertEqual(batches, [[("a", 1), ("b", 1)], [("a", 2), ("b", 2)], [("a", 3), ("b", 3)]])
        self.assertEqual([len(batch) for batch in setups.measure_schedule(order=setups.MAP_SETUPS)], [3, 3, 3, 3])

    def test_schedule_has_three_servers_per_setup_in_mixed_batches(self):
        batches = setups.measure_schedule()
        self.assertEqual([len(batch) for batch in batches], [3, 3, 3, 3])
        for batch in batches:
            self.assertEqual(len({setup for setup, _ in batch}), 3)
        jobs = [job for batch in batches for job in batch]
        self.assertEqual(len(set(jobs)), 12)
        for setup in setups.ORDER:
            self.assertEqual(sorted(index for name, index in jobs if name == setup), [1, 2, 3])


class MetricsTest(unittest.TestCase):
    def test_tokens_are_spread_between_first_and_last(self):
        self.assertAlmostEqual(loadgen.tokens_in_window(row(0, 8, 12, 100), 10, 20), 50)
        self.assertAlmostEqual(loadgen.tokens_in_window(row(0, 11, 13, 100), 10, 20), 100)
        self.assertAlmostEqual(loadgen.tokens_in_window(row(0, 18, 22, 100), 10, 20), 50)
        self.assertEqual(loadgen.tokens_in_window(row(0, 21, 22, 100), 10, 20), 0)
        self.assertEqual(loadgen.tokens_in_window(row(0, 11, 13, 100, ok=False), 10, 20), 0)
        self.assertEqual(loadgen.tokens_in_window(row(0, 11, 11, 1), 10, 20), 1)

    def test_summary_of_a_known_level(self):
        rows = [row(10, 10.5, 12.5, 201), row(11, 11.25, 13.25, 201), row(12, 13.0, 15.0, 201), row(13, 13.1, 13.2, 5),
                row(14, None, None, 0, ok=False, end=14.1), row(5, 6, 14, 80), row(19, 19.5, 30, 100)]
        summary = loadgen.summarize(rows, 10, 20, 4)
        expected = (201 * 3 + 5 + 80 * 4 / 8 + 100 * 0.5 / 10.5) / 10
        self.assertAlmostEqual(summary["output_tokens_per_second"], expected, places=1)
        self.assertEqual((summary["requests_sent_in_window"], summary["requests_ok"], summary["errors"]), (6, 5, 1))
        self.assertEqual(summary["request_speed_p50_tokens_per_second"], 100.0)
        self.assertAlmostEqual(summary["inter_token_p95_ms"], 10 + (10500 / 99 - 10) * 0.85, places=2)  # pulled up by the slow request sent at 19 s
        self.assertEqual(summary["ttft_p50_ms"], 500.0)
        self.assertEqual(summary["requests_without_speed"], 1)
        self.assertEqual(summary["errors_outside_window"], 0)

    def test_percentile_interpolates(self):
        self.assertIsNone(loadgen.percentile([], 0.5))
        self.assertEqual(loadgen.percentile([1, 2, 3, 4], 0.5), 2.5)
        self.assertAlmostEqual(loadgen.percentile(list(range(101)), 0.95), 95)

    def test_parse_reads_reasoning_content_usage_and_errors(self):
        def line(event):
            return b"data: " + (event if isinstance(event, bytes) else json.dumps(event).encode()) + b"\n"

        lines = [(1.0, line({"choices": [{"delta": {"role": "assistant", "content": ""}}]})), (1.5, line({"choices": [{"delta": {"reasoning_content": "hm "}}]})),
                 (1.7, line({"choices": [{"delta": {"content": "yes"}}]})), (1.8, line({"choices": [{"delta": {}, "finish_reason": "stop"}]})),
                 (1.8, line({"choices": [], "usage": {"prompt_tokens": 7, "completion_tokens": 3}})), (1.8, line(b"[DONE]"))]
        record = {"sent": 1.0, "end": 1.9, "status": 200, "lines": lines, "error": None, "aborted": False, "index": 4}
        parsed = loadgen.parse(record, 1.0, keep_text=True)
        self.assertTrue(parsed["ok"])
        self.assertEqual((parsed["text"], parsed["first"], parsed["last"], parsed["completion_tokens"], parsed["finish"]), ("hm yes", 0.5, 0.7, 3, "stop"))
        self.assertEqual(loadgen.parse(dict(record, lines=lines[:-1]), 1.0)["error"], "stream ended without [DONE]")
        self.assertFalse(loadgen.parse(dict(record, error="ConnectionResetError: x"), 1.0)["ok"])
        self.assertFalse(loadgen.parse(dict(record, aborted=True), 1.0)["ok"])

    def test_metric_change_and_speculation_from_both_engines(self):
        before = {"vllm:spec_decode_num_drafts_total{m=\"a\"}": 10, "vllm:spec_decode_num_draft_tokens_total{m=\"a\"}": 30,
                  "vllm:spec_decode_num_accepted_tokens_total{m=\"a\"}": 20, "vllm:generation_tokens_total{m=\"a\"}": 100, "vllm:num_requests_running": 3}
        after = {"vllm:spec_decode_num_drafts_total{m=\"a\"}": 110, "vllm:spec_decode_num_draft_tokens_total{m=\"a\"}": 330,
                 "vllm:spec_decode_num_accepted_tokens_total{m=\"a\"}": 230, "vllm:generation_tokens_total{m=\"a\"}": 700, "vllm:num_requests_running": 4}
        delta = loadgen.metric_delta(before, after)
        self.assertEqual(delta["vllm:num_requests_running"], 4)
        self.assertEqual(loadgen.generation_tokens(delta), 600)
        spec = loadgen.speculation(delta)
        self.assertEqual((spec["accepted_per_draft"], spec["accepted_share_of_drafted"]), (2.1, 0.7))
        gauges = loadgen.speculation({"sglang:spec_accept_length{model_name=\"m\"}": 2.8, "sglang:spec_accept_rate{model_name=\"m\"}": 0.7})
        self.assertEqual((gauges["accept_length_gauge"], gauges["accept_rate_gauge"]), (2.8, 0.7))
        self.assertFalse(loadgen.speculation({"vllm:generation_tokens_total": 5})["counters_found"])

    def test_cache_and_eviction_counters_from_both_engines(self):
        vllm = loadgen.prefix_cache({"vllm:prefix_cache_queries_total{m=\"a\"}": 4000.0, "vllm:prefix_cache_hits_total{m=\"a\"}": 3000.0})
        self.assertEqual((vllm["reused_share"], vllm["prompt_tokens"]), (0.75, 4000.0))
        sglang = loadgen.prefix_cache({"sglang:cached_tokens_total{m=\"a\"}": 100.0, "sglang:prompt_tokens_total{m=\"a\"}": 400.0})
        self.assertEqual(sglang["reused_share"], 0.25)
        self.assertFalse(loadgen.prefix_cache({"vllm:generation_tokens_total": 5})["counters_found"])
        full = loadgen.gauges([{"vllm:kv_cache_usage_perc{m=\"a\"}": 0.5, "vllm:num_requests_running{m=\"a\"}": 100.0, "vllm:num_requests_waiting{m=\"a\"}": 0.0},
                               {"vllm:kv_cache_usage_perc{m=\"a\"}": 0.9, "vllm:num_requests_running{m=\"a\"}": 120.0, "vllm:num_requests_waiting{m=\"a\"}": 8.0}])
        self.assertEqual(full["kv_cache_use"], {"mean": 0.7, "max": 0.9, "samples": 2})
        self.assertEqual((full["requests_running"]["mean"], full["requests_waiting"]["max"]), (110.0, 8.0))
        other = loadgen.gauges([{"sglang:token_usage{m=\"a\"}": 0.4, "sglang:mamba_usage{m=\"a\"}": 0.99, "sglang:num_running_reqs{m=\"a\"}": 27.0,
                                 "sglang:num_queue_reqs{m=\"a\"}": 101.0, "sglang:full_token_usage": 0.1}])
        self.assertEqual((other["kv_cache_use"]["max"], other["state_cache_use"]["max"], other["requests_running"]["max"], other["requests_waiting"]["max"]),
                         (0.4, 0.99, 27.0, 101.0))
        self.assertEqual(loadgen.gauges([{"vllm:generation_tokens_total": 5.0}]), {})
        thrown = loadgen.evictions({"vllm:num_preemptions_total{m=\"a\"}": 7.0, "vllm:generation_tokens_total": 5,
                                    "vllm:request_num_preemptions_count{m=\"a\"}": 180.0, "vllm:request_num_preemptions_sum{m=\"a\"}": 7.0})
        self.assertEqual((thrown["counters_found"], thrown["total"], list(thrown["raw"])), (True, 7.0, ["vllm:num_preemptions_total{m=\"a\"}"]))
        self.assertEqual(loadgen.evictions({"sglang:evicted_tokens_total{m=\"a\"}": 900.0})["total"], 900.0)
        # A histogram's count of finished requests is not an eviction count.
        self.assertFalse(loadgen.evictions({"vllm:request_num_preemptions_count{m=\"a\"}": 180.0})["counters_found"])
        self.assertFalse(loadgen.evictions({"vllm:generation_tokens_total": 5})["counters_found"])
        both = loadgen.prefix_cache({"vllm:prefix_cache_queries_total{m=\"a\"}": 100.0, "vllm:prefix_cache_hits_total{m=\"a\"}": 40.0,
                                     "vllm:external_prefix_cache_queries_total{m=\"a\"}": 100.0, "vllm:external_prefix_cache_hits_total{m=\"a\"}": 100.0})
        self.assertEqual(both["reused_share"], 0.4)

    def test_sessions_split_first_token_times_and_thirds_add_up(self):
        rows = [row(10, 12, 14, 40, chain=0, position=0), row(14, 14.2, 16, 40, chain=0, position=1), row(16, 16.2, 18, 40, chain=0, position=2),
                row(11, 13.5, 15, 40, chain=1, position=3)]
        summary = loadgen.summarize(rows, 10, 19, 2)
        self.assertEqual((summary["session_first_requests"], summary["session_later_requests"]), (2, 2))
        self.assertAlmostEqual(summary["ttft_session_first_p50_ms"], 2250.0)
        self.assertAlmostEqual(summary["ttft_session_later_p50_ms"], 200.0)
        self.assertAlmostEqual(sum(summary["output_tokens_per_second_by_third"]) / 3, summary["output_tokens_per_second"], places=1)
        self.assertIsNone(summary["cached_prompt_tokens_share"])
        cached = loadgen.summarize([row(10, 12, 14, 40, cached_tokens=75), row(11, 12, 14, 40, cached_tokens=25)], 10, 19, 2)
        self.assertEqual(cached["cached_prompt_tokens_share"], 0.5)

    def test_rows_survive_packing(self):
        rows = [dict(row(1, 2, 3, 40), sha256="ab", max_gap_ms=1.5, cached_tokens=None, reasoning_chunks=0, chain=3, position=1)]
        for item in rows:
            item.pop("_gaps")
        self.assertEqual(loadgen.unpack(loadgen.pack(rows)), rows)


class FakeServerTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        with socket.socket() as probe:
            probe.bind(("127.0.0.1", 0))
            port = probe.getsockname()[1]
        cls.server = fake_server.serve(port, setups.MODEL_ID, 0.001)
        threading.Thread(target=cls.server.serve_forever, daemon=True).start()
        cls.target = loadgen.Target("127.0.0.1", port, setups.MODEL_ID)
        deadline = time.monotonic() + 5
        while not loadgen.healthy(cls.target) and time.monotonic() < deadline:
            time.sleep(0.05)

    @classmethod
    def tearDownClass(cls):
        cls.server.shutdown()
        cls.server.server_close()

    def test_a_level_measures_the_fake_server(self):
        texts = [f"prompt number {index} " + "word " * (index % 7) for index in range(50)]
        level = loadgen.run_level(self.target, texts, 4, 0.3, 1.2, 64, 10.0)
        summary = level["summary"]
        self.assertEqual((summary["errors"], summary["errors_outside_window"], summary["unfinished_after_cooldown"]), (0, 0, 0))
        self.assertGreater(summary["requests_ok"], 10)
        self.assertTrue(summary["prompts_wrapped"])
        # The client's count and the server's own counter describe the same window.
        self.assertAlmostEqual(summary["output_tokens_per_second"], summary["server_generation_tokens_per_second"], delta=0.15 * summary["output_tokens_per_second"])
        self.assertAlmostEqual(summary["speculation"]["accepted_per_draft"], 2.0, places=1)
        self.assertTrue(all(item["sha256"] for item in level["rows"] if item["ok"]))
        sent = [item for item in level["rows"] if item["ok"]]
        self.assertEqual(len({item["index"] for item in sent}), len(sent))

    def test_unknown_model_is_an_error_not_a_crash(self):
        level = loadgen.run_level(loadgen.Target(self.target.host, self.target.port, "other/model"), ["hello"], 2, 0.1, 0.4, 16, 2.0)
        self.assertGreater(level["summary"]["errors"], 0)
        self.assertEqual(level["summary"]["requests_ok"], 0)
        self.assertEqual(level["summary"]["output_tokens_per_second"], 0)

    def test_sessions_keep_their_order_and_workers_start_staggered(self):
        sessions = [[(f"context {number} ", f"question {position}", 48) for position in range(8)] for number in range(30)]
        level = loadgen.run_level(self.target, sessions, 4, 0.3, 1.0, 0, 10.0, first_shares=[0.05, 0.3, 0.6, 0.9])
        rows = [item for item in level["rows"] if item["ok"]]
        self.assertEqual(level["summary"]["errors"], 0)
        by_chain: dict = {}
        for item in rows:
            by_chain.setdefault(item["chain"], []).append(item["position"])
        # The four workers start at questions 0, 1, 2 and 3; every later session starts at 0.
        self.assertEqual(sorted(positions[0] for chain, positions in by_chain.items() if chain < 4), [0, 1, 2, 3])
        self.assertTrue(all(positions == list(range(positions[0], positions[0] + len(positions))) for positions in by_chain.values()))
        self.assertTrue(all(positions[0] == 0 for chain, positions in by_chain.items() if chain >= 4))
        # Each worker's first answer is cut to its share of the limit; no later one is.
        first = sorted(item["completion_tokens"] for item in rows if item["index"] < 4)
        self.assertEqual(first, [2, 14, 29, 43])
        self.assertTrue(all(item["completion_tokens"] > 30 for item in rows if item["index"] >= 4))
        self.assertTrue(level["summary"]["first_requests_cut"])
        self.assertGreater(level["summary"]["session_later_requests"], level["summary"]["session_first_requests"])

    def test_every_request_of_a_task_run_is_sent_once(self):
        ran = loadgen.run_once(self.target, [(f"task {index}", 16) for index in range(25)], 8)
        self.assertEqual(len(ran["rows"]), 25)
        self.assertTrue(all(item["ok"] and item["text"] for item in ran["rows"]))
        self.assertEqual(len({item["text"] for item in ran["rows"]}), len({len(f"task {index}") % 97 for index in range(25)}))

    def small(self, plan):
        """The plan at loads the stand-in server holds in a second."""
        return dataclasses.replace(plan, check_levels=(4,), cells=tuple(dataclasses.replace(cell, level=min(cell.level, 4), cooldown_max_seconds=5.0)
                                                                         for cell in plan.cells))

    def test_serving_check_and_measured_run_pass_on_the_fake(self):
        plan, files = self.small(setups.H200_PLAN), runner.synthetic_files()
        check = runner.serving_check(self.target, plan, files, sampler_enabled=False, warmup=0.2, window=0.8)
        self.assertTrue(check["passed"], check["failed_steps"])
        self.assertEqual(check["steps"]["tool_call"]["called"], "get_weather")
        self.assertEqual(check["steps"]["repeat"]["identical"], 3)
        self.assertEqual([name for name in check["steps"] if name.startswith("load")], ["load_short", "load_long"])
        result: dict = {}
        saved = []
        runner.measure(self.target, plan, "vllm-publisher", files, result, time.monotonic() + 120, False, "test", lambda: saved.append(len(result.get("cells", []))),
                       None, 0.2, 0.6)
        self.assertEqual([(cell["shape"], cell["key"]) for cell in result["cells"]], [(key.split("/")[0], key) for key in
                                                                                    ("short/4", "short/12", "short/32", "long/4", "long/12", "long/32")])
        self.assertEqual({shape: len(items) for shape, items in result["answers"].items()}, {"short": 4, "long": 4})
        self.assertTrue(all(item["ok"] and item["text"] for items in result["answers"].values() for item in items))
        self.assertEqual(saved, [0, 1, 2, 3, 4, 5, 6])
        self.assertNotIn("stopped_early", result)
        self.assertNotIn("quality", result)
        self.assertFalse(any(cell["summary"]["first_requests_cut"] for cell in result["cells"]))

    def test_the_map_plan_runs_every_kind_and_the_task_set_on_the_fake(self):
        plan, files = self.small(setups.H100_PLAN), runner.synthetic_files()
        check = runner.serving_check(self.target, plan, files, sampler_enabled=False, warmup=0.2, window=0.8)
        self.assertTrue(check["passed"], check["failed_steps"])
        for step in ("load_short", "load_prefix", "load_long", "load_output", "stream_reasoning_on", "output_lengths", "task_sample"):
            self.assertIn(step, check["steps"])
        self.assertEqual(check["steps"]["task_sample"]["items"], 32)
        results = {}
        for setup_id in ("h100-vllm-publisher", "h100-sglang-docs-mtp"):
            results[setup_id] = result = {}
            runner.measure(self.target, plan, setup_id, files, result, time.monotonic() + 300, False, "test", lambda: None, os.getpid(), 0.2, 0.6, 12)
            self.assertNotIn("stopped_early", result)
            self.assertEqual(len(result["quality"]["items"]), 12)
            self.assertTrue(all(item["ok"] and item["text"] for item in result["quality"]["items"]))
            self.assertTrue(all(cell["summary"]["errors"] == 0 and cell["summary"]["first_requests_cut"] for cell in result["cells"]))
            self.assertEqual(list(result["answers"]), ["short"])
        self.assertEqual([cell["key"] for cell in results["h100-vllm-publisher"]["cells"]], [cell.key for cell in plan.cells])
        self.assertEqual([cell["key"] for cell in results["h100-sglang-docs-mtp"]["cells"]], [cell.key for cell in plan.cells[:-1]])
        cells = {cell["key"]: cell for cell in results["h100-vllm-publisher"]["cells"]}
        self.assertTrue(cells["short/32/reasoning"]["thinking"])
        self.assertGreater(cells["prefix/4"]["summary"]["session_later_requests"], 0)
        self.assertEqual(cells["short/4"]["summary"]["session_later_requests"], 0)
        self.assertIn("load_generator_cores_mean", cells["short/4"]["cpu"])
        # long/128 reads two slices of prompt set v1; none of its prompts is sent twice.
        self.assertFalse(cells["long/128"]["summary"]["prompts_wrapped"])
        self.assertEqual(cells["long/128"]["summary"]["prompts_available"], 800)

    def test_the_crossover_plan_runs_its_three_cells_on_the_fake(self):
        files = runner.synthetic_files()
        files["v2"]["kinds"]["short"]["levels"]["128"] = [{"id": f"dry:x:{index}", "content": f"crossover prompt {index}"} for index in range(5000)]
        plan = self.small(setups.PLANS["h100-crossover"])
        result: dict = {}
        runner.measure(self.target, plan, "h100-vllm-publisher-mtp3", files, result, time.monotonic() + 120, False, "test", lambda: None, None, 0.2, 0.6)
        self.assertEqual([cell["key"] for cell in result["cells"]], ["short/48", "short/64", "short/96"])
        self.assertEqual([cell["summary"]["prompts_available"] for cell in result["cells"]], [400, 2500, 2500])
        self.assertEqual(result["answers"], {})
        self.assertNotIn("quality", result)
        self.assertNotIn("stopped_early", result)
        self.assertTrue(all(cell["summary"]["errors"] == 0 and cell["summary"]["first_requests_cut"] for cell in result["cells"]))

    def test_measured_run_stops_before_a_cell_that_cannot_fit(self):
        result: dict = {}
        runner.measure(self.target, setups.H200_PLAN, "vllm-publisher", runner.synthetic_files(), result, time.monotonic() + 1, False, "test", lambda: None,
                       None, 0.2, 0.6)
        self.assertEqual(result["cells"], [])
        self.assertIn("0 of 6 cells", result["stopped_early"])

    def test_the_task_set_is_not_started_without_time_for_it(self):
        plan = dataclasses.replace(self.small(setups.H100_PLAN), cells=())
        result: dict = {}
        runner.measure(self.target, plan, "h100-vllm-publisher", runner.synthetic_files(), result, time.monotonic() + 30, False, "test", lambda: None, None, 0.2, 0.6)
        self.assertIn("task set", result["stopped_early"])
        self.assertNotIn("quality", result)


class DriverTest(unittest.TestCase):
    HOST = {"gpu_count": 1, "name": "NVIDIA H100 80GB HBM3", "driver_version": "610.57.04", "modal_region": "uk"}

    def test_a_host_with_another_driver_is_refused_before_the_model_loads(self):
        with mock.patch.object(runner, "host_facts", return_value=dict(self.HOST)), mock.patch.object(runner, "weights_facts") as weights, \
                mock.patch.object(runner, "RESULTS_DIR", tempfile.mkdtemp()):
            result = runner.run_job("h100-vllm-publisher", "measure", 1, "t", {}, expect_gpu="H100", plan_id="h100-map")
            self.assertEqual(result["refused"], {"driver": "610.57.04", "wanted": "620.70.06"})
            self.assertIn("stopped before the model loads", result["error"])
            self.assertNotIn("executed", result)
            weights.assert_not_called()
            # Taken as it is once the restarts are used up; it then fails on the next thing a laptop lacks.
            taken = runner.run_job("h100-vllm-publisher", "measure", 1, "t", {}, expect_gpu="H100", plan_id="h100-map", any_driver=True)
            self.assertEqual(taken["other_driver"], "610.57.04")
            self.assertNotIn("refused", taken)
            right = runner.run_job("h100-vllm-publisher", "measure", 1, "t", {}, expect_gpu="H200", plan_id="h100-map")
            self.assertIn("exactly one H200", right["error"])

    def test_the_h200_plan_takes_any_driver(self):
        self.assertEqual((setups.H200_PLAN.driver, setups.H200_PLAN.driver_restarts), ("", 0))
        self.assertEqual((setups.H100_PLAN.driver, setups.H100_PLAN.driver_restarts, setups.H100_PLAN.driver_take_any), ("620.70.06", 8, False))
        self.assertEqual([setups.driver_wait_seconds(refusals) for refusals in (1, 2, 3, 4, 5, 8)], [15, 30, 45, 60, 60, 60])
        with mock.patch.object(runner, "host_facts", return_value=dict(self.HOST, name="NVIDIA H200")), mock.patch.object(runner, "RESULTS_DIR", tempfile.mkdtemp()):
            result = runner.run_job("vllm-publisher", "measure", 1, "t", {"v1": "x"}, expect_gpu="H200")
        self.assertNotIn("refused", result)


class CpuReadingTest(unittest.TestCase):
    def tree(self, root: Path, ticks: dict) -> None:
        """A /proc with a server (pid 50, its own session), its worker (pid 60) and a stranger."""
        for pid, (name, parent, session, threads) in {50: ("vllm", 1, 50, {"50": ("main", "a"), "51": ("tokio w", "b")}),
                                                      60: ("engine", 50, 50, {"60": ("engine", "c")}),
                                                      70: ("loadgen", 1, 7, {"70": ("python", "d")})}.items():
            total = sum(ticks[key] for _, key in threads.values())
            (root / str(pid) / "task").mkdir(parents=True, exist_ok=True)
            (root / str(pid) / "stat").write_text(f"{pid} ({name}) S {parent} {pid} {session} 0 -1 0 0 0 0 0 {total} 0 0 0 20 0 1 0 0\n")
            for tid, (thread, key) in threads.items():
                (root / str(pid) / "task" / tid).mkdir(exist_ok=True)
                (root / str(pid) / "task" / tid / "stat").write_text(f"{tid} ({thread}) R {parent} {pid} {session} 0 -1 0 0 0 0 0 {ticks[key]} 0 0 0 20 0 1 0 0\n")
        (root / "stat").write_text(f"cpu  {ticks['busy']} 0 0 {ticks['idle']} 0 0 0 0 0 0\n")

    def test_server_and_busiest_thread_from_proc(self):
        tick = os.sysconf("SC_CLK_TCK")
        with tempfile.TemporaryDirectory() as folder:
            root = Path(folder)
            self.tree(root, {"a": 0, "b": 0, "c": 0, "d": 0, "busy": 0, "idle": 0})
            sampler = runner.CpuSampler(50, str(root))
            with mock.patch.object(runner.time, "monotonic", side_effect=[100.0, 110.0]), mock.patch.object(runner.time, "process_time", side_effect=[1.0, 4.0]):
                sampler.mark("start")
                self.tree(root, {"a": 2 * tick, "b": 10 * tick, "c": 13 * tick, "d": 99 * tick, "busy": 30 * tick, "idle": 50 * tick})
                sampler.mark("end")
            reading = sampler.result()
        self.assertEqual((reading["server_cores_mean"], reading["server_processes"], reading["server_threads"]), (2.5, 2, 3))
        self.assertEqual(reading["busiest_threads"][0], {"name": "engine", "share_of_one_core": 1.3})
        self.assertEqual(reading["busiest_threads"][1], {"name": "tokio w", "share_of_one_core": 1.0})
        self.assertEqual(reading["threads_above_90_percent"], 2)
        self.assertEqual(reading["load_generator_cores_mean"], 0.3)
        self.assertEqual(reading["container_busy_cores_mean"], 3.0)

    def test_a_host_without_proc_gives_only_the_load_generators_share(self):
        sampler = runner.CpuSampler(50, "/no/such/proc")
        sampler.mark("start")
        sampler.mark("end")
        reading = sampler.result()
        self.assertNotIn("server_cores_mean", reading)
        self.assertEqual(runner.CpuSampler(50, "/no/such/proc").result(), {})


class PromptsTest(unittest.TestCase):
    SIZES = {"short": {"answers": 3, "check": 4, "levels": {4: 5, 12: 6, 32: 7}}, "long": {"answers": 2, "check": 2, "levels": {4: 2, 12: 2, 32: 2}}}

    @staticmethod
    def count(text):
        return len(text.split())

    @staticmethod
    def trim(text, tokens):
        return " ".join(text.split()[:tokens])

    def rows(self):
        short = [{"message_id": f"m{index:03d}", "parent_id": None, "text": f"Question {index}: how does thing {index} work in practice?", "role": "prompter",
                  "lang": "en" if index % 3 else "es", "review_result": True, "deleted": False, "synthetic": False, "detoxify": {"toxicity": 0.001}} for index in range(40)]
        short += [dict(short[0], message_id="dup", text="question 0:  HOW does thing 0 work in practice?"), dict(short[1], message_id="reply", parent_id="m000"),
                  dict(short[2], message_id="toxic", text="a rude one here please", detoxify={"toxicity": 0.9}), dict(short[3], message_id="gone", text="a deleted one here ok", deleted=True),
                  dict(short[4], message_id="bot", text="an assistant one here ok", role="assistant"), dict(short[5], message_id="tiny", text="hi"),
                  dict(short[6], message_id="unrated", text="one without a toxicity score", detoxify=None)]
        long = [{"id": f"a{index:04d}", "article": " ".join(f"a{index}w{word}" for word in range(900 + index % 300))} for index in range(80)]
        long.append({"id": "short", "article": "too short"})
        return short, long

    def test_assemble_is_deterministic_and_sized(self):
        short, long = self.rows()
        with mock.patch.object(prompts, "SLICES", self.SIZES):
            one, facts = prompts.assemble(short, long, self.count, self.trim)
            two, _ = prompts.assemble(list(reversed(short)), list(reversed(long)), self.count, self.trim)
        self.assertEqual(prompts.serialize(one), prompts.serialize(two))
        self.assertEqual(facts["short"]["candidates"], 40)
        block = one["shapes"]["short"]
        self.assertEqual((len(block["answers"]), len(block["check"]), {level: len(items) for level, items in block["levels"].items()}), (3, 4, {"4": 5, "12": 6, "32": 7}))
        ids = [item["id"] for part in (block["answers"], block["check"], *block["levels"].values()) for item in part]
        self.assertEqual(len(set(ids)), 25)
        self.assertFalse({"oasst1:dup", "oasst1:reply", "oasst1:toxic", "oasst1:gone", "oasst1:bot", "oasst1:tiny", "oasst1:unrated"} & set(ids))

    def test_long_prompts_hit_the_target_and_never_share_an_article(self):
        short, long = self.rows()
        with mock.patch.object(prompts, "SLICES", self.SIZES):
            document, facts = prompts.assemble(short, long, self.count, self.trim)
        block = document["shapes"]["long"]
        items = [item for part in (block["answers"], block["check"], *block["levels"].values()) for item in part]
        used = [article for item in items for article in item["id"].split(":", 1)[1].split("+")]
        self.assertEqual(len(used), len(set(used)))
        self.assertNotIn("short", used)
        for item in items:
            self.assertLessEqual(item["tokens"], prompts.LONG_TARGET_TOKENS)
            self.assertGreater(item["tokens"], prompts.LONG_TARGET_TOKENS - prompts.LONG_MIN_TAIL_TOKENS)
            self.assertTrue(item["content"].endswith(prompts.LONG_TASK))
            self.assertTrue(item["content"].startswith("Article 1:\n"))
        self.assertEqual(facts["long"]["used"], 10)

    def test_too_few_prompts_is_an_error(self):
        short, long = self.rows()
        with mock.patch.object(prompts, "SLICES", dict(self.SIZES, short={"answers": 30, "check": 30, "levels": {4: 1}})):
            with self.assertRaises(ValueError):
                prompts.assemble(short, long, self.count, self.trim)

    def test_real_slices_leave_room_for_the_fastest_setup(self):
        # 150 s of warm-up and window at 32 requests of 295 tokens: 3,000 tok/s would need 1,525 long prompts.
        self.assertGreaterEqual(prompts.SLICES["long"]["levels"][32], 1500)
        self.assertEqual(prompts.SLICES["short"]["answers"], setups.ANSWER_PROMPTS)
        self.assertEqual(set(prompts.SLICES["long"]["levels"]), set(setups.LEVELS))


def prompts_manifest():
    return json.loads((Path(__file__).resolve().parent / "prompts-manifest.json").read_text())


class PromptsV2Test(unittest.TestCase):
    @staticmethod
    def count(text):
        return len(text.split())

    @staticmethod
    def trim(text, tokens):
        return " ".join(text.split()[:tokens])

    def rows(self):
        articles = [{"id": f"a{index:05d}", "article": " ".join(f"w{index}x{word}" for word in range(300 + index % 700))} for index in range(9000)]

        def chat(prefix, count):
            return [{"message_id": f"{prefix}{index}", "parent_id": None, "text": f"question {prefix} number {index} about things", "role": "prompter",
                     "lang": "en", "review_result": True, "deleted": False, "synthetic": False, "detoxify": {"toxicity": 0.01}} for index in range(count)]
        return articles, chat("m", 3000), chat("m", 3000) + chat("n", 4000)

    def test_sessions_share_a_context_and_nothing_else(self):
        articles, first, second = self.rows()
        used = [{"id": "oasst1:m5", "content": "question m number 5 about things"}]
        document, facts = prompts_v2.assemble(articles, first, second, used, self.count, self.trim)
        again, _ = prompts_v2.assemble(articles, first, second, used, self.count, self.trim)
        self.assertEqual(prompts.serialize(document), prompts.serialize(again))
        kinds = document["kinds"]
        self.assertEqual({level: len(items) for level, items in kinds["prefix"]["levels"].items()}, {"4": 80, "32": 300, "128": 560})
        self.assertEqual({level: len(items) for level, items in kinds["output"]["levels"].items()}, {"4": 160, "32": 600, "128": 1500})
        self.assertEqual(len(kinds["short"]["levels"]["128"]), 5000)
        sessions = [item for items in kinds["prefix"]["levels"].values() for item in items] + kinds["prefix"]["check"]
        outputs = [item for items in kinds["output"]["levels"].values() for item in items] + kinds["output"]["check"]
        for item in sessions:
            self.assertLessEqual(item["context_tokens"], prompts_v2.PREFIX_CONTEXT_TOKENS)
            self.assertEqual(len({question["text"] for question in item["questions"]}), 8)
            self.assertTrue(all(question["max_tokens"] in prompts_v2.PREFIX_CAPS for question in item["questions"]))
            self.assertNotIn("{", "".join(question["text"] for question in item["questions"]))
        articles_used = [name for item in sessions for name in item["id"].split(":")[1].split("+")] + [item["id"].split(":")[1] for item in outputs]
        self.assertEqual(len(articles_used), len(set(articles_used)))
        self.assertTrue(all(item["content"].endswith(prompts_v2.OUTPUT_TASK) and item["max_tokens"] in prompts_v2.OUTPUT_CAPS for item in outputs))
        self.assertNotIn("oasst1:m5", {prompt["id"] for prompt in kinds["short"]["levels"]["128"]})
        self.assertEqual(facts["short"]["candidates_not_in_v1"], 6999)
        self.assertEqual(round(sum(prompts_v2.OUTPUT_CAPS) / len(prompts_v2.OUTPUT_CAPS)), prompts_v2.OUTPUT_ANSWER_TOKENS)
        self.assertEqual(round(sum(prompts_v2.PREFIX_CAPS) / len(prompts_v2.PREFIX_CAPS)), prompts_v2.PREFIX_ANSWER_TOKENS)

    def test_a_session_becomes_requests_with_the_same_prefix(self):
        articles, _, _ = self.rows()
        item = prompts_v2.session(prompts.long_articles(articles, 1), self.count, self.trim, __import__("random").Random(1))
        built = runner.chains([item])
        self.assertEqual(len(built), 1)
        self.assertEqual({prefix for prefix, _, _ in built[0]}, {item["context"] + "\n\n"})
        self.assertEqual([(ending, limit) for _, ending, limit in built[0]], [(question["text"], question["max_tokens"]) for question in item["questions"]])
        self.assertEqual(runner.chains([{"content": "plain", "max_tokens": 900}]), [[("", "plain", 900)]])
        self.assertEqual(runner.chains([{"content": "plain"}], 295), [[("", "plain", 295)]])

    def test_too_few_new_short_prompts_is_an_error(self):
        articles, first, _ = self.rows()
        with self.assertRaisesRegex(ValueError, "short"):
            prompts_v2.assemble(articles, first, [], [], self.count, self.trim)

    def test_task_set_is_a_seeded_sample_with_gold_answers(self):
        gsm8k = [{"question": f"q{index}", "answer": f"working\n#### 1,0{index % 10}"} for index in range(1319)]
        mmlu = [{"question": f"m{index}", "subject": f"s{index % 57}", "choices": ["w", "x", "y", "z"], "answer": index % 4} for index in range(14042)]
        document, facts = prompts_v2.quality_set(gsm8k, mmlu)
        again, _ = prompts_v2.quality_set(gsm8k, mmlu)
        self.assertEqual(document, again)
        self.assertEqual((facts["items"], len({item["id"] for item in document["items"]})), (1000, 1000))
        number = next(item for item in document["items"] if item["source"] == "gsm8k")
        self.assertEqual((number["kind"], number["gold"][:2], number["max_tokens"]), ("number", "10", 1024))
        self.assertTrue(number["prompt"].startswith(prompts_v2.GSM8K_INSTRUCTION))
        letter = next(item for item in document["items"] if item["source"] == "mmlu")
        self.assertIn(letter["gold"], "ABCD")
        self.assertTrue(letter["prompt"].endswith("A. w\nB. x\nC. y\nD. z"))

    def test_the_built_files_match_their_manifest(self):
        manifest = json.loads(Path(__file__).with_name("prompts-v2-manifest.json").read_text())
        self.assertEqual(manifest["slices"], {kind: {key: ({str(level): size for level, size in value.items()} if isinstance(value, dict) else value)
                                                     for key, value in sizes.items()} for kind, sizes in prompts_v2.SLICES.items()})
        self.assertEqual(manifest["builds_on"]["sha256"], json.loads(Path(__file__).with_name("prompts-manifest.json").read_text())["sha256"])
        self.assertEqual(manifest["facts"]["quality"]["items"], 1000)
        self.assertRegex(manifest["prompts"]["sha256"] + manifest["quality"]["sha256"], r"^[0-9a-f]{128}$")
        self.assertEqual({source["licence"] for source in manifest["sources"].values()}, {"Apache-2.0", "MIT"})


class QualityTest(unittest.TestCase):
    def test_scoring_reads_the_last_answer_line(self):
        number, letter = {"kind": "number", "gold": "1234"}, {"kind": "letter", "gold": "B"}
        right = lambda item, text: quality.score(item, text)["correct"]  # noqa: E731
        self.assertTrue(right(number, "First 1,000 then 234.\nAnswer: $1,234."))
        self.assertTrue(right(number, "Answer: 99\nWait, that is wrong.\n**Answer: 1234** dollars"))
        self.assertFalse(right(number, "Answer: 1235"))
        self.assertTrue(right(number, "so she has 1234 left"))  # no answer line: the last number
        self.assertFalse(quality.score(number, "so she has 1234 left")["answer_line"])
        self.assertTrue(right({"kind": "number", "gold": "0.5"}, "Answer: 0.50"))
        self.assertTrue(right(letter, "A is wrong because of X.\nAnswer: **B**"))
        self.assertTrue(right(letter, "answer: (B) the second one"))
        self.assertFalse(right(letter, "Answer: C"))
        self.assertFalse(right(letter, "I think B is right"))  # no answer line
        self.assertFalse(right(letter, "Answer: Both"))
        self.assertFalse(right(number, ""))

    def test_failed_and_missing_answers_are_wrong(self):
        items = [{"id": "a", "kind": "number", "gold": "1"}, {"id": "b", "kind": "number", "gold": "2"}, {"id": "c", "kind": "number", "gold": "3"}]
        answers = [{"id": "a", "ok": True, "text": "Answer: 1"}, {"id": "b", "ok": False, "text": "Answer: 2"}]
        self.assertEqual(quality.marks(items, answers), [True, False, False])

    def test_the_verdict_follows_the_interval(self):
        base = [[True] * 900 + [False] * 100]
        same = quality.paired(base, [[True] * 895 + [False] * 5 + [True] * 5 + [False] * 95])
        self.assertEqual((same["verdict"], same["difference"], same["items_only_baseline_right"], same["items_only_setup_right"]),
                         ("no measurable difference", 0.0, 5, 5))
        self.assertTrue(same["low"] < 0 < same["high"])
        worse = quality.paired(base, [[True] * 840 + [False] * 160])
        self.assertEqual((worse["verdict"], worse["difference"]), ("worse", -0.06))
        self.assertLess(worse["high"], 0)
        better = quality.paired(base, [[True] * 960 + [False] * 40])
        self.assertEqual(better["verdict"], "better")
        # Many answers flip both ways: zero is inside the interval, but so is more than the margin.
        noisy = quality.paired([[True] * 700 + [False] * 300], [[False] * 130 + [True] * 570 + [True] * 130 + [False] * 170])
        self.assertEqual((noisy["verdict"], noisy["difference"]), ("not settled", 0.0))
        self.assertGreater(noisy["high"], quality.MARGIN)
        # Three servers a side: an item right on one of three counts a third.
        three = quality.paired([[True, True], [True, False], [True, False]], [[True, True]])
        self.assertEqual((three["baseline_score"], three["setup_score"], three["baseline_servers"]), (0.66667, 1.0, 3))

    def test_identical_answers_are_counted_word_for_word(self):
        left = [{"id": "a", "ok": True, "text": "x"}, {"id": "b", "ok": True, "text": "y"}, {"id": "c", "ok": False, "text": "z"}]
        right = [{"id": "a", "ok": True, "text": "x"}, {"id": "b", "ok": True, "text": "y "}, {"id": "c", "ok": True, "text": "z"}]
        self.assertEqual(quality.identical(left, right), 1)


class MapReportTest(unittest.TestCase):
    ITEMS = [{"id": f"t{index}", "source": "gsm8k" if index % 2 else "mmlu", "kind": "number", "gold": str(index)} for index in range(40)]

    def server(self, setup, index, speeds, wrong=(), **changes):
        """One measured server: `speeds` is output tokens per second by cell key."""
        cells = []
        for key, speed in speeds.items():
            summary = {"output_tokens_per_second": speed * (1 + 0.01 * index), "request_speed_p50_tokens_per_second": 50.0, "ttft_p50_ms": 80.0, "ttft_p95_ms": 200.0,
                       "inter_token_p95_ms": 20.0, "requests_ok": 300, "errors": 0, "unfinished_after_cooldown": 0, "prompts_wrapped": False,
                       "output_tokens_per_second_by_third": [speed, speed, speed], "prefix_cache": {"counters_found": False}, "evictions": {"counters_found": True, "total": 2.0},
                       "speculation": {}}
            summary.update(changes.get(key, {}))
            cells.append({"key": key, "shape": key.split("/")[0], "level": int(key.split("/")[1]), "summary": summary, "gpu": {"utilization_pct_mean": 90.0},
                          "cpu": {"server_cores_mean": 2.0, "load_generator_cores_mean": changes.get("load_generator", 0.2), "busiest_threads": [{"name": "engine", "share_of_one_core": 0.7}]}})
        answers = [{"id": item["id"], "ok": True, "text": f"Answer: {item['gold'] if number not in wrong else 'x'}" + ("" if setup == "h100-vllm-publisher" else " "),
                    "sha256": "s"} for number, item in enumerate(self.ITEMS)]
        return {"schema": runner.SCHEMA, "plan": "h100-map", "mode": "measure", "dry": False, "run_id": "map-1", "server_index": index, "setup": setups.SETUPS[setup].describe(),
                "cells": cells, "answers": {"short": [{"id": "p1", "ok": True, "text": "same" if setup.endswith("publisher") else f"other {index}"}]},
                "quality": {"at_once": 32, "seconds": 100.0, "items": answers}, "facts": {"name": "NVIDIA H100 80GB HBM3"}}

    def run_in(self, folder, servers):
        for result in servers:
            (Path(folder) / f"{result['setup']['id']}-s{result['server_index']}.json").write_text(json.dumps(result))
        return map_report.build([Path(folder)], self.ITEMS)

    def test_the_map_answers_its_questions(self):
        one, two, three, four = setups.MAP_SETUPS
        keys = list(map_report.COMPARED)
        # Setup 2 wins everywhere except at 128, where setup 3 wins the long cell clearly and
        # the output cell by less than the spread between servers.
        speed = {one: {key: 100.0 for key in keys}, two: {key: 150.0 for key in keys}, three: {key: 120.0 for key in keys}, four: {key: 60.0 for key in keys}}
        speed[two]["long/128"], speed[three]["long/128"] = 100.0, 125.0
        speed[two]["output/128"], speed[three]["output/128"] = 100.0, 101.0
        for setup in (one, two):
            speed[setup][map_report.BRIDGE] = 90.0 if setup == one else 99.0
        with tempfile.TemporaryDirectory() as folder:
            servers = [self.server(setup, index, speed[setup], wrong=(0, 1, 2, 3, 4, 5) if setup == four else (0,) if setup == two else ()) for setup in speed for index in (1, 2, 3)]
            summary = self.run_in(folder, servers)
            text = map_report.render(summary)
        first = summary["question_1"]
        self.assertEqual((first["short/4"]["best"], first["short/4"]["documented_option"]["is_best"], first["short/4"]["documented_option"]["runner_up"]), (two, True, three))
        self.assertEqual((first["long/128"]["best"], first["long/128"]["documented_option"]["is_best"], first["long/128"]["documented_option"]["clear"]), (three, False, True))
        self.assertEqual((first["output/128"]["best"], first["output/128"]["documented_option"]["clear"]), (three, False))
        self.assertEqual(first["long/128"]["draft_lengths"]["better"], three)
        fixed = summary["fixed_setup"]
        self.assertEqual(fixed["one_setup_for_everything"]["best_single_setup"], two)
        self.assertEqual((fixed["one_setup_for_everything"]["largest_in"], fixed["one_setup_for_everything"]["largest_shortfall"]), ("long/128", 0.2))
        self.assertAlmostEqual(fixed["one_setup_for_everything"]["mean_shortfall"], (0.2 + 1 - 100 / 101) / 11, places=3)
        self.assertEqual(fixed["wrong_documented_option"][two]["largest_shortfall"], 0.0)
        self.assertAlmostEqual(fixed["wrong_documented_option"][one]["mean_shortfall"], 9 * (1 - 100 / 150) / 11, places=3)
        self.assertEqual((summary["bridge"]["reasoning_on"]["gain"], summary["bridge"]["reasoning_off"]["gain"]), (0.1, 0.5))
        self.assertEqual(summary["cells"]["short/4"][two]["cost_per_million_output_tokens"], round(map_report.USD_PER_HOUR / (153.0 * 3600) * 1e6, 3))
        self.assertAlmostEqual(map_report.USD_PER_HOUR, 4.7101, places=3)
        tasks = summary["task_set"]
        self.assertEqual(tasks["setups"][one]["score_per_server"], [1.0, 1.0, 1.0])
        self.assertEqual((tasks["against_setup_1"][four]["difference"], tasks["against_setup_1"][four]["verdict"]), (-0.15, "worse"))
        self.assertEqual(tasks["against_setup_1"][two]["difference"], -0.025)
        self.assertEqual(tasks["against_setup_1"][two]["identical_answers_server_k_to_k"], [0, 0, 0])
        self.assertEqual([floor["identical_answers"] for floor in tasks["floor_between_setup_1_servers"]], [40, 40, 40])
        self.assertEqual(summary["one_at_a_time"]["within_setup"][one]["identical_on_every_server"], 1)
        self.assertEqual(summary["one_at_a_time"]["against_setup_1"][two]["identical_on_every_server_pair"], 0)
        self.assertIn("Best single setup", text)
        self.assertIn("### short/32/reasoning", text)

    def test_unknown_percentiles_marks_and_missing_cells(self):
        one, two = setups.MAP_SETUPS[:2]
        few = {"output/4": {"requests_ok": 15}, "output/128": {"requests_ok": 300, "unfinished_after_cooldown": 4}, "short/4": {"output_tokens_per_second_by_third": [80.0, 100.0, 120.0]},
               "short/32": {"errors": 3, "prompts_wrapped": True}, "load_generator": 0.9}
        with tempfile.TemporaryDirectory() as folder:
            summary = self.run_in(folder, [self.server(one, 1, {key: 100.0 for key in ("output/4", "output/128", "short/4", "short/32")}, **few),
                                            self.server(two, 1, {"short/4": 150.0, "short/32": 0.0})])
        cell = summary["cells"]["output/4"][one]
        self.assertIsNotNone(cell["ttft_p50_ms"])
        self.assertIsNone(cell["ttft_p95_ms"])
        self.assertIsNone(summary["cells"]["output/128"][one]["ttft_p50_ms"])
        self.assertIsNotNone(summary["cells"]["output/128"][one]["tokens_per_second"])
        self.assertIn("not steady", summary["cells"]["short/4"][one]["marks"])
        self.assertEqual(summary["cells"]["short/32"][one]["marks"], ["3 errors", "prompts used twice", "the load generator may be the limit"])
        # A setup that delivered nothing in a cell has no value there and the whole shortfall.
        self.assertIsNone(summary["cells"]["short/32"][two]["tokens_per_second"])
        self.assertEqual(summary["fixed_setup"]["one_setup_for_everything"]["every_setup"][two]["by_cell"]["short/32"], 1.0)
        self.assertIn("unknown", summary["question_1"]["prefix/4"])
        self.assertIn("unknown", summary["fixed_setup"]["wrong_documented_option"][two]["by_cell"].get("x", "unknown"))

    def test_a_rerun_in_a_later_folder_replaces_the_server_and_other_plans_are_ignored(self):
        one = setups.MAP_SETUPS[0]
        with tempfile.TemporaryDirectory() as first, tempfile.TemporaryDirectory() as second:
            (Path(first) / f"{one}-s1.json").write_text(json.dumps(self.server(one, 1, {"short/4": 100.0})))
            (Path(first) / "vllm-publisher-s1.json").write_text(json.dumps(dict(self.server(one, 1, {"short/4": 5.0}), plan="h200-fast-track")))
            (Path(second) / f"{one}-s1.json").write_text(json.dumps(self.server(one, 1, {"short/4": 200.0})))
            results = map_report.load([Path(first), Path(second)])
        self.assertEqual(len(results), 1)
        self.assertEqual(results[0]["cells"][0]["summary"]["output_tokens_per_second"], 202.0)


class ReportTest(unittest.TestCase):
    def result(self, setup_id, index, speeds, answers=("same",)):
        cells = [{"shape": shape, "level": level, "gpu": {},
                  "summary": {"output_tokens_per_second": speeds[(shape, level)] + index, "request_speed_p50_tokens_per_second": 50.0, "ttft_p50_ms": 100.0,
                              "ttft_p95_ms": 200.0, "inter_token_p95_ms": 9.5, "errors": 0, "speculation": {}}}
                 for shape in setups.SHAPES for level in setups.LEVELS]
        text = answers[min(index - 1, len(answers) - 1)]
        return {"mode": "measure", "dry": False, "server_index": index, "setup": setups.SETUPS[setup_id].describe(), "cells": cells,
                "answers": {shape: [{"id": f"{shape}-1", "ok": True, "text": text}] for shape in setups.SHAPES}}

    def write(self, results):
        folder = Path(tempfile.mkdtemp())
        for result in results:
            (folder / f"{result['setup']['id']}-s{result['server_index']}.json").write_text(json.dumps(result))
        return folder

    def speeds(self, base):
        return {(shape, level): base * level for shape in setups.SHAPES for level in setups.LEVELS}

    def test_the_two_questions(self):
        base = {"vllm-publisher": 100, "vllm-publisher-mtp": 150, "sglang-fp8": 110, "sglang-mtp-bounded-graphs": 150.1}
        results = [self.result(setup, index, self.speeds(value)) for setup, value in base.items() for index in (1, 2, 3)]
        summary, text = report.build(self.write(results))
        answer = summary["questions"]["long/12"]
        self.assertEqual(answer["best"], "sglang-mtp-bounded-graphs")
        self.assertAlmostEqual(answer["over_publisher_command"]["gain"], (150.1 * 12 + 2) / (100 * 12 + 2) - 1, places=3)
        self.assertTrue(answer["over_publisher_command"]["clear"])
        self.assertEqual(answer["over_best_documented"]["baseline"], "vllm-publisher-mtp")
        # 1,803.2 against 1,802: the three servers of each overlap, so the gain is not clear.
        self.assertFalse(answer["over_best_documented"]["clear"])
        self.assertIn("inside the spread between servers", text)
        self.assertIn("### long prompts, 32 requests at once", text)

    def test_missing_setups_stay_unknown(self):
        results = [self.result("sglang-fp8", index, self.speeds(100)) for index in (1, 2)]
        summary, text = report.build(self.write(results))
        self.assertIn("unknown", summary["questions"]["short/4"])
        self.assertIn("unknown", text)
        only_one = [self.result("vllm-publisher", 1, self.speeds(100))]
        summary, _ = report.build(self.write(only_one))
        self.assertIn("unknown", summary["questions"]["short/4"]["over_best_documented"])
        self.assertEqual(summary["questions"]["short/4"]["over_publisher_command"]["gain"], 0)

    def test_answer_mismatches_are_counted_with_an_example(self):
        results = [self.result("sglang-fp8", index, self.speeds(100), ("The cat sat on the mat.",)) for index in (1, 2, 3)]
        results += [self.result("sglang-mtp-bounded-graphs", index, self.speeds(120), ("The cat sat on the mat.", "The cat sat on a mat.", "The cat sat on the mat."))
                    for index in (1, 2, 3)]
        summary, _ = report.build(self.write(results))
        pair = summary["answers"]["pairs"]["sglang-mtp-bounded-graphs vs sglang-fp8"]
        self.assertEqual((pair["prompts"], pair["identical_on_every_server_pair"], pair["server_pairs"], pair["identical_server_pairs"]), (2, 0, 18, 12))
        self.assertEqual(pair["examples"][0]["first_difference_at_character"], 15)
        self.assertEqual(summary["answers"]["within_setup"]["sglang-fp8"], {"prompts": 2, "identical_on_every_server": 2})
        self.assertEqual(summary["answers"]["within_setup"]["sglang-mtp-bounded-graphs"]["identical_on_every_server"], 0)

    def test_dry_and_check_results_are_ignored(self):
        dry = dict(self.result("sglang-fp8", 1, self.speeds(100)), dry=True)
        self.assertEqual(report.load(self.write([dry])), [])

    def test_evidence_keeps_numbers_and_failed_attempts_without_answer_texts(self):
        results = [dict(self.result(setup, index, self.speeds(100)), run_id="m") for setup in ("vllm-publisher", "sglang-fp8") for index in (1, 2, 3)]
        folder = self.write(results)
        (folder / evidence.FAILED).mkdir()
        failed = dict(self.result("sglang-fp8", 2, self.speeds(1)), run_id="m", error="lost its container", cells=[])
        (folder / evidence.FAILED / "sglang-fp8-s2.json").write_text(json.dumps(failed))
        packed = evidence.build(folder, billed_usd=1.5, billing_source="test", rules_commit="abc")
        self.assertEqual((len(packed["servers"]), len(packed["failed_attempts"])), (6, 1))
        self.assertEqual(packed["failed_attempts"][0]["error"], "lost its container")
        self.assertEqual(packed["servers"][0]["levels"][0]["output_tokens_per_second"], results[3]["cells"][0]["summary"]["output_tokens_per_second"])
        self.assertEqual(list(packed["setups"]), ["vllm-publisher", "sglang-fp8"])
        self.assertEqual(packed["questions"]["short/4"]["best"], "sglang-fp8")
        self.assertNotIn("same", json.dumps(packed["servers"]))
        self.assertEqual((packed["rules"]["commit"], packed["billed_usd"], packed["prompts"]["sha256"]), ("abc", 1.5, prompts_manifest()["sha256"]))


if __name__ == "__main__":
    unittest.main()
