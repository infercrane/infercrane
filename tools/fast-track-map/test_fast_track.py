"""Offline tests: no Modal, no GPU, no download.

    python3 -m unittest discover -s tools/fast-track-map -p 'test_*.py'
"""

from __future__ import annotations

import json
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
import prompts  # noqa: E402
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

    def test_every_setup_serves_the_same_model_and_pins_its_image(self):
        for setup in setups.SETUPS.values():
            self.assertIn(setups.MODEL_DIR, setup.command)
            self.assertRegex(setup.image, r"@sha256:[0-9a-f]{64}$")
            self.assertEqual(setup.added_args, ())
        self.assertEqual({s.answers_must_match for s in setups.SETUPS.values() if s.speculation}, {"vllm-publisher", "sglang-fp8"})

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

    def test_rows_survive_packing(self):
        rows = [dict(row(1, 2, 3, 40), sha256="ab", max_gap_ms=1.5)]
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

    def test_serving_check_and_measured_run_pass_on_the_fake(self):
        prompt_set = runner.synthetic_prompts()
        check = runner.serving_check(self.target, prompt_set, sampler_enabled=False, warmup=0.2, window=0.8)
        self.assertTrue(check["passed"], check["failed_steps"])
        self.assertEqual(check["steps"]["tool_call"]["called"], "get_weather")
        self.assertEqual(check["steps"]["repeat"]["identical"], 3)
        result: dict = {}
        saved = []
        with mock.patch.object(setups, "LEVELS", (2, 4)), mock.patch.object(setups, "COOLDOWN_MAX_SECONDS", 5.0):
            prompt_set = runner.synthetic_prompts()
            runner.measure(self.target, prompt_set, result, time.monotonic() + 120, False, "test", lambda: saved.append(len(result.get("cells", []))), 0.2, 0.6)
        self.assertEqual([(cell["shape"], cell["level"]) for cell in result["cells"]], [("short", 2), ("short", 4), ("long", 2), ("long", 4)])
        self.assertEqual({shape: len(items) for shape, items in result["answers"].items()}, {"short": 4, "long": 4})
        self.assertTrue(all(item["ok"] and item["text"] for items in result["answers"].values() for item in items))
        self.assertEqual(saved, [0, 1, 2, 3, 4])
        self.assertNotIn("stopped_early", result)

    def test_measured_run_stops_before_a_cell_that_cannot_fit(self):
        result: dict = {}
        runner.measure(self.target, runner.synthetic_prompts(), result, time.monotonic() + 1, False, "test", lambda: None, 0.2, 0.6)
        self.assertEqual(result["cells"], [])
        self.assertIn("0 of 6 cells", result["stopped_early"])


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
