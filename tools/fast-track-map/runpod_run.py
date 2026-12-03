"""The laptop's side of the RTX 4090 run on RunPod (rules-rtx4090-qwen3-8b-2026-12-03.md).

    python3 runpod_run.py ACTION --state STATE_DIR [options]

Standard library only. RunPod's API v2 (https://api.runpod.io/v2) with the key in the
RUNPOD_API_KEY environment variable; the key is never printed or written anywhere.

Actions:
  price      the RTX 4090's on-demand price per cloud from RunPod's catalog
  balance    the account balance
  launch     refuses above --max-usd-per-hour; creates one on-demand pod; writes STATE_DIR/state.json
  upload     sends the bundle (harness + prompt files) to the pod and unpacks it there
  wait       polls the pod until its servers are done or the wall limit passes; collects
  collect    downloads the pod's results into STATE_DIR/results.tar.gz
  terminate  deletes the pod and checks it is gone
  billing    the pod's billing records

Every state change goes to STATE_DIR (in the workspace, not /tmp), so a crash of the laptop
leaves what is needed to find and terminate the pod.
"""

from __future__ import annotations

import argparse
import base64
import hashlib
import io
import json
import os
import secrets
import sys
import tarfile
import time
import urllib.error
import urllib.request
import zlib
from pathlib import Path

API = "https://api.runpod.io/v2"
GPU = "NVIDIA GeForce RTX 4090"
IMAGE = "vllm/vllm-openai@sha256:cf5b2fdd087eb4f6d261736967cc5cde974bd22ff4df50365f8fa419b6b4c484"
HERE = Path(__file__).resolve().parent
HARNESS_FILES = ("runner.py", "loadgen.py", "quality.py", "setups.py", "fake_server.py", "runpod_pod.py", "prompts-manifest.json", "prompts-v2-manifest.json")
PROMPT_FILES = {"prompts-v1.json": "fast-track-prompts-v1.json", "prompts-v2.json": "fast-track-prompts-v2.json", "quality-v1.json": "fast-track-quality-v1.json"}
PART_BYTES = 8 * 1024 * 1024
BOOT = "import base64,os,zlib;exec(compile(zlib.decompress(base64.b64decode(os.environ['FT_BOOT'])),'runpod_pod.py','exec'))"


def now() -> str:
    return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())


def api(method: str, path: str, body: dict | None = None, timeout: float = 60) -> tuple[int, dict | str]:
    key = os.environ.get("RUNPOD_API_KEY")
    if not key:
        raise SystemExit("RUNPOD_API_KEY is not set")
    request = urllib.request.Request(API + path, data=json.dumps(body).encode() if body is not None else None, method=method,
                                     headers={"Authorization": f"Bearer {key}", "Content-Type": "application/json", "User-Agent": "fast-track-map"})
    try:
        with urllib.request.urlopen(request, timeout=timeout) as response:
            raw = response.read().decode(errors="replace")
            status = response.status
    except urllib.error.HTTPError as error:
        raw, status = error.read().decode(errors="replace"), error.code
    try:
        return status, json.loads(raw) if raw else {}
    except ValueError:
        return status, raw[:2000]


def state_path(folder: Path) -> Path:
    return folder / "state.json"


def load_state(folder: Path) -> dict:
    return json.loads(state_path(folder).read_text())


def save_state(folder: Path, state: dict) -> None:
    folder.mkdir(parents=True, exist_ok=True)
    part = state_path(folder).with_suffix(".part")
    part.write_text(json.dumps(state, indent=1) + "\n")
    part.rename(state_path(folder))


def note(folder: Path, message: str) -> None:
    line = f"{now()} {message}"
    print(line, flush=True)
    with (folder / "driver.log").open("a") as handle:
        handle.write(line + "\n")


