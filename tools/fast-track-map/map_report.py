"""Turns the per-server results of the map on H100 into its tables and answers.

    python3 tools/fast-track-map/map_report.py RESULTS_DIR [RESULTS_DIR ...] [--out DIR]

It applies rules-h100-map-2026-11-23.md and nothing else. Several folders are read as one
run (part A, part B, a rerun); a server found twice counts once, from the last folder named.
The per-server files of the task set hold every answer's text; summary.json keeps the
scores and not the texts.
"""

from __future__ import annotations

import argparse
import json
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import quality  # noqa: E402
import report  # noqa: E402
import setups  # noqa: E402

PLAN = setups.H100_PLAN
THROUGHPUT = "output_tokens_per_second"
# Modal list prices read on 2026-11-23: H100, 8 cores, 48 GiB.
USD_PER_HOUR = 3.9492 + 8 * 0.0000131 * 3600 + 48 * 0.00000222 * 3600
MIN_REQUESTS = {"p50": 10, "p95": 20}
NOT_STEADY = 0.10
LOAD_GENERATOR_LIMIT, CORES_EXHAUSTED = 0.8, 7.5
PERCENTILES = (("request_speed_p50_tokens_per_second", "p50"), ("ttft_p50_ms", "p50"), ("ttft_p95_ms", "p95"), ("inter_token_p95_ms", "p95"))
COMPARED = tuple(cell.key for cell in PLAN.cells if not cell.thinking)  # the eleven cells with reasoning off
BRIDGE = next(cell.key for cell in PLAN.cells if cell.thinking)


def load(directories: list[Path]) -> list[dict]:
    """Measured servers of the map; a server named in two folders is taken from the later one."""
    found: dict = {}
    for directory in directories:
        for path in sorted(directory.glob("*-s*.json")):
            result = json.loads(path.read_text())
            if result.get("mode") == "measure" and not result.get("dry") and result.get("plan") == PLAN.id:
                found[(result["setup"]["id"], result.get("server_index"))] = result
    return [found[key] for key in sorted(found, key=lambda key: (setups.SETUPS[key[0]].number, key[1]))]


def order(results: list[dict]) -> list[str]:
    return sorted({result["setup"]["id"] for result in results}, key=lambda name: setups.SETUPS[name].number)


def known(summary: dict, metric: str, need: str) -> float | None:
    """A percentile over requests, or None when too few requests stand behind it or some
    were left unfinished after the window."""
    if summary.get("requests_ok", 0) < MIN_REQUESTS[need] or summary.get("unfinished_after_cooldown"):
        return None
    return summary.get(metric)


def marks(cell: dict) -> list[str]:
    """What the rules ask to be said about one server's cell."""
    summary, cpu, said = cell["summary"], cell.get("cpu") or {}, []
    thirds = summary.get("output_tokens_per_second_by_third") or []
    if thirds and sum(thirds) > 0 and (max(thirds) - min(thirds)) / (sum(thirds) / len(thirds)) > NOT_STEADY:
        said.append("not steady")
    if (cpu.get("load_generator_cores_mean") or 0) > LOAD_GENERATOR_LIMIT:
        said.append("the load generator may be the limit")
    if (cpu.get("container_busy_cores_mean") or 0) > CORES_EXHAUSTED:
        said.append("at the reserved cores")
    if summary.get("prompts_wrapped"):
        said.append("prompts used twice")
    if summary.get("errors"):
        said.append(f"{summary['errors']} errors")
    if summary.get("unfinished_after_cooldown"):
        said.append(f"{summary['unfinished_after_cooldown']} requests unfinished after the window")
    return said


