"""Turns the per-server results of a measured run into the tables and the two answers.

    python3 tools/fast-track-map/report.py RESULTS_DIR [--out DIR]

It applies rules-2026-11-23.md and nothing else: the value of a setup in a cell is the
median of its servers, a gain counts as clear only when the servers' ranges do not overlap,
and a cell with fewer servers than planned is shown as it is, never filled in.
"""

from __future__ import annotations

import argparse
import json
import statistics
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import setups  # noqa: E402

METRICS = (("output_tokens_per_second", "Output tok/s (server)", True), ("request_speed_p50_tokens_per_second", "Per request tok/s (p50)", True),
           ("ttft_p50_ms", "TTFT p50 (ms)", False), ("ttft_p95_ms", "TTFT p95 (ms)", False), ("inter_token_p95_ms", "Inter-token p95 (ms)", False))
THROUGHPUT = "output_tokens_per_second"


def load(directory: Path) -> list[dict]:
    results = []
    for path in sorted(directory.glob("*-s*.json")):
        result = json.loads(path.read_text())
        if result.get("mode") == "measure" and not result.get("dry"):
            results.append(result)
    return results


def cells(results: list[dict]) -> dict:
    """{(shape, level): {setup: [summary per server]}}; only cells a server finished."""
    table: dict = {}
    for result in results:
        for cell in result.get("cells") or []:
            summary = dict(cell["summary"], server_index=result.get("server_index"), gpu=cell.get("gpu"))
            table.setdefault((cell["shape"], cell["level"]), {}).setdefault(result["setup"]["id"], []).append(summary)
    return table


def stat(summaries: list[dict], metric: str) -> dict | None:
    values = [summary[metric] for summary in summaries if summary.get(metric) is not None]
    if not values:
        return None
    return {"median": statistics.median(values), "min": min(values), "max": max(values), "servers": len(values)}


def compare(best: dict, base: dict) -> dict:
    """Gain of best over base on a higher-is-better metric, and whether it is clear."""
    gain = best["median"] / base["median"] - 1
    return {"gain": round(gain, 4), "clear": best["min"] > base["max"] if gain > 0 else base["min"] > best["max"] if gain < 0 else False}


def answer_questions(by_setup: dict) -> dict:
    """The two questions for one cell, on server output tokens per second."""
    stats = {setup: stat(summaries, THROUGHPUT) for setup, summaries in by_setup.items()}
    stats = {setup: value for setup, value in stats.items() if value}
    one, two = stats.get("vllm-publisher"), stats.get("vllm-publisher-mtp")
    if not stats or one is None:
        return {"unknown": "no result for the publisher's command"}
    best_id = max(stats, key=lambda setup: stats[setup]["median"])
    answer = {"best": best_id, "best_tokens_per_second": stats[best_id]["median"], "servers": {setup: value["servers"] for setup, value in stats.items()},
              "over_publisher_command": dict(compare(stats[best_id], one), baseline_tokens_per_second=one["median"])}
    if two is None:
        answer["over_best_documented"] = {"unknown": "no result for the publisher's command with speculation"}
    else:
        documented_id = "vllm-publisher-mtp" if two["median"] >= one["median"] else "vllm-publisher"
        documented = stats[documented_id]
        answer["over_best_documented"] = dict(compare(stats[best_id], documented), baseline=documented_id, baseline_tokens_per_second=documented["median"])
    return answer


def first_difference(left: str, right: str) -> int:
    for position, (a, b) in enumerate(zip(left, right)):
        if a != b:
            return position
    return min(len(left), len(right))


def answer_comparison(results: list[dict]) -> dict:
    """Do answers at temperature 0 match: across servers of one setup, and between each
    speculation setup and the setup on the same engine without it."""
    answers: dict = {}  # setup -> shape -> prompt id -> [text per server]
    for result in results:
        for shape, items in (result.get("answers") or {}).items():
            for item in items:
                if item.get("ok"):
                    answers.setdefault(result["setup"]["id"], {}).setdefault(shape, {}).setdefault(item["id"], []).append(item["text"])
    out: dict = {"within_setup": {}, "pairs": {}}
    for setup_id, shapes in answers.items():
        prompts = [texts for shape in shapes.values() for texts in shape.values() if len(texts) >= 2]
        out["within_setup"][setup_id] = {"prompts": len(prompts), "identical_on_every_server": sum(1 for texts in prompts if len(set(texts)) == 1)}

    def pair(left_id: str, right_id: str) -> dict:
        total = same_all = pairs = same_pairs = 0
        examples = []
        for shape in setups.SHAPES:
            left, right = answers.get(left_id, {}).get(shape, {}), answers.get(right_id, {}).get(shape, {})
            for prompt_id in sorted(set(left) & set(right)):
                total += 1
                combos = [(a, b) for a in left[prompt_id] for b in right[prompt_id]]
                pairs += len(combos)
                same_pairs += sum(1 for a, b in combos if a == b)
                if all(a == b for a, b in combos):
                    same_all += 1
                elif len(examples) < 5:
                    a, b = next((a, b) for a, b in combos if a != b)
                    at = first_difference(a, b)
                    examples.append({"prompt": prompt_id[:80], "shape": shape, "first_difference_at_character": at,
                                     left_id: a[max(0, at - 60):at + 60], right_id: b[max(0, at - 60):at + 60]})
        return {"prompts": total, "identical_on_every_server_pair": same_all, "server_pairs": pairs, "identical_server_pairs": same_pairs, "examples": examples}

    for setup in setups.SETUPS.values():
        if setup.answers_must_match:
            out["pairs"][f"{setup.id} vs {setup.answers_must_match}"] = pair(setup.id, setup.answers_must_match)
    out["pairs"]["sglang-fp8 vs vllm-publisher (two engines, for information)"] = pair("sglang-fp8", "vllm-publisher")
    return out


