"""Closed-loop load generator for an OpenAI-compatible server. Standard library only.

It runs in the same container as the server it measures, so no network and no laptop is
in the numbers, and it imports nothing from the engine's Python environment.

One level is a fixed number of workers. Each worker sends the next prompt of a fixed list as
soon as its previous answer ends, so exactly `concurrency` requests are in flight. The
workers run through a warm-up, then a measured window of fixed length, then keep the same
load until every request sent inside the window has ended (so the window never sees a
draining server). Arrival times of the stream's lines are recorded during the run and
parsed after it, to keep the client's own work out of the timings.

rules-2026-11-23.md defines each metric; summarize() is that definition in code.
"""

from __future__ import annotations

import hashlib
import http.client
import itertools
import json
import math
import threading
import time
import urllib.error
import urllib.request
from dataclasses import dataclass

# A request with fewer output tokens than this has too few intervals for a per-request
# speed or inter-token time; it still counts for throughput, TTFT and errors.
MIN_SPEED_TOKENS = 32


@dataclass(frozen=True)
class Target:
    host: str
    port: int
    model: str

    def url(self, path: str) -> str:
        return f"http://{self.host}:{self.port}{path}"


def chat_body(target: Target, content: str, max_tokens: int, stream: bool = True) -> dict:
    """The request every setup gets: one user message, temperature 0, thinking off."""
    body = {"model": target.model, "messages": [{"role": "user", "content": content}], "max_tokens": max_tokens, "temperature": 0,
            "stream": stream, "chat_template_kwargs": {"enable_thinking": False}}
    if stream:
        body["stream_options"] = {"include_usage": True}
    return body


def call(target: Target, path: str, body: dict | None = None, timeout: float = 120.0) -> tuple[int, str]:
    request = urllib.request.Request(target.url(path), data=json.dumps(body).encode() if body is not None else None,
                                     method="POST" if body is not None else "GET")
    request.add_header("Content-Type", "application/json")
    try:
        with urllib.request.urlopen(request, timeout=timeout) as response:
            return response.status, response.read().decode(errors="replace")
    except urllib.error.HTTPError as error:
        return error.code, error.read().decode(errors="replace")


def healthy(target: Target) -> bool:
    try:
        return call(target, "/health", timeout=3)[0] == 200
    except OSError:
        return False


def stream_request(target: Target, body: dict, abort: threading.Event | None = None, timeout: float = 600.0) -> dict:
    """Sends one streaming request and records when each `data:` line arrived."""
    record: dict = {"status": None, "lines": [], "error": None, "aborted": False}
    lines = record["lines"]
    connection = http.client.HTTPConnection(target.host, target.port, timeout=timeout)
    record["sent"] = time.perf_counter()
    try:
        connection.request("POST", "/v1/chat/completions", body=json.dumps(body).encode(),
                           headers={"Content-Type": "application/json", "Accept": "text/event-stream"})
        response = connection.getresponse()
        record["status"] = response.status
        if response.status != 200:
            record["error"] = response.read(2000).decode(errors="replace")
        else:
            while True:
                line = response.readline()
                if not line:
                    break
                if line.startswith(b"data:"):
                    lines.append((time.perf_counter(), line))
                    if abort is not None and abort.is_set():
                        record["aborted"] = True
                        break
    except Exception as failure:  # noqa: BLE001 - a failed request is a counted error
        record["error"] = f"{type(failure).__name__}: {str(failure)[:300]}"
    finally:
        record["end"] = time.perf_counter()
        connection.close()
    return record


