"""Fast-track map: serving setups of Qwen3.8-27B-FP8 on one GPU each, on Modal.

Development tool. Each container starts one setup's server and measures it from inside the
same container (runner.py, loadgen.py), so the laptop and the internet are not in the
numbers. A plan (setups.py) fixes the GPU, the setups and the traffic: `h200-fast-track`
(rules-2026-11-23.md) or `h100-map` (rules-h100-map-2026-11-23.md). FAST_TRACK_PLAN picks
it; README.md has the commands.

    uv run --no-project --with modal==1.6.4 modal run tools/fast-track-map/fast_track.py --action preflight
    ...                                             --action build-prompts
    ...                                             --action dry
    ...                                             --action check --setups-csv vllm-publisher,sglang-fp8 --budget-usd 2.50
    ...                                             --action measure --budget-usd 40

Spend guards: a pinned GPU type, retries=0, one call per container, a function timeout, a
budget the run refuses to exceed at list prices, and a wall-clock cancel from this process
for every call (a container that fails while starting is otherwise retried without end).
Modal's billing report is the authority: `modal billing report --for today --show-resources`.
"""

from __future__ import annotations

import json
import os
import sys
import time
from pathlib import Path

import modal

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
import prompts as prompt_set  # noqa: E402
import prompts_v2  # noqa: E402
import runner  # noqa: E402
import setups  # noqa: E402

APP_NAME = "infercrane-fast-track-map"
# The plan is read where the command runs. A container gets its plan as an argument.
PLAN = setups.PLANS[os.environ.get("FAST_TRACK_PLAN", setups.H200_PLAN.id)]
# FAST_TRACK_GPU overrides the plan's GPU for serving checks only (the measured run
# refuses it). "H100!" stops Modal from handing out a larger GPU for an H100 request.
GPU = os.environ.get("FAST_TRACK_GPU", PLAN.gpu).strip().upper()
if GPU not in ("H200", "H100", "L4"):
    raise ValueError("FAST_TRACK_GPU must be H200, H100 or L4")
GPU_REQUEST = "H100!" if GPU == "H100" else GPU
# An L4 server runs an 8B model: half the cores and two thirds of the memory are enough.
GPU_CPU, GPU_MEMORY_MIB = (4.0, 32768) if GPU == "L4" else (8.0, 49152)
# Modal list prices per second (GPU rates as in tools/modal-openrouter-qwen38, CPU and
# memory as in tools/poc-modal/broker.py; L4 read from modal.com/pricing on 2026-11-25).
GPU_PER_SECOND = {"H200": 4.5396 / 3600, "H100": 3.9492 / 3600, "L4": 0.000222}
CORE_PER_SECOND, GIB_PER_SECOND = 0.0000131, 0.00000222
GPU_TIMEOUT_SECONDS = PLAN.function_timeout_seconds  # hard cap per container
CANCEL_MARGIN_SECONDS = 120  # the caller cancels this long after a mode's own limit
QUEUE_SECONDS = {"check": 15 * 60, "measure": 30 * 60}  # waiting for a GPU is not billed
MANIFEST = HERE / "prompts-manifest.json"
MANIFEST_V2 = HERE / "prompts-v2-manifest.json"
# In the container this file sits in /root and the repository is not there.
GDN_PATCH = (HERE.parents[1] if len(HERE.parents) > 1 else HERE) / "deploy" / "openrouter" / "qwen38-sglang-0520" / "patch_gdn_precision.py"
LOCAL_MODULES = ("setups", "loadgen", "runner", "fake_server", "prompts", "prompts_v2", "quality",
                 *(("planner_setups",) if (HERE / "planner_setups.py").exists() else ()))

app = modal.App(APP_NAME)
weights = modal.Volume.from_name("infercrane-poc-modal-weights")
data = modal.Volume.from_name("infercrane-fast-track-map", create_if_missing=True)
status = modal.Dict.from_name("infercrane-fast-track-map-status", create_if_missing=True)
VOLUMES = {"/weights": weights, "/fasttrack": data}


def _engine_image(reference: str) -> modal.Image:
    # Modal's own Python 3.12 runs the function; the engine keeps the image's Python.
    return modal.Image.from_registry(reference, add_python="3.12").entrypoint([]).add_local_python_source(*LOCAL_MODULES)


