"""What the RunPod pod does for the RTX 4090 run (rules-rtx4090-qwen3-8b-2026-12-03.md).

Standard library only; it runs on the vLLM image's own python3 as the container's entrypoint.

1. Serves one HTTP port (8888, behind RunPod's proxy). Every request must carry the run's
   token in `X-Run-Token`. PUT /upload?part=N appends a part of the bundle (the harness and
   the prompt files as one .tar.gz); POST /unpack checks and unpacks it; GET /status, GET
   /log and GET /results (the results folder as .tar.gz) report.
2. Downloads Qwen/Qwen3-8B at the pinned revision into the folder runner.py reads.
3. When both are there, runs the servers of RTX4090_ORDER one after another with
   runner.run_job: each a fresh `vllm serve` process on the pod's one GPU, measured on every
   cell and the task set, then stopped. A server that cannot fit before the pod's deadline is
   skipped and named, never cut short.
4. Holds the results until the laptop collects them. At the deadline it terminates its own
   pod through RunPod's API with the pod-scoped key RunPod injects, whatever has happened.

FT_DRY=1 runs the same path on a laptop: the fake server instead of vLLM, no weights, a
local folder instead of /fasttrack, short clocks.
"""

from __future__ import annotations

import hashlib
import io
import json
import os
import subprocess
import sys
import tarfile
import threading
import time
import traceback
import urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

DRY = os.environ.get("FT_DRY") == "1"
ROOT = Path(os.environ.get("FT_ROOT", "/fasttrack"))
TOKEN = os.environ["FT_TOKEN"]
RUN_ID = os.environ.get("FT_RUN_ID", "rtx4090-dry")
DEADLINE = float(os.environ["FT_DEADLINE_EPOCH"])  # self-termination, epoch seconds
PORT = int(os.environ.get("FT_PORT", "8888"))
# What one server needs at most before the deadline: startup, five cells and their
# cool-downs, the task set and stopping (runner's own limit for a measure is 40 minutes).
SERVER_SECONDS = float(os.environ.get("FT_SERVER_SECONDS", str(40 * 60)))
BUNDLE = ROOT / "bundle.tar.gz"
HARNESS = ROOT / "harness"
RESULTS = ROOT / "results"
LOG = ROOT / "pod.log"
STATE: dict = {"run_id": RUN_ID, "dry": DRY, "phase": "waiting for the bundle", "started_epoch": time.time(), "deadline_epoch": DEADLINE,
               "uploaded_bytes": 0, "bundle_sha256": None, "weights": None, "servers": [], "done": False}
LOCK = threading.Lock()


def log(message: str) -> None:
    line = f"{time.strftime('%Y-%m-%dT%H:%M:%SZ', time.gmtime())} {message}"
    print(line, flush=True)
    with LOCK:
        with LOG.open("a") as handle:
            handle.write(line + "\n")


def set_state(**changes) -> None:
    with LOCK:
        STATE.update(changes)


