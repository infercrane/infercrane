"""Builds prompt set v2 and the task set for the map on H100. Real text, open licences, fixed seed.

Prompt set v2 adds what the map needs beyond prompt set v1 (prompts.py):

- prefix: sessions the way document chat and agents send them. A session is one context of
  whole news articles (CNN/DailyMail, Apache-2.0) and eight different questions about it.
  Every request repeats its session's context word for word and ends in one question, so
  seven of a session's eight requests can reuse a prefix of about 3,800 tokens if the engine
  keeps it. A request is about 3,900 tokens, the public trace's median input.
- output: one news article and a fixed task that asks for a long piece. Each request carries
  its own answer limit, between 826 and 1,928 tokens and 1,377 on average (the public
  trace's p95 output), so the answers of one level do not all end at the same moment.
- short, 128 at once: first-turn user messages of OpenAssistant oasst1 and oasst2
  (Apache-2.0) that prompt set v1 does not use.

The task set is 500 GSM8K test problems and 500 MMLU test questions (both MIT), each with a
fixed instruction that ends the answer in a line the scorer reads (quality.py).

The selection functions take plain rows and a token counter, so the offline tests run them
without a tokenizer or a download. build() does the real work inside a CPU container on
Modal (fast_track.py, action build-prompts-v2); the files' sha256 go into
prompts-v2-manifest.json, and every GPU container checks its files against it.
"""

from __future__ import annotations

import hashlib
import json
import random
from typing import Callable, Iterable, Iterator

import prompts

SCHEMA = "infercrane.fast-track-prompts/v2"
QUALITY_SCHEMA = "infercrane.fast-track-quality/v1"
SEED = prompts.SEED + 2  # v1 used SEED and SEED + 1
SOURCES = {
    "articles": {"dataset": "abisee/cnn_dailymail", "revision": "96df5e686bee6baa90b8bee7c28b81fa3fa6223d",
                 "file": "3.0.0/train-00001-of-00003.parquet", "licence": "Apache-2.0", "url": "https://huggingface.co/datasets/abisee/cnn_dailymail",
                 "note": "prompt set v1 took its articles from train-00000-of-00003, so no article is in both sets"},
    "oasst1": dict(prompts.SOURCES["short"]),
    "oasst2": {"dataset": "OpenAssistant/oasst2", "revision": "179dd21fc55192153d94adb0e0ce8f69e222bf75",
               "file": "data/train-00000-of-00001-88ba0162028a73fc.parquet", "licence": "Apache-2.0",
               "url": "https://huggingface.co/datasets/OpenAssistant/oasst2"},
    "gsm8k": {"dataset": "openai/gsm8k", "revision": "740312add88f781978c0658806c59bc2815b9866", "file": "main/test-00000-of-00001.parquet",
              "licence": "MIT", "url": "https://huggingface.co/datasets/openai/gsm8k"},
    "mmlu": {"dataset": "cais/mmlu", "revision": "c30699e8356da336a370243923dbaf21066bb9fe", "file": "all/test-00000-of-00001.parquet",
             "licence": "MIT", "url": "https://huggingface.co/datasets/cais/mmlu"},
}
# Sessions and prompts per slice. A level never reuses a session or a prompt, on any level
# of the same server; the sizes leave room for the fastest setup.
SLICES = {"prefix": {"check": 16, "levels": {4: 80, 32: 300, 128: 560}},
          "output": {"check": 32, "levels": {4: 160, 32: 600, 128: 1500}},
          "short": {"levels": {128: 5000}}}
SHORT_128_MINIMUM = 3600

PREFIX_CONTEXT_TOKENS = 3840
PREFIX_QUESTIONS = 8
PREFIX_ANSWER_TOKENS = 295  # the public trace's median output, as in prompt set v1
PREFIX_CAPS = tuple(round(PREFIX_ANSWER_TOKENS * share) for share in (0.6, 0.8, 1.0, 1.2, 1.4))
QUESTIONS = (
    "Summarise article {n} in three sentences.",
    "List every person named in article {n} and say in one line who each of them is.",
    "What are the most important figures and dates in article {n}? Explain what each one refers to.",
    "Write a headline and a two-sentence teaser for article {n}.",
    "Which of the articles above would still matter to a reader in ten years, and why?",
    "Explain the background a reader needs in order to understand article {n}.",
    "What questions does article {n} leave open? List them and say why each one matters.",
    "Rewrite the opening of article {n} for a ten-year-old reader.",
    "Compare article {a} with article {b}: what do they have in common and where do they differ?",
    "Write a short briefing on all the articles above for someone who has not read them.",
    "Who is affected by the events in article {n}, and how?",
    "Give a timeline of the events described in article {n}.",
    "Quote the three sentences of article {n} that carry the most information, and explain your choice.",
    "What would be a fair objection to the way article {n} presents its subject?",
    "Describe the tone of article {n} and give two examples from the text.",
    "Draft three follow-up questions a reporter should ask about article {n}.",
)

