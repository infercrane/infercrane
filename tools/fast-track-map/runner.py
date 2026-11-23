"""What one container does: start one setup's server, check or measure it, stop it.

Standard library only, like loadgen.py: the Modal function runs on its own Python and
starts the engine with the image's own executable, so nothing here depends on the engine's
packages. `dry` swaps the engine for fake_server.py and skips the GPU, and runs the same
path otherwise.
"""

from __future__ import annotations

import hashlib
import json
import os
import shutil
import signal
import subprocess
import sys
import time
from pathlib import Path

import loadgen
import quality
import setups

# v2: a result names its plan, a cell has a key and a CPU reading, and a server of the map
# also holds the task set's answers. v1 results (the H200 run) read the same way otherwise.
SCHEMA = "infercrane.fast-track-map/v2"
PROMPTS_PATH = setups.PROMPT_FILES["v1"]["path"]
RESULTS_DIR = "/fasttrack/results"
GDN_PATCH = "/opt/infercrane/patch_gdn_precision.py"
GDN_RECEIPT = "/opt/infercrane/gdn-precision-patch.json"
DEFAULT_PLAN = setups.H200_PLAN.id
# What the task set needs at the end of a server's life; without it the set is not started.
QUALITY_SECONDS = 300
WEATHER_TOOL = {"type": "function", "function": {"name": "get_weather", "description": "Current weather for a city",
                                                 "parameters": {"type": "object", "properties": {"city": {"type": "string"}}, "required": ["city"]}}}
LOG_WORDS = ("kv cache", "maximum concurrency", "deepgemm", "deep_gemm", "loading weights took", "model loading took", "error", "panic",
             "version", "mamba", "max_num_seqs", "speculative", "cuda graph", "traceback", "exception", "mtp", "nextn", "died", "warning",
             "max_running_requests", "max_total_num_tokens", "radix")
# Lines every request writes; they would crowd the startup facts out of the highlights.
LOG_NOISE = ("access_log", "decode batch", "prefill batch", "auto-aborting", "it/s]", "s/it]", "post /v1/", "get /metrics", "get /health")


def host_facts() -> dict:
    """What tells two hosts apart and can make one serve faster than another."""
    fields = "name,uuid,pci.bus_id,driver_version,vbios_version,memory.total,power.limit,clocks.max.sm"
    facts: dict = {}
    try:
        probe = subprocess.run(["nvidia-smi", f"--query-gpu={fields}", "--format=csv,noheader"], capture_output=True, text=True, timeout=30)
        rows = probe.stdout.strip().splitlines() if probe.returncode == 0 else []
        facts["gpu_count"] = len(rows)
        if rows:
            facts.update(zip(fields.split(","), (part.strip() for part in rows[0].split(","))))
    except (OSError, subprocess.TimeoutExpired):
        facts["gpu_count"] = 0
    try:
        cpuinfo = Path("/proc/cpuinfo").read_text()
        first = dict(line.split(":", 1) for line in cpuinfo.split("\n\n")[0].splitlines() if ":" in line)
        facts["cpu_model"] = {key.strip(): value.strip() for key, value in first.items()}.get("model name", "unknown")
        facts["cpu_threads_visible"] = sum(1 for line in cpuinfo.splitlines() if line.split(":", 1)[0].strip() == "processor")
    except OSError:
        facts["cpu_model"] = "unknown"
    for name in ("MODAL_REGION", "MODAL_CLOUD_PROVIDER"):
        facts[name.lower()] = os.environ.get(name, "unknown")
    return facts


class GpuSampler:
    """Clock, power, temperature and use of the GPU while one level runs."""

    QUERY = "clocks.sm,power.draw,temperature.gpu,utilization.gpu,memory.used"

    def __init__(self, enabled: bool) -> None:
        self.enabled, self.process = enabled, None

    def start(self) -> None:
        if self.enabled:
            self.process = subprocess.Popen(["nvidia-smi", f"--query-gpu={self.QUERY}", "--format=csv,noheader,nounits", "-lms", "1000"],
                                            stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True)

    def stop(self) -> dict:
        if self.process is None:
            return {}
        self.process.terminate()
        try:
            samples, _ = self.process.communicate(timeout=10)
        except subprocess.TimeoutExpired:
            self.process.kill()
            return {}
        rows = []
        for line in samples.strip().splitlines():
            try:
                rows.append([float(part) for part in line.split(",")])
            except ValueError:
                continue
        if not rows:
            return {}
        columns = list(zip(*rows))
        mean = lambda values: round(sum(values) / len(values), 1)  # noqa: E731
        return {"samples": len(rows), "sm_clock_mhz_mean": mean(columns[0]), "power_w_mean": mean(columns[1]), "temperature_c_max": max(columns[2]),
                "utilization_pct_mean": mean(columns[3]), "memory_used_mib_max": max(columns[4])}