def table(results: list[dict]) -> dict:
    """{cell key: {setup: [one entry per server]}}, an entry being the cell's summary with
    its percentiles made unknown where the rules say so, its readings and its marks."""
    cells: dict = {}
    for result in results:
        for cell in result.get("cells") or []:
            summary = dict(cell["summary"])
            for metric, need in PERCENTILES:
                summary[metric] = known(cell["summary"], metric, need)
            cpu, gpu = cell.get("cpu") or {}, cell.get("gpu") or {}
            busiest = (cpu.get("busiest_threads") or [{}])[0]
            entry = dict(summary, server_index=result.get("server_index"), marks=marks(cell),
                         server_cores=cpu.get("server_cores_mean"), busiest_thread=busiest.get("share_of_one_core"), busiest_thread_name=busiest.get("name"),
                         load_generator_cores=cpu.get("load_generator_cores_mean"), gpu_utilization=gpu.get("utilization_pct_mean"),
                         reused_share=(cell["summary"].get("prefix_cache") or {}).get("reused_share"),
                         evicted=(cell["summary"].get("evictions") or {}).get("total") if (cell["summary"].get("evictions") or {}).get("counters_found") else None,
                         kv_cache_use_max=((cell["summary"].get("gauges") or {}).get("kv_cache_use") or {}).get("max"),
                         state_cache_use_max=((cell["summary"].get("gauges") or {}).get("state_cache_use") or {}).get("max"),
                         requests_running_mean=((cell["summary"].get("gauges") or {}).get("requests_running") or {}).get("mean"),
                         requests_waiting_mean=((cell["summary"].get("gauges") or {}).get("requests_waiting") or {}).get("mean"),
                         accepted_per_draft=(cell["summary"].get("speculation") or {}).get("accepted_per_draft"),
                         accept_length=(cell["summary"].get("speculation") or {}).get("accept_length_gauge"))
            cells.setdefault(cell["key"], {}).setdefault(result["setup"]["id"], []).append(entry)
    return cells


def usable(entries: list[dict]) -> list[dict]:
    """Servers whose cell delivered tokens."""
    return [entry for entry in entries if entry.get(THROUGHPUT)]


def medians(cells: dict, key: str) -> dict:
    """{setup: stat of output tokens per second} for one cell."""
    stats = {setup: report.stat(usable(entries), THROUGHPUT) for setup, entries in cells.get(key, {}).items()}
    return {setup: value for setup, value in stats.items() if value}


def cost_per_million(tokens_per_second: float | None) -> float | None:
    return round(USD_PER_HOUR / (tokens_per_second * 3600) * 1e6, 3) if tokens_per_second else None


def question_one(cells: dict) -> dict:
    """Per cell: the best setup, the documented option's distance to it, and the better of
    the two draft lengths."""
    documented, short_draft = PLAN.setups[1], PLAN.setups[2]
    answers = {}
    for key in COMPARED:
        stats = medians(cells, key)
        if not stats:
            answers[key] = {"unknown": "no setup delivered tokens in this cell"}
            continue
        best = max(stats, key=lambda setup: stats[setup]["median"])
        answer = {"best": best, "best_tokens_per_second": stats[best]["median"], "servers": {setup: value["servers"] for setup, value in stats.items()}}
        if documented not in stats:
            answer["documented_option"] = {"unknown": "no result for setup 2"}
        elif best == documented:
            runner_up = max((setup for setup in stats if setup != documented), key=lambda setup: stats[setup]["median"], default=None)
            answer["documented_option"] = {"is_best": True, "runner_up": runner_up,
                                           **(report.compare(stats[documented], stats[runner_up]) if runner_up else {})}
        else:
            answer["documented_option"] = {"is_best": False, "tokens_per_second": stats[documented]["median"], **report.compare(stats[best], stats[documented])}
        both = [setup for setup in (documented, short_draft) if setup in stats]
        if len(both) == 2:
            longer, shorter = stats[documented], stats[short_draft]
            better = documented if longer["median"] >= shorter["median"] else short_draft
            answer["draft_lengths"] = {"better": better, "three_over_one": report.compare(longer, shorter)}
        answers[key] = answer
    return answers


def shortfalls(cells: dict, competing: list[str]) -> dict:
    """{setup: {cell: 1 - value / best of the competing setups}}; 1 where a setup has no value."""
    out: dict = {setup: {} for setup in competing}
    for key in COMPARED:
        stats = {setup: value for setup, value in medians(cells, key).items() if setup in competing}
        if not stats:
            continue
        best = max(value["median"] for value in stats.values())
        for setup in competing:
            out[setup][key] = round(1 - stats[setup]["median"] / best, 4) if setup in stats else 1.0
    return out


