"""Packs a measured run into one evidence file.

    python3 tools/fast-track-map/evidence.py RESULTS_DIR --out FILE [--billed-usd 28.10] [--billing-source TEXT] [--rules-commit SHA]
        [--failed-because TEXT]

The file holds what ran (model, images, commands, prompt set), every server's machine and
per-level numbers, and what report.py makes of them. Request rows and answer texts stay in
the per-server result files; an answer is kept here as the sha256 of its text. A failed
attempt that a rerun replaced belongs in RESULTS_DIR/failed-attempts and is listed, not
counted.
"""

from __future__ import annotations

import argparse
import hashlib
import json
import sys
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
import report  # noqa: E402
import setups  # noqa: E402

FAILED = "failed-attempts"


def server(result: dict) -> dict:
    return {"setup": result["setup"]["id"], "server_index": result.get("server_index"), "run_id": result.get("run_id"), "started_at": result.get("started_at"),
            "call": result.get("call"), "machine": result.get("facts"), "executed": result.get("executed"), "startup_seconds": result.get("startup_seconds"),
            "container_seconds": result.get("container_seconds"), "error": result.get("error"), "stopped_early": result.get("stopped_early"),
            "prompts_sha256": (result.get("prompts") or {}).get("sha256"), "gdn_precision_patch_applied": bool(result.get("gdn_precision_patch")),
            "levels": [{"shape": cell["shape"], "level": cell["level"], "gpu": cell.get("gpu"), **cell["summary"]} for cell in result.get("cells") or []],
            "answers_sha256": {shape: [item.get("sha256") if item.get("ok") else None for item in items] for shape, items in (result.get("answers") or {}).items()}}


def attempts(directory: Path) -> list[dict]:
    """Every result file in a folder, whatever became of the server."""
    return [json.loads(path.read_text()) for path in sorted(directory.glob("*-s*.json"))] if directory.is_dir() else []


def build(directory: Path, billed_usd: float | None = None, billing_source: str = "", rules_commit: str = "", failed_because: str = "") -> dict:
    results = report.load(directory)
    summary, _ = report.build(directory)
    rules = sorted(HERE.glob("rules-*.md"))[-1]
    manifest = json.loads((HERE / "prompts-manifest.json").read_text())
    used = {result["setup"]["id"]: result["setup"] for result in results}
    return {"schema": "infercrane.fast-track-map-evidence/v1",
            "run_ids": sorted({result.get("run_id") for result in results if result.get("run_id")}),
            "rules": {"file": f"tools/fast-track-map/{rules.name}", "sha256": hashlib.sha256(rules.read_bytes()).hexdigest(), "commit": rules_commit or None},
            "model": {"id": setups.MODEL_ID, "revision": setups.MODEL_REVISION},
            "prompts": {"sha256": manifest.get("sha256"), "sources": manifest.get("sources")},
            "traffic": {"levels": list(setups.LEVELS), "shapes": list(setups.SHAPES), "max_tokens": setups.MAX_TOKENS, "warmup_seconds": setups.WARMUP_SECONDS,
                        "window_seconds": setups.WINDOW_SECONDS, "servers_per_setup": setups.SERVERS_PER_SETUP},
            "setups": {setup_id: {key: used[setup_id].get(key) for key in ("number", "label", "engine", "engine_version", "image", "command", "env", "speculation")}
                       for setup_id in setups.ORDER if setup_id in used},
            "servers": [server(result) for result in results],
            "failed_attempts": [server(result) for result in attempts(directory / FAILED)], "failed_because": failed_because or None,
            "cells": summary["cells"], "questions": summary["questions"], "answers": summary["answers"],
            "billed_usd": billed_usd, "billing_source": billing_source or None}


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("results", type=Path)
    parser.add_argument("--out", type=Path, required=True)
    parser.add_argument("--billed-usd", type=float)
    parser.add_argument("--billing-source", default="")
    parser.add_argument("--rules-commit", default="")
    parser.add_argument("--failed-because", default="", help="why the attempts in failed-attempts ended, in words")
    arguments = parser.parse_args()
    evidence = build(arguments.results, arguments.billed_usd, arguments.billing_source, arguments.rules_commit, arguments.failed_because)
    arguments.out.write_text(json.dumps(evidence, indent=1, ensure_ascii=False) + "\n")
    print(f"{arguments.out}: {len(evidence['servers'])} servers, {len(evidence['failed_attempts'])} failed attempts kept")