def stat_fields(path: str) -> dict | None:
    """One /proc/<pid>/stat (or .../task/<tid>/stat): name, parent, session and CPU ticks."""
    try:
        text = Path(path).read_text()
        rest = text[text.rindex(")") + 2:].split()
        return {"name": text[text.index("(") + 1:text.rindex(")")], "parent": int(rest[1]), "session": int(rest[3]), "ticks": int(rest[11]) + int(rest[12])}
    except (OSError, ValueError, IndexError):
        return None


def process_times(root_pid: int, proc: str = "/proc") -> dict | None:
    """CPU seconds used so far by the server's processes (its session and its descendants)
    and by each of their threads. None where /proc cannot be read."""
    try:
        ticks = os.sysconf("SC_CLK_TCK")
        stats = {int(name): stat_fields(f"{proc}/{name}/stat") for name in os.listdir(proc) if name.isdigit()}
    except (OSError, ValueError, AttributeError):
        return None
    stats = {pid: fields for pid, fields in stats.items() if fields}
    members = {pid for pid, fields in stats.items() if pid == root_pid or fields["session"] == root_pid}
    grown = True
    while grown:
        grown = False
        for pid, fields in stats.items():
            if pid not in members and fields["parent"] in members:
                members.add(pid)
                grown = True
    threads: dict = {}
    for pid in members:
        try:
            names = os.listdir(f"{proc}/{pid}/task")
        except OSError:
            continue
        for name in names:
            fields = stat_fields(f"{proc}/{pid}/task/{name}/stat")
            if fields:
                threads[f"{pid}/{name}"] = (fields["name"], fields["ticks"] / ticks)
    return {"processes": len(members), "seconds": sum(stats[pid]["ticks"] for pid in members) / ticks, "threads": threads} if members else None


def host_busy(proc: str = "/proc") -> tuple[float, float] | None:
    """Busy and total CPU seconds of everything the container can see, from /proc/stat."""
    try:
        parts = [float(part) for part in Path(f"{proc}/stat").read_text().splitlines()[0].split()[1:]]
        ticks = os.sysconf("SC_CLK_TCK")
    except (OSError, ValueError, IndexError, AttributeError):
        return None
    return (sum(parts) - parts[3] - (parts[4] if len(parts) > 4 else 0.0)) / ticks, sum(parts) / ticks


class CpuSampler:
    """CPU use of the server and of the load generator between the two edges of a window.

    A busy GPU needs the server's threads to keep up. One thread near a whole core, or the
    load generator near one (its Python runs one thread at a time), says the number next to
    it may be held back by CPU, not by the GPU."""

    def __init__(self, root_pid: int | None, proc: str = "/proc") -> None:
        self.root_pid, self.proc, self.marks = root_pid, proc, {}

    def mark(self, event: str) -> None:
        self.marks[event] = (time.monotonic(), time.process_time(), process_times(self.root_pid, self.proc) if self.root_pid else None, host_busy(self.proc))

    def result(self) -> dict:
        if "start" not in self.marks or "end" not in self.marks:
            return {}
        (t0, own0, server0, host0), (t1, own1, server1, host1) = self.marks["start"], self.marks["end"]
        seconds = t1 - t0
        if seconds <= 0:
            return {}
        reading: dict = {"seconds": round(seconds, 2), "cores_visible": os.cpu_count(), "load_generator_cores_mean": round((own1 - own0) / seconds, 3)}
        if server0 and server1:
            shares = sorted(((used - server0["threads"].get(key, (name, 0.0))[1]) / seconds, name) for key, (name, used) in server1["threads"].items())
            reading.update(server_cores_mean=round((server1["seconds"] - server0["seconds"]) / seconds, 3), server_processes=server1["processes"],
                           server_threads=len(server1["threads"]),
                           busiest_threads=[{"name": name, "share_of_one_core": round(share, 3)} for share, name in reversed(shares[-3:])],
                           threads_above_90_percent=sum(1 for share, _ in shares if share > 0.9))
        if host0 and host1 and host1[1] > host0[1]:
            reading["container_busy_cores_mean"] = round((host1[0] - host0[0]) / seconds, 3)
        return reading


