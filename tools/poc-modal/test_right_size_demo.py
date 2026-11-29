"""Offline tests for the right-size demonstration (rules-right-size-demo-2026-11-28.md): its
inputs, its consistency gate, and the driver's gates and switch checks. Nothing runs remotely."""

from __future__ import annotations

import json
import os
import signal
import sys
import tempfile
import time
import unittest
from pathlib import Path
from unittest import mock

sys.path.insert(0, str(Path(__file__).resolve().parent))
import poc_modal  # noqa: E402
import right_size_demo  # noqa: E402

# A stand-in for the product's grader: every answer ending in the expected value is right.
FAKE_READING = [sys.executable, "-I", "-c", """
import json, sys
args = dict(zip(sys.argv[1::2], sys.argv[2::2]))
items = json.load(open(args["--set"]))["prompts"]
answers = json.load(open(args["--answers"]))
scores = {item["id"]: float(answers[item["id"]].endswith(item["expected"][0])) for item in items}
print(json.dumps({"set": "gsm8k-500", "items": len(items), "share_right": sum(scores.values()) / len(items), "scores": scores}))
"""]


def task_set(count: int) -> dict:
    return {"schema": "infercrane.dev/quality-eval-set/v1", "name": "gsm8k-test-1000", "version": "1", "grading": "answer_line", "max_tokens": 1024,
            "prompts": [{"id": f"gsm8k-{index:04d}", "prompt": f"What is {index} + 1? End with Answer:", "expected": [str(index + 1)]} for index in range(count)]}