vllm_image = _engine_image(setups.VLLM_IMAGE)
sglang_image = _engine_image(setups.SGLANG_IMAGE)
sglang_current_image = _engine_image(setups.SGLANG_CURRENT_IMAGE)
if GDN_PATCH.exists():
    sglang_image = sglang_image.add_local_file(GDN_PATCH, runner.GDN_PATCH)
builder_image = (modal.Image.debian_slim(python_version="3.12")
                 .pip_install("tokenizers==0.23.3", "pyarrow==26.0.1", "huggingface_hub==1.1.4")
                 .add_local_python_source(*LOCAL_MODULES))


def rate_per_second(gpu: str = GPU) -> float:
    return GPU_PER_SECOND[gpu] + GPU_CPU * CORE_PER_SECOND + GPU_MEMORY_MIB / 1024 * GIB_PER_SECOND


def _job(setup_id: str, mode: str, server_index: int, run_id: str, prompts_sha256: dict, tag: str, dry: bool, expect_gpu: str, plan_id: str,
         any_driver: bool = False) -> dict:
    return runner.run_job(setup_id, mode, server_index, run_id, prompts_sha256, dry=dry, expect_gpu=expect_gpu,
                          commit=data.commit, on_start=lambda epoch: status.put(tag, epoch), plan_id=plan_id, any_driver=any_driver)


GPU_OPTIONS = dict(gpu=GPU_REQUEST, cpu=GPU_CPU, memory=GPU_MEMORY_MIB, volumes=VOLUMES, timeout=GPU_TIMEOUT_SECONDS, retries=0,
                   max_containers=setups.BATCH_SIZE, single_use_containers=True)
CPU_OPTIONS = dict(cpu=2.0, memory=4096, volumes=VOLUMES, timeout=20 * 60, retries=0, max_containers=2, single_use_containers=True)


@app.function(image=vllm_image, **GPU_OPTIONS)
def gpu_vllm(setup_id: str, mode: str, server_index: int, run_id: str, prompts_sha256: dict, tag: str, expect_gpu: str, plan_id: str,
             any_driver: bool = False) -> dict:
    return _job(setup_id, mode, server_index, run_id, prompts_sha256, tag, False, expect_gpu, plan_id, any_driver)


@app.function(image=sglang_image, **GPU_OPTIONS)
def gpu_sglang(setup_id: str, mode: str, server_index: int, run_id: str, prompts_sha256: dict, tag: str, expect_gpu: str, plan_id: str,
               any_driver: bool = False) -> dict:
    return _job(setup_id, mode, server_index, run_id, prompts_sha256, tag, False, expect_gpu, plan_id, any_driver)


@app.function(image=sglang_current_image, **GPU_OPTIONS)
def gpu_sglang_current(setup_id: str, mode: str, server_index: int, run_id: str, prompts_sha256: dict, tag: str, expect_gpu: str, plan_id: str,
                       any_driver: bool = False) -> dict:
    return _job(setup_id, mode, server_index, run_id, prompts_sha256, tag, False, expect_gpu, plan_id, any_driver)


def _cpu(image_key: str, action: str, setup_id: str, mode: str, run_id: str, prompts_sha256: dict | None, tag: str, plan_id: str) -> dict:
    return _preflight(image_key) if action == "preflight" else _job(setup_id, mode, 0, run_id, prompts_sha256 or {}, tag, True, "", plan_id)


@app.function(image=vllm_image, **CPU_OPTIONS)
def cpu_vllm(action: str, setup_id: str = "", mode: str = "check", run_id: str = "", prompts_sha256: dict | None = None, tag: str = "",
             plan_id: str = runner.DEFAULT_PLAN) -> dict:
    return _cpu("vllm", action, setup_id, mode, run_id, prompts_sha256, tag, plan_id)


@app.function(image=sglang_image, **CPU_OPTIONS)
def cpu_sglang(action: str, setup_id: str = "", mode: str = "check", run_id: str = "", prompts_sha256: dict | None = None, tag: str = "",
               plan_id: str = runner.DEFAULT_PLAN) -> dict:
    return _cpu("sglang", action, setup_id, mode, run_id, prompts_sha256, tag, plan_id)


@app.function(image=sglang_current_image, **CPU_OPTIONS)
def cpu_sglang_current(action: str, setup_id: str = "", mode: str = "check", run_id: str = "", prompts_sha256: dict | None = None, tag: str = "",
                       plan_id: str = runner.DEFAULT_PLAN) -> dict:
    return _cpu("sglang-current", action, setup_id, mode, run_id, prompts_sha256, tag, plan_id)