def engine_executable(setup: setups.Setup) -> list[str]:
    """The image's own way to start its engine, never the Modal function's Python."""
    if setup.engine == "vllm":
        found = shutil.which("vllm", path="/opt/venv/bin:/usr/local/bin:/usr/bin:/bin")
        if found:
            return [found]
        raise RuntimeError("the image has no `vllm` executable")
    if setup.launcher == "serve":
        found = shutil.which("sglang", path="/opt/sglang/bin:/opt/venv/bin:/usr/local/bin:/usr/bin:/bin")
        if found:
            return [found, "serve"]
        raise RuntimeError("the image has no `sglang` executable")
    for python in ("/opt/sglang/bin/python", "/opt/venv/bin/python", "/usr/bin/python3"):
        if Path(python).exists() and subprocess.run([python, "-c", "import sglang"], capture_output=True, env=engine_env({})).returncode == 0:
            return [python, "-m", "sglang.launch_server"]
    raise RuntimeError("the image has no Python that can import sglang")


def engine_env(extra: dict) -> dict:
    """The container's environment for the engine, without the Modal function's own Python
    paths (its packages must not shadow the engine's)."""
    env = dict(os.environ)
    kept = [part for part in env.get("PYTHONPATH", "").split(":") if part and not part.startswith(("/pkg", "/root", "/__modal"))]
    env.pop("PYTHONPATH", None)
    env.pop("PYTHONHOME", None)
    if kept:
        env["PYTHONPATH"] = ":".join(kept)
    env.update(extra)
    return env


def server_command(setup: setups.Setup, dry: bool) -> list[str]:
    if dry:
        return [sys.executable, str(Path(__file__).with_name("fake_server.py")), str(setup.port), setups.MODEL_ID]
    return [*engine_executable(setup), *setup.command]


def apply_gdn_patch(setup: setups.Setup) -> dict:
    """September's SGLang runs, control and chosen alike, carried three one-line fixes from
    two upstream SGLang pull requests (deploy/openrouter/qwen38-sglang-0520). The patch
    refuses any source file whose hash it does not know."""
    python = engine_executable(setup)[0]
    done = subprocess.run([python, GDN_PATCH], capture_output=True, text=True, timeout=120, env=engine_env({}))
    if done.returncode != 0:
        raise RuntimeError(f"the GDN precision patch failed: {(done.stdout + done.stderr)[-1500:]}")
    return json.loads(Path(GDN_RECEIPT).read_text())


def weights_facts() -> dict:
    root = Path(setups.MODEL_DIR)
    marker = root / ".complete"
    files = [path for path in root.rglob("*") if path.is_file() and ".cache" not in path.parts] if root.is_dir() else []
    facts = {"dir": setups.MODEL_DIR, "revision_marker": marker.read_text().strip() if marker.exists() else None,
             "files": len(files), "bytes": sum(path.stat().st_size for path in files)}
    for name in ("config.json", "chat_template.jinja", "tokenizer.json"):
        path = root / name
        if path.exists():
            facts[f"{name}_sha256"] = hashlib.sha256(path.read_bytes()).hexdigest()
    return facts