OUTPUT_ANSWER_TOKENS = 1377  # the public trace's p95 output
OUTPUT_CAPS = tuple(round(OUTPUT_ANSWER_TOKENS * share) for share in (0.6, 0.7, 0.8, 0.9, 1.0, 1.1, 1.2, 1.3, 1.4))
OUTPUT_ARTICLE_TOKENS = 900
OUTPUT_TASK = ("Write a long feature article based on the news story above, for a general reader. Give the background, explain what led to "
               "the events, describe who is affected and how, and say what could happen next. Write at least 2,000 words.")

QUALITY_ITEMS = {"gsm8k": 500, "mmlu": 500}
GSM8K_INSTRUCTION = ("Solve this problem. Show your working, then give the final answer on the last line in the form \"Answer: <number>\".")
MMLU_INSTRUCTION = ("Answer this multiple-choice question. Explain your reasoning briefly, then give the final answer on the last line in the "
                    "form \"Answer: <letter>\".")
# Room for the working and the answer line. With 512 and 384, the serving checks cut 12 of
# 32 answers before their answer line.
QUALITY_MAX_TOKENS = {"gsm8k": 1024, "mmlu": 1024}
LETTERS = "ABCD"


def context(articles: Iterator[tuple[str, str]], count: Callable[[str], int], trim: Callable[[str, int], str],
            target: int = PREFIX_CONTEXT_TOKENS) -> dict:
    """Whole articles joined, the last one cut, so the context holds `target` tokens."""
    blocks, ids, used = [], [], 0
    while target - used >= prompts.LONG_MIN_TAIL_TOKENS:
        article_id, text = next(articles)
        block = f"Article {len(blocks) + 1}:\n{text.strip()}\n\n"
        tokens = count(block)
        if used + tokens > target:
            block = trim(block, target - used).rstrip() + "\n\n"
            tokens = count(block)
        blocks.append(block)
        ids.append(article_id)
        used += tokens
    return {"ids": ids, "text": "".join(blocks).rstrip()}


def session(articles: Iterator[tuple[str, str]], count: Callable[[str], int], trim: Callable[[str, int], str], rng: random.Random,
            target: int = PREFIX_CONTEXT_TOKENS) -> dict:
    """One context and eight different questions about it. The request for a question is
    the context, a blank line and the question."""
    block = context(articles, count, trim, target)
    questions = []
    for template in rng.sample(QUESTIONS, PREFIX_QUESTIONS):
        one, other = (rng.sample(range(1, len(block["ids"]) + 1), 2) if len(block["ids"]) > 1 else (1, 1))
        text = template.format(n=one, a=min(one, other), b=max(one, other))
        questions.append({"text": text, "tokens": count(text), "max_tokens": rng.choice(PREFIX_CAPS)})
    return {"id": "cnn_dailymail:" + "+".join(block["ids"]), "context": block["text"], "context_tokens": count(block["text"]),
            "articles": len(block["ids"]), "questions": questions}


def output_prompt(article_id: str, text: str, count: Callable[[str], int], trim: Callable[[str, int], str], rng: random.Random) -> dict:
    body = text.strip()
    if count(body) > OUTPUT_ARTICLE_TOKENS:
        body = trim(body, OUTPUT_ARTICLE_TOKENS).rstrip()
    content = f"{body}\n\n{OUTPUT_TASK}"
    return {"id": f"cnn_dailymail:{article_id}", "content": content, "tokens": count(content), "max_tokens": rng.choice(OUTPUT_CAPS)}


def normal(text: str) -> str:
    return " ".join(text.lower().split())


def new_short_prompts(oasst1_rows: Iterable[dict], oasst2_rows: Iterable[dict], count: Callable[[str], int], used: Iterable[dict]) -> list[dict]:
    """First-turn messages under prompt set v1's filter that v1 does not hold: what oasst1
    has left, then what oasst2 adds."""
    taken_ids = {prompt["id"].split(":", 1)[1] for prompt in used}
    taken_texts = {normal(prompt["content"]) for prompt in used}
    kept = []
    for name, rows in (("oasst1", oasst1_rows), ("oasst2", oasst2_rows)):
        for prompt in prompts.short_candidates(rows, count):
            message_id, key = prompt["id"].split(":", 1)[1], normal(prompt["content"])
            if message_id in taken_ids or key in taken_texts:
                continue
            taken_ids.add(message_id)
            taken_texts.add(key)
            kept.append(dict(prompt, id=f"{name}:{message_id}"))
    return kept