def parse(record: dict, origin: float = 0.0, keep_text: bool = False) -> dict:
    """Turns a raw record into one row. Times are seconds after `origin`."""
    first = last = None
    pieces: list[str] = []
    gaps: list[float] = []
    usage: dict = {}
    finish, done, bad = None, False, 0
    for stamp, line in record["lines"]:
        raw = line[5:].strip()
        if raw == b"[DONE]":
            done = True
            continue
        if not raw:
            continue
        try:
            event = json.loads(raw)
        except ValueError:
            bad += 1
            continue
        if event.get("usage"):
            usage = event["usage"]
        for choice in event.get("choices") or []:
            if choice.get("finish_reason") is not None:
                finish = choice["finish_reason"]
            delta = choice.get("delta") or {}
            piece = (delta.get("reasoning_content") or delta.get("reasoning") or "") + (delta.get("content") or "")
            if piece:
                if first is None:
                    first = stamp
                else:
                    gaps.append(stamp - last)
                last = stamp
                pieces.append(piece)
    text = "".join(pieces)
    completion = int(usage.get("completion_tokens") or 0)
    error = record["error"]
    if error is None and not record["aborted"]:
        if not done:
            error = "stream ended without [DONE]"
        elif finish is None:
            error = "no finish_reason"
        elif completion < 1 or first is None:
            error = "no output tokens"
        elif bad:
            error = f"{bad} unreadable stream lines"
    row = {"index": record.get("index"), "sent": round(record["sent"] - origin, 4), "end": round(record["end"] - origin, 4),
           "first": None if first is None else round(first - origin, 4), "last": None if last is None else round(last - origin, 4),
           "status": record["status"], "error": error, "aborted": record["aborted"], "ok": error is None and not record["aborted"],
           "prompt_tokens": int(usage.get("prompt_tokens") or 0), "completion_tokens": completion, "finish": finish,
           "chunks": len(pieces), "max_gap_ms": round(max(gaps) * 1000, 2) if gaps else None,
           "sha256": hashlib.sha256(text.encode()).hexdigest() if text else None}
    row["_gaps"] = gaps
    if keep_text:
        row["text"] = text
    return row


def percentile(values: list[float], quantile: float) -> float | None:
    """Linear interpolation between the two nearest ranks; None for no values."""
    ordered = sorted(values)
    if not ordered:
        return None
    position = (len(ordered) - 1) * quantile
    lower, upper = math.floor(position), math.ceil(position)
    return ordered[lower] + (ordered[upper] - ordered[lower]) * (position - lower)


def tokens_in_window(row: dict, start: float, end: float) -> float:
    """The row's output tokens that arrived inside [start, end), taking them as evenly
    spread between its first and last token."""
    if not row["ok"] or row["first"] is None:
        return 0.0
    first, last, tokens = row["first"], row["last"], row["completion_tokens"]
    if last <= first:
        return float(tokens) if start <= first < end else 0.0
    overlap = min(last, end) - max(first, start)
    return tokens * overlap / (last - first) if overlap > 0 else 0.0


def _rounded(value: float | None, digits: int = 2) -> float | None:
    return None if value is None else round(value, digits)