def price() -> dict:
    status, body = api("GET", "/catalog/gpus?include=AVAILABILITY&product=POD")
    if status != 200:
        raise SystemExit(f"catalog answered {status}: {str(body)[:500]}")
    items = body if isinstance(body, list) else body.get("data") or body.get("gpus") or body.get("items") or []
    found = next((item for item in items if item.get("id") == GPU), None)
    if not found:
        raise SystemExit(f"{GPU} is not in the catalog")
    return {"id": found["id"], "price": found.get("price"), "availability": found.get("availability"), "read_at": now()}


def pod_url(state: dict, path: str) -> str:
    if state.get("local_url"):
        return state["local_url"] + path
    return f"https://{state['pod_id']}-8888.proxy.runpod.net{path}"


def pod_call(state: dict, method: str, path: str, data: bytes | None = None, timeout: float = 90) -> tuple[int, bytes]:
    request = urllib.request.Request(pod_url(state, path), data=data, method=method,
                                     headers={"X-Run-Token": state["token"], "User-Agent": "fast-track-map", "Content-Type": "application/octet-stream"})
    try:
        with urllib.request.urlopen(request, timeout=timeout) as response:
            return response.status, response.read()
    except urllib.error.HTTPError as error:
        return error.code, error.read()
    except (urllib.error.URLError, OSError) as error:
        return 0, str(error).encode()


def launch(folder: Path, run_id: str, max_usd_per_hour: float, wall_seconds: int, cloud: str) -> dict:
    if state_path(folder).exists() and load_state(folder).get("pod_id") and not load_state(folder).get("terminated_at"):
        raise SystemExit(f"{state_path(folder)} names a pod that is not terminated; terminate it first")
    try:
        listing = price()
    except SystemExit as unreadable:  # the key may lack catalog:read; the pod's own rate is checked below
        listing = {"unreadable": str(unreadable)[:300], "read_at": now()}
    rate = (listing.get("price") or {}).get(cloud.lower())
    if rate is not None and float(rate) > max_usd_per_hour:
        raise SystemExit(f"refused: the {cloud} price is {rate} USD/h, the rules allow {max_usd_per_hour}")
    token = secrets.token_urlsafe(24)
    deadline = time.time() + wall_seconds
    boot = base64.b64encode(zlib.compress((HERE / "runpod_pod.py").read_bytes(), 9)).decode()
    body = {"name": f"fast-track-{run_id}", "image": IMAGE, "gpu": {"id": GPU, "count": 1, **({"minCudaVersion": os.environ["FT_MIN_CUDA"]} if os.environ.get("FT_MIN_CUDA") else {})}, "cloud": cloud, "disk": 80,
            "ports": ["8888/http"], "entrypoint": ["python3", "-c", BOOT],
            "env": {"FT_TOKEN": token, "FT_RUN_ID": run_id, "FT_DEADLINE_EPOCH": str(int(deadline)), "FT_BOOT": boot,
                    **({"FT_DIAG": "1"} if os.environ.get("FT_DIAG") == "1" else {}),
                    **json.loads(os.environ.get("FT_EXTRA_ENV") or "{}")}}
    if os.environ.get("FT_IMAGE"):  # diagnostics only: another image on the same kind of host
        body["image"] = os.environ["FT_IMAGE"]
    state = {"run_id": run_id, "cloud": cloud, "image": body["image"], "gpu_request": body["gpu"], "extra_env": json.loads(os.environ.get("FT_EXTRA_ENV") or "{}"), "catalog": listing, "max_usd_per_hour": max_usd_per_hour, "wall_seconds": wall_seconds,
             "deadline_epoch": int(deadline), "token": token, "requested_at": now()}
    save_state(folder, state)
    status, created = api("POST", "/pods", body)
    if status not in (200, 201, 202) or not isinstance(created, dict) or not created.get("id"):
        state["launch_error"] = {"status": status, "body": str(created)[:1500]}
        save_state(folder, state)
        raise SystemExit(f"create answered {status}: {str(created)[:800]}")
    state.update(pod_id=created["id"], created_at=now(), created_epoch=time.time(), pod_cost_usd_per_hour=created.get("cost"),
                 pod_at_create={key: created.get(key) for key in ("id", "status", "cloud", "dataCenterId", "gpu", "cost", "image", "disk")})
    save_state(folder, state)
    note(folder, f"pod {created['id']} created on {cloud} at {created.get('cost')} USD/h; wall limit {wall_seconds} s")
    cost = created.get("cost")
    if cost is None:
        _, again = api("GET", f"/pods/{created['id']}")
        cost = again.get("cost") if isinstance(again, dict) else None
    if cost is None or float(cost) > max_usd_per_hour:
        note(folder, f"refused: the pod's rate is {cost} USD/h, the rules allow {max_usd_per_hour}; terminating it now")
        terminate(folder)
        raise SystemExit("refused on price")
    return state