class InputsTest(unittest.TestCase):
    def test_the_draw_is_fixed_by_the_seed_whatever_the_order(self) -> None:
        ids = [f"item-{index}" for index in range(1000)]
        first = right_size_demo.draw(ids)
        self.assertEqual(len(first), 500)
        self.assertEqual(len(set(first)), 500)
        self.assertEqual(first, sorted(first))
        self.assertEqual(first, right_size_demo.draw(list(reversed(ids))))
        self.assertNotEqual(first, right_size_demo.draw(ids, seed=right_size_demo.SEED + 1))
        with self.assertRaises(ValueError):
            right_size_demo.draw(ids[:10], count=11)

    def test_prepare_writes_the_builder_inputs_and_the_reference_reading(self) -> None:
        with tempfile.TemporaryDirectory() as folder:
            root = Path(folder)
            document = task_set(600)
            (root / "set.json").write_text(json.dumps(document))
            # The 8B answered every item, two thirds of them right.
            answers = {item["id"]: f"Answer: {item['expected'][0] if index % 3 else 'wrong'}" for index, item in enumerate(document["prompts"])}
            (root / "teach.json").write_text(json.dumps({"tasks": {"gsm8k-test-1000": answers}}))
            inputs = right_size_demo.prepare(root / "set.json", root / "teach.json", root / "out", reading=FAKE_READING)
            out = root / "out"
            requests = [json.loads(line) for line in (out / "requests.jsonl").read_text().splitlines()]
            grades = [json.loads(line) for line in (out / "grades.jsonl").read_text().splitlines()]
            self.assertEqual(len(requests), 500)
            self.assertEqual([row["id"] for row in requests], [row["id"] for row in grades])
            self.assertEqual(set(requests[0]), {"id", "prompt"})  # no time: file order is the order of time
            by_id = {item["id"]: item for item in document["prompts"]}
            self.assertTrue(all(row["expected"] == by_id[row["id"]]["expected"][0] for row in grades))
            items = json.loads((out / "items.json").read_text())
            self.assertEqual((items["name"], items["version"], len(items["prompts"])), ("gsm8k-500", "seed-20261126", 500))
            self.assertEqual(inputs["items"], 500)
            self.assertEqual(set(inputs["files"]), {"requests.jsonl", "grades.jsonl", "items.json", "teacher-answers.json", "reference-reading.json"})
            self.assertTrue(all(digest.startswith("sha256:") for digest in inputs["files"].values()))
            self.assertGreater(inputs["reference_share_right"], 0.5)
            self.assertLess(inputs["reference_share_right"], 0.8)
            again = right_size_demo.prepare(root / "set.json", root / "teach.json", root / "again", reading=FAKE_READING)
            self.assertEqual(again["files"], inputs["files"])

    def test_prepare_refuses_another_set_or_missing_answers(self) -> None:
        with tempfile.TemporaryDirectory() as folder:
            root = Path(folder)
            (root / "other.json").write_text(json.dumps(dict(task_set(600), name="mmlu")))
            (root / "set.json").write_text(json.dumps(task_set(600)))
            (root / "teach.json").write_text(json.dumps({"tasks": {"gsm8k-test-1000": {"gsm8k-0000": "Answer: 1"}}}))
            with self.assertRaisesRegex(ValueError, "not the earlier experiment's"):
                right_size_demo.prepare(root / "other.json", root / "teach.json", root / "out", reading=FAKE_READING)
            with self.assertRaisesRegex(ValueError, "no 8B answer"):
                right_size_demo.prepare(root / "set.json", root / "teach.json", root / "out", reading=FAKE_READING)

    def test_consistency_allows_two_points_and_no_more(self) -> None:
        items = [f"i{index}" for index in range(100)]
        reference = {item: 1.0 if index < 90 else 0.0 for index, item in enumerate(items)}
        two_fewer = {item: 1.0 if index < 88 else 0.0 for index, item in enumerate(items)}
        three_fewer = {item: 1.0 if index < 87 else 0.0 for index, item in enumerate(items)}
        self.assertTrue(right_size_demo.consistent(reference, two_fewer, items)["pass"])
        verdict = right_size_demo.consistent(reference, three_fewer, items)
        self.assertFalse(verdict["pass"])
        self.assertEqual(verdict["difference"], -0.03)
        self.assertFalse(right_size_demo.consistent(reference, {"i0": 1.0}, items)["pass"])
        self.assertFalse(right_size_demo.consistent(reference, reference, [])["pass"])

    def test_the_committed_inputs_hold_the_earlier_reading_by_value(self) -> None:
        self.assertEqual(right_size_demo.check_inputs(), 0.914)
        scores = json.loads((right_size_demo.COMMITTED / "reference-reading.json").read_text())["scores"]
        self.assertEqual((len(scores), sum(scores.values())), (500, 457))

    def test_inputs_that_differ_from_their_record_are_refused(self) -> None:
        def copy(root: Path) -> Path:
            folder = root / "inputs"
            folder.mkdir()
            for name in (*right_size_demo.CARRIED, "inputs.json"):
                (folder / name).write_bytes((right_size_demo.COMMITTED / name).read_bytes())
            return folder

        def record(folder: Path, **changes: object) -> None:
            document = json.loads((folder / "inputs.json").read_text())
            document["files"] |= {name: right_size_demo.sha256(folder / name) for name in right_size_demo.CARRIED}
            (folder / "inputs.json").write_text(json.dumps(document | changes))

        with tempfile.TemporaryDirectory() as root:
            folder = copy(Path(root))
            grades = (folder / "grades.jsonl").read_text().splitlines()
            (folder / "grades.jsonl").write_text("\n".join([grades[0].replace('"18"', '"19"'), *grades[1:]]) + "\n")
            with self.assertRaisesRegex(ValueError, "grades.jsonl does not match"):
                right_size_demo.check_inputs(folder)
            # Re-recorded, but in another order than the requests.
            (folder / "grades.jsonl").write_text("\n".join([grades[1], grades[0], *grades[2:]]) + "\n")
            record(folder)
            with self.assertRaisesRegex(ValueError, "same items"):
                right_size_demo.check_inputs(folder)
            (folder / "grades.jsonl").write_text("\n".join(grades) + "\n")
            record(folder, reference_share_right=0.92)
            with self.assertRaisesRegex(ValueError, "457 of 500 right is not the recorded share 0.92"):
                right_size_demo.check_inputs(folder)
            reading = json.loads((folder / "reference-reading.json").read_text())
            reading["scores"]["gsm8k.test.00000"] = 0.5
            (folder / "reference-reading.json").write_text(json.dumps(reading))
            record(folder)
            with self.assertRaisesRegex(ValueError, "other than 1 or 0"):
                right_size_demo.check_inputs(folder)

    def test_the_driver_checks_its_inputs_before_anything_starts(self) -> None:
        with tempfile.TemporaryDirectory() as root:
            folder = Path(root)
            for name in (*right_size_demo.CARRIED, "inputs.json"):
                (folder / name).write_bytes((right_size_demo.COMMITTED / name).read_bytes())
            (folder / "requests.jsonl").write_text("")
            with mock.patch.object(poc_modal, "require_tools", side_effect=AssertionError("started")), self.assertRaises(SystemExit):
                poc_modal.run_migration(8.0, None, "Qwen/Qwen3-8B", folder)