def summarize(rows: list[dict], start: float, end: float, concurrency: int) -> dict:
    """The metrics of one level. `rows` are parsed rows; start and end bound the measured
    window on the rows' clock."""
    window = end - start
    counted = [row for row in rows if not row["aborted"]]
    sent_in = [row for row in counted if start <= row["sent"] < end]
    good = [row for row in sent_in if row["ok"]]
    paced = [row for row in good if row["completion_tokens"] >= MIN_SPEED_TOKENS and row["last"] > row["first"]]
    ttft = [(row["first"] - row["sent"]) * 1000 for row in good]
    speed = [(row["completion_tokens"] - 1) / (row["last"] - row["first"]) for row in paced]
    itl = [(row["last"] - row["first"]) * 1000 / (row["completion_tokens"] - 1) for row in paced]
    gaps = [gap * 1000 for row in paced for gap in row.get("_gaps", ())]
    latency = [(row["end"] - row["sent"]) * 1000 for row in good]
    finished_in = [row for row in counted if row["ok"] and start <= row["end"] < end]
    errors = [row for row in sent_in if not row["ok"]]
    finishes: dict = {}
    for row in good:
        finishes[row["finish"]] = finishes.get(row["finish"], 0) + 1
    return {
        "concurrency": concurrency, "window_seconds": round(window, 3),
        "output_tokens_per_second": round(sum(tokens_in_window(row, start, end) for row in counted) / window, 2),
        "request_speed_p50_tokens_per_second": _rounded(percentile(speed, 0.50)),
        "ttft_p50_ms": _rounded(percentile(ttft, 0.50)), "ttft_p95_ms": _rounded(percentile(ttft, 0.95)),
        "inter_token_p95_ms": _rounded(percentile(itl, 0.95), 3), "inter_token_p50_ms": _rounded(percentile(itl, 0.50), 3),
        "inter_chunk_gap_p95_ms": _rounded(percentile(gaps, 0.95), 3),
        "latency_p50_ms": _rounded(percentile(latency, 0.50)), "latency_p95_ms": _rounded(percentile(latency, 0.95)),
        "requests_sent_in_window": len(sent_in), "requests_ok": len(good), "errors": len(errors),
        "error_examples": [str(row["error"])[:200] for row in errors[:3]],
        "requests_without_speed": len(good) - len(paced),
        "finish_reasons": finishes,
        "prompt_tokens_mean": _rounded(sum(row["prompt_tokens"] for row in good) / len(good)) if good else None,
        "completion_tokens_mean": _rounded(sum(row["completion_tokens"] for row in good) / len(good)) if good else None,
        # Cross-checks of the throughput, by two other countings.
        "finished_requests_tokens_per_second": round(sum(row["completion_tokens"] for row in finished_in) / window, 2),
        "requests_finished_per_second": round(len(finished_in) / window, 3),
        "errors_outside_window": sum(1 for row in counted if not row["ok"]) - len(errors),
    }


def scrape(target: Target) -> dict[str, float]:
    """The server's Prometheus samples, without histogram buckets."""
    try:
        status, text = call(target, "/metrics", timeout=10)
    except OSError:
        return {}
    if status != 200:
        return {}
    samples: dict[str, float] = {}
    for line in text.splitlines():
        if not line or line.startswith("#") or " " not in line:
            continue
        key, raw = line.rsplit(" ", 1)
        if key.split("{", 1)[0].endswith("_bucket"):
            continue
        try:
            samples[key] = float(raw)
        except ValueError:
            continue
    return samples


def metric_families(target: Target) -> list[str]:
    try:
        status, text = call(target, "/metrics", timeout=10)
    except OSError:
        return []
    return sorted({line.split()[2] for line in text.splitlines() if line.startswith("# TYPE") and len(line.split()) >= 4}) if status == 200 else []


def metric_delta(before: dict[str, float], after: dict[str, float]) -> dict[str, float]:
    """Counters as their change over the window, gauges as their value at its end."""
    delta: dict[str, float] = {}
    for key, value in after.items():
        name = key.split("{", 1)[0]
        change = value - before.get(key, 0.0) if name.endswith(("_total", "_sum", "_count", "_created")) else value
        if change:
            delta[key] = round(change, 6)
    return delta


def speculation(delta: dict[str, float]) -> dict:
    """Acceptance of drafted tokens over the window, from whichever counters the engine has.
    vLLM exports counters (accepted, drafted, drafts); SGLang exports gauges."""
    def total(word: str) -> float:
        return sum(value for key, value in delta.items() if word in key.split("{", 1)[0].lower())

    accepted, drafted, drafts = total("spec_decode_num_accepted_tokens_total"), total("spec_decode_num_draft_tokens_total"), total("spec_decode_num_drafts_total")
    raw = {key: value for key, value in delta.items() if "spec" in key.split("{", 1)[0].lower() and not key.split("{", 1)[0].endswith("_created")}
    summary: dict = {"counters_found": bool(raw), "raw": raw}
    if drafts > 0:
        summary.update(accepted_tokens=accepted, drafted_tokens=drafted, drafts=drafts, accepted_per_draft=round(accepted / drafts, 4),
                       accepted_share_of_drafted=round(accepted / drafted, 4) if drafted else None)
    lengths = [value for key, value in raw.items() if "spec_accept_length" in key.lower()]
    rates = [value for key, value in raw.items() if "spec_accept_rate" in key.lower()]
    if lengths:
        summary["accept_length_gauge"] = lengths[0]
    if rates:
        summary["accept_rate_gauge"] = rates[0]
    return summary