def build_bundle(corpus: Path) -> bytes:
    buffer = io.BytesIO()
    with tarfile.open(fileobj=buffer, mode="w:gz", compresslevel=6) as archive:
        for name in HARNESS_FILES:
            archive.add(str(HERE / name), arcname=f"harness/{name}")
        for published, source in PROMPT_FILES.items():
            archive.add(str(corpus / source), arcname=f"prompts/{published}")
    return buffer.getvalue()


def wait_ping(folder: Path, state: dict, limit: float) -> None:
    started = time.time()
    while time.time() - started < limit:
        status, _ = pod_call(state, "GET", "/ping", timeout=20)
        if status == 200:
            note(folder, f"pod answers after {time.time() - started:.0f} s")
            return
        if time.time() > state["deadline_epoch"]:
            break
        time.sleep(15)
    raise SystemExit("the pod's port never answered")


def upload(folder: Path, corpus: Path, ping_limit: float) -> None:
    state = load_state(folder)
    bundle = build_bundle(corpus)
    digest = hashlib.sha256(bundle).hexdigest()
    note(folder, f"bundle {len(bundle)} bytes, sha256 {digest}")
    wait_ping(folder, state, ping_limit)
    for attempt in range(1, 4):
        ok = True
        for part, start in enumerate(range(0, len(bundle), PART_BYTES)):
            status, body = pod_call(state, "PUT", f"/upload?part={part}", bundle[start:start + PART_BYTES])
            if status != 200:
                note(folder, f"part {part} answered {status}: {body[:200]!r}; starting the upload again")
                ok = False
                break
        if ok:
            status, body = pod_call(state, "POST", f"/unpack?sha256={digest}", b"")
            if status == 200:
                state = load_state(folder)
                state.update(bundle_sha256=digest, bundle_bytes=len(bundle), uploaded_at=now())
                save_state(folder, state)
                note(folder, "bundle unpacked on the pod")
                return
            note(folder, f"unpack answered {status}: {body[:300]!r}")
        time.sleep(10 * attempt)
    raise SystemExit("the bundle did not reach the pod")


def collect(folder: Path) -> bool:
    state = load_state(folder)
    status, body = pod_call(state, "GET", "/results", timeout=95)
    if status != 200:
        note(folder, f"results answered {status}: {body[:200]!r}")
        return False
    part = folder / "results.tar.gz.part"
    part.write_bytes(body)
    part.rename(folder / "results.tar.gz")
    note(folder, f"results collected: {len(body)} bytes")
    return True


def wait(folder: Path, every: float) -> int:
    state = load_state(folder)
    limit = state["deadline_epoch"] - 300  # collect and terminate five minutes before the pod's own deadline
    last = ""
    while time.time() < limit:
        status, body = pod_call(state, "GET", "/status", timeout=30)
        if status == 200:
            pod = json.loads(body)
            (folder / "pod-status.json").write_text(json.dumps(pod, indent=1) + "\n")
            line = f"{pod['phase']}; servers {[(s['setup'], s['server_index'], s.get('cells'), s.get('task_items'), s.get('skipped')) for s in pod['servers']]}"
            if line != last:
                note(folder, line)
                last = line
            if pod.get("done"):
                collect(folder)
                return 0
        else:
            note(folder, f"status answered {status}: {body[:160]!r}")
        time.sleep(every)
    note(folder, "wall limit reached: collecting what is there")
    collect(folder)
    return 3