@app.function(image=vllm_image, **dict(GPU_OPTIONS, max_containers=1))
def gpu_vllm_screen(setup_ids: list, run_id: str, prompts_sha256: dict, tag: str, expect_gpu: str, plan_id: str) -> dict:
    """A screen: every setup in turn on this one machine (runner.run_screen)."""
    return runner.run_screen(list(setup_ids), run_id, prompts_sha256, plan_id, dry=False, expect_gpu=expect_gpu, commit=data.commit,
                             on_start=lambda epoch: status.put(tag, epoch))


@app.function(image=vllm_image, **CPU_OPTIONS)
def cpu_vllm_screen(setup_ids: list, run_id: str, tag: str, plan_id: str) -> dict:
    """The same screen on CPU with stand-in servers and short windows: the path, no numbers."""
    return runner.run_screen(list(setup_ids), run_id, {}, plan_id, dry=True, commit=data.commit, on_start=lambda epoch: status.put(tag, epoch),
                             window=4.0, warmup=1.0, tasks=12)


@app.function(image=builder_image, cpu=2.0, memory=8192, volumes=VOLUMES, timeout=40 * 60, retries=0)
def download_weights(model_id: str, revision: str, folder: str) -> dict:
    """Stages a public model's weights at one commit on the weights volume, with the marker
    the runner checks. Safetensors, config and tokenizer files only."""
    from huggingface_hub import snapshot_download

    path = snapshot_download(model_id, revision=revision, local_dir=folder,
                             allow_patterns=["*.safetensors", "*.json", "*.txt", "*.jinja", "tokenizer*", "*.model"])
    files = [item for item in Path(path).rglob("*") if item.is_file() and ".cache" not in item.parts]
    (Path(folder) / ".complete").write_text(revision)
    weights.commit()
    return {"model": model_id, "revision": revision, "folder": folder, "files": len(files), "bytes": sum(item.stat().st_size for item in files)}


IMAGES = {"vllm": setups.VLLM_IMAGE, "sglang": setups.SGLANG_IMAGE, "sglang-current": setups.SGLANG_CURRENT_IMAGE}
FUNCTIONS = {setups.VLLM_IMAGE: (gpu_vllm, cpu_vllm), setups.SGLANG_IMAGE: (gpu_sglang, cpu_sglang),
             setups.SGLANG_CURRENT_IMAGE: (gpu_sglang_current, cpu_sglang_current)}


@app.function(image=builder_image, cpu=2.0, memory=8192, volumes=VOLUMES, timeout=30 * 60, retries=0)
def build_prompts() -> dict:
    manifest = prompt_set.build(f"{setups.MODEL_DIR}/tokenizer.json", runner.PROMPTS_PATH, {"model": setups.MODEL_ID, "revision": setups.MODEL_REVISION})
    data.commit()
    return manifest


@app.function(image=builder_image, cpu=2.0, memory=16384, volumes=VOLUMES, timeout=30 * 60, retries=0)
def build_prompts_v2() -> dict:
    files = setups.PROMPT_FILES
    manifest = prompts_v2.build(f"{setups.MODEL_DIR}/tokenizer.json", files["v1"]["path"], files["v2"]["path"], files["quality"]["path"],
                                {"model": setups.MODEL_ID, "revision": setups.MODEL_REVISION})
    data.commit()
    return manifest


