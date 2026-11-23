"""Builds the prompt set every setup is measured with. Real text, open licences, fixed seed.

Two shapes:

- short: first-turn user messages of OpenAssistant oasst1 (Apache-2.0), as written.
- long: CNN/DailyMail news articles (Apache-2.0) joined until the message holds 3,900
  tokens by the model's own tokenizer, followed by one fixed task. With the chat template
  that is the Chutes trace's median input of about 3,900 tokens.

The selection functions take plain rows and a token counter, so the offline tests run them
without a tokenizer or a download. build() does the real work inside a CPU container on
Modal (fast_track.py, action build-prompts) and writes one JSON file to the run's volume;
its sha256 goes into prompts-manifest.json, and every GPU container checks the file against
it before it sends a request.
"""

from __future__ import annotations

import hashlib
import json
import random
from typing import Callable, Iterable, Iterator

SCHEMA = "infercrane.fast-track-prompts/v1"
SEED = 20261123
SOURCES = {
    "short": {"dataset": "OpenAssistant/oasst1", "revision": "fdf72ae0827c1cda404aff25b6603abec9e3399b",
              "file": "data/train-00000-of-00001-b42a775f407cee45.parquet", "licence": "Apache-2.0",
              "url": "https://huggingface.co/datasets/OpenAssistant/oasst1"},
    "long": {"dataset": "abisee/cnn_dailymail", "revision": "96df5e686bee6baa90b8bee7c28b81fa3fa6223d",
             "file": "3.0.0/train-00000-of-00003.parquet", "licence": "Apache-2.0",
             "url": "https://huggingface.co/datasets/abisee/cnn_dailymail"},
}
# Prompts per slice. A level never reuses a prompt, on any level of the same server, so
# neither engine's prefix cache can help; the sizes leave room for the fastest setup.
SLICES = {"short": {"answers": 24, "check": 64, "levels": {4: 800, 12: 1600, 32: 3000}},
          "long": {"answers": 24, "check": 48, "levels": {4: 600, 12: 1000, 32: 1500}}}
SHORT_TOKENS = (4, 400)
SHORT_MAX_TOXICITY = 0.1
LONG_TARGET_TOKENS = 3900
LONG_ARTICLE_CHARS = (1200, 12000)
# Below this many tokens of room, no further article is started.
LONG_MIN_TAIL_TOKENS = 120
LONG_TASK = ("Write a detailed briefing on the articles above for a reader who has not seen them. Cover every article: what happened, "
             "who is involved, the figures and dates that matter, and what remains open.")


def slice_total(shape: str) -> int:
    sizes = SLICES[shape]
    return sizes["answers"] + sizes["check"] + sum(sizes["levels"].values())


def short_candidates(rows: Iterable[dict], count: Callable[[str], int]) -> list[dict]:
    """First-turn human messages that passed review, are not toxic, and are not repeated."""
    kept, seen = [], set()
    for row in sorted(rows, key=lambda row: row["message_id"]):
        text = (row.get("text") or "").strip()
        toxicity = (row.get("detoxify") or {}).get("toxicity")
        if row.get("role") != "prompter" or row.get("parent_id") or row.get("deleted") or row.get("synthetic"):
            continue
        if row.get("review_result") is not True or toxicity is None or toxicity >= SHORT_MAX_TOXICITY:
            continue
        key = " ".join(text.lower().split())
        if not key or key in seen:
            continue
        tokens = count(text)
        if not SHORT_TOKENS[0] <= tokens <= SHORT_TOKENS[1]:
            continue
        seen.add(key)
        kept.append({"id": f"oasst1:{row['message_id']}", "lang": row.get("lang"), "content": text, "tokens": tokens})
    return kept


def long_prompt(articles: Iterator[tuple[str, str]], count: Callable[[str], int], trim: Callable[[str, int], str],
                target: int = LONG_TARGET_TOKENS) -> dict:
    """Joins whole articles and cuts the last one, so the message holds `target` tokens."""
    task = "\n\n" + LONG_TASK
    budget = target - count(task)
    blocks, ids, used = [], [], 0
    while budget - used >= LONG_MIN_TAIL_TOKENS:
        article_id, text = next(articles)
        block = f"Article {len(blocks) + 1}:\n{text.strip()}\n\n"
        tokens = count(block)
        if used + tokens > budget:
            block = trim(block, budget - used).rstrip() + "\n\n"
            tokens = count(block)
        blocks.append(block)
        ids.append(article_id)
        used += tokens
    content = "".join(blocks).rstrip() + task
    return {"id": "cnn_dailymail:" + "+".join(ids), "content": content, "tokens": count(content), "articles": len(ids)}


def long_articles(rows: Iterable[dict], seed: int) -> Iterator[tuple[str, str]]:
    usable = sorted((str(row["id"]), row["article"]) for row in rows
                    if row.get("article") and LONG_ARTICLE_CHARS[0] <= len(row["article"]) <= LONG_ARTICLE_CHARS[1])
    random.Random(seed).shuffle(usable)
    return iter(usable)