def terminate(folder: Path) -> None:
    state = load_state(folder)
    if not state.get("pod_id"):
        note(folder, "no pod in the state file")
        return
    for attempt in range(1, 6):
        status, body = api("DELETE", f"/pods/{state['pod_id']}")
        check, after = api("GET", f"/pods/{state['pod_id']}")
        gone = check == 404 or (isinstance(after, dict) and after.get("status") == "TERMINATED")
        note(folder, f"terminate {state['pod_id']}: delete {status}, then get {check} {after.get('status') if isinstance(after, dict) else ''}")
        if gone:
            state.update(terminated_at=now(), terminated_epoch=time.time())
            save_state(folder, state)
            return
        time.sleep(10 * attempt)
    raise SystemExit(f"pod {state['pod_id']} is not confirmed gone; terminate it in the RunPod console")


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--first-balance", type=float, default=14.8447660436, help="the run's first balance reading (2026-12-03 13:14 UTC)")
    parser.add_argument("--cap", type=float, default=3.0)
    parser.add_argument("action", choices=("price", "balance", "budget", "launch", "upload", "wait", "collect", "terminate", "billing", "pods"))
    parser.add_argument("--state", type=Path, required=False)
    parser.add_argument("--run-id", default="rtx4090-8b-1")
    parser.add_argument("--cloud", default="COMMUNITY", choices=("COMMUNITY", "SECURE"))
    parser.add_argument("--max-usd-per-hour", type=float, default=0.60)
    parser.add_argument("--wall-seconds", type=int, default=3 * 3600 + 15 * 60)
    parser.add_argument("--corpus", type=Path, default=Path("/Users/yasintoy/infercrane/reports/real-results/corpus"))
    parser.add_argument("--ping-limit", type=float, default=25 * 60)
    parser.add_argument("--every", type=float, default=60)
    args = parser.parse_args()
    if args.action == "price":
        print(json.dumps(price(), indent=1))
    elif args.action == "balance":
        print(json.dumps(api("GET", "/billing/balance")[1]))
    elif args.action == "budget":
        # The run's total spend is the balance's fall since its first reading. A launch is
        # allowed only when that plus the new pod's worst case (rate cap x wall limit) stays
        # within the hard cap.
        balance = float(api("GET", "/billing/balance")[1]["balanceAmount"])
        spent = args.first_balance - balance
        worst = args.max_usd_per_hour * args.wall_seconds / 3600
        line = {"read_at": now(), "balance": balance, "spent_so_far": round(spent, 4), "next_pod_worst_case": round(worst, 4), "cap": args.cap}
        print(json.dumps(line))
        if args.state:
            with (args.state / "budget.log").open("a") as handle:
                handle.write(json.dumps(line) + "\n")
        return 0 if spent + worst <= args.cap else 5
    elif args.action == "pods":
        status, body = api("GET", "/pods")
        rows = body if isinstance(body, list) else (body.get("data") or body.get("pods") or []) if isinstance(body, dict) else []
        print(json.dumps({"status": status, "pods": [{key: pod.get(key) for key in ("id", "name", "status", "cost", "gpu")} for pod in rows]}, indent=1))
    elif args.action == "launch":
        launch(args.state, args.run_id, args.max_usd_per_hour, args.wall_seconds, args.cloud)
    elif args.action == "upload":
        upload(args.state, args.corpus, args.ping_limit)
    elif args.action == "wait":
        return wait(args.state, args.every)
    elif args.action == "collect":
        return 0 if collect(args.state) else 1
    elif args.action == "terminate":
        terminate(args.state)
    elif args.action == "billing":
        state = load_state(args.state)
        status, body = api("GET", f"/billing/pods?podId={state['pod_id']}&bucketSize=hour&startTime={state['requested_at']}&endTime={now()}")
        (args.state / "billing.json").write_text(json.dumps({"read_at": now(), "status": status, "body": body}, indent=1) + "\n")
        print(json.dumps(body, indent=1)[:4000])
    return 0


if __name__ == "__main__":
    sys.exit(main())