def verdict(identity: str, candidate: str, result: str = "PASS", binding: str = "bind-8b", revision: str | None = None, reference: float | None = 0.914) -> dict:
    return {"id": identity, "candidate_id": candidate, "binding_id": binding, "revision_id": revision or f"rev-{candidate}", "verdict": result, "reference_score": reference}


CANDIDATES = [{"id": "c1", "revision_id": "rev-c1"}, {"id": "c2", "revision_id": "rev-c2"}]
BEHAVED = {"behaved": True, "why": "ok"}


class GatesTest(unittest.TestCase):
    def gates(self, verdicts: list[dict], campaign_set: str = "sha256:set", switch: dict | None = None, reference: float = 0.914) -> dict:
        return poc_modal.demo_gates(verdicts, CANDIDATES, "bind-8b", "sha256:set", campaign_set, reference, switch or BEHAVED)

    def test_every_gate_passes_on_a_complete_bound_consistent_run(self) -> None:
        gates = self.gates([verdict("v1", "c1"), verdict("v2", "c2", "BLOCK", reference=0.9)])
        self.assertTrue(all(gate["pass"] for gate in gates.values()), gates)

    def test_a_setup_without_a_verdict_fails_completed(self) -> None:
        gates = self.gates([verdict("v1", "c1")])
        self.assertFalse(gates["completed"]["pass"])
        self.assertFalse(gates["bound"]["pass"])
        self.assertFalse(poc_modal.demo_gates([], [], "bind-8b", "sha256:set", "sha256:set", 0.914, BEHAVED)["completed"]["pass"])

    def test_another_baseline_revision_or_set_fails_bound(self) -> None:
        self.assertFalse(self.gates([verdict("v1", "c1", binding="bind-api"), verdict("v2", "c2")])["bound"]["pass"])
        self.assertFalse(self.gates([verdict("v1", "c1", revision="rev-old"), verdict("v2", "c2")])["bound"]["pass"])
        self.assertFalse(self.gates([verdict("v1", "c1"), verdict("v2", "c2")], campaign_set="sha256:other")["bound"]["pass"])
        self.assertFalse(self.gates([verdict("v1", "c1"), verdict("v2", "c2")], campaign_set="")["bound"]["pass"])

    def test_the_current_model_must_read_as_in_the_earlier_reading(self) -> None:
        self.assertTrue(self.gates([verdict("v1", "c1", reference=0.894), verdict("v2", "c2")])["consistent"]["pass"])
        self.assertFalse(self.gates([verdict("v1", "c1", reference=0.893), verdict("v2", "c2")])["consistent"]["pass"])
        self.assertFalse(self.gates([verdict("v1", "c1", reference=None), verdict("v2", "c2", reference=None)])["consistent"]["pass"])

    def test_the_switch_gate_is_the_switch_check(self) -> None:
        gates = self.gates([verdict("v1", "c1"), verdict("v2", "c2")], switch={"behaved": False, "why": "canary NOT admitted"})
        self.assertFalse(gates["switch_behaves"]["pass"])
        self.assertIn("NOT admitted", gates["switch_behaves"]["why"])