def lay_out(shape: str, prompts: list[dict]) -> dict:
    """Cuts one shape's prompts into its slices, in a fixed order."""
    sizes, position, block = SLICES[shape], 0, {"levels": {}}
    if len(prompts) < slice_total(shape):
        raise ValueError(f"{shape}: {len(prompts)} prompts, {slice_total(shape)} needed")
    for name in ("answers", "check"):
        block[name] = prompts[position:position + sizes[name]]
        position += sizes[name]
    for level, size in sizes["levels"].items():
        block["levels"][str(level)] = prompts[position:position + size]
        position += size
    return block


def assemble(short_rows: Iterable[dict], long_rows: Iterable[dict], count: Callable[[str], int], trim: Callable[[str, int], str],
             seed: int = SEED) -> tuple[dict, dict]:
    """The prompt set and facts about it, from the two datasets' rows."""
    pool = short_candidates(short_rows, count)
    random.Random(seed).shuffle(pool)
    short = pool[:slice_total("short")]
    articles = long_articles(long_rows, seed + 1)
    long = [long_prompt(articles, count, trim) for _ in range(slice_total("long"))]
    document = {"schema": SCHEMA, "seed": seed, "sources": SOURCES, "long_task": LONG_TASK,
                "shapes": {"short": lay_out("short", short), "long": lay_out("long", long)}}
    languages: dict = {}
    for prompt in short:
        languages[prompt["lang"]] = languages.get(prompt["lang"], 0) + 1
    facts = {"short": {"candidates": len(pool), "used": len(short), "content_tokens": spread([prompt["tokens"] for prompt in short]),
                       "languages": dict(sorted(languages.items(), key=lambda item: -item[1]))},
             "long": {"used": len(long), "content_tokens": spread([prompt["tokens"] for prompt in long]),
                      "articles_per_prompt": spread([prompt["articles"] for prompt in long]), "articles_used": sum(prompt["articles"] for prompt in long)}}
    return document, facts


def spread(values: list[int]) -> dict:
    ordered = sorted(values)
    return {"min": ordered[0], "p50": ordered[len(ordered) // 2], "max": ordered[-1], "mean": round(sum(ordered) / len(ordered), 1)}


def serialize(document: dict) -> bytes:
    """One fixed byte form, so the same inputs always give the same sha256."""
    return json.dumps(document, ensure_ascii=False, sort_keys=True, separators=(",", ":")).encode()


def file_sha256(path: str) -> str:
    digest = hashlib.sha256()
    with open(path, "rb") as handle:
        for chunk in iter(lambda: handle.read(1 << 20), b""):
            digest.update(chunk)
    return digest.hexdigest()


def build(tokenizer_json: str, out_path: str, model: dict) -> dict:
    """Runs in the builder container: downloads the two pinned files, builds, writes."""
    import importlib.metadata
    import os

    import pyarrow.parquet as parquet
    from huggingface_hub import hf_hub_download
    from tokenizers import Tokenizer

    tokenizer = Tokenizer.from_file(tokenizer_json)

    def count(text: str) -> int:
        return len(tokenizer.encode(text, add_special_tokens=False).ids)

    def trim(text: str, tokens: int) -> str:
        return tokenizer.decode(tokenizer.encode(text, add_special_tokens=False).ids[:max(0, tokens)]).rstrip("�")

    sources, rows = {}, {}
    for shape, columns in (("short", ["message_id", "parent_id", "text", "role", "lang", "review_result", "deleted", "synthetic", "detoxify"]),
                           ("long", ["id", "article"])):
        source = SOURCES[shape]
        path = hf_hub_download(source["dataset"], source["file"], repo_type="dataset", revision=source["revision"])
        sources[shape] = dict(source, file_sha256=file_sha256(path), file_bytes=os.path.getsize(path))
        rows[shape] = parquet.read_table(path, columns=columns).to_pylist()
    document, facts = assemble(rows["short"], rows["long"], count, trim)
    data = serialize(document)
    os.makedirs(os.path.dirname(out_path), exist_ok=True)
    with open(out_path, "wb") as handle:
        handle.write(data)
    first = {shape: {name: [prompt["id"][:80] for prompt in block[name][:2]] for name in ("answers", "check")}
             for shape, block in document["shapes"].items()}
    return {"schema": "infercrane.fast-track-prompts-manifest/v1", "file": out_path, "sha256": hashlib.sha256(data).hexdigest(), "bytes": len(data),
            "seed": SEED, "sources": sources, "slices": SLICES, "long_task": LONG_TASK, "long_target_tokens": LONG_TARGET_TOKENS,
            "tokenizer": dict(model, tokenizer_json_sha256=file_sha256(tokenizer_json), tokenizers_version=importlib.metadata.version("tokenizers")),
            "facts": facts, "first_ids": first}