def _preflight(image_key: str) -> dict:
    """No GPU: what the image holds, and whether its engine knows every flag we pass."""
    import subprocess

    own = [setup for setup in setups.SETUPS.values() if setup.image == IMAGES[image_key]]
    engine = own[0].engine
    facts: dict = {"engine": engine, "image": own[0].image, "function_python": sys.version.split()[0],
                   "env": {name: os.environ.get(name) for name in ("PATH", "PYTHONPATH", "LD_LIBRARY_PATH", "VIRTUAL_ENV")}}
    executable = runner.engine_executable(own[0])
    facts["executable"] = executable
    python = executable[0]
    if engine == "vllm" or own[0].launcher == "serve":
        shebang = Path(executable[0]).read_bytes().splitlines()[0].decode(errors="replace")
        facts["shebang"] = shebang
        python = shebang[2:].strip().split()[0] if shebang.startswith("#!") else "python3"
    packages = ("vllm", "sglang", "torch", "transformers", "tokenizers", "flashinfer-python", "sgl-kernel", "sglang-kernel", "triton", "xformers", "fastsafetensors")
    probe = ("import importlib.metadata as m, json\nout = {}\n"
             f"for name in {packages!r}:\n    try:\n        out[name] = m.version(name)\n    except m.PackageNotFoundError:\n        pass\nprint(json.dumps(out))")
    done = subprocess.run([python, "-c", probe], capture_output=True, text=True, env=runner.engine_env({}), timeout=300)
    facts["versions"] = json.loads(done.stdout.strip().splitlines()[-1]) if done.returncode == 0 and done.stdout.strip() else {"error": (done.stdout + done.stderr)[-800:]}
    help_commands = [[*executable, "serve", "--help=all"], [*executable, "serve", "--help"]] if engine == "vllm" else [[*executable, "--help"]]
    help_text = ""
    for command in help_commands:
        done = subprocess.run(command, capture_output=True, text=True, env=runner.engine_env({}), timeout=600)
        help_text += done.stdout + done.stderr
    facts["help_chars"] = len(help_text)
    facts["help_head"] = help_text[:3000]
    facts["flags"] = {setup.id: {flag: flag in help_text for flag in setup.flags} for setup in own}
    facts["help_failed"] = "Traceback" in help_text
    if engine == "vllm":
        package = subprocess.run([python, "-c", "import vllm, os; print(os.path.dirname(vllm.__file__))"], capture_output=True, text=True, env=runner.engine_env({}), timeout=300).stdout.strip()
        facts["package_dir"] = package
        grep = subprocess.run(["grep", "-rIl", "VLLM_USE_RUST_FRONTEND", package], capture_output=True, text=True, timeout=120)
        facts["rust_frontend_mentions"] = grep.stdout.strip().splitlines()[:12]
        lines = subprocess.run(["grep", "-rIn", "-i", "rust_frontend\\|RustFrontend", package], capture_output=True, text=True, timeout=120)
        facts["rust_frontend_lines"] = [line[-260:] for line in lines.stdout.strip().splitlines()[:40]]
        # vLLM 0.34.0 cannot print its help without a GPU, so the flags are also looked up in its source.
        sources = "\n".join(path.read_text(errors="replace") for path in [Path(package) / "engine" / "arg_utils.py", *sorted((Path(package) / "entrypoints").rglob("cli_args.py"))] if path.exists())
        facts["flags_in_source"] = {setup.id: {flag: (flag in sources or flag.lstrip("-").replace("-", "_") in sources) for flag in setup.flags} for setup in own}
        envs_lines = (Path(package) / "envs.py").read_text(errors="replace").splitlines()
        facts["rust_frontend_resolution"] = envs_lines[610:665]
        model_lines = (Path(package) / "config" / "model.py").read_text(errors="replace").splitlines()
        facts["rust_frontend_model_notes"] = model_lines[1100:1135]
        found = subprocess.run("find / -xdev \\( -name 'vllm-rs*' -o -name 'vllm_rs*' \\) -not -path '/proc/*' 2>/dev/null | head -20", shell=True, capture_output=True, text=True, timeout=300)
        facts["vllm_rs_files"] = found.stdout.strip().splitlines()
        binaries = [path for path in facts["vllm_rs_files"] if os.path.isfile(path) and os.access(path, os.X_OK)]
        if binaries:
            shown = subprocess.run([binaries[0], "--help"], capture_output=True, text=True, timeout=60)
            facts["vllm_rs_help"] = (shown.stdout + shown.stderr)[:2500]
        listed = subprocess.run([python, "-m", "pip", "list"], capture_output=True, text=True, env=runner.engine_env({}), timeout=300)
        facts["packages_named_like_a_frontend"] = [line for line in listed.stdout.splitlines() if any(word in line.lower() for word in ("vllm", "rust", "frontend"))]
        find = subprocess.run(f"find {package} / -maxdepth 4 \\( -iname '*rust*frontend*' -o -iname 'vllm-frontend*' -o -iname 'vllm_rs*' \\) 2>/dev/null | head -20",
                              shell=True, capture_output=True, text=True, timeout=120)
        facts["rust_frontend_files"] = find.stdout.strip().splitlines()
    elif own[0].gdn_patch:
        try:
            facts["gdn_precision_patch"] = runner.apply_gdn_patch(own[0])
        except Exception as failure:  # noqa: BLE001 - the preflight reports it
            facts["gdn_precision_patch"] = {"error": str(failure)[-800:]}
    facts["weights"] = runner.weights_facts()
    facts["prompts_file"] = os.path.getsize(runner.PROMPTS_PATH) if os.path.exists(runner.PROMPTS_PATH) else None
    return facts


