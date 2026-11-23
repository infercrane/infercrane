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
import setups

SCHEMA = "infercrane.fast-track-map/v1"
PROMPTS_PATH = "/fasttrack/prompts/prompts-v1.json"
RESULTS_DIR = "/fasttrack/results"
GDN_PATCH = "/opt/infercrane/patch_gdn_precision.py"
GDN_RECEIPT = "/opt/infercrane/gdn-precision-patch.json"
# How long a server may take to answer /health, and the whole container's limit, per mode.
STARTUP_SECONDS = {"check": 9 * 60, "measure": 14 * 60}
LIMIT_SECONDS = {"check": 12 * 60, "measure": 35 * 60}
WEATHER_TOOL = {"type": "function", "function": {"name": "get_weather", "description": "Current weather for a city",
                                                 "parameters": {"type": "object", "properties": {"city": {"type": "string"}}, "required": ["city"]}}}
LOG_WORDS = ("kv cache", "maximum concurrency", "deepgemm", "deep_gemm", "loading weights took", "model loading took", "error", "panic",
             "version", "mamba", "max_num_seqs", "speculative", "cuda graph", "traceback", "exception", "mtp", "nextn", "died", "warning")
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


def engine_executable(setup: setups.Setup) -> list[str]:
    """The image's own way to start its engine, never the Modal function's Python."""
    if setup.engine == "vllm":
        found = shutil.which("vllm", path="/opt/venv/bin:/usr/local/bin:/usr/bin:/bin")
        if found:
            return [found]
        raise RuntimeError("the image has no `vllm` executable")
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


def synthetic_prompts() -> dict:
    """Stand-in prompts for a dry run before the real set exists."""
    def slice_(tag: str, count: int, words: int) -> list[dict]:
        return [{"id": f"dry:{tag}:{index}", "content": " ".join(f"{tag}{index}w{word}" for word in range(words))} for index in range(count)]

    return {"schema": "dry", "shapes": {shape: {"answers": slice_(shape + "a", 4, words), "check": slice_(shape + "c", 64, words),
                                                "levels": {str(level): slice_(f"{shape}{level}", 400, words) for level in setups.LEVELS}}
                                        for shape, words in (("short", 12), ("long", 600))}}


def load_prompts(expected_sha256: str, dry: bool) -> tuple[dict, dict]:
    path = Path(PROMPTS_PATH)
    if not path.exists():
        if dry:
            return synthetic_prompts(), {"source": "synthetic stand-in (dry run without the prompt file)"}
        raise RuntimeError(f"{PROMPTS_PATH} is missing; run the build-prompts action first")
    data = path.read_bytes()
    digest = hashlib.sha256(data).hexdigest()
    if expected_sha256 and digest != expected_sha256:
        raise RuntimeError(f"prompt file sha256 {digest} differs from the manifest's {expected_sha256}")
    if not expected_sha256 and not dry:
        raise RuntimeError("no prompt manifest digest was given")
    return json.loads(data), {"source": PROMPTS_PATH, "sha256": digest, "bytes": len(data)}


def contents(prompts: dict, shape: str, part: str, level: int | None = None) -> list[dict]:
    block = prompts["shapes"][shape]
    return block["levels"][str(level)] if part == "levels" else block[part]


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


def answer(target: loadgen.Target, prompt: dict, max_tokens: int) -> dict:
    record = loadgen.stream_request(target, loadgen.chat_body(target, prompt["content"], max_tokens))
    row = loadgen.parse(record, record["sent"], keep_text=True)
    return {"id": prompt["id"], "ok": row["ok"], "error": row["error"], "text": row.get("text", ""), "sha256": row["sha256"],
            "prompt_tokens": row["prompt_tokens"], "completion_tokens": row["completion_tokens"], "finish": row["finish"],
            "seconds": round(row["end"], 3)}


def serving_check(target: loadgen.Target, prompts: dict, sampler_enabled: bool, warmup: float = 4.0, window: float = 12.0) -> dict:
    """Start-to-serve checks plus a few seconds of the real load path. Every step runs even
    when an earlier one fails, so one paid start reports everything it can."""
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

    def stream() -> dict:
        record = loadgen.stream_request(target, loadgen.chat_body(target, "Explain in a paragraph why the sky is blue.", 96))
        row = loadgen.parse(record, record["sent"], keep_text=True)
        return {"passed": row["ok"], "error": row["error"], "ttft_ms": None if row["first"] is None else round(row["first"] * 1000, 1),
                "completion_tokens": row["completion_tokens"], "prompt_tokens": row["prompt_tokens"], "chunks": row["chunks"], "finish": row["finish"],
                "text": row.get("text", "")[:300], "first_lines": [line.decode(errors="replace")[:240] for _, line in record["lines"][:3]],
                "last_lines": [line.decode(errors="replace")[:240] for _, line in record["lines"][-3:]]}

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
                "has_generation_token_counter": any(key.split("{", 1)[0].endswith("generation_tokens_total") for key in samples)}

    def load(shape: str):
        def run() -> dict:
            sampler = GpuSampler(sampler_enabled)
            sampler.start()
            level = loadgen.run_level(target, [prompt["content"] for prompt in contents(prompts, shape, "check")], 4, warmup, window, setups.MAX_TOKENS, 30.0)
            summary = dict(level["summary"], gpu=sampler.stop())
            summary["passed"] = summary["errors"] == 0 and summary["errors_outside_window"] == 0 and summary["output_tokens_per_second"] > 0
            return summary
        return run

    def repeat() -> dict:
        # The same prompt twice on one server: does temperature 0 repeat itself here?
        pairs = []
        for prompt in contents(prompts, "short", "answers")[:3]:
            one, two = answer(target, prompt, setups.MAX_TOKENS), answer(target, prompt, setups.MAX_TOKENS)
            pairs.append({"id": prompt["id"], "same": one["sha256"] == two["sha256"], "ok": one["ok"] and two["ok"],
                          "completion_tokens": [one["completion_tokens"], two["completion_tokens"]], "text": one["text"][:200]})
        return {"passed": all(pair["ok"] for pair in pairs), "identical": sum(pair["same"] for pair in pairs), "of": len(pairs), "pairs": pairs}

    step("models", models)
    step("chat", chat)
    step("stream", stream)
    step("tool_call", tool_call)
    step("metrics", metrics)
    step("load_short", load("short"))
    step("load_long", load("long"))
    step("repeat", repeat)
    return {"passed": not failures, "failed_steps": failures, "steps": steps}