def results_archive() -> bytes:
    buffer = io.BytesIO()
    with tarfile.open(fileobj=buffer, mode="w:gz") as archive:
        if RESULTS.exists():
            archive.add(str(RESULTS), arcname="results")
        if LOG.exists():
            archive.add(str(LOG), arcname="pod.log")
    return buffer.getvalue()


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *args) -> None:
        pass

    def reply(self, code: int, body: bytes, kind: str = "application/json") -> None:
        self.send_response(code)
        self.send_header("Content-Type", kind)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def allowed(self) -> bool:
        if self.headers.get("X-Run-Token") != TOKEN:
            self.reply(403, b'{"error":"forbidden"}')
            return False
        return True

    def do_GET(self) -> None:  # noqa: N802 - http.server's name
        if self.path == "/ping":
            self.reply(200, b'{"ok":true}')
            return
        if not self.allowed():
            return
        if self.path == "/status":
            with LOCK:
                body = json.dumps(dict(STATE, now_epoch=time.time())).encode()
            self.reply(200, body)
        elif self.path == "/log":
            text = LOG.read_bytes()[-20000:] if LOG.exists() else b""
            self.reply(200, text, "text/plain")
        elif self.path == "/results":
            self.reply(200, results_archive(), "application/gzip")
        else:
            self.reply(404, b'{"error":"not found"}')

    def do_PUT(self) -> None:  # noqa: N802
        if not self.allowed():
            return
        length = int(self.headers.get("Content-Length") or 0)
        data = self.rfile.read(length)
        if not self.path.startswith("/upload?part="):
            self.reply(404, b'{"error":"not found"}')
            return
        part = int(self.path.split("=", 1)[1])
        with LOCK:
            if part == 0 and BUNDLE.exists():
                BUNDLE.unlink()
            expected = STATE.get("next_part", 0)
            if part != expected:
                self.reply(409, json.dumps({"error": "wrong part", "expected": expected}).encode())
                return
            with BUNDLE.open("ab") as handle:
                handle.write(data)
            STATE["next_part"] = part + 1
            STATE["uploaded_bytes"] = BUNDLE.stat().st_size
        self.reply(200, json.dumps({"part": part, "bytes": len(data)}).encode())

    def do_POST(self) -> None:  # noqa: N802
        if not self.allowed():
            return
        if self.path.startswith("/unpack?sha256="):
            wanted = self.path.split("=", 1)[1]
            digest = hashlib.sha256(BUNDLE.read_bytes()).hexdigest() if BUNDLE.exists() else None
            if digest != wanted:
                with LOCK:
                    STATE["next_part"] = 0
                self.reply(409, json.dumps({"error": "sha256 differs", "got": digest}).encode())
                return
            with tarfile.open(BUNDLE) as archive:
                for member in archive.getmembers():
                    if member.name.startswith("/") or ".." in Path(member.name).parts:
                        raise ValueError(f"unsafe path in the bundle: {member.name}")
                archive.extractall(ROOT)
            set_state(bundle_sha256=digest, phase="bundle unpacked")
            log(f"bundle unpacked, sha256 {digest}")
            self.reply(200, json.dumps({"sha256": digest}).encode())
        else:
            self.reply(404, b'{"error":"not found"}')


def download_weights() -> None:
    sys.path.insert(0, str(HARNESS))
    import setups

    model = setups.QWEN3_8B
    target = Path(model.dir)
    if DRY:
        set_state(weights={"skipped": "dry run"})
        return
    started = time.monotonic()
    log(f"downloading {model.id} at {model.revision} into {target}")
    command = ["python3", "-c", "import sys; from huggingface_hub import snapshot_download; "
               "snapshot_download(sys.argv[1], revision=sys.argv[2], local_dir=sys.argv[3], allow_patterns=['*.json', '*.safetensors', '*.txt', '*.jinja', 'LICENSE'])",
               model.id, model.revision, str(target)]
    for attempt in range(1, 4):
        done = subprocess.run(command, capture_output=True, text=True)
        if done.returncode == 0:
            break
        log(f"weights download attempt {attempt} failed: {(done.stdout + done.stderr)[-800:]}")
        time.sleep(20)
    else:
        raise RuntimeError("the weights did not download in three attempts")
    (target / ".complete").write_text(model.revision + "\n")
    files = [path for path in target.rglob("*") if path.is_file() and ".cache" not in path.parts]
    set_state(weights={"seconds": round(time.monotonic() - started, 1), "files": len(files), "bytes": sum(path.stat().st_size for path in files)})
    log(f"weights ready: {STATE['weights']}")


def runpod_facts() -> dict:
    keys = ("RUNPOD_POD_ID", "RUNPOD_DC_ID", "RUNPOD_GPU_COUNT", "RUNPOD_CPU_COUNT", "CUDA_VERSION")
    facts = {key.lower(): os.environ.get(key, "unknown") for key in keys}
    try:
        facts["memory_total_kib"] = int(next(line.split()[1] for line in Path("/proc/meminfo").read_text().splitlines() if line.startswith("MemTotal")))
    except (OSError, StopIteration, ValueError):
        facts["memory_total_kib"] = None
    return facts


GPU_CHECK = ("import json, os, torch; torch.cuda.init(); x = torch.ones(1024, device='cuda'); "
             "print(json.dumps({'torch': torch.__version__, 'torch_cuda': torch.version.cuda, 'device': torch.cuda.get_device_name(0), "
             "'capability': list(torch.cuda.get_device_capability(0)), 'sum': float((x * 2).sum().item()), "
             "'cuda_visible_devices': os.environ.get('CUDA_VISIBLE_DEVICES'), 'nvidia_visible_devices': os.environ.get('NVIDIA_VISIBLE_DEVICES')}))")