def _function(setup_id: str, dry: bool):
    return FUNCTIONS[setups.SETUPS[setup_id].image][1 if dry else 0]


def _still_running(failure: BaseException) -> bool:
    # FunctionCall.get(timeout=...) raises TimeoutError while the call has no result yet.
    return type(failure).__name__ == "TimeoutError"


def run_batch(jobs: list[tuple[str, int]], mode: str, run_id: str, prompts_sha256: dict, dry: bool, out: Path) -> list[dict]:
    """Starts the jobs together and waits for all of them. Every call is cancelled when it
    has no GPU after the queue limit, when it outlives its mode's limit, and in any case
    before this function returns."""
    pending, results = {}, []

    def spawn(setup_id: str, index: int, tag: str, any_driver: bool = False):
        if dry:
            return _function(setup_id, True).spawn("dry", setup_id, mode, run_id, prompts_sha256, tag, PLAN.id)
        return _function(setup_id, False).spawn(setup_id, mode, index, run_id, prompts_sha256, tag, GPU, PLAN.id, any_driver)

    try:
        for setup_id, index in jobs:
            tag = f"{run_id}:{setup_id}:{index}"
            call = spawn(setup_id, index, tag)
            pending[tag] = {"call": call, "setup": setup_id, "index": index, "spawned": time.time(), "started": None, "refused": [], "respawn_at": None}
            print(f"spawned {tag} ({call.object_id})", flush=True)
            time.sleep(3)
        while pending:
            for tag, job in list(pending.items()):
                if job.get("respawn_at"):
                    # Waiting to start again after a host with another driver.
                    if time.time() < job["respawn_at"]:
                        time.sleep(1)
                        continue
                    take_any = PLAN.driver_take_any and len(job["refused"]) >= PLAN.driver_restarts
                    job.update(call=spawn(job["setup"], job["index"], tag, any_driver=take_any), spawned=time.time(), started=None, respawn_at=None)
                    print(f"spawned {tag} ({job['call'].object_id})", flush=True)
                    continue
                outcome = None
                try:
                    outcome = job["call"].get(timeout=5)
                except Exception as failure:  # noqa: BLE001 - one lost job does not void the others
                    if not _still_running(failure):
                        outcome = {"error": f"{type(failure).__name__}: {str(failure)[-800:]}"}
                if outcome is None:
                    now = time.time()
                    if job["started"] is None:
                        job["started"] = status.get(tag, None)
                        if job["started"]:
                            print(f"{tag}: container started after {job['started'] - job['spawned']:.0f} s", flush=True)
                    if job["started"] is None and now - job["spawned"] > QUEUE_SECONDS[mode]:
                        outcome = {"error": f"no {GPU} was scheduled within {QUEUE_SECONDS[mode] // 60} minutes; cancelled", "not_scheduled": True}
                    elif job["started"] is not None and now - job["started"] > _limit(job["setup"], mode):
                        outcome = {"error": f"cancelled at the wall-clock limit of {_limit(job['setup'], mode)} s after its start"}
                if outcome is None:
                    continue
                job["call"].cancel(terminate_containers=True)
                if outcome.get("refused"):
                    # A host with another NVIDIA driver: the container stopped before the model loaded.
                    job["refused"].append({"driver": outcome["refused"].get("driver"), "container_seconds": outcome.get("container_seconds"),
                                           "call": job["call"].object_id, "region": (outcome.get("facts") or {}).get("modal_region")})
                    if len(job["refused"]) <= PLAN.driver_restarts:
                        wait = setups.driver_wait_seconds(len(job["refused"]))
                        print(f"{tag}: host refused for NVIDIA driver {outcome['refused'].get('driver')} after {outcome.get('container_seconds')} s; "
                              f"start {len(job['refused']) + 1} follows in {wait} s", flush=True)
                        try:
                            status.pop(tag)
                        except Exception:  # noqa: BLE001 - a missing key is fine
                            pass
                        job["respawn_at"] = time.time() + wait
                        continue
                    outcome["error"] = (f"not measured: {len(job['refused'])} starts in a row landed on hosts with another NVIDIA driver "
                                        f"({', '.join(sorted({str(host['driver']) for host in job['refused']}))}); the run wants {PLAN.driver}")
                outcome["refused_hosts"] = job["refused"]
                outcome.setdefault("setup", setups.SETUPS[job["setup"]].describe())
                outcome.setdefault("server_index", job["index"])
                outcome["call"] = {"id": job["call"].object_id, "tag": tag, "spawned_epoch": job["spawned"], "started_epoch": job["started"] or outcome.get("started_epoch"),
                                   "queue_seconds": round((job["started"] or outcome.get("started_epoch") or time.time()) - job["spawned"], 1)}
                path = out / f"{job['setup']}-s{job['index']}.json"
                path.write_text(json.dumps(outcome, indent=1) + "\n")
                print(f"{tag}: done in {outcome.get('container_seconds', '?')} s, {('error: ' + str(outcome['error'])[:300]) if outcome.get('error') else 'no error'}; wrote {path}", flush=True)
                results.append(outcome)
                del pending[tag]
    finally:
        for job in pending.values():
            job["call"].cancel(terminate_containers=True)
        for tag in [f"{run_id}:{setup_id}:{index}" for setup_id, index in jobs]:
            try:
                status.pop(tag)
            except Exception:  # noqa: BLE001 - a missing key is fine
                pass
    return results