def synthetic_files() -> dict:
    """Stand-in prompt files for a dry run where the real ones are missing."""
    def slice_(tag: str, count: int, words: int) -> list[dict]:
        return [{"id": f"dry:{tag}:{index}", "content": " ".join(f"{tag}{index}w{word}" for word in range(words))} for index in range(count)]

    def sessions(tag: str, count: int) -> list[dict]:
        return [{"id": f"dry:{tag}:{index}", "context": " ".join(f"{tag}{index}c{word}" for word in range(300)),
                 "questions": [{"text": f"question {number} about {tag}{index}", "tokens": 5, "max_tokens": 40 + number} for number in range(8)]}
                for index in range(count)]

    def outputs(tag: str, count: int) -> list[dict]:
        return [dict(prompt, max_tokens=48 + index % 9) for index, prompt in enumerate(slice_(tag, count, 80))]

    v1 = {"schema": "dry", "shapes": {shape: {"answers": slice_(shape + "a", 4, words), "check": slice_(shape + "c", 64, words),
                                              "levels": {str(level): slice_(f"{shape}{level}", 400, words) for level in setups.LEVELS}}
                                      for shape, words in (("short", 12), ("long", 600))}}
    v2 = {"schema": "dry", "kinds": {"prefix": {"check": sessions("pc", 16), "levels": {str(level): sessions(f"p{level}", 80) for level in setups.MAP_LEVELS}},
                                     "output": {"check": outputs("oc", 32), "levels": {str(level): outputs(f"o{level}", 300) for level in setups.MAP_LEVELS}},
                                     "short": {"levels": {"128": slice_("s128", 800, 12)}}}}
    tasks = {"schema": "dry", "items": [{"id": f"dry:task:{index}", "source": "dry", "kind": "number", "gold": str(index), "max_tokens": 48,
                                        "prompt": f"What is {index} plus zero?"} for index in range(40)]}
    return {"v1": v1, "v2": v2, "quality": tasks}


def load_files(plan: setups.Plan, expected: dict, dry: bool) -> tuple[dict, dict]:
    """The plan's prompt files, each checked against its manifest's sha256."""
    files, facts = {}, {}
    for key in plan.files:
        path = Path(setups.PROMPT_FILES[key]["path"])
        if not path.exists():
            if dry:
                files[key], facts[key] = synthetic_files()[key], {"source": "synthetic stand-in (dry run without the prompt file)"}
                continue
            raise RuntimeError(f"{path} is missing; run the build-prompts actions first")
        data = path.read_bytes()
        digest = hashlib.sha256(data).hexdigest()
        if expected.get(key) and digest != expected[key]:
            raise RuntimeError(f"{path} has sha256 {digest}, its manifest says {expected[key]}")
        if not expected.get(key) and not dry:
            raise RuntimeError(f"no manifest digest was given for {path}")
        files[key], facts[key] = json.loads(data), {"source": str(path), "sha256": digest, "bytes": len(data)}
    return files, facts


def load_prompts(expected_sha256: str, dry: bool) -> tuple[dict, dict]:
    """Prompt set v1 alone, as the H200 run read it."""
    files, facts = load_files(setups.H200_PLAN, {"v1": expected_sha256}, dry)
    return files["v1"], facts["v1"]


def dig(document: dict, path: tuple) -> list:
    for step in path:
        document = document[step]
    return document


def contents(prompts: dict, shape: str, part: str, level: int | None = None) -> list[dict]:
    block = prompts["shapes"][shape]
    return block["levels"][str(level)] if part == "levels" else block[part]


def chains(entries: list[dict], max_tokens: int = 0) -> list[list[tuple[str, str, int]]]:
    """Entries of a prompt file as the load generator takes them. A session becomes its
    requests in order: the context once per request, then one question."""
    built = []
    for entry in entries:
        if "context" in entry:
            prefix = entry["context"] + "\n\n"
            built.append([(prefix, question["text"], question.get("max_tokens") or max_tokens) for question in entry["questions"]])
        else:
            built.append([("", entry["content"], max_tokens or entry["max_tokens"])])
    return built


def shares(plan: setups.Plan, key: str, workers: int) -> list[float] | None:
    return setups.stagger_shares(workers, f"{plan.stagger_seed}:{key}") if plan.stagger_seed else None


def check_slice(files: dict, kind: str) -> list[dict]:
    file, path = setups.CHECK_SLICES[kind]
    return dig(files[file], path)


def kinds(plan: setups.Plan) -> list[str]:
    return list(dict.fromkeys(cell.kind for cell in plan.cells))


def log_highlights(text: str, lines: int = 80) -> list[str]:
    kept = [line for line in text.splitlines() if not any(noise in line.lower() for noise in LOG_NOISE)]
    return [line[-300:] for line in kept if any(word in line.lower() for word in LOG_WORDS)][-lines:]


def stop_server(process: subprocess.Popen) -> None:
    if process.poll() is not None:
        return
    for sig, wait in ((signal.SIGTERM, 30), (signal.SIGKILL, 10)):
        try:
            os.killpg(process.pid, sig)
        except (ProcessLookupError, PermissionError):
            process.send_signal(sig)
        try:
            process.wait(timeout=wait)
            return
        except subprocess.TimeoutExpired:
            continue