def lay_out(kind: str, items: list[dict]) -> dict:
    sizes, position, block = SLICES[kind], 0, {"levels": {}}
    needed = sizes.get("check", 0) + sum(sizes["levels"].values())
    if len(items) < needed:
        raise ValueError(f"{kind}: {len(items)} items, {needed} needed")
    if "check" in sizes:
        block["check"] = items[:sizes["check"]]
        position = sizes["check"]
    for level, size in sizes["levels"].items():
        block["levels"][str(level)] = items[position:position + size]
        position += size
    return block


def assemble(article_rows: Iterable[dict], oasst1_rows: Iterable[dict], oasst2_rows: Iterable[dict], v1_short: Iterable[dict],
             count: Callable[[str], int], trim: Callable[[str, int], str], seed: int = SEED) -> tuple[dict, dict]:
    """Prompt set v2 and facts about it."""
    articles = prompts.long_articles(article_rows, seed)
    rng = random.Random(seed + 1)
    sessions = [session(articles, count, trim, rng) for _ in range(SLICES["prefix"]["check"] + sum(SLICES["prefix"]["levels"].values()))]
    outputs = [output_prompt(*next(articles), count, trim, rng) for _ in range(SLICES["output"]["check"] + sum(SLICES["output"]["levels"].values()))]
    pool = new_short_prompts(oasst1_rows, oasst2_rows, count, v1_short)
    random.Random(seed + 2).shuffle(pool)
    wanted = SLICES["short"]["levels"][128]
    if len(pool) < SHORT_128_MINIMUM:
        raise ValueError(f"short: {len(pool)} prompts that prompt set v1 does not use, {SHORT_128_MINIMUM} needed")
    short = pool[:wanted]
    document = {"schema": SCHEMA, "seed": seed, "sources": SOURCES, "output_task": OUTPUT_TASK,
                "request": {"prefix": "context, a blank line, one question; max_tokens from the question",
                            "output": "content; max_tokens from the prompt", "short": "content; max_tokens 295"},
                "kinds": {"prefix": lay_out("prefix", sessions), "output": lay_out("output", outputs), "short": {"levels": {"128": short}}}}
    languages: dict = {}
    for prompt in short:
        languages[prompt["lang"]] = languages.get(prompt["lang"], 0) + 1
    request_tokens = [item["context_tokens"] + 2 + question["tokens"] for item in sessions for question in item["questions"]]
    facts = {"prefix": {"sessions": len(sessions), "requests": len(request_tokens), "context_tokens": prompts.spread([item["context_tokens"] for item in sessions]),
                        "request_tokens_about": prompts.spread(request_tokens), "articles_per_session": prompts.spread([item["articles"] for item in sessions]),
                        "answer_limit": prompts.spread([question["max_tokens"] for item in sessions for question in item["questions"]])},
             "output": {"prompts": len(outputs), "content_tokens": prompts.spread([item["tokens"] for item in outputs]),
                        "answer_limit": prompts.spread([item["max_tokens"] for item in outputs])},
             "short": {"candidates_not_in_v1": len(pool), "used": len(short), "content_tokens": prompts.spread([prompt["tokens"] for prompt in short]),
                       "from": {name: sum(1 for prompt in short if prompt["id"].startswith(name + ":")) for name in ("oasst1", "oasst2")},
                       "languages": dict(sorted(languages.items(), key=lambda item: -item[1]))}}
    return document, facts


def gsm8k_item(index: int, row: dict) -> dict:
    gold = row["answer"].split("####")[-1].strip().replace(",", "")
    return {"id": f"gsm8k:test:{index}", "source": "gsm8k", "kind": "number", "gold": gold, "max_tokens": QUALITY_MAX_TOKENS["gsm8k"],
            "prompt": f"{GSM8K_INSTRUCTION}\n\n{row['question'].strip()}"}


def mmlu_item(index: int, row: dict) -> dict:
    choices = "\n".join(f"{letter}. {str(choice).strip()}" for letter, choice in zip(LETTERS, row["choices"]))
    return {"id": f"mmlu:test:{index}", "source": "mmlu", "kind": "letter", "gold": LETTERS[int(row["answer"])], "subject": row.get("subject"),
            "max_tokens": QUALITY_MAX_TOKENS["mmlu"], "prompt": f"{MMLU_INSTRUCTION}\n\n{row['question'].strip()}\n{choices}"}