def _limit(setup_id: str, mode: str) -> int:
    """When the caller cancels a container: its own limit plus a margin."""
    return setups.limit_seconds(PLAN, setup_id, mode) + CANCEL_MARGIN_SECONDS


def _at_limit(jobs: list[tuple[str, int]], mode: str) -> float:
    """What the jobs cost at list prices if each runs to its cancel."""
    return sum(_limit(setup_id, mode) for setup_id, _ in jobs) * rate_per_second()


def _spend(results: list[dict], gpu: str = GPU) -> float:
    seconds = sum((result.get("container_seconds") or 0) + sum(host.get("container_seconds") or 0 for host in result.get("refused_hosts") or [])
                  for result in results)
    return round(seconds * rate_per_second(gpu), 2)


def _manifest_sha256(required: bool) -> dict:
    """The sha256 of each prompt file the plan reads, from the committed manifests."""
    digests = {}
    for key in PLAN.files:
        entry = setups.PROMPT_FILES[key]
        manifest = HERE / entry["manifest"]
        if manifest.exists():
            pinned = json.loads(manifest.read_text())
            digests[key] = (pinned[entry["manifest_key"]] if entry["manifest_key"] else pinned)["sha256"]
        elif required:
            raise SystemExit(f"{manifest.name} is missing; run the build-prompts actions first")
    return digests


