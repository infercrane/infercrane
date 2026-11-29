"""Prepares the right-size demonstration's inputs on the laptop, for $0.

The demonstration (rules-right-size-demo-2026-11-28.md) asks the migration Proof whether
Qwen3-4B answers 500 GSM8K test items as well as Qwen3-8B, the model the endpoint serves.
The items are 500 of the 1,000 GSM8K test items an earlier experiment prepared, drawn with
seed 20261126, with that experiment's exact prompts. The earlier experiment (training a
smaller model from the 8B's answers) did not pass its own bar and is not claimed here; its
own records are not published. It kept the 8B's answer to each item: graded with the
product's own grader (tools/poc-modal/reading), that is the reading the demonstration's 8B
must agree with.

    python3 -I tools/poc-modal/right_size_demo.py prepare \\
        --task-set GSM8K_1000.json --teacher-answers ANSWERS.json --out DIR

GSM8K_1000.json is that 1,000-item task set and ANSWERS.json the 8B's answers to it, the
"teacher" answers of the earlier experiment. Their digests are in inputs.json under "source".

It writes, in DIR: requests.jsonl and grades.jsonl (the inputs of `infercrane evaluation
set build`), items.json (the 500 items as a task set, for the reading), teacher-answers.json,
reference-reading.json, and inputs.json with every file's sha256. No text leaves the laptop.

The run needs no file outside the repository: requests.jsonl, grades.jsonl,
reference-reading.json (the earlier reading by value, 1 or 0 for each item) and inputs.json are
committed in right-size-demo-2026-11-28/ next to this file. items.json and
teacher-answers.json only computed the reading; their digests stay in inputs.json.
`check_inputs` refuses a folder whose files differ from that record.
"""

from __future__ import annotations

import argparse
import hashlib
import json
import random
import subprocess
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
SEED = 20261126
ITEMS = 500
SOURCE_SET = "gsm8k-test-1000"
DEMO_SET = "gsm8k-500"
# The run's inputs, committed with the rules; the files the driver reads from them.
COMMITTED = ROOT / "tools" / "poc-modal" / "right-size-demo-2026-11-28"
CARRIED = ("requests.jsonl", "grades.jsonl", "reference-reading.json")


def sha256(path: Path) -> str:
    return "sha256:" + hashlib.sha256(path.read_bytes()).hexdigest()


def draw(ids: list[str], count: int = ITEMS, seed: int = SEED) -> list[str]:
    """The items, the same for the same IDs whatever their order."""
    if count > len(ids):
        raise ValueError(f"cannot draw {count} items from {len(ids)}")
    return sorted(random.Random(seed).sample(sorted(ids), count))


def write_lines(path: Path, rows: list[dict]) -> None:
    path.write_text("".join(json.dumps(row, ensure_ascii=False) + "\n" for row in rows))