def wait_ready(process: subprocess.Popen, target: loadgen.Target, log_path: Path, seconds: float, tag: str) -> float:
    started, last_note = time.monotonic(), 0.0
    while not loadgen.healthy(target):
        if process.poll() is not None:
            raise RuntimeError(f"server exited with {process.returncode} while starting")
        waited = time.monotonic() - started
        if waited > seconds:
            raise TimeoutError(f"server not ready after {seconds:.0f} s")
        if waited - last_note >= 30:
            last_note = waited
            tail = log_path.read_text(errors="replace").strip().splitlines()[-1:] if log_path.exists() else []
            print(f"{tag}: starting, {waited:.0f} s: {(tail[0][-160:] if tail else '')}", flush=True)
        time.sleep(2)
    return round(time.monotonic() - started, 1)


def answer(target: loadgen.Target, prompt: dict, max_tokens: int, thinking: bool = False) -> dict:
    record = loadgen.stream_request(target, loadgen.chat_body(target, prompt["content"], max_tokens, thinking=thinking))
    row = loadgen.parse(record, record["sent"], keep_text=True)
    return {"id": prompt["id"], "ok": row["ok"], "error": row["error"], "text": row.get("text", ""), "sha256": row["sha256"],
            "prompt_tokens": row["prompt_tokens"], "completion_tokens": row["completion_tokens"], "finish": row["finish"],
            "seconds": round(row["end"], 3)}