@app.local_entrypoint()
def main(action: str, setups_csv: str = "", budget_usd: float = 0.0, run_id: str = "", only: str = "", out: str = ".infercrane/fast-track-map",
         already_billed_usd: float = 0.0, track_cap_usd: float = 0.0, together: bool = False) -> None:
    """--setups-csv picks setups for dry and check; --only "setup:index,..." reruns single
    servers of a measured run; --together starts a single setup's servers in one batch. With --track-cap-usd, a batch does not start when what was
    billed before this run (--already-billed-usd), this run's estimate so far and the
    batch at its time limit would together pass the cap."""
    chosen = [name for name in setups_csv.split(",") if name] or list(PLAN.setups)
    unknown = [name for name in chosen if name not in setups.SETUPS]
    if unknown:
        raise SystemExit(f"unknown setups {unknown}; this plan's: {', '.join(PLAN.setups)}")
    run_id = run_id or f"{action}-{time.strftime('%Y%m%dT%H%M%SZ', time.gmtime())}"
    out_dir = Path(out) / run_id
    out_dir.mkdir(parents=True, exist_ok=True)
    if action == "preflight":
        for name, function in (("vllm", cpu_vllm), ("sglang", cpu_sglang), ("sglang-current", cpu_sglang_current)):
            if only and name not in only.split(","):
                continue
            call = function.spawn("preflight")
            try:
                facts = call.get(timeout=20 * 60)
            finally:
                call.cancel(terminate_containers=True)
            (out_dir / f"preflight-{name}.json").write_text(json.dumps(facts, indent=1) + "\n")
            print(json.dumps(facts, indent=1), flush=True)
        return
    if action == "build-prompts":
        call = build_prompts.spawn()
        try:
            manifest = call.get(timeout=30 * 60)
        finally:
            call.cancel(terminate_containers=True)
        manifest["built_at"] = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
        MANIFEST.write_text(json.dumps(manifest, indent=1) + "\n")
        print(json.dumps(manifest, indent=1))
        return
    if action == "build-prompts-v2":
        call = build_prompts_v2.spawn()
        try:
            manifest = call.get(timeout=30 * 60)
        finally:
            call.cancel(terminate_containers=True)
        manifest["built_at"] = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
        MANIFEST_V2.write_text(json.dumps(manifest, indent=1) + "\n")
        print(json.dumps(manifest, indent=1))
        return
    if action == "download-weights":
        call = download_weights.spawn(PLAN.model.id, PLAN.model.revision, PLAN.model.dir)
        try:
            facts = call.get(timeout=40 * 60)
        finally:
            call.cancel(terminate_containers=True)
        (out_dir / "weights.json").write_text(json.dumps(facts, indent=1) + "\n")
        print(json.dumps(facts, indent=1))
        return
    if action in ("screen", "dry-screen"):
        _screen(chosen, run_id, out_dir, budget_usd, dry=action == "dry-screen")
        return
    if action == "dry":
        # Same images and code path on CPU with a stand-in server: one job per chosen setup
        # in check mode, then one in measure mode.
        results = []
        for start in range(0, len(chosen), 2):
            results += run_batch([(name, 0) for name in chosen[start:start + 2]], "check", run_id + "-check", _manifest_sha256(False), True, out_dir)
        results += run_batch([(chosen[0], 0)], "measure", run_id + "-measure", _manifest_sha256(False), True, out_dir)
        for result in results:
            print(json.dumps({"setup": result["setup"]["id"], "mode": result.get("mode"), "error": result.get("error"),
                              "check": (result.get("check") or {}).get("passed"), "failed_steps": (result.get("check") or {}).get("failed_steps"),
                              "cells": len(result.get("cells") or [])}), flush=True)
        return
    if action not in ("check", "measure"):
        raise SystemExit("actions: preflight, build-prompts, download-weights, dry, dry-screen, check, measure, screen")
    sha256 = _manifest_sha256(True)
    if action == "check":
        batches = [[(name, 0) for name in chosen[start:start + setups.BATCH_SIZE]] for start in range(0, len(chosen), setups.BATCH_SIZE)]
    else:
        if GPU != PLAN.gpu:
            raise SystemExit(f"the measured run of plan {PLAN.id} is on {PLAN.gpu} only")
        outside = [name for name in chosen if name not in PLAN.setups and not (PLAN.id == setups.H100_PLAN.id and name in setups.PLANNER_SETUPS)]
        if outside:
            raise SystemExit(f"{outside} are not setups of plan {PLAN.id}")
        batches = setups.measure_schedule(order=chosen)
        if together:
            # A measured run of fewer setups than a batch holds: its servers start together
            # instead of one after another.
            flat = [job for batch in batches for job in batch]
            batches = [flat[start:start + setups.BATCH_SIZE] for start in range(0, len(flat), setups.BATCH_SIZE)]
        if only:
            wanted = {(item.split(":")[0], int(item.split(":")[1])) for item in only.split(",")}
            batches = [[job for job in batch if job in wanted] for batch in batches]
            batches = [batch for batch in batches if batch]
    jobs = [job for batch in batches for job in batch]
    longest = max(_limit(setup_id, action) for setup_id, _ in jobs)
    cap = _at_limit(jobs, action)
    if cap > budget_usd:
        raise SystemExit(f"{len(jobs)} {GPU} containers of at most {longest // 60} min can cost up to ${cap:.2f} at ${rate_per_second() * 3600:.2f}/h; pass --budget-usd {cap:.2f} or fewer jobs")
    print(f"{action} {run_id}, plan {PLAN.id}: {len(jobs)} {GPU} containers, at most {setups.BATCH_SIZE} at once, at most {longest // 60} min each: cap ${cap:.2f} at list prices", flush=True)
    results, skipped = [], []
    for batch in batches:
        # Billing has run about 3% above the estimate (the seconds before a container's own clock starts).
        worst = already_billed_usd + 1.03 * (_spend(results) + _at_limit(batch, action))
        if track_cap_usd and worst > track_cap_usd:
            skipped += batch
            print(f"NOT STARTED, the track cap would be passed: {batch} (billed before ${already_billed_usd:.2f}, this run so far ${_spend(results):.2f}, "
                  f"this batch at its limit ${_at_limit(batch, action):.2f}, cap ${track_cap_usd:.2f})", flush=True)
            continue
        results += run_batch(batch, action, run_id, sha256, False, out_dir)
        print(f"estimated so far: ${_spend(results):.2f} (container seconds x list price; the billing report is the authority)", flush=True)
    summary = {"run_id": run_id, "plan": PLAN.id, "action": action, "gpu": GPU, "rate_usd_per_hour": round(rate_per_second() * 3600, 4), "cap_usd": round(cap, 2),
               "estimated_usd": _spend(results), "prompts_sha256": sha256, "not_started_for_the_track_cap": skipped,
               "jobs": [{"setup": result["setup"]["id"], "server_index": result.get("server_index"), "error": result.get("error"),
                         "container_seconds": result.get("container_seconds"), "startup_seconds": result.get("startup_seconds"),
                         "queue_seconds": result["call"]["queue_seconds"], "check_passed": (result.get("check") or {}).get("passed"),
                         "failed_steps": (result.get("check") or {}).get("failed_steps"), "cells": len(result.get("cells") or []),
                         "gpu": (result.get("facts") or {}).get("name"), "driver": (result.get("facts") or {}).get("driver_version"),
                         "refused_hosts": result.get("refused_hosts") or [], "kernel_cache": result.get("kernel_cache")} for result in results]}
    (out_dir / "run.json").write_text(json.dumps(summary, indent=1) + "\n")
    print(json.dumps(summary, indent=1))