def prepare(task_set: Path, teacher_answers: Path, out: Path, reading: list[str] | None = None) -> dict:
    document = json.loads(task_set.read_text())
    if document.get("name") != SOURCE_SET or document.get("grading") != "answer_line":
        raise ValueError(f"{task_set} is not the earlier experiment's {SOURCE_SET} task set")
    answers = json.loads(teacher_answers.read_text())["tasks"][SOURCE_SET]
    by_id = {item["id"]: item for item in document["prompts"]}
    chosen = draw(list(by_id))
    missing = [item for item in chosen if item not in answers]
    if missing:
        raise ValueError(f"{teacher_answers} holds no 8B answer for {len(missing)} chosen items, first {missing[0]}")
    out.mkdir(parents=True, exist_ok=True)
    # The build reads requests in file order; with no time on any line that order is the
    # order of time, and every request is graded, so all 500 are held out.
    write_lines(out / "requests.jsonl", [{"id": item, "prompt": by_id[item]["prompt"]} for item in chosen])
    write_lines(out / "grades.jsonl", [{"id": item, "expected": by_id[item]["expected"][0]} for item in chosen])
    items = dict(document, name=DEMO_SET, version=f"seed-{SEED}", prompts=[by_id[item] for item in chosen])
    (out / "items.json").write_text(json.dumps(items, ensure_ascii=False, indent=1) + "\n")
    (out / "teacher-answers.json").write_text(json.dumps({item: answers[item] for item in chosen}, ensure_ascii=False) + "\n")
    command = reading or ["go", "run", "./tools/poc-modal/reading"]
    done = subprocess.run([*command, "--set", str(out / "items.json"), "--answers", str(out / "teacher-answers.json")],
                          cwd=ROOT, capture_output=True, text=True, check=False)
    if done.returncode != 0:
        raise RuntimeError(f"the reading failed: {done.stderr.strip()[-800:]}")
    (out / "reference-reading.json").write_text(done.stdout)
    files = {name: sha256(out / name) for name in ("requests.jsonl", "grades.jsonl", "items.json", "teacher-answers.json", "reference-reading.json")}
    inputs = {"seed": SEED, "items": len(chosen), "source": {"task_set": sha256(task_set), "teacher_answers": sha256(teacher_answers)},
              "files": files, "reference_share_right": json.loads(done.stdout)["share_right"]}
    (out / "inputs.json").write_text(json.dumps(inputs, indent=1) + "\n")
    return inputs


def check_inputs(directory: Path = COMMITTED) -> float:
    """Checks the run's inputs against their record (inputs.json) before anything starts: every
    file the driver reads has its recorded digest, the three hold the same items in the same
    order, and the reference share is the earlier reading recomputed from its 1 or 0 per item.
    Returns that share."""
    record = json.loads((directory / "inputs.json").read_text())
    for name in CARRIED:
        if sha256(directory / name) != record["files"][name]:
            raise ValueError(f"{name} does not match its recorded digest")
    requests = [json.loads(line)["id"] for line in (directory / "requests.jsonl").read_text().splitlines()]
    grades = [json.loads(line)["id"] for line in (directory / "grades.jsonl").read_text().splitlines()]
    scores = json.loads((directory / "reference-reading.json").read_text())["scores"]
    if requests != grades or len(set(requests)) != len(requests) or set(requests) != set(scores) or len(requests) != record["items"]:
        raise ValueError("requests, grades and the reading do not hold the same items")
    if any(score not in (0, 1) for score in scores.values()):
        raise ValueError("the reading holds a score other than 1 or 0")
    share = sum(scores.values()) / len(scores)
    if abs(share - float(record["reference_share_right"])) > 1e-9:
        raise ValueError(f"the reading's {sum(scores.values())} of {len(scores)} right is not the recorded share {record['reference_share_right']}")
    return share


def consistent(reference: dict, measured: dict, items: list[str], tolerance: float = 0.02) -> dict:
    """The consistency gate: the current model's share right on the items, in the run and in
    the earlier reading, differ by at most tolerance (2 points)."""
    def share(scores: dict) -> float:
        return sum(float(scores[item]) for item in items) / len(items)
    if not items or any(item not in reference or item not in measured for item in items):
        return {"pass": False, "why": "the two readings do not hold the same items"}
    then, now = share(reference), share(measured)
    return {"pass": abs(now - then) <= tolerance + 1e-12, "earlier": round(then, 4), "run": round(now, 4), "difference": round(now - then, 4), "tolerance": tolerance}


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("action", choices=["prepare"])
    parser.add_argument("--task-set", type=Path, required=True, help=f"the earlier experiment's 1,000-item GSM8K task set ({SOURCE_SET}, answer_line grading)")
    parser.add_argument("--teacher-answers", type=Path, required=True,
                        help=f"the 8B's answers to that set from the earlier experiment, as {{\"tasks\": {{\"{SOURCE_SET}\": {{ITEM_ID: ANSWER}}}}}}")
    parser.add_argument("--out", type=Path, required=True, help="the folder to write the inputs to")
    options = parser.parse_args()
    print(json.dumps(prepare(options.task_set, options.teacher_answers, options.out), indent=1))
    return 0


if __name__ == "__main__":
    sys.exit(main())
