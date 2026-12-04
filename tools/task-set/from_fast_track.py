#!/usr/bin/env python3
"""Turns the fast-track map's task set into a task eval set the product reads.

    from_fast_track.py TASKS.json EVAL_SET.json [--first N]

TASKS.json is `infercrane.fast-track-quality/v1` (tools/fast-track-map, prompts_v2.py): items
with a prompt, a kind (number or letter), a gold answer and an answer limit. The output is an
eval set with grading `answer_line` (internal/qualitycheck, task.go): the same prompts and gold
answers, ids with `:` written as `.`, and the largest answer limit of the items. Upload it with
`infercrane evaluation set upload` and name its digest as the run's `quality_eval_set`.
`--first N` keeps the first N items in the task set's seeded order and names the set
`gsm8k-mmlu-N`; examples/evaluation holds the sets it made (README there).

Standard library only. The output carries no licence of its own: the items keep the licences
the task set names (GSM8K and MMLU, MIT), which the eval set's name records.
"""

from __future__ import annotations

import json
import sys
from pathlib import Path


def convert(document: dict, first: int | None = None) -> dict:
    if document.get("schema") != "infercrane.fast-track-quality/v1":
        raise ValueError(f"not a fast-track task set: {document.get('schema')!r}")
    items = document["items"] if first is None else document["items"][:first]
    if first is not None and (first < 1 or len(items) < first):
        raise ValueError(f"--first {first}: the task set has {len(document['items'])} items")
    prompts = []
    for item in items:
        gold = str(item["gold"]).strip()
        if item["kind"] == "letter" and gold not in ("A", "B", "C", "D"):
            raise ValueError(f"{item['id']}: a letter item's gold answer must be A to D, not {gold!r}")
        prompts.append({"id": item["id"].replace(":", "."), "prompt": item["prompt"], "expected": [gold]})
    sources = ", ".join(f"{name} ({source['licence']})" for name, source in sorted(document.get("sources", {}).items()))
    name = f"fast-track-task-set-{len(prompts)}" if first is None else f"gsm8k-mmlu-{len(prompts)}"
    return {"schema": "infercrane.dev/quality-eval-set/v1", "name": name, "version": f"seed-{document.get('seed')} {sources}".strip()[:128],
            "max_tokens": max(int(item.get("max_tokens") or 1024) for item in items), "grading": "answer_line", "prompts": prompts}


def main() -> int:
    args = sys.argv[1:]
    first = None
    if len(args) == 4 and args[2] == "--first" and args[3].isdigit():
        first, args = int(args[3]), args[:2]
    if len(args) != 2:
        print(__doc__.strip().splitlines()[2].strip(), file=sys.stderr)
        return 2
    eval_set = convert(json.loads(Path(args[0]).read_text()), first)
    body = json.dumps(eval_set, ensure_ascii=False, separators=(",", ":"))
    Path(args[1]).write_text(body)
    print(f"{len(eval_set['prompts'])} items, {len(body.encode()) >> 10} KiB -> {args[1]}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