def quality_set(gsm8k_rows: list[dict], mmlu_rows: list[dict], seed: int = SEED) -> tuple[dict, dict]:
    """A seeded sample of each source's test split, in a fixed mixed order."""
    picked = []
    for offset, (name, rows, make) in enumerate((("gsm8k", gsm8k_rows, gsm8k_item), ("mmlu", mmlu_rows, mmlu_item))):
        usable = [index for index, row in enumerate(rows) if name != "mmlu" or len(row["choices"]) == 4]
        if len(usable) < QUALITY_ITEMS[name]:
            raise ValueError(f"{name}: {len(usable)} usable rows, {QUALITY_ITEMS[name]} needed")
        chosen = sorted(random.Random(seed + 10 + offset).sample(usable, QUALITY_ITEMS[name]))
        picked += [make(index, rows[index]) for index in chosen]
    random.Random(seed + 20).shuffle(picked)
    subjects: dict = {}
    for item in picked:
        if item["source"] == "mmlu":
            subjects[item["subject"]] = subjects.get(item["subject"], 0) + 1
    document = {"schema": QUALITY_SCHEMA, "seed": seed, "sources": {name: SOURCES[name] for name in QUALITY_ITEMS},
                "instructions": {"gsm8k": GSM8K_INSTRUCTION, "mmlu": MMLU_INSTRUCTION}, "items": picked}
    facts = {"items": len(picked), "by_source": dict(QUALITY_ITEMS), "mmlu_subjects": len(subjects),
             "gold_letters": {letter: sum(1 for item in picked if item["gold"] == letter) for letter in LETTERS}}
    return document, facts


def build(tokenizer_json: str, v1_path: str, out_path: str, quality_path: str, model: dict) -> dict:
    """Runs in the builder container: downloads the pinned files, builds, writes both files."""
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

    wanted = {"articles": ["id", "article"], "gsm8k": ["question", "answer"], "mmlu": ["question", "subject", "choices", "answer"],
              "oasst1": ["message_id", "parent_id", "text", "role", "lang", "review_result", "deleted", "synthetic", "detoxify"]}
    wanted["oasst2"] = wanted["oasst1"]
    sources, rows = {}, {}
    for name, columns in wanted.items():
        source = SOURCES[name]
        path = hf_hub_download(source["dataset"], source["file"], repo_type="dataset", revision=source["revision"])
        sources[name] = dict(source, file_sha256=prompts.file_sha256(path), file_bytes=os.path.getsize(path))
        rows[name] = parquet.read_table(path, columns=columns).to_pylist()
    with open(v1_path, "rb") as handle:
        v1_bytes = handle.read()
    v1 = json.loads(v1_bytes)["shapes"]["short"]
    v1_short = [*v1["answers"], *v1["check"], *(prompt for level in v1["levels"].values() for prompt in level)]
    document, facts = assemble(rows["articles"], rows["oasst1"], rows["oasst2"], v1_short, count, trim)
    quality, quality_facts = quality_set(rows["gsm8k"], rows["mmlu"])
    written = {}
    for key, path, payload in (("prompts", out_path, document), ("quality", quality_path, quality)):
        data = prompts.serialize(payload)
        os.makedirs(os.path.dirname(path), exist_ok=True)
        with open(path, "wb") as handle:
            handle.write(data)
        written[key] = {"file": path, "sha256": hashlib.sha256(data).hexdigest(), "bytes": len(data)}
    return {"schema": "infercrane.fast-track-prompts-manifest/v2", "prompts": written["prompts"], "quality": written["quality"],
            "seed": SEED, "sources": sources, "slices": SLICES, "builds_on": {"file": v1_path, "sha256": hashlib.sha256(v1_bytes).hexdigest()},
            "prefix": {"context_tokens": PREFIX_CONTEXT_TOKENS, "questions_per_session": PREFIX_QUESTIONS, "answer_limits": list(PREFIX_CAPS), "questions": list(QUESTIONS)},
            "output": {"article_tokens_at_most": OUTPUT_ARTICLE_TOKENS, "answer_limits": list(OUTPUT_CAPS), "task": OUTPUT_TASK},
            "quality_items": dict(QUALITY_ITEMS, max_tokens=QUALITY_MAX_TOKENS),
            "tokenizer": dict(model, tokenizer_json_sha256=prompts.file_sha256(tokenizer_json), tokenizers_version=importlib.metadata.version("tokenizers")),
            "facts": dict(facts, quality=quality_facts)}