def gpu_check() -> dict:
    """Attempt 1's servers all died in CUDA initialisation (`CUDA unknown error`) before any
    model loaded. This runs the same initialisation in the image's own Python, plus one tensor
    operation, before the weights are fetched."""
    if DRY:
        return {"passed": True, "skipped": "dry run"}
    smi = subprocess.run(["nvidia-smi", "--query-gpu=name,uuid,driver_version,memory.total,power.limit", "--format=csv,noheader"],
                         capture_output=True, text=True, timeout=60)
    done = subprocess.run(["python3", "-c", GPU_CHECK], capture_output=True, text=True, timeout=300)
    check = {"passed": done.returncode == 0, "nvidia_smi": smi.stdout.strip()[:300], "output": done.stdout.strip()[-600:],
             "error": (done.stderr.strip().splitlines() or [""])[-1][-400:] if done.returncode else None}
    return check


CU_INIT = ("import ctypes, json; lib = ctypes.CDLL('libcuda.so.1'); code = lib.cuInit(0); version = ctypes.c_int(0); "
           "lib.cuDriverGetVersion(ctypes.byref(version)); "
           "maps = sorted({line.split()[-1] for line in open('/proc/self/maps') if 'libcuda' in line}); "
           "print(json.dumps({'cuInit': code, 'driver_api_version': version.value, 'libcuda_loaded': maps}))")
DIAGNOSTICS = (
    ("driver", "cat /proc/driver/nvidia/version"),
    ("devices", "ls -l /dev/nvidia* 2>&1"),
    ("ldconfig_libcuda", "ldconfig -p | grep -E 'libcuda|libnvidia-ml' 2>&1"),
    ("compat_folder", "ls -l /usr/local/cuda/compat /usr/local/cuda-13.0/compat 2>&1 | head -20"),
    ("ld_so_conf", "cat /etc/ld.so.conf.d/* 2>&1"),
    ("env", "env | grep -E 'CUDA|NVIDIA|LD_' | sort"),
    ("smi_q", "nvidia-smi -q | grep -iE 'driver version|cuda version|persistence|mig mode|compute mode|virtualization|addressing|product brand|product architecture' 2>&1"),
    ("cuinit_default", f"python3 -c \"{CU_INIT}\" 2>&1 | tail -3"),
    ("cuinit_no_ld_library_path", f"env -u LD_LIBRARY_PATH python3 -c \"{CU_INIT}\" 2>&1 | tail -3"),
    ("torch_default", f"python3 -c \"{GPU_CHECK}\" 2>&1 | tail -2"),
    ("torch_no_ld_library_path", f"env -u LD_LIBRARY_PATH python3 -c \"{GPU_CHECK}\" 2>&1 | tail -2"),
    ("torch_after_30s", f"sleep 30; python3 -c \"{GPU_CHECK}\" 2>&1 | tail -2"),
)


def diagnose() -> None:
    """FT_DIAG=1: no weights, no servers. Records why CUDA does or does not start here."""
    found = {}
    for name, command in DIAGNOSTICS:
        try:
            done = subprocess.run(["bash", "-c", command], capture_output=True, text=True, timeout=180)
            found[name] = (done.stdout + done.stderr).strip()[-3000:]
        except Exception as failure:  # noqa: BLE001 - recorded
            found[name] = f"{type(failure).__name__}: {failure}"
        log(f"diag {name}: {found[name][:300]}")
    (RESULTS / "diagnostics.json").write_text(json.dumps(found, indent=1) + "\n")
    set_state(diagnostics=found, phase="diagnostics done", done=True)