def fixed_price(cells: dict, measured: list[str]) -> dict:
    """The two numbers of "the price of a fixed setup"."""
    def describe(short: dict) -> dict:
        if not short:
            return {"unknown": "no cell"}
        worst = max(short, key=lambda key: short[key])
        kinds = {kind: round(sum(value for key, value in short.items() if key.startswith(kind + "/")) / max(1, sum(1 for key in short if key.startswith(kind + "/"))), 4)
                 for kind in setups.MAP_KINDS if any(key.startswith(kind + "/") for key in short)}
        return {"mean_shortfall": round(sum(short.values()) / len(short), 4), "largest_shortfall": short[worst], "largest_in": worst, "cells": len(short),
                "by_kind": kinds, "by_cell": short}

    everything = {setup: describe(short) for setup, short in shortfalls(cells, measured).items()}
    ranked = [setup for setup in measured if "mean_shortfall" in everything[setup]]
    single = min(ranked, key=lambda setup: everything[setup]["mean_shortfall"]) if ranked else None
    documented = [setup for setup in PLAN.setups[:2] if setup in measured]
    return {"one_setup_for_everything": {"best_single_setup": single, **(everything[single] if single else {}), "every_setup": everything},
            "wrong_documented_option": {setup: describe(short) for setup, short in shortfalls(cells, documented).items()} if len(documented) == 2
            else {"unknown": "setups 1 and 2 are not both measured"}}


def bridge(cells: dict) -> dict:
    """The documented option's gain over the publisher's command at 32 short requests at
    once, with reasoning off and with it on."""
    one, two = PLAN.setups[0], PLAN.setups[1]
    out = {}
    for label, key in (("reasoning_off", "short/32"), ("reasoning_on", BRIDGE)):
        stats = medians(cells, key)
        out[label] = ({"cell": key, "setup_1": stats[one]["median"], "setup_2": stats[two]["median"], **report.compare(stats[two], stats[one])}
                      if one in stats and two in stats else {"cell": key, "unknown": "setups 1 and 2 are not both measured"})
    return out


def one_at_a_time(results: list[dict]) -> dict:
    """The 24 answers asked one at a time: identical within a setup, and against setup 1."""
    texts: dict = {}
    for result in results:
        for items in (result.get("answers") or {}).values():
            for item in items:
                if item.get("ok"):
                    texts.setdefault(result["setup"]["id"], {}).setdefault(item["id"], []).append(item["text"])
    out: dict = {"within_setup": {}, "against_setup_1": {}}
    base = texts.get(PLAN.baseline, {})
    for setup, prompts in texts.items():
        several = [answers for answers in prompts.values() if len(answers) > 1]
        out["within_setup"][setup] = {"prompts": len(several), "identical_on_every_server": sum(1 for answers in several if len(set(answers)) == 1)}
        if setup != PLAN.baseline and base:
            shared = sorted(set(prompts) & set(base))
            out["against_setup_1"][setup] = {"prompts": len(shared), "identical_on_every_server_pair": sum(
                1 for prompt in shared if all(a == b for a in prompts[prompt] for b in base[prompt]))}
    return out