def _screen(chosen: list[str], run_id: str, out_dir: Path, budget_usd: float, dry: bool) -> None:
    """One container runs every chosen setup in turn (the first again at the end). The
    budget must cover the container to its own limit; the caller cancels it at that limit
    plus a margin, and when no GPU comes within the queue limit."""
    import screen as ranking

    limit = PLAN.limit_seconds["screen"] + CANCEL_MARGIN_SECONDS
    cap = 0.0 if dry else limit * rate_per_second()
    if cap > budget_usd:
        raise SystemExit(f"a screen of {len(chosen)} setups on one {GPU} may run {limit // 60} min: up to ${cap:.2f} at ${rate_per_second() * 3600:.2f}/h; pass --budget-usd {cap:.2f}")
    tag = f"{run_id}:screen"
    sha256 = {} if dry else _manifest_sha256(True)
    call = cpu_vllm_screen.spawn(chosen, run_id, tag, PLAN.id) if dry else gpu_vllm_screen.spawn(chosen, run_id, sha256, tag, GPU, PLAN.id)
    print(f"{'dry ' if dry else ''}screen {run_id}, plan {PLAN.id}: {', '.join(runner.screen_order(PLAN, chosen))} on one {'CPU' if dry else GPU}; "
          f"cap ${cap:.2f} at list prices ({call.object_id})", flush=True)
    spawned, started, result = time.time(), None, None
    try:
        while result is None:
            try:
                result = call.get(timeout=10)
            except Exception as failure:  # noqa: BLE001 - a lost call ends the screen with its reason
                if not _still_running(failure):
                    result = {"error": f"{type(failure).__name__}: {str(failure)[-800:]}", "runs": []}
                    break
            if result is None:
                now = time.time()
                started = started or status.get(tag, None)
                if started is None and now - spawned > QUEUE_SECONDS["measure"]:
                    result = {"error": f"no {GPU} was scheduled within {QUEUE_SECONDS['measure'] // 60} minutes; cancelled", "runs": []}
                elif started is not None and now - started > limit:
                    result = {"error": f"cancelled at the wall-clock limit of {limit} s after its start", "runs": []}
    finally:
        call.cancel(terminate_containers=True)
        try:
            status.pop(tag)
        except Exception:  # noqa: BLE001 - a missing key is fine
            pass
    seconds = result.get("container_seconds") or (time.time() - (started or time.time()))
    result["call"] = {"id": call.object_id, "spawned_epoch": spawned, "started_epoch": started,
                      "estimated_usd": 0.0 if dry else round(seconds * rate_per_second(), 2), "rate_usd_per_hour": round(rate_per_second() * 3600, 4)}
    (out_dir / "screen.json").write_text(json.dumps(result) + "\n")
    print(ranking.table(ranking.rank(result)), flush=True)
    print(f"estimated ${result['call']['estimated_usd']:.2f} (container seconds x list price; the billing report is the authority); wrote {out_dir / 'screen.json'}", flush=True)