def serving_check(target: loadgen.Target, plan: setups.Plan, files: dict, sampler_enabled: bool, server_pid: int | None = None,
                  warmup: float = 4.0, window: float = 12.0) -> dict:
    """Start-to-serve checks plus a few seconds of the real load path, for every kind of
    traffic the plan measures. Every step runs even when an earlier one fails, so one paid
    start reports everything it can."""
    steps: dict = {}
    failures: list[str] = []

    def step(name: str, action) -> None:
        try:
            steps[name] = action()
            if steps[name].get("passed") is False:
                failures.append(name)
        except Exception as failure:  # noqa: BLE001 - recorded, the next step still runs
            steps[name] = {"passed": False, "error": f"{type(failure).__name__}: {str(failure)[:600]}"}
            failures.append(name)

    def models() -> dict:
        status, body = loadgen.call(target, "/v1/models")
        ids = [item.get("id") for item in json.loads(body).get("data", [])] if status == 200 else []
        return {"passed": target.model in ids, "status": status, "ids": ids}

    def chat() -> dict:
        body = loadgen.chat_body(target, "Name three primary colors.", 64, stream=False)
        status, text = loadgen.call(target, "/v1/chat/completions", body)
        message = json.loads(text)["choices"][0]["message"] if status == 200 else {}
        return {"passed": status == 200 and bool(message.get("content")), "status": status, "content": str(message.get("content"))[:300],
                "usage": json.loads(text).get("usage") if status == 200 else None, "body": text[:300] if status != 200 else None}

    def stream(thinking: bool = False):
        def run() -> dict:
            record = loadgen.stream_request(target, loadgen.chat_body(target, "Explain in a paragraph why the sky is blue.", 96, thinking=thinking))
            row = loadgen.parse(record, record["sent"], keep_text=True)
            return {"passed": row["ok"], "error": row["error"], "ttft_ms": None if row["first"] is None else round(row["first"] * 1000, 1),
                    "completion_tokens": row["completion_tokens"], "prompt_tokens": row["prompt_tokens"], "chunks": row["chunks"], "finish": row["finish"],
                    "reasoning_chunks": row["reasoning_chunks"], "text": row.get("text", "")[:300],
                    "first_lines": [line.decode(errors="replace")[:240] for _, line in record["lines"][:3]],
                    "last_lines": [line.decode(errors="replace")[:240] for _, line in record["lines"][-3:]]}
        return run

    def tool_call() -> dict:
        body = loadgen.chat_body(target, "What is the weather in Paris?", 128, stream=False)
        body["tools"] = [WEATHER_TOOL]
        status, text = loadgen.call(target, "/v1/chat/completions", body)
        calls = (json.loads(text)["choices"][0]["message"].get("tool_calls") or []) if status == 200 else []
        function = calls[0]["function"] if calls else {}
        return {"passed": function.get("name") == "get_weather" and "Paris" in str(function.get("arguments")), "status": status,
                "called": function.get("name"), "arguments": function.get("arguments"), "body": text[:500] if not calls else None}

    def metrics() -> dict:
        families = loadgen.metric_families(target)
        samples = loadgen.scrape(target)
        return {"passed": bool(families), "families": families, "speculation_samples": sorted(key for key in samples if "spec" in key.lower()),
                "cache_samples": sorted(key for key in samples if "cache" in key.lower())[:40],
                "has_generation_token_counter": any(key.split("{", 1)[0].endswith("generation_tokens_total") for key in samples)}

    def load(kind: str, level: int = 4, cooldown: float = 30.0):
        def run() -> dict:
            gpu, cpu = GpuSampler(sampler_enabled), CpuSampler(server_pid)
            gpu.start()
            ran = loadgen.run_level(target, chains(check_slice(files, kind), 0 if kind in ("prefix", "output") else setups.MAX_TOKENS), level,
                                    warmup, window, setups.MAX_TOKENS, cooldown, on_window=cpu.mark, first_shares=shares(plan, f"check/{kind}/{level}", level))
            summary = dict(ran["summary"], gpu=gpu.stop(), cpu=cpu.result())
            summary["passed"] = summary["errors"] == 0 and summary["errors_outside_window"] == 0 and summary["output_tokens_per_second"] > 0
            return summary
        return run

    def repeat() -> dict:
        # The same prompt twice on one server: does temperature 0 repeat itself here?
        pairs = []
        for prompt in check_slice(files, "short")[:3]:
            one, two = answer(target, prompt, setups.MAX_TOKENS), answer(target, prompt, setups.MAX_TOKENS)
            pairs.append({"id": prompt["id"], "same": one["sha256"] == two["sha256"], "ok": one["ok"] and two["ok"],
                          "completion_tokens": [one["completion_tokens"], two["completion_tokens"]], "text": one["text"][:200]})
        return {"passed": all(pair["ok"] for pair in pairs), "identical": sum(pair["same"] for pair in pairs), "of": len(pairs), "pairs": pairs}

    def output_lengths() -> dict:
        # Long answers run to their end: do they reach the limit each prompt carries?
        prompts = check_slice(files, "output")[:8]
        ran = loadgen.run_once(target, [(prompt["content"], prompt["max_tokens"]) for prompt in prompts], 8)
        rows = ran["rows"]
        return {"passed": all(row["ok"] for row in rows), "seconds": ran["seconds"], "limits": [prompt["max_tokens"] for prompt in prompts],
                "completion_tokens": [row["completion_tokens"] for row in rows], "finish": [row["finish"] for row in rows],
                "errors": [row["error"] for row in rows if not row["ok"]][:3], "text": (rows[0].get("text") or "")[:300]}

    def task_sample() -> dict:
        items = files["quality"]["items"][:32]
        ran = loadgen.run_once(target, [(item["prompt"], item["max_tokens"]) for item in items], 16)
        marks = [quality.score(item, row.get("text") or "") for item, row in zip(items, ran["rows"])]
        return {"passed": all(row["ok"] for row in ran["rows"]), "seconds": ran["seconds"], "items": len(items), "correct": sum(mark["correct"] for mark in marks),
                "with_an_answer_line": sum(mark["answer_line"] for mark in marks), "completion_tokens": [row["completion_tokens"] for row in ran["rows"]],
                "finish": sorted({str(row["finish"]) for row in ran["rows"]}), "example": (ran["rows"][0].get("text") or "")[-300:]}

    step("models", models)
    step("chat", chat)
    step("stream", stream())
    step("tool_call", tool_call)
    step("metrics", metrics)
    for level in plan.check_levels:
        for kind in kinds(plan):
            step(f"load_{kind}" if level == 4 else f"load_{kind}_{level}", load(kind, level, 30.0 if level == 4 else 20.0))
    step("repeat", repeat)
    if any(cell.thinking for cell in plan.cells):
        step("stream_reasoning_on", stream(thinking=True))
    if "output" in kinds(plan):
        step("output_lengths", output_lengths)
    if plan.quality_at_once:
        step("task_sample", task_sample)
    return {"passed": not failures, "failed_steps": failures, "steps": steps}