def measure(target: loadgen.Target, prompts: dict, result: dict, deadline: float, sampler_enabled: bool, tag: str, save,
            warmup: float = setups.WARMUP_SECONDS, window: float = setups.WINDOW_SECONDS) -> None:
    """The run the rules describe: answers, then every shape at every level."""
    for prompt in contents(prompts, "short", "check")[:2] + contents(prompts, "long", "check")[:2]:
        answer(target, prompt, 32)  # first requests of a new server, not measured
    result["answers"] = {}
    for shape in setups.SHAPES:
        result["answers"][shape] = [answer(target, prompt, setups.MAX_TOKENS) for prompt in contents(prompts, shape, "answers")[:setups.ANSWER_PROMPTS]]
        bad = sum(1 for item in result["answers"][shape] if not item["ok"])
        print(f"{tag}: answers {shape}: {len(result['answers'][shape])} saved, {bad} failed", flush=True)
    save()
    result["cells"] = []
    need = warmup + window + setups.COOLDOWN_MAX_SECONDS / 2 + 15
    for shape in setups.SHAPES:
        for level in setups.LEVELS:
            if time.monotonic() + need > deadline:
                result["stopped_early"] = f"{len(result['cells'])} of {len(setups.SHAPES) * len(setups.LEVELS)} cells fit in the container's time limit"
                return
            sampler = GpuSampler(sampler_enabled)
            sampler.start()
            ran = loadgen.run_level(target, [prompt["content"] for prompt in contents(prompts, shape, "levels", level)], level,
                                    warmup, window, setups.MAX_TOKENS, setups.COOLDOWN_MAX_SECONDS)
            summary = ran["summary"]
            result["cells"].append({"shape": shape, "level": level, "summary": summary, "gpu": sampler.stop(),
                                    "rows": loadgen.pack(ran["rows"]), "metric_delta": ran["metric_delta"]})
            print(f"{tag}: {shape} x{level}: {summary['output_tokens_per_second']:.0f} output tok/s, per request p50 {summary['request_speed_p50_tokens_per_second']} tok/s, "
                  f"TTFT p50 {summary['ttft_p50_ms']} ms p95 {summary['ttft_p95_ms']} ms, errors {summary['errors']}", flush=True)
            save()
            time.sleep(3)  # let requests the level abandoned leave the server


def run_job(setup_id: str, mode: str, server_index: int, run_id: str, prompts_sha256: str = "", dry: bool = False, expect_gpu: str = "H200",
            commit=None, on_start=None) -> dict:
    """One container's whole life. Never raises: a failure is part of the result."""
    setup = setups.SETUPS[setup_id]
    started = time.monotonic()
    tag = f"{setup_id}#{server_index}"
    result: dict = {"schema": SCHEMA, "run_id": run_id, "mode": mode, "dry": dry, "server_index": server_index, "setup": setup.describe(),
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
        deadline = started + LIMIT_SECONDS[mode] - 30
        result["facts"] = {} if dry else host_facts()
        print(f"{tag}: {json.dumps(result['facts'])}", flush=True)
        if not dry and (result["facts"].get("gpu_count") != 1 or expect_gpu not in str(result["facts"].get("name"))):
            raise RuntimeError(f"this run needs exactly one {expect_gpu}, the host has {result['facts'].get('gpu_count')} x {result['facts'].get('name')}")
        prompts, result["prompts"] = load_prompts(prompts_sha256, dry)
        if not dry:
            result["weights"] = weights_facts()
            if result["weights"]["revision_marker"] != setups.MODEL_REVISION:
                raise RuntimeError(f"the volume does not hold {setups.MODEL_ID} at {setups.MODEL_REVISION}: {result['weights']}")
            if setup.engine == "sglang":
                result["gdn_precision_patch"] = apply_gdn_patch(setup)
        command = server_command(setup, dry)
        result["executed"] = command
        target = loadgen.Target("127.0.0.1", setup.port, setups.MODEL_ID)
        with log_path.open("w") as log:
            process = subprocess.Popen(command, stdout=log, stderr=subprocess.STDOUT, env=engine_env(setup.env), start_new_session=True)
        result["startup_seconds"] = wait_ready(process, target, log_path, min(STARTUP_SECONDS[mode], deadline - time.monotonic()), tag)
        print(f"{tag}: ready after {result['startup_seconds']} s", flush=True)
        if mode == "check":
            result["check"] = serving_check(target, prompts, not dry)
            print(f"{tag}: check {'passed' if result['check']['passed'] else 'FAILED ' + str(result['check']['failed_steps'])}", flush=True)
        else:
            # A dry run keeps the path and shortens the clock; its numbers mean nothing.
            measure(target, prompts, result, deadline, not dry, tag, save, *((2.0, 6.0) if dry else ()))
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