def task_set(results: list[dict], items: list[dict]) -> dict:
    """Scores per setup, the paired comparison with setup 1, and the floor between setup 1's
    own servers."""
    servers: dict = {}
    for result in results:
        if (result.get("quality") or {}).get("items"):
            servers.setdefault(result["setup"]["id"], []).append((result.get("server_index"), result["quality"]))
    if not servers or not items:
        return {"unknown": "no server holds task answers" if items else "the task set's file was not given"}
    right = {setup: [quality.marks(items, run["items"]) for _, run in runs] for setup, runs in servers.items()}
    sources = sorted({item["source"] for item in items})

    def scores(setup: str) -> dict:
        per_server = [round(sum(server) / len(server), 5) for server in right[setup]]
        by_source = {source: round(sum(server[index] for server in right[setup] for index, item in enumerate(items) if item["source"] == source)
                                   / (len(right[setup]) * sum(1 for item in items if item["source"] == source)), 5) for source in sources}
        lines = [sum(quality.score(item, by_id.get(item["id"], {}).get("text") or "")["answer_line"] for item in items)
                 for by_id in ({answer["id"]: answer for answer in run["items"]} for _, run in servers[setup])]
        return {"servers": len(per_server), "score_per_server": per_server, "by_source": by_source, "answers_with_the_answer_line": lines,
                "failed_requests": [sum(1 for answer in run["items"] if not answer.get("ok")) for _, run in servers[setup]],
                "seconds": [run.get("seconds") for _, run in servers[setup]],
                "identical_between_own_servers": [quality.identical(servers[setup][a][1]["items"], servers[setup][b][1]["items"])
                                                  for a in range(len(servers[setup])) for b in range(a + 1, len(servers[setup]))]}

    out: dict = {"items": len(items), "margin": quality.MARGIN, "setups": {setup: scores(setup) for setup in servers}, "against_setup_1": {}}
    base = PLAN.baseline
    if base not in right:
        out["against_setup_1"] = {"unknown": "setup 1 has no task answers"}
        return out
    for setup in servers:
        if setup == base:
            continue
        by_index = dict(servers[base])
        out["against_setup_1"][setup] = dict(quality.paired(right[base], right[setup]),
                                             identical_answers_server_k_to_k=[quality.identical(by_index[index]["items"], run["items"])
                                                                              for index, run in servers[setup] if index in by_index])
    # The floor: setup 1's servers against each other, one pair at a time.
    out["floor_between_setup_1_servers"] = [dict(quality.paired([right[base][a]], [right[base][b]]), servers=[servers[base][a][0], servers[base][b][0]],
                                                 identical_answers=quality.identical(servers[base][a][1]["items"], servers[base][b][1]["items"]))
                                            for a in range(len(right[base])) for b in range(a + 1, len(right[base]))]
    return out


def build(directories: list[Path], task_items: list[dict] | None = None) -> dict:
    results = load(directories)
    cells, measured = table(results), order(results)
    numbers = {key: {setup: {"tokens_per_second": report.stat(usable(entries), THROUGHPUT),
                             "cost_per_million_output_tokens": cost_per_million((report.stat(usable(entries), THROUGHPUT) or {}).get("median")),
                             **{metric: report.stat(entries, metric) for metric, _ in PERCENTILES},
                             **{reading: report.stat(entries, reading) for reading in ("server_cores", "busiest_thread", "load_generator_cores", "gpu_utilization",
                                                                                     "reused_share", "evicted", "accepted_per_draft", "accept_length",
                                                                                     "kv_cache_use_max", "state_cache_use_max", "requests_running_mean",
                                                                                     "requests_waiting_mean",
                                                                                     "ttft_session_first_p50_ms", "ttft_session_later_p50_ms",
                                                                                     "completion_tokens_mean", "prompt_tokens_mean")},
                             "errors": sum(entry.get("errors", 0) for entry in entries), "servers": len(entries),
                             "marks": sorted({mark for entry in entries for mark in entry["marks"]})}
                     for setup, entries in by_setup.items()} for key, by_setup in cells.items()}
    servers = [{"setup": result["setup"]["id"], "server_index": result.get("server_index"), "run_id": result.get("run_id"), "error": result.get("error"),
                "stopped_early": result.get("stopped_early"), "cells": len(result.get("cells") or []), "task_answers": len((result.get("quality") or {}).get("items") or []),
                "startup_seconds": result.get("startup_seconds"), "container_seconds": result.get("container_seconds"),
                "gpu": (result.get("facts") or {}).get("name"), "driver": (result.get("facts") or {}).get("driver_version"),
                "other_driver": result.get("other_driver"), "refused_hosts": len(result.get("refused_hosts") or []),
                "kernel_cache_restored": (result.get("kernel_cache") or {}).get("restored"),
                "region": (result.get("facts") or {}).get("modal_region")} for result in results]
    return {"schema": "infercrane.fast-track-map-h100-summary/v1", "plan": PLAN.id, "sources": [str(directory) for directory in directories],
            "usd_per_hour": round(USD_PER_HOUR, 4), "servers": servers, "setups": measured, "cells": numbers, "question_1": question_one(cells),
            "fixed_setup": fixed_price(cells, measured), "bridge": bridge(cells), "one_at_a_time": one_at_a_time(results),
            "task_set": task_set(results, task_items or [])}