def generation_tokens(delta: dict[str, float]) -> float | None:
    """The server's own count of generated tokens over the window, when it exports one."""
    values = [value for key, value in delta.items() if key.split("{", 1)[0].endswith("generation_tokens_total")]
    return round(sum(values), 1) if values else None


def run_level(target: Target, prompts: list[str], concurrency: int, warmup_seconds: float, window_seconds: float, max_tokens: int,
              cooldown_max_seconds: float = 60.0, on_window=None) -> dict:
    """Runs one level and returns its summary, its rows and the server's metric change.

    on_window(event) is called with "start" and "end" at the window's edges (the GPU
    sampler hooks in there)."""
    counter = itertools.count()
    lock = threading.Lock()
    records: list[dict] = []
    in_flight: dict[int, float] = {}
    stop, abort = threading.Event(), threading.Event()

    def worker() -> None:
        while not stop.is_set():
            with lock:
                index = next(counter)
                in_flight[index] = time.perf_counter()
            record = stream_request(target, chat_body(target, prompts[index % len(prompts)], max_tokens), abort)
            record["index"] = index
            with lock:
                in_flight.pop(index, None)
                records.append(record)
            if record["error"] is not None and record["status"] != 200:
                time.sleep(0.2)  # a refusing server must not turn the loop into a busy spin

    origin = time.perf_counter()
    start, end = origin + warmup_seconds, origin + warmup_seconds + window_seconds
    threads = [threading.Thread(target=worker, daemon=True) for _ in range(concurrency)]
    for thread in threads:
        thread.start()
    time.sleep(max(0.0, start - time.perf_counter()))
    before = scrape(target)
    if on_window:
        on_window("start")
    time.sleep(max(0.0, end - time.perf_counter()))
    after = scrape(target)
    if on_window:
        on_window("end")
    # Same load until every request sent inside the window has ended.
    cooldown_until = end + cooldown_max_seconds
    while time.perf_counter() < cooldown_until:
        with lock:
            if not any(sent < end for sent in in_flight.values()):
                break
        time.sleep(0.05)
    with lock:
        unfinished = sum(1 for sent in in_flight.values() if sent < end)
    stop.set()
    abort.set()
    for thread in threads:
        thread.join(timeout=15)
    with lock:
        taken = list(records)
    rows = [parse(record, origin) for record in taken]
    rows.sort(key=lambda row: row["sent"])
    summary = summarize(rows, warmup_seconds, warmup_seconds + window_seconds, concurrency)
    delta = metric_delta(before, after)
    server_tokens = generation_tokens(delta)
    used = max((row["index"] for row in rows), default=-1) + 1
    summary.update(warmup_seconds=warmup_seconds, cooldown_seconds=round(time.perf_counter() - end, 2), unfinished_after_cooldown=unfinished,
                   prompts_used=used, prompts_available=len(prompts), prompts_wrapped=used > len(prompts),
                   server_generation_tokens_per_second=None if server_tokens is None else round(server_tokens / window_seconds, 2),
                   speculation=speculation(delta))
    for row in rows:
        row.pop("_gaps", None)
    return {"summary": summary, "rows": rows, "metric_delta": delta}


COLUMNS = ("index", "sent", "first", "last", "end", "status", "ok", "aborted", "prompt_tokens", "completion_tokens", "finish", "chunks", "max_gap_ms", "sha256", "error")


def pack(rows: list[dict]) -> dict:
    """Rows as columns, which is a third of the size in JSON."""
    return {"columns": list(COLUMNS), "rows": [[row.get(column) for column in COLUMNS] for row in rows]}


def unpack(packed: dict) -> list[dict]:
    return [dict(zip(packed["columns"], row)) for row in packed["rows"]]