def measure(target: loadgen.Target, plan: setups.Plan, setup_id: str, files: dict, result: dict, deadline: float, sampler_enabled: bool, tag: str, save,
            server_pid: int | None = None, warmup: float | None = None, window: float | None = None, tasks: int | None = None) -> None:
    """The run the rules describe: answers one at a time, then every cell of the plan, then
    the task set. `tasks` cuts the task set short (dry run)."""
    warmup = plan.warmup_seconds if warmup is None else warmup
    window = plan.window_seconds if window is None else window
    for kind in kinds(plan):  # first requests of a new server, not measured
        for prefix, ending, _ in [chain[0] for chain in chains(check_slice(files, kind)[:2], 32)]:
            answer(target, {"id": "first", "content": prefix + ending}, 32)
    result["answers"] = {}
    for kind, file, path, count, max_tokens in plan.answers:
        result["answers"][kind] = [answer(target, prompt, max_tokens) for prompt in dig(files[file], path)[:count]]
        bad = sum(1 for item in result["answers"][kind] if not item["ok"])
        print(f"{tag}: answers {kind}: {len(result['answers'][kind])} saved, {bad} failed", flush=True)
    save()
    result["cells"] = []
    cells = plan.cells_for(setup_id)
    for cell in cells:
        if time.monotonic() + warmup + window + cell.cooldown_max_seconds / 2 + 15 > deadline:
            result["stopped_early"] = f"{len(result['cells'])} of {len(cells)} cells fit in the container's time limit"
            return
        gpu, cpu = GpuSampler(sampler_enabled), CpuSampler(server_pid)
        gpu.start()
        entries = [entry for path in cell.paths for entry in dig(files[cell.file], path)]
        ran = loadgen.run_level(target, chains(entries, cell.max_tokens), cell.level, warmup, window, cell.max_tokens,
                                cell.cooldown_max_seconds, on_window=cpu.mark, thinking=cell.thinking, first_shares=shares(plan, cell.key, cell.level))
        summary = ran["summary"]
        result["cells"].append({"key": cell.key, "shape": cell.kind, "level": cell.level, "thinking": cell.thinking, "summary": summary, "gpu": gpu.stop(),
                                "cpu": cpu.result(), "rows": loadgen.pack(ran["rows"]), "metric_delta": ran["metric_delta"]})
        print(f"{tag}: {cell.key}: {summary['output_tokens_per_second']:.0f} output tok/s, per request p50 {summary['request_speed_p50_tokens_per_second']} tok/s, "
              f"TTFT p50 {summary['ttft_p50_ms']} ms p95 {summary['ttft_p95_ms']} ms, errors {summary['errors']}, "
              f"server CPU {result['cells'][-1]['cpu'].get('server_cores_mean')} cores", flush=True)
        save()
        time.sleep(3)  # let requests the level abandoned leave the server
    if not plan.quality_at_once:
        return
    if tasks is None and time.monotonic() + QUALITY_SECONDS > deadline:
        result["stopped_early"] = "the task set did not fit in the container's time limit"
        return
    items = files["quality"]["items"][:tasks]
    ran = loadgen.run_once(target, [(item["prompt"], item["max_tokens"]) for item in items], plan.quality_at_once)
    result["quality"] = {"at_once": plan.quality_at_once, "seconds": ran["seconds"], "output_tokens_per_second": ran["output_tokens_per_second"],
                         "speculation": ran["speculation"],
                         "items": [{"id": item["id"], "ok": row["ok"], "error": row["error"], "text": row.get("text") or "", "sha256": row["sha256"],
                                    "prompt_tokens": row["prompt_tokens"], "completion_tokens": row["completion_tokens"], "finish": row["finish"]}
                                   for item, row in zip(items, ran["rows"])]}
    bad = sum(1 for item in result["quality"]["items"] if not item["ok"])
    print(f"{tag}: task set: {len(items)} answers in {ran['seconds']:.0f} s, {bad} failed", flush=True)
    save()


