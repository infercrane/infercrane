"""Scores the task set and compares a setup with the baseline, item by item.

Standard library only. rules-h100-map-2026-11-23.md states the rule in words; this file is
the rule in code, and both were committed before the first measured server.

Scoring one answer:

- The answer is what follows the last "Answer:" in the text. For a number task it is the
  first number after it (thousands commas and currency signs dropped); for a multiple-choice
  task it is the first of the letters A to D that stands alone after it.
- A text without "Answer:" is scored on its last number for a number task, and is wrong for
  a multiple-choice task. A request that failed is wrong.

Comparing a setup with the baseline: every item has a score per side, the share of that
side's servers that got it right. The difference is the mean over items of (setup minus
baseline), and its 95% interval is the mean plus and minus 1.96 standard errors of those
per-item differences. The verdict is fixed by where that interval lies (MARGIN).
"""

from __future__ import annotations

import math
import re

MARGIN = 0.03  # three percentage points
MARKER = re.compile(r"answer\s*[:：]", re.IGNORECASE)
NUMBER = re.compile(r"-?\d[\d,]*(?:\.\d+)?|-?\.\d+")
LETTER = re.compile(r"(?<![A-Za-z])([A-D])(?![A-Za-z])")


def as_number(text: str) -> float | None:
    try:
        return float(text.replace(",", "").rstrip("."))
    except ValueError:
        return None


def score(item: dict, text: str) -> dict:
    """Whether one answer text is right, whether it has the answer line, and what it gave."""
    marks = list(MARKER.finditer(text or ""))
    after = text[marks[-1].end():] if marks else ""
    given = None
    if item["kind"] == "number":
        numbers = NUMBER.findall(after) if marks else NUMBER.findall(text or "")
        if numbers:
            given = numbers[0] if marks else numbers[-1]
        value, gold = (as_number(given) if given else None), as_number(str(item["gold"]))
        correct = value is not None and gold is not None and abs(value - gold) < 1e-6
    else:
        found = LETTER.search(after)
        given = found.group(1) if found else None
        correct = given == item["gold"]
    return {"correct": bool(correct), "answer_line": bool(marks), "given": given}


def marks(items: list[dict], answers: list[dict]) -> list[bool]:
    """One server's answers as right or wrong, in the task set's order. An answer that is
    missing or failed is wrong."""
    by_id = {answer["id"]: answer for answer in answers}
    return [bool(by_id.get(item["id"], {}).get("ok")) and score(item, by_id[item["id"]].get("text") or "")["correct"] for item in items]


def interval(differences: list[float]) -> dict:
    count = len(differences)
    mean = sum(differences) / count
    error = math.sqrt(sum((value - mean) ** 2 for value in differences) / (count - 1) / count) if count > 1 else float("inf")
    low, high = mean - 1.96 * error, mean + 1.96 * error
    if low > 0:
        verdict = "better"
    elif high < 0:
        verdict = "worse"
    elif -MARGIN <= low and high <= MARGIN:
        verdict = "no measurable difference"
    else:
        verdict = "not settled"
    return {"difference": round(mean, 5), "low": round(low, 5), "high": round(high, 5), "verdict": verdict, "items": count}


def paired(baseline: list[list[bool]], setup: list[list[bool]]) -> dict:
    """`baseline` and `setup` hold one list of right-or-wrong per server, each in the task
    set's order. Returns both scores, the paired difference and its 95% interval."""
    count = len(baseline[0])
    share = lambda servers, index: sum(server[index] for server in servers) / len(servers)  # noqa: E731
    base, other = [share(baseline, index) for index in range(count)], [share(setup, index) for index in range(count)]
    return {"baseline_score": round(sum(base) / count, 5), "setup_score": round(sum(other) / count, 5),
            "baseline_servers": len(baseline), "setup_servers": len(setup),
            "items_only_baseline_right": sum(1 for a, b in zip(base, other) if a > b), "items_only_setup_right": sum(1 for a, b in zip(base, other) if b > a),
            **interval([b - a for a, b in zip(base, other)])}


def identical(left: list[dict], right: list[dict]) -> int:
    """How many items two servers answered word for word the same."""
    texts = {answer["id"]: answer.get("text") for answer in left if answer.get("ok")}
    return sum(1 for answer in right if answer.get("ok") and answer["id"] in texts and texts[answer["id"]] == answer.get("text"))