class Endpoint:
    """The endpoint as the control plane answers it, with the plan the steps leave."""

    def __init__(self, plan: dict, operation_status: str = "succeeded") -> None:
        self.plan, self.calls, self.reads, self.operation_status = plan, [], [], operation_status

    def api(self, method: str, path: str, *args, **kwargs) -> dict:
        self.reads.append((method, path))
        if path.startswith("/api/v1/operations/"):
            return {"id": path.rsplit("/", 1)[1], "status": self.operation_status}
        if "/optimization/campaigns/" in path:
            # The campaign read does not carry the activation operation; only the activation call does.
            return {"campaign": {"id": "run1"}}
        return {"active_plan": self.plan, "bindings": [{"name": "current", "id": "bind-8b", "kind": "deployment"}, {"name": "api", "id": "bind-api", "kind": "external"}]}


BASELINE_ALONE = {"routing_policy": "single", "bindings": [{"binding_id": "bind-8b", "weight": 10000}]}
CANARY = {"routing_policy": "weighted", "migration_verdict_id": "v1", "bindings": [{"binding_id": "bind-8b", "weight": 9500}, {"binding_id": "bind-4b", "weight": 500}]}


class SwitchTest(unittest.TestCase):
    def run_switch(self, verdicts: list[dict], endpoint: Endpoint, on_cli) -> dict:
        def cli(*args, **kwargs):
            endpoint.calls.append(args)
            return on_cli(args) or ""
        with mock.patch.object(poc_modal.poc, "api", endpoint.api), mock.patch.object(poc_modal.poc, "cli", cli), mock.patch.object(poc_modal.time, "sleep", lambda seconds: None):
            return poc_modal.try_switch("run1", "chat", "bind-8b", verdicts)

    def test_a_pass_is_activated_as_a_canary_then_rolled_back(self) -> None:
        endpoint = Endpoint(BASELINE_ALONE)

        def on_cli(args):
            if args[:2] == ("optimize", "activate"):
                endpoint.plan = CANARY
                return json.dumps({"campaign": {"id": "run1"}, "activation_operation": {"id": "op-7", "status": "pending"}})
            endpoint.plan = BASELINE_ALONE if args[:2] == ("migrate", "rollback") else endpoint.plan
        result = self.run_switch([verdict("v1", "c1"), verdict("v2", "c2", "BLOCK")], endpoint, on_cli)
        self.assertTrue(result["behaved"], result)
        self.assertIn("activation succeeded", result["why"])
        self.assertEqual([call[:2] for call in endpoint.calls], [("optimize", "activate"), ("migrate", "rollback")])
        self.assertIn("c1", endpoint.calls[0])
        # The operation is read by the ID the activation call returned, not from the campaign.
        self.assertIn(("GET", "/api/v1/operations/op-7"), endpoint.reads)

    def test_the_wait_ends_when_the_operation_ends_and_stops_at_its_limit(self) -> None:
        answer = json.dumps({"activation_operation": {"id": "op-7", "status": "pending"}})
        reads = iter(["running", "running", "failed"])
        api = lambda method, path, *args, **kwargs: {"status": next(reads)}  # noqa: E731
        with mock.patch.object(poc_modal.poc, "cli", lambda *args, **kwargs: answer), mock.patch.object(poc_modal.poc, "api", api), \
                mock.patch.object(poc_modal.time, "sleep", lambda seconds: None):
            self.assertEqual(poc_modal.activate("run1", "c1"), "failed")
        clock = iter([0.0, 0.0, 901.0])
        with mock.patch.object(poc_modal.poc, "cli", lambda *args, **kwargs: answer), \
                mock.patch.object(poc_modal.poc, "api", lambda *args, **kwargs: {"status": "running"}), \
                mock.patch.object(poc_modal.time, "sleep", lambda seconds: None), mock.patch.object(poc_modal.time, "monotonic", lambda: next(clock)):
            self.assertEqual(poc_modal.activate("run1", "c1"), "running")
        # An answer naming no operation is not waited on.
        with mock.patch.object(poc_modal.poc, "cli", lambda *args, **kwargs: json.dumps({"campaign": {"id": "run1"}})), \
                mock.patch.object(poc_modal.poc, "api", lambda *args, **kwargs: self.fail("no operation to read")):
            self.assertEqual(poc_modal.activate("run1", "c1"), "unread")

    def test_the_canary_must_hold_at_most_five_percent_by_its_weights(self) -> None:
        for plan, behaves in ((CANARY, True), (dict(CANARY, bindings=[{"binding_id": "bind-8b", "weight": 19}, {"binding_id": "bind-4b", "weight": 1}]), True),
                              (dict(CANARY, bindings=[{"binding_id": "bind-8b", "weight": 9000}, {"binding_id": "bind-4b", "weight": 1000}]), False),
                              (dict(CANARY, bindings=[{"binding_id": "bind-4b", "weight": 10000}]), False),
                              (dict(CANARY, bindings=[{"binding_id": "bind-8b", "weight": 10000}, {"binding_id": "bind-4b", "weight": 0}]), False),
                              (dict(CANARY, bindings=[{"binding_id": "bind-8b"}, {"binding_id": "bind-4b"}]), False)):
            endpoint = Endpoint(BASELINE_ALONE)

            def on_cli(args, plan=plan, endpoint=endpoint):
                if args[:2] == ("optimize", "activate"):
                    endpoint.plan = plan
                    return json.dumps({"activation_operation": {"id": "op-7"}})
                endpoint.plan = BASELINE_ALONE if args[:2] == ("migrate", "rollback") else endpoint.plan
            result = self.run_switch([verdict("v1", "c1")], endpoint, on_cli)
            self.assertEqual(result["behaved"], behaves, (plan["bindings"], result))
            self.assertIn("no traffic was sent through it", result["why"])
        self.assertEqual(poc_modal.canary_share(CANARY, "bind-8b"), 500)

    def test_a_pass_whose_canary_never_comes_does_not_behave(self) -> None:
        endpoint = Endpoint(BASELINE_ALONE)
        result = self.run_switch([verdict("v1", "c1")], endpoint, lambda args: None)
        self.assertFalse(result["behaved"])
        self.assertIn("NOT admitted", result["why"])

    def test_a_block_is_refused_and_the_endpoint_stays_on_the_baseline(self) -> None:
        endpoint = Endpoint(BASELINE_ALONE)
        refusal = json.dumps({"step": "canary", "activated": False, "evaluation": {"decision": "BLOCK"}})
        result = self.run_switch([verdict("v1", "c1", "BLOCK"), verdict("v2", "c2", "UNKNOWN")], endpoint, lambda args: refusal)
        self.assertTrue(result["behaved"], result)
        self.assertEqual([call[:2] for call in endpoint.calls], [("migrate", "canary"), ("migrate", "canary")])
        # A refusal the CLI reports as an error (no JSON on stdout) is still a refusal.
        self.assertTrue(self.run_switch([verdict("v1", "c1", "BLOCK")], Endpoint(BASELINE_ALONE), lambda args: "")["behaved"])

    def test_a_canary_admitted_without_a_pass_does_not_behave(self) -> None:
        endpoint = Endpoint(BASELINE_ALONE)
        result = self.run_switch([verdict("v1", "c1", "BLOCK")], endpoint, lambda args: json.dumps({"step": "canary", "activated": True}))
        self.assertFalse(result["behaved"])
        self.assertFalse(self.run_switch([], Endpoint(BASELINE_ALONE), lambda args: None)["behaved"])

    def test_the_baseline_is_the_one_deployment_binding(self) -> None:
        with mock.patch.object(poc_modal.poc, "api", Endpoint(BASELINE_ALONE).api):
            self.assertEqual(poc_modal.deployment_binding("chat"), ("current", "bind-8b"))
        two = lambda *args, **kwargs: {"bindings": [{"name": "a", "id": "1", "kind": "deployment"}, {"name": "b", "id": "2", "kind": "deployment"}]}  # noqa: E731
        with mock.patch.object(poc_modal.poc, "api", two), self.assertRaises(SystemExit):
            poc_modal.deployment_binding("chat")