def speculation_note(summaries: list[dict]) -> str:
    notes = []
    for summary in summaries:
        spec = summary.get("speculation") or {}
        if spec.get("accepted_per_draft") is not None:
            notes.append(f"{spec['accepted_per_draft']:.2f} accepted per draft ({100 * (spec.get('accepted_share_of_drafted') or 0):.0f}% of drafted)")
        elif spec.get("accept_length_gauge") is not None:
            notes.append(f"accept length {spec['accept_length_gauge']:.2f}")
    return "; ".join(notes) if notes else "no counters"


def number(value: float | None, digits: int = 0) -> str:
    return "unknown" if value is None else f"{value:,.{digits}f}"


def render(table: dict, questions: dict, comparison: dict) -> str:
    lines = []
    for shape in setups.SHAPES:
        for level in setups.LEVELS:
            by_setup = table.get((shape, level), {})
            lines += [f"### {shape} prompts, {level} requests at once", "",
                      "| Setup | Servers | " + " | ".join(title for _, title, _ in METRICS) + " | Errors | Speculation |",
                      "|---|---:|" + "---:|" * len(METRICS) + "---:|---|"]
            for setup_id in setups.ORDER:
                summaries = by_setup.get(setup_id, [])
                row = [f"{setups.SETUPS[setup_id].number}. {setup_id}", str(len(summaries))]
                for metric, _, _ in METRICS:
                    value = stat(summaries, metric)
                    digits = 2 if metric == "inter_token_p95_ms" else 0
                    row.append("unknown" if value is None else f"{number(value['median'], digits)} ({number(value['min'], digits)} to {number(value['max'], digits)})")
                row.append(str(sum(summary.get("errors", 0) for summary in summaries)) if summaries else "unknown")
                row.append(speculation_note(summaries) if setups.SETUPS[setup_id].speculation else "off")
                lines.append("| " + " | ".join(row) + " |")
            answer = questions.get(f"{shape}/{level}", {})
            if "unknown" in answer:
                lines += ["", f"Answers: unknown ({answer['unknown']})."]
            else:
                first, second = answer["over_publisher_command"], answer["over_best_documented"]
                clear = lambda item: "clear of the spread between servers" if item["clear"] else "inside the spread between servers"  # noqa: E731
                lines += ["", f"Best: {answer['best']} at {number(answer['best_tokens_per_second'])} output tok/s. "
                          f"Over the publisher's command: {100 * first['gain']:+.1f}% ({clear(first)}). "
                          + ("Over the better of setups 1 and 2: unknown." if "unknown" in second else
                             f"Over the better of setups 1 and 2 ({second['baseline']}): {100 * second['gain']:+.1f}% ({clear(second)}).")]
            lines.append("")
    lines += ["### Answers at temperature 0", ""]
    for setup_id, value in comparison["within_setup"].items():
        lines.append(f"- {setup_id}: {value['identical_on_every_server']} of {value['prompts']} prompts gave the same text on every server.")
    for name, value in comparison["pairs"].items():
        lines.append(f"- {name}: {value['identical_on_every_server_pair']} of {value['prompts']} prompts identical on every pair of servers "
                     f"({value['identical_server_pairs']} of {value['server_pairs']} server pairs).")
    return "\n".join(lines) + "\n"


def build(directory: Path) -> tuple[dict, str]:
    results = load(directory)
    table = cells(results)
    questions = {f"{shape}/{level}": answer_questions(table.get((shape, level), {})) for shape in setups.SHAPES for level in setups.LEVELS}
    comparison = answer_comparison(results)
    servers = [{"setup": result["setup"]["id"], "server_index": result.get("server_index"), "error": result.get("error"), "stopped_early": result.get("stopped_early"),
                "cells": len(result.get("cells") or []), "startup_seconds": result.get("startup_seconds"), "container_seconds": result.get("container_seconds"),
                "gpu": (result.get("facts") or {}).get("name"), "gpu_uuid": (result.get("facts") or {}).get("uuid"), "driver": (result.get("facts") or {}).get("driver_version"),
                "region": (result.get("facts") or {}).get("modal_region")} for result in results]
    summary = {"schema": "infercrane.fast-track-map-summary/v1", "source": str(directory), "servers": servers,
               "cells": {f"{shape}/{level}": {setup_id: {metric: stat(summaries, metric) for metric, _, _ in METRICS}
                                              for setup_id, summaries in by_setup.items()} for (shape, level), by_setup in sorted(table.items())},
               "questions": questions, "answers": comparison}
    return summary, render(table, questions, comparison)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("results", type=Path)
    parser.add_argument("--out", type=Path)
    arguments = parser.parse_args()
    summary, text = build(arguments.results)
    target = arguments.out or arguments.results
    target.mkdir(parents=True, exist_ok=True)
    (target / "summary.json").write_text(json.dumps(summary, indent=1) + "\n")
    (target / "tables.md").write_text(text)
    print(text)