def render(summary: dict) -> str:
    """The tables in Markdown: one per cell, then the answers."""
    number = report.number
    lines = []
    for key in [cell.key for cell in PLAN.cells]:
        by_setup = summary["cells"].get(key, {})
        lines += [f"### {key}", "", "| Setup | Servers | Output tok/s | $ per million | Per request tok/s | TTFT p50 ms | TTFT p95 ms | Server cores | GPU % | Marks |",
                  "|---|---:|---:|---:|---:|---:|---:|---:|---:|---|"]
        for setup in summary["setups"]:
            row = by_setup.get(setup)
            if not row:
                continue
            spread = lambda value, digits=0: "unknown" if not value else f"{number(value['median'], digits)} ({number(value['min'], digits)} to {number(value['max'], digits)})"  # noqa: E731
            lines.append(f"| {setups.SETUPS[setup].number}. {setup} | {row['servers']} | {spread(row['tokens_per_second'])} | {number(row['cost_per_million_output_tokens'], 2)} | "
                         f"{spread(row['request_speed_p50_tokens_per_second'])} | {spread(row['ttft_p50_ms'])} | {spread(row['ttft_p95_ms'])} | "
                         f"{spread(row['server_cores'], 1)} | {spread(row['gpu_utilization'])} | {'; '.join(row['marks']) or '-'} |")
        answer = summary["question_1"].get(key)
        if answer and "unknown" not in answer:
            documented = answer["documented_option"]
            text = f"Best: {answer['best']} at {number(answer['best_tokens_per_second'])} output tok/s. "
            if documented.get("is_best"):
                text += "Setup 2 is the best" + (f", {100 * documented['gain']:+.1f}% over {documented['runner_up']} ({'clear' if documented['clear'] else 'inside the spread'})." if documented.get("runner_up") else ".")
            elif "unknown" not in documented:
                text += f"It is {100 * documented['gain']:+.1f}% over setup 2 ({'clear' if documented['clear'] else 'inside the spread between servers'})."
            lines += ["", text]
        lines.append("")
    fixed = summary["fixed_setup"]["one_setup_for_everything"]
    if fixed.get("best_single_setup"):
        lines += ["### The price of a fixed setup", "",
                  f"- Best single setup: {fixed['best_single_setup']}, mean shortfall {100 * fixed['mean_shortfall']:.1f}% over {fixed['cells']} cells, "
                  f"largest {100 * fixed['largest_shortfall']:.1f}% in {fixed['largest_in']}."]
        wrong = summary["fixed_setup"]["wrong_documented_option"]
        for setup, value in wrong.items():
            if isinstance(value, dict) and "mean_shortfall" in value:
                lines.append(f"- Always {setup}: mean shortfall {100 * value['mean_shortfall']:.1f}%, largest {100 * value['largest_shortfall']:.1f}% in {value['largest_in']}.")
        lines.append("")
    tasks = summary["task_set"]
    if "unknown" not in tasks:
        lines += ["### Task set", ""]
        for setup, value in tasks["setups"].items():
            lines.append(f"- {setup}: score per server {', '.join(f'{100 * score:.1f}%' for score in value['score_per_server'])}.")
        for setup, value in (tasks.get("against_setup_1") or {}).items():
            if "verdict" in value:
                lines.append(f"- {setup} against setup 1: {100 * value['difference']:+.2f} points (95% interval {100 * value['low']:+.2f} to {100 * value['high']:+.2f}): "
                             f"{value['verdict']}. Identical answers, server k to k: {value['identical_answers_server_k_to_k']} of {tasks['items']}.")
        lines.append("")
    return "\n".join(lines) + "\n"


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("results", type=Path, nargs="+")
    parser.add_argument("--out", type=Path)
    parser.add_argument("--tasks", type=Path, help="the task set's file (fast-track-quality-v1.json); without it the task set is not scored")
    arguments = parser.parse_args()
    items = json.loads(arguments.tasks.read_text())["items"] if arguments.tasks else None
    summary = build(arguments.results, items)
    target = arguments.out or arguments.results[-1]
    target.mkdir(parents=True, exist_ok=True)
    (target / "summary.json").write_text(json.dumps(summary, indent=1) + "\n")
    (target / "tables.md").write_text(render(summary))
    print(render(summary))