def run_job(setup_id: str, mode: str, server_index: int, run_id: str, prompts_sha256: str | dict = "", dry: bool = False, expect_gpu: str = "H200",
            commit=None, on_start=None, plan_id: str = DEFAULT_PLAN) -> dict:
    """One container's whole life. Never raises: a failure is part of the result.
    `prompts_sha256` is the manifest digest of each prompt file by key (or v1's alone)."""
    setup, plan = setups.SETUPS[setup_id], setups.PLANS[plan_id]
    expected = prompts_sha256 if isinstance(prompts_sha256, dict) else {"v1": prompts_sha256}
    started = time.monotonic()
    tag = f"{setup_id}#{server_index}"
    result: dict = {"schema": SCHEMA, "run_id": run_id, "plan": plan.id, "mode": mode, "dry": dry, "server_index": server_index, "setup": setup.describe(),
                    "model": {"id": setups.MODEL_ID, "revision": setups.MODEL_REVISION},
                    "started_at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()), "started_epoch": time.time()}
    if on_start:
        on_start(result["started_epoch"])
    out_dir = Path(RESULTS_DIR) / run_id
    log_path = Path("/tmp/server.log")
    process = None

    def save() -> None:
        try:
            out_dir.mkdir(parents=True, exist_ok=True)
            (out_dir / f"{setup_id}-s{server_index}.json").write_text(json.dumps(result) + "\n")
            if log_path.exists():
                shutil.copyfile(log_path, out_dir / f"{setup_id}-s{server_index}.server.log")
            if commit:
                commit()
        except Exception as failure:  # noqa: BLE001 - the result still returns to the caller
            print(f"{tag}: could not save to the volume: {failure}", flush=True)

    try:
        deadline = started + plan.limit_seconds[mode] - 30
        result["facts"] = {} if dry else host_facts()
        print(f"{tag}: {json.dumps(result['facts'])}", flush=True)
        if not dry and (result["facts"].get("gpu_count") != 1 or expect_gpu not in str(result["facts"].get("name"))):
            raise RuntimeError(f"this run needs exactly one {expect_gpu}, the host has {result['facts'].get('gpu_count')} x {result['facts'].get('name')}")
        files, result["prompt_files"] = load_files(plan, expected, dry)
        result["prompts"] = result["prompt_files"].get("v1")
        if not dry:
            result["weights"] = weights_facts()
            if result["weights"]["revision_marker"] != setups.MODEL_REVISION:
                raise RuntimeError(f"the volume does not hold {setups.MODEL_ID} at {setups.MODEL_REVISION}: {result['weights']}")
            if setup.gdn_patch:
                result["gdn_precision_patch"] = apply_gdn_patch(setup)
        command = server_command(setup, dry)
        result["executed"] = command
        target = loadgen.Target("127.0.0.1", setup.port, setups.MODEL_ID)
        with log_path.open("w") as log:
            process = subprocess.Popen(command, stdout=log, stderr=subprocess.STDOUT, env=engine_env(setup.env), start_new_session=True)
        result["startup_seconds"] = wait_ready(process, target, log_path, min(plan.startup_seconds[mode], deadline - time.monotonic()), tag)
        print(f"{tag}: ready after {result['startup_seconds']} s", flush=True)
        if mode == "check":
            # A dry run keeps the path and shortens the clock; its numbers mean nothing.
            result["check"] = serving_check(target, plan, files, not dry, process.pid, *((1.0, 3.0) if dry else ()))
            print(f"{tag}: check {'passed' if result['check']['passed'] else 'FAILED ' + str(result['check']['failed_steps'])}", flush=True)
        else:
            measure(target, plan, setup_id, files, result, deadline, not dry, tag, save, process.pid, *((2.0, 6.0, 40) if dry else ()))
        if process.poll() is not None:
            raise RuntimeError(f"server exited with {process.returncode} while serving")
    except Exception as failure:  # noqa: BLE001 - recorded in the result, never retried
        result["error"] = f"{type(failure).__name__}: {str(failure)[-3000:]}"
        print(f"{tag}: {result['error'][:500]}", flush=True)
    finally:
        if process is not None:
            stop_server(process)
    server_log = log_path.read_text(errors="replace") if log_path.exists() else ""
    result["log_lines"] = log_highlights(server_log)
    if result.get("error") or (result.get("check") and not result["check"]["passed"]):
        result["log_tail"] = [line[-300:] for line in server_log.splitlines() if not any(noise in line.lower() for noise in LOG_NOISE)][-80:]
    result["container_seconds"] = round(time.monotonic() - started, 1)
    save()
    return result