def run_servers() -> None:
    if os.environ.get("FT_DIAG") == "1":
        diagnose()
        return
    while not (HARNESS / "runner.py").exists():
        if time.time() > DEADLINE:
            return
        time.sleep(2)
    check = gpu_check()
    set_state(gpu_check=check)
    log(f"gpu check: {json.dumps(check)}")
    if not check["passed"]:
        set_state(phase="gpu check failed", done=True)
        return
    weights = threading.Thread(target=download_weights_safe, daemon=True)
    weights.start()
    weights.join()
    if STATE.get("weights", {}).get("error"):
        set_state(phase="weights failed", done=True)
        return
    sys.path.insert(0, str(HARNESS))
    import runner
    import setups

    runner.RESULTS_DIR = str(RESULTS)
    for key in setups.PROMPT_FILES:
        setups.PROMPT_FILES[key]["path"] = str(ROOT / "prompts" / Path(setups.PROMPT_FILES[key]["path"]).name)
    manifests = {"v1": json.loads((HARNESS / "prompts-manifest.json").read_text())["sha256"],
                 "v2": json.loads((HARNESS / "prompts-v2-manifest.json").read_text())["prompts"]["sha256"],
                 "quality": json.loads((HARNESS / "prompts-v2-manifest.json").read_text())["quality"]["sha256"]}
    plan = setups.RTX4090_8B_PLAN
    seen: dict = {}
    order = setups.RTX4090_ORDER_ONE if os.environ.get("FT_SERVERS_PER_SETUP") == "1" else setups.RTX4090_ORDER
    set_state(order=list(order))
    for setup_id in order:
        seen[setup_id] = seen.get(setup_id, 0) + 1
        index = seen[setup_id]
        entry = {"setup": setup_id, "server_index": index}
        STATE["servers"].append(entry)
        if time.time() + SERVER_SECONDS > DEADLINE - 120:
            entry["skipped"] = "it would not fit before the pod's deadline"
            log(f"{setup_id}#{index}: skipped, it would not fit before the deadline")
            continue
        set_state(phase=f"measuring {setup_id}#{index}")
        entry["started_epoch"] = time.time()
        result = runner.run_job(setup_id, "measure", index, RUN_ID, manifests, dry=DRY, expect_gpu="4090", plan_id=plan.id)
        result["runpod"] = runpod_facts()
        path = RESULTS / RUN_ID / f"{setup_id}-s{index}.json"
        path.write_text(json.dumps(result) + "\n")
        entry.update(ended_epoch=time.time(), error=result.get("error"), cells=len(result.get("cells") or []),
                     task_items=len((result.get("quality") or {}).get("items") or []), startup_seconds=result.get("startup_seconds"))
        log(f"{setup_id}#{index}: done, cells {entry['cells']}, task items {entry['task_items']}, error {entry['error']}")
    set_state(phase="done; holding results until collected", done=True)


def download_weights_safe() -> None:
    try:
        download_weights()
    except Exception as failure:  # noqa: BLE001 - recorded, the run stops
        set_state(weights={"error": f"{type(failure).__name__}: {failure}"})
        log(f"weights failed: {failure}")


def run_servers_safe() -> None:
    try:
        run_servers()
    except Exception:  # noqa: BLE001 - recorded; the pod still holds what it has
        log("run failed:\n" + traceback.format_exc()[-3000:])
        set_state(phase="run failed", done=True)


def terminate_self() -> None:
    """At the deadline: delete this pod with the key RunPod injects. In a dry run, exit."""
    while time.time() < DEADLINE:
        time.sleep(15)
    log("deadline reached: terminating this pod")
    if DRY:
        os._exit(0)
    pod, key = os.environ.get("RUNPOD_POD_ID"), os.environ.get("RUNPOD_API_KEY")
    for attempt in range(10):
        try:
            request = urllib.request.Request(f"https://api.runpod.io/v2/pods/{pod}", method="DELETE", headers={"Authorization": f"Bearer {key}"})
            with urllib.request.urlopen(request, timeout=30) as response:
                log(f"self-termination answered {response.status}")
                return
        except Exception as failure:  # noqa: BLE001 - keep trying; the laptop also terminates
            log(f"self-termination attempt {attempt + 1} failed: {failure}")
            time.sleep(30)
    os._exit(1)


def main() -> None:
    ROOT.mkdir(parents=True, exist_ok=True)
    RESULTS.mkdir(parents=True, exist_ok=True)
    log(f"pod up; run {RUN_ID}; deadline in {DEADLINE - time.time():.0f} s; dry {DRY}")
    threading.Thread(target=terminate_self, daemon=True).start()
    threading.Thread(target=run_servers_safe, daemon=True).start()
    ThreadingHTTPServer(("0.0.0.0", PORT), Handler).serve_forever()


if __name__ == "__main__":
    main()