class StopTest(unittest.TestCase):
    def test_term_hup_and_int_unwind_the_run_once(self) -> None:
        saved = {signum: signal.getsignal(signum) for signum in (signal.SIGTERM, signal.SIGHUP, signal.SIGINT)}
        try:
            for signum in saved:
                poc_modal.stop_on_signals()
                unwound = []
                try:
                    try:
                        os.kill(os.getpid(), signum)
                        time.sleep(1)
                    finally:
                        unwound.append("finally ran")
                        # A second signal while the run unwinds does not cut the teardown short.
                        with mock.patch.object(poc_modal, "log"):
                            os.kill(os.getpid(), signal.SIGTERM)
                            time.sleep(0.1)
                        unwound.append("teardown finished")
                except KeyboardInterrupt as stop:
                    self.assertIn(signal.Signals(signum).name, str(stop))
                self.assertEqual(unwound, ["finally ran", "teardown finished"], signal.Signals(signum).name)
        finally:
            for signum, handler in saved.items():
                signal.signal(signum, handler)

    def test_a_signal_ignored_at_start_stays_ignored(self) -> None:
        # The rules launch the run under nohup, which starts it with HUP ignored: closing the
        # terminal must not tear down a paid run.
        saved = {signum: signal.getsignal(signum) for signum in (signal.SIGTERM, signal.SIGHUP, signal.SIGINT)}
        try:
            signal.signal(signal.SIGHUP, signal.SIG_IGN)
            self.assertEqual(poc_modal.stop_on_signals(), [signal.SIGTERM, signal.SIGINT])
            self.assertIs(signal.getsignal(signal.SIGHUP), signal.SIG_IGN)
            os.kill(os.getpid(), signal.SIGHUP)
            time.sleep(0.1)  # nothing raised: the run goes on
            with self.assertRaises(KeyboardInterrupt):
                os.kill(os.getpid(), signal.SIGTERM)
                time.sleep(1)
            # The second signal is ignored by the run's own handler; HUP stays ignored.
            self.assertIs(signal.getsignal(signal.SIGHUP), signal.SIG_IGN)
        finally:
            for signum, handler in saved.items():
                signal.signal(signum, handler)

    def test_the_broker_is_told_which_process_to_watch(self) -> None:
        command = poc_modal.broker_command(8.0, False, 6)
        self.assertEqual(command[command.index("--harness-pid") + 1], str(os.getpid()))


class LabelsTest(unittest.TestCase):
    def test_a_migrations_setups_are_named_by_the_candidate_model(self) -> None:
        # In a migration "your current setup" is the endpoint's current model, not the
        # candidate's starting point.
        labels = poc_modal.migration_labels({"a": "Your current setup (the publisher's vLLM command)", "b": "A copy of your current setup (must not win)",
                                             "c": "One draft token"}, "Qwen/Qwen3-4B")
        self.assertEqual(labels, {"a": "Qwen/Qwen3-4B (the publisher's vLLM command)", "b": "A copy of Qwen/Qwen3-4B's first setup (must not win)",
                                  "c": "One draft token"})

if __name__ == "__main__":
    unittest.main()
