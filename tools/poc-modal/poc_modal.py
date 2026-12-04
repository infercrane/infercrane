#!/usr/bin/env python3
"""One optimization campaign through the real InferCrane control plane on Modal GPUs.

    poc_modal.py choose-model  rank the most downloaded FP8 checkpoints from Qwen, Z.ai and
                               DeepSeek that fit one H100 and have a published one-H100 vLLM
                               command, and say whether the pinned model is still the pick
    poc_modal.py up            kind cluster, local registry, model server proxy image, Postgres and
                               `infercrane serve` (Kubernetes provider) in the cluster. No GPU.
    poc_modal.py download      stage the pinned weights on a Modal volume (CPU only)
    poc_modal.py dry           one lease through the broker, tunnel and proxy on a Modal CPU
                               container with a stand-in server (no GPU)
    poc_modal.py run           the publisher's command on a GPU as the current setup, Mooncake
                               replay through the gateway; Replay capture; the server is then
                               held at the campaign's load while the product's planner chooses
                               what to try from the endpoint's own diagnosis; a campaign of the
                               current setup, the planner's choice, and a copy of the current
                               setup that must not win; the built-in answer check and ranking.
                               Stops at the proposal.
    poc_modal.py ask-planner   the same up to the planner's answer, on one GPU, and no campaign:
                               what the planner proposes for this traffic shape at this load
                               (--shape, --requests-at-once), with its reasons. Nothing is
                               measured.
                               --traffic real-text composes every request from a prompt corpus
                               of real text, so speculative setups are measured, not skipped.
                               --smoke shrinks the traffic so the whole path costs a few dollars.
                               --stand-in runs the same path on CPU stand-in servers for cents;
                               --stand-in local runs them on this machine, with no Modal.
    poc_modal.py down          delete the cluster and registry

Development only. Modal is not an InferCrane provider: the control plane runs its
Kubernetes provider unchanged, and each model server pod is a proxy
(internal/testtools/modal-gpu-proxy) to one H100 container that a laptop broker
(broker.py) starts with the pod's exact vLLM arguments. Built on tools/poc-local/poc.py.
"""

from __future__ import annotations

import argparse
import collections
import concurrent.futures
import datetime as dt
import hashlib
import importlib.util
import json
import os
import re
import shutil
import signal
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
from collections.abc import Callable
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE.parent / "poc-local"))
sys.path.insert(0, str(HERE))
import corpus as prompt_corpus  # noqa: E402
import models  # noqa: E402
import poc  # noqa: E402
import right_size_demo  # noqa: E402

ROOT = poc.ROOT
MODAL_CLIENT = "modal==1.6.4"
# The same table the GPU side enforces; the broker refuses any other model or argument.
MODEL = models.QWEN38_27B_FP8
MODEL_ID, MODEL_REVISION = MODEL.id, MODEL.revision
# How long the product's approval for a campaign holds. An approval that ends mid-campaign
# ends the campaign. The first campaign on H100s took 92 minutes with three setups at 80
# seconds a turn; four setups with two gains on longer prompts can pass three hours.
APPROVAL_HOURS = 6
BROKER_PORT = 18095
BROKER_HOST = "host.docker.internal"  # the Mac host as seen from kind pods (Docker Desktop)
PROFILE, OBJECTIVE = "throughput", "throughput"  # 32 concurrent streams per measured run
# The requests at once a campaign measures with are its benchmark profile's. A campaign
# bound to recorded traffic takes nothing else from the profile, so these three built-in
# profiles are three load levels; the objective stays output throughput. The product has
# no profile with 12 at once.
# The product's benchmark profile for each load. 128 is the load of its overload profile: for
# `ask-planner`, and for `run` only on a map cell (--cell), whose own requests the map measured
# at 128; a Mooncake replay has never been planned at it.
LOAD_PROFILES = {32: "throughput", 8: "balanced", 4: "long-context", 128: "overload"}
# Loads no product profile holds: a campaign is measured with the throughput profile at the
# proposal's --target-concurrency, which the product measures at. The fast-track map's L4
# cells run at these.
TARGET_LOADS = (16, 64)
LOADS = tuple(sorted({*LOAD_PROFILES, *TARGET_LOADS}))
AT_ONCE = 32


def set_load(at_once: int) -> None:
    """The load every measured run of the campaign holds, and the product profile it uses."""
    global PROFILE, AT_ONCE
    if at_once not in LOADS:
        raise ValueError(f"a campaign runs at {', '.join(map(str, LOADS))} requests at once, not {at_once}")
    PROFILE, AT_ONCE = LOAD_PROFILES.get(at_once, "throughput"), at_once


def load_flags() -> list[str]:
    """The proposal's load: its profile, and the target concurrency when no profile holds it."""
    return ["--profile", PROFILE, *(() if AT_ONCE in LOAD_PROFILES else ("--target-concurrency", str(AT_ONCE)))]


# A campaign on a map cell measures the cell's recorded traffic shape. At 128 at once the
# product warms each run up with 256 requests and then sends the shape's requests, so the
# shape holds up to 1,000 of them (the replay command's own limit): about eight rounds of 128.
CELL_CAPTURE_REQUESTS = 1000
MAX_INPUT_TOKENS = 30000  # the traffic shape of the 2026-11-20 run; Qwen3.8 serves 262,144 positions
# A smoke run proves a paid campaign's path for a few dollars. The judge keeps its four
# paired rounds and its fresh-server confirmation (the product has no shorter mode: with
# one pair it cannot decide), so the traffic shrinks instead: fewer and shorter requests,
# spread over long enough for the control plane's engine scrape (every 30 s) to see a
# loaded server twice.
SMOKE = {"requests": 40, "max_input_tokens": 6000, "max_output_tokens": 128, "spread_seconds": 150.0}
# Traffic shapes: the median input and output tokens of a request. "mooncake" is the trace
# as the 2026-11-20 run replayed it (inputs halved, outputs capped at 512). The other three
# are the product's public workload shapes, medians of the Chutes data (CC BY 4.0;
# internal/performanceprofile public-interactive, public-long-prefill, public-decode-heavy).
# The trace's rows are scaled so their medians land there; its spread, arrival times and
# shared prefixes stay.
SHAPES = {"mooncake": None, "interactive": (3919, 295), "long-prefill": (7897, 295), "decode-heavy": (3919, 1377)}


def shape_scales(shape: str, rows: list[dict]) -> dict:
    """How to scale the trace's rows for a traffic shape: divisors for input and output
    lengths, and the cap on output tokens."""
    if SHAPES[shape] is None:
        return {"input_scale": 2.0, "output_scale": 1.0, "max_output_tokens": 512}
    median = lambda values: sorted(values)[len(values) // 2]  # noqa: E731
    target_input, target_output = SHAPES[shape]
    return {"input_scale": median([row["input_length"] for row in rows]) / target_input, "output_scale": median([row["output_length"] for row in rows]) / target_output,
            "max_output_tokens": min(4096, 4 * target_output)}

# Same names as the laptop PoC but separate resources, so both can exist at once.
poc.STATE_DIR = ROOT / ".infercrane" / "poc-modal"
poc.STATE_FILE = poc.STATE_DIR / "state.json"
poc.OUTPUT = poc.STATE_DIR / "output"
poc.CLUSTER = "infercrane-gpu-poc"
poc.CONTEXT = f"kind-{poc.CLUSTER}"
poc.NODE = f"{poc.CLUSTER}-control-plane"
poc.REGISTRY = "infercrane-gpu-poc-registry"
poc.REGISTRY_PORT = 5002
poc.CONTROL_PLANE_IMAGE = "infercrane-gpu-poc/control-plane:dev"
poc.APPROVAL_HOURS = APPROVAL_HOURS
poc.API_PORT = 18081
poc.BASELINE = "gpu-baseline"
poc.OPTIMIZED = "gpu-optimized"
poc.MODEL_ID = MODEL_ID
poc.MODEL_REVISION = MODEL_REVISION


def select_model(model_id: str) -> None:
    """Sets the model every setup of the run serves (models.MODELS; the weights must be staged)."""
    global MODEL, MODEL_ID, MODEL_REVISION
    MODEL = models.MODELS[model_id]
    MODEL_ID, MODEL_REVISION = MODEL.id, MODEL.revision
    poc.MODEL_ID, poc.MODEL_REVISION = MODEL_ID, MODEL_REVISION


poc.MOONCAKE_BLOCK_TOKENS = 512
STATE_DIR, OUTPUT, log, fail = poc.STATE_DIR, poc.OUTPUT, poc.log, poc.fail
LEDGER = STATE_DIR / "broker-ledger.json"

CURRENT_SETUPS = ("publisher", "publisher-speculation")
TRAFFIC = ("mooncake-words", "real-text")
# Stated in every result, so its tokens per second are not read as another run's.
REASONING_NOTE = ("Requests do not switch the model's reasoning off, so it reasons before it answers, as a request without that switch does in production. "
                  "Output tokens per second count every generated token, reasoning included. The built-in answer check does switch reasoning off for its "
                  "24 short prompts and scores word overlap with the current setup's answers (token F1, at most 64 tokens each), not exact text.")
DOCUMENTED_LABEL = "The publisher's documented speculation option"
PLAIN_LABEL = "The publisher's plain command"
# Local stand-ins for a cell at this load or more behave like the overloaded server step 1's
# second paid run met: every request waits 5 s for its first token (3 drafts measured 5.3 s at
# 128), and while 64 or more run, /health takes 6 s in the first 8 s of every 25 s, longer than
# the runtime proxy's 4 s check and the control plane's 5 s probe. The rehearsal then passes only
# if a probe missed during the cell load and no request failed.
STAND_IN_OVERLOAD_LOAD = 64
STAND_IN_OVERLOAD = {"STAND_IN_FIRST_TOKEN_SECONDS": "5", "STAND_IN_SLOW_HEALTH_SECONDS": "6"}
# Skip reasons that come from the product's own starting setup, not from the traffic.
STARTING_SETUP_REFUSALS = ("Dynamo serving graph", "pinned custom image")
# What a campaign on a map cell measures, stated in its result.
CELL_CAMPAIGN_TRACE = ("the shape (lengths and order, no text) of the map cell's own requests the gateway recorded while the planner was asked, "
                       f"up to {CELL_CAPTURE_REQUESTS}; the control plane composed each measured request's text from the run's prompt corpus")
CELL_CAMPAIGN_REASONING = ("The planner saw the cell's requests with reasoning as the cell says. The recorded shape does not keep that switch, so the "
                           "campaign's measured requests leave the model's reasoning on, each answer capped at its recorded length; output tokens per "
                           "second count reasoning tokens.")
# The broker runs four servers at once: the current setup, two setups to try, and the copy.
CANDIDATE_SLOTS = 2
CANDIDATES: list = []
# What this run measures with. Set by configure() and by `run`'s flags.
RUN = {"traffic": "mooncake-words", "shape": "mooncake", "corpus": None, "smoke": False, "stand_in": False, "current_setup": "publisher", "planner_setups": 1, "driver": None, "cell": None,
       "plain_arm": False, "cell_requests": CELL_CAPTURE_REQUESTS, "gpu_timeout_minutes": 360, "keep_endpoint_minutes": 0, "task_set": None}


def configure(engine: str | None = None, gpu: str | None = None, current_setup: str = "publisher") -> None:
    """Sets the run's engine image, GPU type and current setup. The GPU rate is Modal's
    list price for the GPU alone: the container's CPU and memory are billed on top and are
    in the broker's estimate and Modal's billing report, not in this rate."""
    global VLLM_IMAGE, ENGINE_VERSION, GPU_HOURLY_USD, CONTROL, COPY
    models.select(engine or models.ENGINE.key, gpu or models.ACCELERATOR.key)
    if models.ACCELERATOR.usd_per_second <= 0:
        fail(f"no price is kept for {models.ACCELERATOR.key}: read Modal's list price for it (GPU alone) on modal.com/pricing and give it with --gpu-usd-per-second")
    VLLM_IMAGE, ENGINE_VERSION = models.ENGINE.image, models.ENGINE.label
    GPU_HOURLY_USD = round(models.ACCELERATOR.usd_per_second * 3600, 4)
    poc.ACCELERATOR = models.ACCELERATOR.key
    poc.ACCELERATOR_RESOURCE = f"infercrane.dev/modal-{models.ACCELERATOR.key.lower()}-lease"
    poc.NOMINAL_HOURLY_USD = GPU_HOURLY_USD
    RUN["current_setup"] = current_setup
    if current_setup == "publisher-speculation":
        if not MODEL.publisher_speculation:
            fail(f"{MODEL_ID} has no publisher-documented speculation option in models.py")
        CONTROL = ("Your current setup (the publisher's vLLM command with its documented speculation option)", "publisher-speculation", MODEL.speculation_args)
    else:
        CONTROL = ("Your current setup (the publisher's vLLM command)", "publisher-command", MODEL.current_args)
    # The same setup again on its own server. It must never win: if it does, the judge
    # crowned a difference between two machines, and the run proves nothing. Only the
    # sampling seed differs, which gives it its own identity and does not change its speed.
    COPY = ("A copy of your current setup (must not win)", f"{CONTROL[1]}-copy", [*CONTROL[2], "--seed", "1"])
    CANDIDATES[:] = [CONTROL]


configure()


def sh(*command: str, **kwargs) -> str:
    return poc.run(*command, **kwargs)


def state() -> dict:
    return poc.state()


def save(values: dict) -> None:
    poc.save(values)


# ---------------------------------------------------------------- up


def proxy_image() -> str:
    tag = f"localhost:{poc.REGISTRY_PORT}/infercrane-gpu-poc/modal-gpu-proxy:dev"
    log("setup", "building the model server proxy image (internal/testtools/modal-gpu-proxy)")
    sh("docker", "build", "-q", "-f", str(poc.POC / "modal-gpu-proxy.Dockerfile"), "-t", tag, str(ROOT), quiet=True)
    sh("docker", "push", "-q", tag, quiet=True)
    pushed = sh("docker", "inspect", "--format", "{{index .RepoDigests 0}}", tag, capture=True).strip()
    if "@sha256:" not in pushed:
        fail(f"could not read a registry digest for {tag}")
    return f"{poc.REGISTRY_ALIAS}/infercrane-gpu-poc/modal-gpu-proxy@{pushed.split('@', 1)[1]}"


def advertise_leases(count: int) -> None:
    """The node advertises one schedulable slot per remote GPU the broker may run, labeled
    with the GPU type the work runs on; the resource name says it is a Modal lease."""
    poc.kubectl("label", "node", poc.NODE, f"{poc.ACCELERATOR_LABEL}={poc.ACCELERATOR}", "--overwrite")
    escaped = poc.ACCELERATOR_RESOURCE.replace("~", "~0").replace("/", "~1")
    patch = json.dumps([{"op": "add", "path": f"/status/capacity/{escaped}", "value": str(count)},
                        {"op": "add", "path": f"/status/allocatable/{escaped}", "value": str(count)}])
    sh("kubectl", "--context", poc.CONTEXT, "patch", "node", poc.NODE, "--subresource=status", "--type=json", "-p", patch, quiet=True)
    for _ in range(30):
        if poc.ACCELERATOR_RESOURCE.split("/", 1)[1] in poc.kubectl("get", "node", poc.NODE, "-o", "jsonpath={.status.allocatable}"):
            break
        time.sleep(1)
    else:
        fail("the node did not report the Modal lease resource as allocatable")
    log("setup", f"node advertises {count} x {poc.ACCELERATOR_RESOURCE} (one per remote {poc.ACCELERATOR} the broker may run)")


def rate_card() -> str:
    now = dt.datetime.now(dt.timezone.utc).replace(microsecond=0)
    stamp = lambda moment: moment.isoformat().replace("+00:00", "Z")  # noqa: E731
    row = {"cloud": "kubernetes", "region": "", "gpu": poc.ACCELERATOR, "gpu_count": 1, "replicas": 1, "hourly_usd": GPU_HOURLY_USD, "currency": "USD",
           "source": f"operator-rate-card/modal-{poc.ACCELERATOR.lower()}-list-{models.ACCELERATOR.price_read}", "authority": "account_contract", "cost_scope": "instance_total",
           "observed_at": stamp(now - dt.timedelta(minutes=5)), "valid_until": stamp(now + dt.timedelta(days=7))}
    return json.dumps([row], separators=(",", ":"))


# Where the control plane reads the run's prompt corpus: a directory of the kind node,
# mounted read-only into the control plane pod. A ConfigMap would cap the corpus at 1 MiB.
NODE_CORPUS_DIR, POD_CORPUS = "/var/lib/infercrane-poc-corpus", "/etc/infercrane-corpus/prompt-corpus.json"
CORPUS_VARIABLE = "INFERCRANE_REPLAY_PROMPT_CORPUS_FILE"


def mount_corpus(path: Path | None) -> None:
    """Gives the control plane the prompt corpus, or takes it away. With a corpus the
    product composes every replayed campaign request from it; without one AIPerf
    synthesizes the text, as before."""
    if path is None:
        poc.kubectl("-n", poc.NAMESPACE, "set", "env", "deploy/infercrane", f"{CORPUS_VARIABLE}-")
        save({"corpus": None})
        return
    text = prompt_corpus.load(path)
    sh("docker", "exec", poc.NODE, "mkdir", "-p", NODE_CORPUS_DIR, quiet=True)
    sh("docker", "cp", str(path), f"{poc.NODE}:{NODE_CORPUS_DIR}/prompt-corpus.json", quiet=True)
    sh("docker", "exec", poc.NODE, "chmod", "644", f"{NODE_CORPUS_DIR}/prompt-corpus.json", quiet=True)
    patch = {"spec": {"template": {"spec": {
        "volumes": [{"name": "prompt-corpus", "hostPath": {"path": NODE_CORPUS_DIR, "type": "Directory"}}],
        "containers": [{"name": "infercrane", "env": [{"name": CORPUS_VARIABLE, "value": POD_CORPUS}],
                        "volumeMounts": [{"name": "prompt-corpus", "mountPath": str(Path(POD_CORPUS).parent), "readOnly": True}]}]}}}}
    poc.kubectl("-n", poc.NAMESPACE, "patch", "deploy", "infercrane", "--type=strategic", "-p", json.dumps(patch))
    save({"corpus": text.identity})
    log("setup", f"prompt corpus for replay measurement: {text.identity['name']} · {text.identity['license']} · {text.identity['passages']} passages · {text.digest[:19]}…")


def corpus_in_control_plane(text: prompt_corpus.Corpus) -> None:
    """Fails unless the running control plane composes its replay from exactly this
    corpus: the same bytes on the node, and the setting on the deployment."""
    setting = poc.kubectl("-n", poc.NAMESPACE, "get", "deploy", "infercrane", "-o", f"jsonpath={{.spec.template.spec.containers[0].env[?(@.name=='{CORPUS_VARIABLE}')].value}}", check=False).strip()
    digest = sh("docker", "exec", poc.NODE, "sha256sum", f"{NODE_CORPUS_DIR}/prompt-corpus.json", capture=True, check=False).split(" ", 1)[0].strip()
    if setting != POD_CORPUS or f"sha256:{digest}" != text.digest:
        fail(f"the control plane does not hold this prompt corpus ({text.digest[:19]}…); run `poc_modal.py up --corpus {text.path}` first")


# The tools each command calls. A run checks them before anything else, so a missing tool
# stops it at once instead of after the broker or a GPU has started.
UP_TOOLS = ("docker", "kubectl", "go", "curl", "uv")
RUN_TOOLS = ("docker", "kubectl", "uv")


def require_tools(tools: tuple[str, ...]) -> None:
    missing = [tool for tool in tools if not shutil.which(tool)]
    if missing:
        fail(f"{', '.join(missing)} {'is' if len(missing) == 1 else 'are'} required and not on PATH ({os.environ.get('PATH', '')})")


def up(corpus: Path | None = None) -> None:
    require_tools(UP_TOOLS)
    if not state().get("api_key"):
        save({"api_key": __import__("secrets").token_hex(24)})
    kind = poc.kind_binary()
    poc.ensure_registry()
    poc.ensure_cluster(kind)
    advertise_leases(CANDIDATE_SLOTS + 2)
    image = proxy_image()
    save({"model_image": image})
    log("setup", "building the control plane image")
    sh("docker", "build", "-q", "--target", "runtime", "-t", poc.CONTROL_PLANE_IMAGE, str(ROOT), quiet=True)
    sh(kind, "load", "docker-image", poc.CONTROL_PLANE_IMAGE, "--name", poc.CLUSTER, quiet=True)
    for manifest in ("namespace.yaml", "service-accounts.yaml", "provider-rbac.yaml"):
        poc.kubectl("apply", "-f", str(ROOT / "deploy" / "kubernetes" / "base" / manifest))
    secret = poc.kubectl("-n", poc.NAMESPACE, "create", "secret", "generic", "infercrane-worker", f"--from-literal=api-key={state()['api_key']}", "--dry-run=client", "-o", "json")
    subprocess.run(["kubectl", "--context", poc.CONTEXT, "apply", "-f", "-"], input=secret, text=True, check=True, capture_output=True)
    rendered = (poc.POC / "manifests.yaml").read_text()
    for key, value in {"POSTGRES_IMAGE": poc.POSTGRES_IMAGE, "CONTROL_PLANE_IMAGE": poc.CONTROL_PLANE_IMAGE, "MODEL_IMAGE": image,
                       "ACCELERATOR_RESOURCE": poc.ACCELERATOR_RESOURCE, "ACCELERATOR_LABEL": poc.ACCELERATOR_LABEL, "PRICES_JSON": rate_card()}.items():
        rendered = rendered.replace(f"@@{key}@@", value)
    subprocess.run(["kubectl", "--context", poc.CONTEXT, "apply", "-f", "-"], input=rendered, text=True, check=True, capture_output=True)
    mount_corpus(corpus)
    log("setup", "starting Postgres and the InferCrane control plane in the cluster")
    poc.kubectl("-n", poc.NAMESPACE, "rollout", "status", "deploy/postgres", "--timeout=300s")
    poc.kubectl("-n", poc.NAMESPACE, "rollout", "restart", "deploy/infercrane")
    poc.kubectl("-n", poc.NAMESPACE, "rollout", "status", "deploy/infercrane", "--timeout=300s")
    poc.port_forward()
    poc.cli("doctor", "--kubernetes", check=False)
    log("ready", f"control plane at http://127.0.0.1:{poc.API_PORT}; no GPU is running")


# ---------------------------------------------------------------- broker


def broker_command(budget: float, dry: bool, max_starts: int) -> list[str]:
    command = ["uv", "run", "--quiet", "--no-project", "--with", MODAL_CLIENT, "python", str(HERE / "broker.py"), "--token-file", str(poc.STATE_FILE),
               "--budget-usd", str(budget), "--listen", f"127.0.0.1:{BROKER_PORT}", "--ledger", str(LEDGER), "--max-starts", str(max_starts),
               # The broker runs in its own session, so a signal to this process does not reach
               # it: it watches this process instead and stops every container when it is gone.
               "--harness-pid", str(os.getpid())]
    if RUN["stand_in"] == "local":
        return command + ["--local", "--local-host", BROKER_HOST]
    if dry:
        return command + ["--dry"]
    # Every setup of a run serves on one NVIDIA driver. Named here, it is the run's choice;
    # left out, it is whatever the first host happens to have, and a run pinned to a driver
    # few hosts carry spends its starts looking for them.
    return command + (["--driver", RUN["driver"]] if RUN.get("driver") else [])


class BrokerProcess:
    """The broker runs for exactly as long as the run; stopping it stops every container."""

    def __init__(self, budget: float, dry: bool, max_starts: int) -> None:
        self.log_path = STATE_DIR / ("broker-dry.log" if dry else "broker.log")
        # The broker defines the Modal app, so the run's GPU timeout reaches every container.
        environment = dict(os.environ, POC_MODAL_GPU_TIMEOUT_SECONDS=str(RUN["gpu_timeout_minutes"] * 60))
        self.process = subprocess.Popen(broker_command(budget, dry, max_starts), stdout=self.log_path.open("a"), stderr=subprocess.STDOUT, cwd=ROOT, start_new_session=True,
                                        env=environment)
        save({"broker_pid": self.process.pid})
        # The broker's port is open before its Modal app is up, and the app's first start
        # with a new engine image unpacks about 10 GB on Modal, so the first answer can take
        # many minutes. No container runs meanwhile, so the wait costs nothing.
        deadline, told = time.monotonic() + 25 * 60, False
        while time.monotonic() < deadline:
            if self.process.poll() is not None:
                fail(f"the broker exited: {self.log_path.read_text()[-1500:]}")
            try:
                self.request("GET", "/v1/ledger", timeout=5)
                return
            except (urllib.error.URLError, OSError):
                if not told and time.monotonic() > deadline - 24 * 60:
                    told = True
                    log("broker", f"waiting for the broker's Modal app (a new engine image is built once; see {self.log_path})")
                time.sleep(2)
        self.process.kill()
        save({"broker_pid": None})
        fail(f"the broker did not start within 25 minutes: {self.log_path.read_text()[-1500:]}")

    def request(self, method: str, path: str, body: dict | None = None, timeout: float = 60) -> dict:
        data = json.dumps(body).encode() if body is not None else None
        request = urllib.request.Request(f"http://127.0.0.1:{BROKER_PORT}{path}", method=method, data=data)
        request.add_header("Authorization", f"Bearer {state()['api_key']}")
        request.add_header("Content-Type", "application/json")
        with urllib.request.urlopen(request, timeout=timeout) as response:
            raw = response.read()
        return json.loads(raw) if raw else {}

    def ledger(self) -> dict:
        return self.request("GET", "/v1/ledger")

    def stop(self) -> dict:
        ledger: dict = {}
        if self.process.poll() is None:
            try:
                ledger = self.request("POST", "/v1/stop-all")
            except Exception:  # noqa: BLE001 - stopping the process stops the app anyway
                pass
            time.sleep(10)
            self.process.send_signal(signal.SIGTERM)
            try:
                self.process.wait(timeout=90)
            except subprocess.TimeoutExpired:
                self.process.kill()
        save({"broker_pid": None})
        return json.loads(LEDGER.read_text()) if LEDGER.exists() else ledger


def check_broker_reachable() -> None:
    """The pods reach the broker on the Mac host; prove it from inside the cluster first."""
    probe = ("import urllib.request, urllib.error\n"
             f"try:\n    urllib.request.urlopen('http://{BROKER_HOST}:{BROKER_PORT}/v1/ledger', timeout=5)\n"
             "except urllib.error.HTTPError as e:\n    print(e.code)\n")
    out = poc.kubectl("-n", poc.NAMESPACE, "exec", "deploy/infercrane", "--", "python3", "-c", probe, check=False).strip()
    if out != "401":
        fail(f"pods cannot reach the broker at http://{BROKER_HOST}:{BROKER_PORT} (got {out!r})")
    log("broker", f"reachable from the cluster at http://{BROKER_HOST}:{BROKER_PORT}")


# ---------------------------------------------------------------- run


def workload() -> dict:
    # The base vLLM arguments live in the workload command, so the control plane's spec
    # records every argument the remote server runs with; candidates add runtime args.
    command = ["/modal-gpu-proxy", "--broker", f"http://{BROKER_HOST}:{BROKER_PORT}", "--port", "${PORT}", "--model", "${MODEL}", "--", "--served-model-name", "${MODEL}"]
    return {"image": state()["model_image"], "command": command, "protocol": "openai", "port": poc.SERVER_PORT, "readiness_path": "/health", "models_path": "/v1/models",
            "metrics_path": "/metrics", "cancellation": "http-disconnect", "drain": "connection", "shutdown_grace_seconds": 20}


def runtime(args: list[str]) -> dict:
    return {"engine": "custom-oci", "version": ENGINE_VERSION, "args": args, "workload": workload()}


def server_kind() -> str:
    return {"local": "stand-in (on this machine)", "modal": "CPU stand-in"}.get(RUN["stand_in"], poc.ACCELERATOR)


def harness_version() -> dict:
    """The commit a run's harness and control plane sources were at, and whether they had
    uncommitted changes: a result names the code that produced it."""
    def git(*args: str) -> str:
        return subprocess.run(["git", "-C", str(ROOT), *args], capture_output=True, text=True).stdout.strip()
    return {"commit": git("rev-parse", "HEAD"), "uncommitted_changes": bool(git("status", "--porcelain", "--", "tools", "internal", "cmd"))}


def deployed(name: str) -> bool:
    listing = poc.api("GET", "/api/v1/deployments")
    rows = listing.get("data", listing.get("deployments", [])) if isinstance(listing, dict) else listing
    return any((row.get("name") if isinstance(row, dict) else row) == name for row in rows)


def cancel_baseline_operations() -> None:
    """Cancels the current setup's unresolved operations: the product refuses to delete a
    deployment that has one, and a `deploy --wait` on it never returns by itself."""
    try:
        listing = json.loads(poc.cli("operation", "list", "--limit", "50", "--output", "json"))
    except (SystemExit, json.JSONDecodeError):
        listing = []
    rows = listing.get("data", listing.get("operations", [])) if isinstance(listing, dict) else listing
    for row in rows:
        if row.get("resource_name") == poc.BASELINE and row.get("status") in ("queued", "pending", "running", "waiting"):
            log("deploy", f"cancelling its unresolved {row.get('kind')}")
            poc.cli("operation", "cancel", row["id"], check=False)


# A lease that failed is followed by a new one within seconds when the broker will start
# another server (a refused host, a preempted container). After this long without one, none
# comes: the engine failed to start, or the run's starts are used up.
DEAD_END_SECONDS = 90


def server_dead_end(since: float) -> str:
    """Why the broker will start no server for this run any more, or "" while one can
    still come. Read from the broker's ledger: a lease requested since `since` failed and
    no lease is live."""
    try:
        leases = [lease for lease in json.loads(LEDGER.read_text()).get("leases") or [] if lease.get("requested_at", 0) >= since]
    except (OSError, json.JSONDecodeError):
        return ""
    if not leases or any(lease.get("state") in ("requested", "starting", "ready", "stopping") for lease in leases):
        return ""
    last = leases[-1]
    if last.get("state") != "failed":
        return ""
    error = " ".join(str(last.get("error") or "").split())
    return f"{len(leases)} start{'s' if len(leases) != 1 else ''}, the last ended with {last.get('reason') or 'an error'}: {error[-500:]}"


def remove_leftover_baseline() -> None:
    """A run that stops before its traffic shape is recorded leaves the current setup
    deployed. The next run could not deploy it ("deployment gpu-baseline already exists"),
    and the old pod would ask the new broker for a server of its own. A run stopped while
    that server was still starting also leaves the deploy itself unresolved, and the
    product refuses to delete a deployment with an unresolved operation, so that is
    cancelled first."""
    if not deployed(poc.BASELINE):
        return
    log("deploy", f"removing {poc.BASELINE}, left deployed by an earlier run that did not finish")
    cancel_baseline_operations()
    deadline = time.monotonic() + 120
    while deployed(poc.BASELINE):
        poc.cli("delete", poc.BASELINE, "--yes", "--wait", check=False)
        if time.monotonic() > deadline:
            fail(f"{poc.BASELINE} from an earlier run could not be removed; see `infercrane operation list`")
        time.sleep(5)


def deploy_baseline(purpose: str = "") -> None:
    spec = {"apiVersion": "infercrane.dev/v1", "kind": "Deployment", "name": poc.BASELINE, "model": {"id": MODEL_ID, "revision": MODEL_REVISION}, "runtime": runtime(list(CONTROL[2])),
            "compute": {"mode": "elastic"}, "resources": {"gpu": poc.ACCELERATOR, "gpu_count": 1}, "provider": {"cloud": "kubernetes", "adapter": "kubernetes", "region": ""},
            "scaling": {"min_replicas": 1, "max_replicas": 1}, "routing": {"strategy": "round-robin"}}
    path = STATE_DIR / "baseline.yaml"
    path.write_text(json.dumps(spec, indent=2))
    digest = hashlib.sha256(json.dumps(spec, sort_keys=True).encode()).hexdigest()[:12]
    log("deploy", f"current setup: {MODEL_ID} on {ENGINE_VERSION} ({' '.join(CONTROL[2])}), one {server_kind()} ({poc.BASELINE}); first start loads the image and weights")
    # The key names this run. A key of the spec alone made a second run in the same cluster
    # a replay of the first run's deploy, after that run had removed the deployment: nothing
    # was deployed and every replayed request got a 404.
    # `deploy --wait` returns when the server serves. When no server can come any more it
    # would wait for its own timeout with nothing rented, so the wait is watched: seen on
    # 2026-11-23, twice, with both starts refused on a named driver and with an engine
    # that ran into its own 600 s startup limit while the weights loaded slowly.
    since, failure = time.time() - 5, []

    def deploy() -> None:
        try:
            poc.cli("deploy", str(path), "--idempotency-key", f"{poc.BASELINE}-{digest}-{state()['run_id']}{'-' + purpose if purpose else ''}", "--wait", capture=False)
        except SystemExit as error:
            failure.append(error)

    waiting, dead_since = threading.Thread(target=deploy, daemon=True), None
    waiting.start()
    while waiting.is_alive():
        waiting.join(timeout=5)
        why = server_dead_end(since)
        dead_since = (dead_since or time.monotonic()) if why else None
        if dead_since and time.monotonic() - dead_since >= DEAD_END_SECONDS:
            cancel_baseline_operations()
            fail(f"the current setup's server did not start and the broker starts no other ({why})")
    if failure:
        raise failure[0]


def chat_request(row: dict, index: int, input_scale: float, output_scale: float, max_input: int, max_output: int,
                 text: prompt_corpus.Corpus | None, shift: int = 0) -> tuple[dict, dict]:
    """One trace row as a chat request through the gateway, and what it sends.

    The trace has no content. Without a corpus the prompt is words generated from the
    row's prefix block hashes and the answer is forced to its recorded length. With one,
    the request is real text composed from the corpus (corpus.compose), the same prefix
    blocks share the same passages, and the answer ends where the model ends it, capped at
    the recorded length. shift moves every prefix block to other text of the same shape:
    the hold after the replay sends the trace's rows again without sending its prompts
    again, which the engine would answer from its prefix cache."""
    block = max(1, round(poc.MOONCAKE_BLOCK_TOKENS / input_scale))
    target = min(max_input, max(8, round(row["input_length"] / input_scale)))
    output = max(1, min(max_output, round(row["output_length"] / output_scale)))
    hash_ids = [hash_id + shift for hash_id in (row.get("hash_ids") or [row["timestamp"]])]
    # Streamed, as chat traffic is and as the campaign's measured requests are (its
    # load profiles stream), so the planner diagnoses the server under the kind of
    # load its proposal is then measured with. The captured trace also carries a
    # real time to first token, and a long answer is never a connection that stays
    # silent until it is done.
    body = {"model": poc.BASELINE, "stream": True, "stream_options": {"include_usage": True}, "temperature": 0, "max_tokens": output}
    sent = {"max_tokens": output, "planned_input_tokens": 0, "session": hash_ids[0] if row.get("hash_ids") else shift}
    if text is None:
        words: list[str] = []
        for hash_id in hash_ids:
            words += poc.block_text(hash_id, block)
        words = (words + poc.block_text(row["timestamp"] + shift, target))[:target]
        shared, unique = words[:-block] or words[:1], words[-block:]
        sent["input_words"] = len(words)
        body |= {"ignore_eos": True, "messages": [{"role": "system", "content": " ".join(shared)}, {"role": "user", "content": " ".join(unique)}]}
    else:
        # Only the blocks the capped request still covers, so a capped row keeps its
        # leading prefix and drops its tail, as the word replay does.
        body["messages"], sent["planned_input_tokens"] = prompt_corpus.compose(text, hash_ids[:max(1, -(-target // block))], target, block, index)
        sent["input_words"] = sum(len(message["content"].split()) for message in body["messages"])
    return body, sent


def send_chat(body: dict, session: int | str, key: str) -> tuple[int, str]:
    """Sends one streamed chat request through the gateway and reads it to its end. Returns
    the output tokens the server reported, and why the request failed ("" when it did not)."""
    request = urllib.request.Request(f"http://127.0.0.1:{poc.API_PORT}/v1/chat/completions", data=json.dumps(body).encode(), method="POST")
    for header, value in {"Authorization": f"Bearer {key}", "Content-Type": "application/json", "X-InferCrane-Session-ID": session if isinstance(session, str) else f"mooncake-{session}", "X-InferCrane-Parent-Session-ID": "mooncake-replay"}.items():
        request.add_header(header, value)
    try:
        with urllib.request.urlopen(request, timeout=600) as response:
            usage, complete = stream_usage(response)
    except urllib.error.HTTPError as error:
        return 0, refusal_reason(error)
    except (urllib.error.URLError, OSError, ValueError) as error:
        return 0, type(error).__name__
    if not complete:
        return 0, "stream ended early"
    return int((usage or {}).get("completion_tokens", 0)), ""


def refusal_reason(error: urllib.error.HTTPError) -> str:
    """An answered failure as its status and the gateway's own message, so a record tells a
    404 for want of a route from a 503 for want of an answer upstream."""
    try:
        message = str((json.loads(error.read(4096) or b"{}").get("error") or {}).get("message") or "")
    except (OSError, ValueError, AttributeError):
        message = ""
    return f"{error.code} {message[:80]}".strip()


def replay_mooncake(requests_total: int, input_scale: float, max_output: int, workers: int, max_input: int = MAX_INPUT_TOKENS,
                    spread_seconds: float | None = None, text: prompt_corpus.Corpus | None = None, output_scale: float = 1.0) -> dict:
    """Replays the first rows of the Mooncake trace through the gateway at their recorded
    arrival times (stretched over spread_seconds when given). Input lengths are divided
    by input_scale and capped to fit the model, output lengths by output_scale and capped
    at max_output. What a request holds is chat_request's to say."""
    rows = poc.mooncake_rows()[:requests_total]
    start = rows[0]["timestamp"]
    stretch = spread_seconds / max(1.0, (rows[-1]["timestamp"] - start) / 1000) if spread_seconds else 1.0
    what = f"real text from the prompt corpus “{text.identity['name']}” ({text.identity['license']})" if text else "prompts are generated words"
    log("traffic", f"replaying {len(rows)} requests from the Mooncake (Kimi) production trace at their recorded arrival times"
        f"{f' stretched over {spread_seconds:.0f} s' if spread_seconds else ''}: shared prefixes kept, inputs divided by {input_scale:.2f} and capped at {max_input} tokens, outputs divided by {output_scale:.2f} and capped at {max_output}; {what}")
    key, began, failures = state()["api_key"], time.monotonic(), []
    totals = {"input_words": 0, "max_tokens": 0, "planned_input_tokens": 0}

    def one(indexed: tuple[int, dict]) -> int:
        index, row = indexed
        delay = (row["timestamp"] - start) / 1000 * stretch - (time.monotonic() - began)
        if delay > 0:
            time.sleep(delay)
        body, sent = chat_request(row, index, input_scale, output_scale, max_input, max_output, text)
        for name in totals:
            totals[name] += sent[name]
        tokens, failure = send_chat(body, sent["session"], key)
        if failure:
            failures.append(failure)
        return tokens

    with concurrent.futures.ThreadPoolExecutor(max_workers=workers) as pool:
        tokens = sum(pool.map(one, enumerate(rows)))
    seconds = time.monotonic() - began
    note = f" · {len(failures)} of {len(rows)} requests failed ({', '.join(sorted(set(failures)))})" if failures else ""
    log("traffic", f"done in {seconds:.0f} s: {tokens} output tokens reported by the server{note} · trace: kvcache-ai/Mooncake FAST'25 (Apache-2.0)")
    if len(failures) > len(rows) // 2:
        fail("most replayed requests failed; check the gateway and the model server before measuring")
    return {"requests": len(rows), "failed": len(failures), "seconds": round(seconds, 1), "output_tokens": tokens, "input_words_sent": totals["input_words"],
            "input_scale": round(input_scale, 4), "output_scale": round(output_scale, 4), "max_input_tokens": max_input, "max_output_tokens": max_output, "spread_seconds": spread_seconds,
            "text": {"source": "operator_corpus", "corpus": text.identity, "planned_input_tokens": totals["planned_input_tokens"], "answers": "end where the model ends them, capped at the recorded length"}
            if text else {"source": "generated_words", "answers": "forced to the recorded length (ignore_eos)"}}


# The planner is asked this long into the hold at the earliest: the control plane reads the
# engine every 30 seconds, so by then its latest reading was taken under the hold's load.
HOLD_BEFORE_ASK_SECONDS = 45
HOLD_LIMIT_SECONDS = 300
PLANNER_POLL_SECONDS = 5


def hold_load(requests_total: int, at_once: int, input_scale: float, max_output: int, until: Callable[[], bool], max_input: int = MAX_INPUT_TOKENS,
              text: prompt_corpus.Corpus | None = None, output_scale: float = 1.0) -> dict:
    """Keeps the current setup loaded after the replay, until the planner has been asked.

    The replay is a burst: its requests arrive within seconds and a GPU finishes them in
    about a minute, before the control plane has windowed measurements. A planner asked
    then reads an idle server (it takes the running requests from the engine's latest
    reading). So the trace's rows are sent again in a closed loop, at_once at a time, the
    load the campaign measures every setup at, with other text of the same shapes, and
    the planner is asked during it. These requests are sent after the traffic shape is
    recorded, so they are not part of what the campaign replays."""
    rows = poc.mooncake_rows()[:requests_total]
    key, began, lock = state()["api_key"], time.monotonic(), threading.Lock()
    count = {"next": 0, "sent": 0, "failed": 0}
    log("traffic", f"holding the current setup at {at_once} requests at once until the planner has been asked: the same {len(rows)} rows again with other text, not recorded")

    def worker() -> None:
        while not until() and time.monotonic() - began < HOLD_LIMIT_SECONDS:
            with lock:
                number = count["next"]
                count["next"] += 1
            index, cycle = number % len(rows), number // len(rows) + 1
            body, sent = chat_request(rows[index], index, input_scale, output_scale, max_input, max_output, text, shift=cycle * 1_000_003)
            _, failure = send_chat(body, sent["session"], key)
            with lock:
                count["sent"] += 1
                count["failed"] += bool(failure)

    threads = [threading.Thread(target=worker, daemon=True) for _ in range(at_once)]
    for thread in threads:
        thread.start()
    for thread in threads:
        thread.join()
    seconds = time.monotonic() - began
    log("traffic", f"hold ended after {seconds:.0f} s: {count['sent']} requests, {count['failed']} failed")
    return {"requests_at_once": at_once, "seconds": round(seconds, 1), "requests": count["sent"], "failed": count["failed"], "recorded_in_the_traffic_shape": False,
            "ask_after_seconds": HOLD_BEFORE_ASK_SECONDS, "limit_seconds": HOLD_LIMIT_SECONDS}


def load_cell(cells_path: Path, key: str, prompts_path: Path, cells_sha256: str = "") -> dict:
    """One cell of the fast-track map: its kind, its load, its reasoning switch, and its own
    requests. The prompt file must be the one the cell names, by sha256; the cell file
    itself is checked against cells_sha256 when one is given, because the map's cells are
    fixed by that hash and the file on disk has changed more than once."""
    cells_body = cells_path.read_bytes()
    cells_digest = hashlib.sha256(cells_body).hexdigest()
    if cells_sha256 and cells_digest != cells_sha256.lower().removeprefix("sha256:"):
        fail(f"{cells_path} has sha256 {cells_digest[:12]}…, not the {cells_sha256[:12]}… this check was told to read")
    document = json.loads(cells_body)
    cell = next((entry for entry in document.get("cells", []) if entry.get("key") == key), None)
    if cell is None:
        fail(f"{cells_path.name} has no cell {key!r}; it has {', '.join(entry['key'] for entry in document.get('cells', []))}")
    if int(cell["requests_at_once"]) not in LOADS:
        fail(f"cell {key} runs {cell['requests_at_once']} requests at once; the planner can be asked at {list(LOADS)}")
    body = prompts_path.read_bytes()
    digest, expected = hashlib.sha256(body).hexdigest(), document["files"][cell["file"]]["sha256"]
    if digest != expected:
        fail(f"{prompts_path} is not the prompt file cell {key} names: sha256 {digest[:12]}…, the cell's file is {expected[:12]}…")
    prompts, entries = json.loads(body), []
    for path in cell.get("paths") or [cell["path"]]:  # a cell may read several slices of its file, in order
        part = prompts
        for step in path:
            part = part[step]
        entries += part
    if cell.get("slice"):  # (first, end) within the requests the paths hold, as the map reads them
        first, end = cell["slice"]
        entries = entries[first:end]
    limit = cell["max_tokens"] if isinstance(cell["max_tokens"], int) else 0
    at_once, seed = int(cell["requests_at_once"]), document.get("stagger_seed")
    # The map measures a cell after its warm-up (the file's, or the cell's own). The planner
    # is asked no sooner than that, and never sooner than a hold would be.
    warmup = float(cell.get("warmup_seconds") or document.get("warmup_seconds") or 0)
    return {"key": key, "kind": cell["kind"], "requests_at_once": at_once, "reasoning": not str(cell["reasoning"]).startswith("off"),
            "ask_after_seconds": max(HOLD_BEFORE_ASK_SECONDS, warmup), "warmup_seconds": warmup,
            "chains": cell_chains(entries, limit), "first_shares": stagger_shares(at_once, f"{seed}:{key}") if seed else None, "stagger_seed": seed,
            "prompts_sha256": digest, "cells_sha256": cells_digest}


def stagger_shares(workers: int, seed: str) -> list[float]:
    """The share of its answer limit each worker's first request gets, as the map's load
    generator cuts it (tools/fast-track-map, setups.stagger_shares): evenly spaced between
    0 and 1, in a seeded order, so workers that start together do not end their first
    answers together and move in waves."""
    import random

    shares = [(position + 0.5) / workers for position in range(workers)]
    random.Random(seed).shuffle(shares)
    return shares


def cell_chains(entries: list[dict], max_tokens: int) -> list[list[tuple[str, int]]]:
    """A cell's entries as the map's load generator sends them (tools/fast-track-map,
    runner.chains): a session is its requests in order, each its context, a blank line and
    one question, with that question's answer limit; a plain prompt is a session of one."""
    built = []
    for entry in entries:
        if "context" in entry:
            built.append([(entry["context"] + "\n\n" + question["text"], question.get("max_tokens") or max_tokens) for question in entry["questions"]])
        else:
            built.append([(entry["content"], max_tokens or entry["max_tokens"])])
    return built


def cell_body(content: str, max_tokens: int, reasoning: bool) -> dict:
    """The request the map sends (loadgen.chat_body): one user message, temperature 0,
    streamed, the model's reasoning switched off unless the cell leaves it on."""
    body = {"model": poc.BASELINE, "messages": [{"role": "user", "content": content}], "max_tokens": max_tokens, "temperature": 0,
            "stream": True, "stream_options": {"include_usage": True}}
    if not reasoning:
        body["chat_template_kwargs"] = {"enable_thinking": False}
    return body


# Failed requests of a cell load that run B may still follow, when the runtime proxy counted
# every one of them as failing between itself and the remote server (the step 1 rules,
# "Attempt 4"): such a request never reached the engine the planner reads.
NETWORK_FAILURES_ALLOWED = 4


def proxy_snapshot() -> dict[str, dict]:
    """Each running model server pod's own evidence (modal-gpu-proxy's /proxy/stats): its
    measured round trip to its remote server, and what failed between the two."""
    try:
        pods = json.loads(poc.kubectl("-n", poc.NAMESPACE, "get", "pods", "-l", "app.kubernetes.io/managed-by=infercrane", "-o", "json", check=False))["items"]
    except (OSError, ValueError, KeyError, subprocess.SubprocessError):  # no cluster: nothing to read
        return {}
    known = {}
    for pod in pods:
        name = pod["metadata"]["name"]
        if pod.get("status", {}).get("phase") != "Running":
            continue
        try:
            known[name] = json.loads(pod_get(name, "/proxy/stats"))
        except Exception:  # noqa: BLE001 - optional evidence
            continue
    return known


def failures_by_hop(failed: int, reasons: dict[str, int], before: dict[str, dict], after: dict[str, dict]) -> dict:
    """Where a load's failed requests failed, from the runtime proxies' counts read before and
    after it. A request the proxy answered 502 for want of an answer from its remote server
    failed on the network to the remote GPU, which only this harness has; one the remote side
    answered with a 5xx failed there; the rest failed before the proxy, in the gateway or the
    router. Run B may follow only failures of the first kind, at most NETWORK_FAILURES_ALLOWED."""
    network, server_errors, cancelled = [], collections.Counter(), 0
    for pod, stats in after.items():
        earlier = before.get(pod) or {}
        new = int(stats.get("failed_requests") or 0) - int(earlier.get("failed_requests") or 0)
        network += [dict(entry, pod=pod) for entry in (stats.get("failures") or [])[-new:]] if new > 0 else []
        cancelled += int(stats.get("cancelled_requests") or 0) - int(earlier.get("cancelled_requests") or 0)
        for status, number in (stats.get("server_errors") or {}).items():
            server_errors[status] += int(number) - int((earlier.get("server_errors") or {}).get(status) or 0)
    server_errors = +server_errors
    chat = sum(entry.get("path") == "/v1/chat/completions" for entry in network)
    before_proxy = max(0, failed - chat - sum(server_errors.values()))
    refusals = {reason: number for reason, number in reasons.items() if not reason.startswith("503")}
    if not failed:
        within, why = True, "no request failed"
    elif not after:
        within, why = False, "the runtime proxies' counts could not be read, so no failure can be placed"
    elif refusals:
        within, why = False, f"failed other than as a 503 for want of an answer upstream: {', '.join(f'{reason} x{number}' for reason, number in refusals.items())}"
    elif server_errors:
        within, why = False, f"the remote side answered {sum(server_errors.values())} with a server error ({', '.join(f'{status} x{number}' for status, number in server_errors.items())})"
    elif before_proxy:
        within, why = False, f"{before_proxy} failed before the runtime proxy, in the gateway or the router"
    elif failed > NETWORK_FAILURES_ALLOWED:
        within, why = False, f"{failed} failed on the network to the remote GPU, more than the {NETWORK_FAILURES_ALLOWED} allowed"
    else:
        within, why = True, f"all {failed} failed on the network to the remote GPU (the runtime proxy answered 502), within the {NETWORK_FAILURES_ALLOWED} allowed"
    return {"failed": failed, "network_to_the_remote_gpu": chat, "remote_side_server_errors": dict(server_errors), "before_the_runtime_proxy": before_proxy,
            "proxy_failures": network, "cancelled_by_the_caller": cancelled, "proxies_read": sorted(after), "within_attempt_4_gate": within, "why": why}


def cell_load(cell: dict, until: Callable[[], bool], snapshot: Callable[[], dict] | None = None, tally: dict | None = None,
              purpose: str = "until the planner has been asked") -> dict:
    """Runs a map cell's own requests through the gateway until the planner has answered,
    the way the map's load generator runs them next to the server (loadgen.run_level): a
    fixed number of workers, each sending its next request when its last answer ends; a
    session's requests one after another from one worker; worker n starts its first
    session at question n modulo the session's length, and its first request's answer
    limit is cut by the cell's share for that worker. Like that generator it starts the list
    again if it runs out, and the record says whether it did. A caller that must know what
    was sent even if the load is interrupted passes its own tally, counted as answers end."""
    chains, at_once = cell["chains"], cell["requests_at_once"]
    key, began, lock = state()["api_key"], time.monotonic(), threading.Lock()
    count = tally if tally is not None else {}
    for name in ("next", "sent", "failed", "output_tokens"):
        count.setdefault(name, 0)
    reasons: collections.Counter = collections.Counter()
    log("traffic", f"map cell {cell['key']}: its own {sum(len(chain) for chain in chains)} requests ({cell['kind']}), {at_once} at once, closed loop, reasoning {'on' if cell['reasoning'] else 'off'}, {purpose}")

    def worker(number: int) -> None:
        opening, first_request = True, True
        while not until() and time.monotonic() - began < HOLD_LIMIT_SECONDS:
            with lock:
                index = count["next"]
                count["next"] += 1
            chain = chains[index % len(chains)]
            begin, opening = (number % len(chain) if opening else 0), False
            for content, limit in chain[begin:]:
                if until() or time.monotonic() - began >= HOLD_LIMIT_SECONDS:
                    return
                if first_request and cell.get("first_shares"):
                    limit = max(1, round(limit * cell["first_shares"][number]))
                first_request = False
                tokens, failure = send_chat(cell_body(content, limit, cell["reasoning"]), f"cell-{index}", key)
                with lock:
                    count["sent"] += 1
                    count["failed"] += bool(failure)
                    count["output_tokens"] += tokens
                    if failure:
                        reasons[failure] += 1
                if failure:
                    time.sleep(0.2)  # a refusing server must not turn the loop into a busy spin

    snapshot = snapshot or proxy_snapshot
    proxies_before = snapshot()
    threads = [threading.Thread(target=worker, args=(number,), daemon=True) for number in range(at_once)]
    for thread in threads:
        thread.start()
    for thread in threads:
        thread.join()
    seconds = time.monotonic() - began
    hops = failures_by_hop(count["failed"], dict(reasons), proxies_before, snapshot())
    why = f" ({', '.join(f'{reason} x{number}' for reason, number in reasons.most_common())})" if reasons else ""
    log("traffic", f"cell load ended after {seconds:.0f} s: {count['sent']} requests, {count['failed']} failed{why}")
    if count["failed"]:
        log("traffic", f"failed requests by hop: {hops['network_to_the_remote_gpu']} on the network to the remote GPU, {sum(hops['remote_side_server_errors'].values())} answered by the remote side, "
            f"{hops['before_the_runtime_proxy']} before the runtime proxy; {hops['why']}")
    if count["failed"] > count["sent"] // 2:
        fail(f"most of the cell's requests failed{why}; check the gateway, the deployment's events and the model server")
    if RUN["stand_in"] and count["failed"]:
        # A rehearsal passes only with every request answered: step 1's second paid run lost
        # its cell load to failures that a stand-in answering at once never caused. One that
        # asked the stand-ins to drop requests passes only if each is placed where it failed.
        dropped = [number for number in os.environ.get("STAND_IN_DROP_CHAT_REQUESTS", "").split(",") if number.strip()]
        if not (dropped and count["failed"] == len(dropped) == hops["network_to_the_remote_gpu"] and hops["within_attempt_4_gate"]):
            fail(f"{count['failed']} of the cell's requests failed on stand-in servers{why}; a rehearsal needs none")
        log("traffic", f"the stand-ins dropped {len(dropped)} chat requests on purpose, and each is placed on the network to the remote GPU")
    return {"source": "map_cell", "cell": cell["key"], "kind": cell["kind"], "requests_at_once": at_once, "reasoning": "on" if cell["reasoning"] else "off",
            "requests": count["sent"], "failed": count["failed"], "failure_reasons": dict(reasons), "failures_by_hop": hops, "output_tokens": count["output_tokens"], "seconds": round(seconds, 1),
            "sessions_started": count["next"], "list_started_again": count["next"] > len(chains), "first_requests_cut": bool(cell.get("first_shares")), "stagger_seed": cell.get("stagger_seed"),
            "prompts_sha256": cell["prompts_sha256"], "cells_sha256": cell["cells_sha256"],
            "ask_after_seconds": cell["ask_after_seconds"], "cell_warmup_seconds": cell["warmup_seconds"], "limit_seconds": HOLD_LIMIT_SECONDS}


def stand_in_overloaded() -> bool:
    return RUN["stand_in"] == "local" and bool(RUN.get("cell")) and RUN["cell"]["requests_at_once"] >= STAND_IN_OVERLOAD_LOAD


def rehearsal_health_checks() -> dict:
    """What the control plane made of the overloaded stand-in's slow health checks during the
    cell load. The rehearsal passes only if one was missed and the route stayed: a rehearsal in
    which no probe met a slow answer shows nothing, and a withdrawn route is the second paid
    run's failure."""
    rows = poc.api("GET", f"/api/v1/deployments/{poc.BASELINE}/events")
    rows = rows.get("data", []) if isinstance(rows, dict) else rows
    missed = sum(row.get("type") == "replica_probe_missed" for row in rows)
    withdrawn = sum(row.get("type") == "replica_unhealthy" for row in rows)
    log("traffic", f"health checks during the cell load: {missed} missed with the route kept, {withdrawn} with the route withdrawn")
    if withdrawn:
        fail("the control plane withdrew the deployment's route during the cell load; a rehearsal needs it kept")
    if not missed:
        fail("no health check met the stand-in's slow answer during the cell load, so this rehearsal shows nothing about it; run it again")
    return {"missed_with_route_kept": missed, "withdrawn": withdrawn}


def stream_usage(lines) -> tuple[dict | None, bool]:
    """Reads a streamed chat completion to its end. Returns the token usage the server
    reported, and whether the stream finished with its [DONE] line; a stream cut before
    that is a failed request, whatever arrived first."""
    usage, complete = None, False
    for raw in lines:
        line = raw.decode(errors="replace").strip() if isinstance(raw, bytes) else raw.strip()
        if not line.startswith("data:"):
            continue
        data = line[5:].strip()
        if data == "[DONE]":
            complete = True
            break
        try:
            chunk = json.loads(data)
        except json.JSONDecodeError:
            continue
        if isinstance(chunk, dict) and chunk.get("usage"):
            usage = chunk["usage"]
    return usage, complete


def pod_get(pod: str, path: str) -> str:
    """Reads a pod's endpoint through the Kubernetes API; raises OSError when it cannot."""
    completed = subprocess.run(["kubectl", "--context", poc.CONTEXT, "get", "--raw", f"/api/v1/namespaces/{poc.NAMESPACE}/pods/{pod}:{poc.SERVER_PORT}/proxy{path}"],
                               capture_output=True, text=True, timeout=30)
    if completed.returncode != 0:
        raise OSError(f"{pod}{path}: {completed.stderr.strip()[-300:]}")
    return completed.stdout


# Engine measurements that exist only once two scrapes of the loaded server are compared.
WINDOWED = {"runtime_requests_completed", "runtime_queue_time_p95", "runtime_prefill_time_p95", "runtime_decode_time_p95"}


def engine_measured(document: object) -> bool:
    """True once endpoint monitoring holds a windowed engine measurement."""
    stack = [document]
    while stack:
        item = stack.pop()
        if isinstance(item, dict):
            if item.get("name") in WINDOWED and item.get("availability") == "available":
                return True
            stack.extend(item.values())
        elif isinstance(item, list):
            stack.extend(item)
    return False


class Planner:
    """Asks the product's planner what to try, from the current setup's own diagnosis, the
    way a customer does with `optimize propose --diagnosis-endpoint`. It asks during the
    hold after the replay (hold_load), once the control plane has windowed engine
    measurements and the hold has run for HOLD_BEFORE_ASK_SECONDS, so the diagnosis reads
    a server under the load the campaign measures at. The hold goes on until the planner
    has answered. If the hold reaches its limit first, the planner is asked anyway and
    the record says so."""

    def __init__(self) -> None:
        self.hold_started: float | None = None
        self.hold_at_once = 0
        self.hold_over, self.done = threading.Event(), threading.Event()
        self.proposal: dict | None = None
        self.asked: str = ""
        self.error: str = ""
        self.thread = threading.Thread(target=self.run, daemon=True)

    def hold(self, at_once: int, what: str = "the server was held", ask_after: float | None = None) -> None:
        """Called as the load the planner is asked under begins."""
        self.hold_at_once, self.hold_started, self.what = at_once, time.monotonic(), what
        self.ask_after = HOLD_BEFORE_ASK_SECONDS if ask_after is None else ask_after
        self.thread.start()

    def run(self) -> None:
        try:
            while True:
                try:
                    measured = engine_measured(poc.api("GET", f"/api/v1/endpoints/{poc.BASELINE}/monitoring"))
                except SystemExit:
                    measured = False
                held = time.monotonic() - (self.hold_started or time.monotonic())
                if self.hold_over.is_set():
                    self.asked = "after the hold ended" + ("" if measured else ", without windowed engine measurements")
                    break
                if measured and held >= self.ask_after:
                    self.asked = f"while {self.what} at {self.hold_at_once} requests at once, {held:.0f} s into the hold"
                    break
                time.sleep(PLANNER_POLL_SECONDS)
            self.proposal = json.loads(poc.cli("optimize", "propose", MODEL_ID, "--model-revision", MODEL_REVISION, "--provider", "kubernetes", "--gpu", poc.ACCELERATOR,
                                               "--runtimes", "vllm", "--objective", OBJECTIVE, *load_flags(), "--max-candidates", "6",
                                               # The pinned config.json says whether the model has its own
                                               # prediction head; without it the planner skips speculation.
                                               "--diagnosis-endpoint", poc.BASELINE, "--allow-model-metadata-network", "--include-simulated", "--output", "json"))
        except (SystemExit, Exception) as failure:  # noqa: BLE001 - reported by finish()
            self.error = f"{type(failure).__name__}: {failure}"
        finally:
            self.done.set()

    def finish(self) -> dict:
        self.hold_over.set()
        self.thread.join(timeout=300)
        if self.proposal is None:
            fail(f"the planner returned no proposal: {self.error or 'it did not answer within 5 minutes'}")
        log("plan", f"asked the planner {self.asked}")
        return self.proposal


def capture_shape(expected: int, max_requests: int = 200) -> str:
    """Records the replayed traffic's shape before the hold adds requests to the endpoint's
    history. The gateway reports finished requests to the control plane in batches, so the
    capture is repeated, for up to a minute, until it holds every replayed request."""
    deadline = time.monotonic() + 60
    while True:
        try:
            output = json.loads(poc.cli("replay", poc.BASELINE, "--window", "1h", "--max-requests", str(max_requests), "--output", "json"))
        except SystemExit:
            output = {}
        summary = output.get("summary") or (output.get("trace") or {}).get("summary") or {}
        recorded = int(summary.get("requests") or 0)
        if recorded >= expected or time.monotonic() > deadline:
            break
        time.sleep(5)
    digest = (output.get("shape_digest") or (output.get("trace") or {}).get("shape_digest") or "").removeprefix("sha256:")
    if len(digest) != 64:
        return poc.capture_replay()  # fails with the control plane's own words
    if recorded < expected:
        log("capture", f"only {recorded} of {expected} replayed requests are in the recorded shape after a minute; the campaign replays those")
    log("capture", f"traffic shape recorded without content: sha256:{digest[:12]}… {json.dumps(summary)[:160]}")
    return digest


def plan(proposal: dict) -> list[dict]:
    """Turns the planner's setups into campaign setups. Each of the planner's setups is its
    starting setup with one change, chosen by a diagnosis rule; the same change is applied
    to the current setup. A setup the remote GPU cannot run as measured is skipped with
    the reason, and the copy of the current setup is added last.

    Speculative decoding is measured only when the traffic has real text. Then the
    publisher's documented speculation option is always one of the measured setups,
    whether or not the planner proposed it: it is the baseline a result has to beat, and
    the record says which of the two happened."""
    diagnosis = proposal.get("diagnosis") or {}
    log("diagnose", f"{diagnosis.get('state', 'no diagnosis')}: {diagnosis.get('summary') or diagnosis.get('primary_bottleneck') or 'the planner recorded no summary'}")
    for technique in diagnosis.get("techniques") or []:
        if technique.get("skipped"):
            log("plan", f"the planner chose “{technique.get('label')}” and did not build it: {technique['skipped']}")
    # Step 1's first run A: every technique was refused because the product's own starting
    # setup was a Dynamo serving graph, so the check showed nothing about the diagnosis. A
    # refusal of that kind is the product's, not the traffic's, and it stops any run here.
    refused = [technique for technique in diagnosis.get("techniques") or [] if any(words in (technique.get("skipped") or "") for words in STARTING_SETUP_REFUSALS)]
    if refused:
        fail("the product refused what its planner chose because of its own starting setup, so this run would show nothing about the diagnosis: "
             + "; ".join(f"“{technique.get('label')}”: {technique['skipped']}" for technique in refused))
    start_id = (proposal.get("starting_point") or {}).get("candidate_id")
    start = next((c for c in proposal.get("candidates", []) if c["id"] == start_id), None)
    if start is None:
        fail(f"the planner's proposal has no starting setup: {json.dumps(proposal)[:600]}")
    start_runtime = start["deployment"]["runtime"]
    real_text = RUN["traffic"] in ("real-text", "map-cell")
    record, runnable = [], []
    for candidate in proposal["candidates"]:
        if candidate["id"] == start_id:
            continue
        reason, deployment = candidate.get("reason") or {}, candidate["deployment"]
        runtime_doc = deployment["runtime"]
        args = models.with_change(CONTROL[2], start_runtime.get("args") or [], runtime_doc.get("args") or [])
        row = {"label": reason.get("label") or candidate.get("configuration_profile"), "technique": reason.get("technique"), "priority": reason.get("priority"),
               "rules": reason.get("rules", []), "summary": reason.get("summary", ""),
               "evidence": reason.get("evidence", []), "planner_args": runtime_doc.get("args") or [], "args": args}
        skipped = ""
        if reason.get("role") in ("reference", "copy"):
            # The planner's checks of its own plan. This harness adds its own copy of the
            # current setup, and with --plain-arm the publisher's plain command.
            skipped = "a check of the plan, not a change: the harness measures its own copy and, with --plain-arm, the plain command"
        elif (deployment.get("resources") or {}).get("gpu_count", 1) != 1 or (deployment.get("provider") or {}).get("adapter") != "kubernetes":
            skipped = "it needs more than one GPU or another provider adapter"
        elif (runtime_doc.get("env") or {}) != (start_runtime.get("env") or {}):
            skipped = "it changes the engine's environment, which every setup of a run shares"
        elif models.speculates(args) and not real_text:
            skipped = "speculative decoding: the replayed traffic has no real text, so draft acceptance would not be honest (run with --traffic real-text)"
        elif args == list(CONTROL[2]):
            skipped = "the current setup already makes this change"
        elif MODEL.max_num_seqs and int(dict(models.parse(args)).get("--max-num-seqs") or 0) > MODEL.max_num_seqs:
            skipped = f"vLLM cannot start it on one {poc.ACCELERATOR}: {MODEL.id} fits at most {MODEL.max_num_seqs} requests at once"
        elif any(args == other["args"] for other in runnable):
            skipped = "a setup ranked higher already makes this change"
        else:
            try:
                models.check_args(["--served-model-name", MODEL_ID, *args], MODEL_ID)
            except ValueError as error:
                skipped = f"the remote GPU refuses it: {error}"
        row["skipped"] = skipped
        # Whether the remote GPU can run it as it would be measured; what a campaign has
        # room for is decided below and does not change this.
        row["runnable"] = not skipped
        row["profile"] = candidate.get("configuration_profile") or "planner-setup"
        record.append(row)
        if skipped:
            log("plan", f"skip “{row['label']}”: {skipped}")
        else:
            runnable.append(row)
    # A smoke run measures one setup next to the current setup and its copy: with real
    # text the speculation setup, which is the path a paid campaign most needs proven.
    # --plain-arm takes one of the two slots for the publisher's plain command.
    plain = RUN.get("plain_arm") and models.speculates(CONTROL[2])
    room = (1 if RUN["smoke"] else CANDIDATE_SLOTS) - (1 if plain else 0)
    # --planner-setups 0 records the planner's plan and measures none of it beyond the
    # speculation setup: a campaign of the current setup, that setup and the copy.
    slots = max(0 if real_text else 1, min(RUN["planner_setups"], room))
    measured = runnable[:slots]
    documented = None
    if real_text and MODEL.publisher_speculation and not models.speculates(CONTROL[2]):
        own = next((row for row in runnable if row["args"] == MODEL.speculation_args), None)
        documented = {"args": MODEL.speculation_args, "source": MODEL.speculation_source, "proposed_by_planner": own is not None,
                      "planner_rank": runnable.index(own) + 1 if own else None}
        if own is None or own not in measured:
            measured = measured[:room - 1]
            if own is not None:
                measured.append(own)
    for row in runnable:
        if row not in measured:
            row["skipped"] = ("this run measures one setup next to the current setup and its copy, and with real text that is the speculation setup" if documented and (RUN["smoke"] or slots == 0) else
                              f"only the planner's first {len(measured)} setup{'s fit' if len(measured) != 1 else ' fits'} next to the current setup and its copy")
            log("plan", f"skip “{row['label']}”: {row['skipped']}")
    chosen = [CONTROL]
    for row in measured:
        chosen.append((row["label"], row.pop("profile"), row["args"]))
        log("plan", f"try “{row['label']}”: {row['summary'] or ', '.join(row['rules'])}  [change: {' '.join(row['planner_args'])}]")
    for row in record:
        row.pop("profile", None)
    if documented and not documented["proposed_by_planner"]:
        chosen.append((DOCUMENTED_LABEL, "publisher-speculation", MODEL.speculation_args))
        log("plan", f"also measure “{DOCUMENTED_LABEL}”: the planner did not propose it, and it is the baseline a result has to beat  [change: {' '.join(MODEL.publisher_speculation)}]")
    if plain:
        # The current setup speculates; the plain command is the other documented setup, so a
        # result is compared with both of the publisher's setups.
        own = next((row for row in measured if row["args"] == MODEL.current_args), None)
        if own is None:
            chosen.append((PLAIN_LABEL, "publisher-command", MODEL.current_args))
            log("plan", f"also measure “{PLAIN_LABEL}”: it is the publisher's other setup, and a result has to beat both")
        # The planner's list carries the plain command as a check of its plan
        # (role "reference") since the planner's standing setups; measured here once.
        listed = any(row["args"] == MODEL.current_args for row in record)
        save({"plain_command": {"args": MODEL.current_args, "proposed_by_planner": own is not None, "in_planners_list": listed}})
    if len(chosen) > 1:
        chosen.append(COPY)
        log("plan", f"also measure “{COPY[0]}”: it must not win, or the run proves nothing")
    CANDIDATES[:] = chosen
    save({"plan": [{"label": label, "profile": profile, "args": args} for label, profile, args in chosen],
          "planner": {"diagnosis": diagnosis, "input_diagnosis": (proposal.get("input") or {}).get("diagnosis"), "model_features": (proposal.get("input") or {}).get("model_features"),
                      "setups": record, "documented_speculation": documented}})
    return record


def proposal(digest: str, eval_set: str = "", migrate_from: str = "") -> dict:
    # Kubernetes + this GPU + vLLM has no live qualification row, so the planner only offers it
    # as a simulated path (as the laptop PoC's SIMULATED-CPU). The harness replaces the
    # runtime with the proxy workload anyway; the template supplies the campaign's shape.
    base = json.loads(poc.cli("optimize", "propose", MODEL_ID, "--model-revision", MODEL_REVISION, "--provider", "kubernetes", "--gpu", poc.ACCELERATOR, "--objective", OBJECTIVE,
                              *load_flags(), "--workload-fingerprint", f"sha256:{digest}", "--max-candidates", str(len(CANDIDATES)), "--source", "catalog",
                              "--include-simulated", *(("--eval-set", eval_set) if eval_set else ()), *(("--migrate-from", migrate_from) if migrate_from else ()), "--output", "json"))
    template = next((c for c in base.get("candidates", []) if c["deployment"]["provider"]["adapter"] == "kubernetes"), None)
    if template is None:
        fail(f"the planner returned no Kubernetes template candidate: {json.dumps(base)[:600]}")
    candidates = []
    for rank, (label, profile, args) in enumerate(CANDIDATES, start=1):
        deployment = json.loads(json.dumps(template["deployment"]))
        deployment.pop("serving", None)
        deployment["name"] = poc.OPTIMIZED
        deployment["runtime"] = runtime(args)
        deployment["resources"] = dict(deployment.get("resources") or {}, gpu=poc.ACCELERATOR, gpu_count=1)
        # One GPU per setup: the comparison is per GPU, and the broker runs at most four.
        deployment["scaling"] = dict(deployment.get("scaling") or {}, min_replicas=1, max_replicas=1)
        identity = hashlib.sha256(json.dumps({"profile": profile, "deployment": deployment}, sort_keys=True).encode()).hexdigest()
        candidate = json.loads(json.dumps(template)) | {"id": identity, "rank": rank, "configuration_profile": profile, "deployment": deployment}
        candidate["features"] = [{"name": "runtime_args", "state": "candidate" if args else "baseline", "source": label}]
        candidates.append(candidate)
    base["candidates"] = candidates
    base["starting_point"] = dict(base["starting_point"], candidate_id=candidates[0]["id"])
    return base


def task_eval_set(path: Path) -> dict:
    """The eval set a task-set file becomes: a fast-track task set
    (infercrane.fast-track-quality/v1) converted by tools/task-set/from_fast_track.py, or an
    eval set already, as it is."""
    document = json.loads(path.read_text())
    if document.get("schema") == "infercrane.fast-track-quality/v1":
        spec = importlib.util.spec_from_file_location("from_fast_track", ROOT / "tools" / "task-set" / "from_fast_track.py")
        module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(module)
        document = module.convert(document)
    if document.get("grading") != "answer_line":
        fail(f"{path} is not a task set: its grading is {document.get('grading')!r}, a task set's is answer_line")
    return document


def upload_task_set(path: Path) -> str:
    """Uploads the run's task set to the control plane and returns its digest: the campaign's
    answer check then scores every setup on its items against the current setup's, with the
    product's paired rule (internal/qualitycheck, task sets)."""
    document = task_eval_set(path)
    converted = STATE_DIR / "task-eval-set.json"
    converted.write_text(json.dumps(document))
    uploaded = json.loads(poc.cli("evaluation", "set", "upload", "--output", "json", str(converted)))
    digest = uploaded.get("digest") or (uploaded.get("eval_set") or {}).get("digest")
    if not digest:
        fail(f"the eval set upload returned no digest: {json.dumps(uploaded)[:300]}")
    log("quality", f"answers are checked on the task set {document['name']} ({len(document['prompts'])} items), {digest[:19]}…")
    save({"task_set": {"digest": digest, "name": document["name"], "items": len(document["prompts"])}})
    return digest


def campaign_create(doc: dict) -> str:
    """The idempotency key covers the whole proposal and this run: the same planner input
    with other candidates is a different campaign, and a new run is a new campaign rather
    than a replay of an earlier, possibly cancelled one."""
    identity = json.dumps({"proposal": doc, "run": state()["run_id"]}, sort_keys=True)
    key = "poc-modal-" + hashlib.sha256(identity.encode()).hexdigest()[:24]
    created = poc.api("POST", "/api/v1/optimization/campaigns", {"proposal": doc, "intent": "new_endpoint"}, headers={"Idempotency-Key": key})
    campaign = created.get("id") or (created.get("campaign") or {}).get("id")
    if not campaign:
        fail(f"campaign create returned no id: {json.dumps(created)[:400]}")
    return campaign


DRAFT_TOKENS, ACCEPTED_TOKENS = "vllm:spec_decode_num_draft_tokens", "vllm:spec_decode_num_accepted_tokens"


def speculation_evidence(measured: dict) -> dict | None:
    """Drafted and accepted tokens per arm of a measurement, summed over its runs, from the
    engine counters the product stored with each run (AIPerf's server-metrics export). An
    arm whose runs carry no such counters is absent: unknown, never zero. Throughput alone
    cannot tell a working drafter from one that loaded and was ignored."""
    arms: dict = {}
    for window, runs in (("first", measured.get("runs") or []), ("fresh_servers", (measured.get("confirmation") or {}).get("runs") or [])):
        for run in runs:
            metrics = (run.get("server_metrics") or {}).get("metrics") or {}
            drafted = ((metrics.get(DRAFT_TOKENS) or {}).get("stats") or {}).get("total")
            accepted = ((metrics.get(ACCEPTED_TOKENS) or {}).get("stats") or {}).get("total")
            if drafted is None or accepted is None:
                continue
            arm = arms.setdefault(f"{run.get('arm', 'candidate')}/{window}", {"draft_tokens": 0.0, "accepted_tokens": 0.0, "runs": 0})
            arm["draft_tokens"] += drafted
            arm["accepted_tokens"] += accepted
            arm["runs"] += 1
    for arm in arms.values():
        arm["acceptance"] = round(arm["accepted_tokens"] / arm["draft_tokens"], 4) if arm["draft_tokens"] else None
    return arms or None


def benchmark_row(candidate: dict) -> dict | None:
    try:
        rows = poc.api("GET", f"/api/v1/deployments/{candidate['deployment_name']}/benchmarks")
    except SystemExit:
        return None
    rows = rows.get("data", rows.get("benchmarks", [])) if isinstance(rows, dict) else rows
    row = next((r for r in rows if r.get("id") == candidate.get("benchmark_id")), None)
    if not row:
        return None
    workload_doc = row.get("workload", row.get("workload_json"))
    workload_doc = json.loads(workload_doc) if isinstance(workload_doc, str) and workload_doc else (workload_doc or {})
    keys = ("output_token_throughput", "request_throughput", "ttft_p50_ms", "ttft_p95_ms", "tpot_p95_ms", "latency_p50_ms", "latency_p95_ms", "request_count", "succeeded", "failed", "duration_seconds", "goodput")
    out = {key: row.get(key) for key in keys}
    measured = workload_doc.get("measured") or {}
    out |= {"speculation": speculation_evidence(measured), "prompt_text": (workload_doc.get("replay") or {}).get("prompt_text"),
            "output_tps": row.get("output_token_throughput"), "comparison": measured.get("comparison") or {},
            "confirmation": (measured.get("confirmation") or {}).get("comparison"),
            "confidence_95": workload_doc.get("confidence_95"), "concurrency": workload_doc.get("concurrency"), "request_count_per_run": workload_doc.get("request_count_per_run"),
            "profile_runs": workload_doc.get("profile_runs"), "workload_source": workload_doc.get("workload_source")}
    return out


poc.benchmark_row = benchmark_row


def network_stats() -> None:
    """Keeps each live pod's measured round trip to its remote GPU; pods are removed later."""
    save({"network": state().get("network", {}) | proxy_snapshot()})


LIVE_LEASES = ("requested", "starting", "ready", "stopping")


def live_lease_ids(broker: BrokerProcess) -> set[str]:
    """The leases whose remote server is not stopped yet."""
    return {lease["lease_id"] for lease in broker.ledger()["leases"] if lease["state"] in LIVE_LEASES}


def wait_for_lease_end(broker: BrokerProcess, pod_prefix: str, timeout_s: int = 300, others: set[str] | None = None) -> None:
    """Waits until every remote server but `others` (leases that were live before, such as
    a finished campaign's servers) has stopped. Leases name pods, not deployments, so the
    servers to wait for are told apart by when they started."""
    deadline = time.monotonic() + timeout_s
    while time.monotonic() < deadline:
        if not live_lease_ids(broker) - (others or set()):
            return
        time.sleep(5)
    fail(f"remote GPUs still running after the {pod_prefix} pods stopped; stop them with: poc_modal.py stop-gpus")


def laptop_load() -> dict:
    """The laptop's load averages now. The control plane, the judge and the load generator
    run on it, so a busy laptop is part of a campaign's evidence."""
    one, five, fifteen = os.getloadavg()
    return {"at": dt.datetime.now(dt.timezone.utc).replace(microsecond=0).isoformat().replace("+00:00", "Z"), "load_average": [round(one, 2), round(five, 2), round(fifteen, 2)], "cpus": os.cpu_count()}


def run_settings(text: prompt_corpus.Corpus | None) -> dict:
    """What this run measures with, kept in its record and compared on --reuse-capture."""
    return {"traffic": RUN["traffic"], "shape": f"map cell {RUN['cell']['key']}" if RUN.get("cell") else RUN["shape"],
            "requests_at_once": AT_ONCE, "corpus": text.identity if text else None, "smoke": RUN["smoke"], "stand_in": RUN["stand_in"],
            "current_setup": RUN["current_setup"], "engine": models.ENGINE.key, "runtime_image": VLLM_IMAGE, "gpu_type": poc.ACCELERATOR,
            "driver": RUN.get("driver") or "the first host's (not pinned: every server of the run serves on that one driver, which may differ from the map's)",
            "model": MODEL_ID, "profile": PROFILE, "gpu_timeout_minutes": RUN["gpu_timeout_minutes"], "gpu_usd_per_second": models.ACCELERATOR.usd_per_second,
            "gpu_price_read": models.ACCELERATOR.price_read,
            "task_set": str(RUN["task_set"].name) if RUN.get("task_set") else None,
            **({"cell_requests": RUN["cell_requests"]} if RUN.get("cell") else {})}


def run_campaign(budget: float, requests_total: int | None, reuse_capture: bool, planner_only: bool = False) -> None:
    require_tools(RUN_TOOLS)
    if not state().get("model_image"):
        fail("run `poc_modal.py up` first")
    previous = state()
    text = None
    # A campaign on a map cell replays the cell's recorded shape, and the control plane
    # composes each measured request's text from its prompt corpus, so that corpus is named.
    cell_campaign = bool(RUN.get("cell")) and not planner_only
    if RUN["traffic"] == "real-text" or cell_campaign:
        if cell_campaign and RUN["corpus"] is None:
            fail("a campaign on a map cell measures with the control plane's prompt corpus; name the file `up --corpus` mounted with --corpus")
        try:
            text = prompt_corpus.load(RUN["corpus"])
        except (OSError, ValueError) as error:
            fail(f"--traffic real-text needs a prompt corpus: {error}")
        corpus_in_control_plane(text)
    elif (previous.get("corpus") or {}).get("digest") and not RUN.get("cell"):  # a cell's planner check measures nothing
        fail("the control plane holds a prompt corpus, so it would measure real text; run with --traffic real-text, or `poc_modal.py up` without --corpus")
    if not MODEL.setup.checked and not RUN["stand_in"]:
        log("model", f"{MODEL_ID} has no recorded serving check on {models.ENGINE.key}; run `modal_gpu.py::main --action check` before paying for a campaign")
    smoke = SMOKE if RUN["smoke"] else {}
    requests_total = requests_total or smoke.get("requests", 200)
    settings = run_settings(text)
    publisher_check()
    if reuse_capture and not (previous.get("capture_digest") and previous.get("plan") and previous.get("diagnosis")):
        fail("--reuse-capture needs an earlier run's recorded traffic shape and diagnosis")
    if reuse_capture and {key: value for key, value in (previous.get("run") or {}).items() if key != "stand_in"} != {key: value for key, value in settings.items() if key != "stand_in"}:
        fail("--reuse-capture needs the same traffic, corpus, engine, GPU type and current setup as the run that recorded the traffic")
    poc.port_forward()
    poc.reset_previous()  # clears the plan and diagnosis; a reused capture keeps its own
    remove_leftover_baseline()
    kept = {key: previous.get(key) for key in ("capture_digest", "plan", "diagnosis", "traffic", "planner")} if reuse_capture else {"traffic": None, "capture_digest": None, "planner": None}
    save({"network": {}, "run_started_at": time.time(), "run_id": __import__("secrets").token_hex(8), "run": settings, "laptop_at_start": laptop_load(), "harness": harness_version()} | kept)
    log("laptop", f"load average {os.getloadavg()[0]:.1f} on {os.cpu_count()} CPUs at the start; a campaign wants a quiet laptop")
    # Worst case with real text: the traffic server, four campaign servers (current setup,
    # two setups to try, the copy), and two fresh servers for every setup whose gain is
    # measured again, the copy included if its first window errs: eleven. Five more for a
    # server Modal preempts and for starts that end on hosts with another NVIDIA driver
    # (a start has four tries; in the first campaign two starts used all of theirs). The
    # dollar cap, not this count, bounds the spend.
    overloaded = stand_in_overloaded()
    if overloaded:
        os.environ.update(STAND_IN_OVERLOAD)
        log("broker", f"stand-ins act overloaded while {STAND_IN_OVERLOAD_LOAD} or more requests run: a {STAND_IN_OVERLOAD['STAND_IN_FIRST_TOKEN_SECONDS']} s wait for each "
            f"new first token, and /health slow for {STAND_IN_OVERLOAD['STAND_IN_SLOW_HEALTH_SECONDS']} s at times")
    broker = BrokerProcess(budget, dry=RUN["stand_in"], max_starts=2 if planner_only else 16 if text or cell_campaign else 6)
    log("broker", f"stand-in servers on the laptop, at most {CANDIDATE_SLOTS + 2} at once; no Modal, nothing is spent" if RUN["stand_in"] == "local" else
        f"remote {server_kind()} servers capped at ${budget:.2f} for this run (estimate from Modal list prices), at most {CANDIDATE_SLOTS + 2} at once")
    try:
        check_broker_reachable()
        if reuse_capture:
            digest, diagnosis = previous["capture_digest"], previous["diagnosis"]
            CANDIDATES[:] = [(row["label"], row["profile"], row["args"]) for row in previous["plan"]]
            log("capture", f"reusing the recorded traffic shape sha256:{digest[:12]}… and its diagnosis: {', '.join(row['label'] for row in previous['plan'][1:])}")
        elif RUN.get("cell"):
            # The planner is asked about one cell of the fast-track map: the product sees
            # that cell's own requests, at the cell's load, and nothing else.
            deploy_baseline()
            planner, digest = Planner(), ""
            planner.hold(RUN["cell"]["requests_at_once"], "the cell's own requests ran", RUN["cell"]["ask_after_seconds"])
            traffic = cell_load(RUN["cell"], until=planner.done.is_set)
            if overloaded:
                traffic["health_checks"] = rehearsal_health_checks()
            if cell_campaign:
                # The campaign measures the shape of the requests the cell sent while the
                # planner was asked: lengths and order, never their text.
                digest = capture_shape(min(traffic["requests"] - traffic["failed"], RUN["cell_requests"]), RUN["cell_requests"])
                save({"capture_digest": digest})
            save({"traffic": traffic})
            plan(planner.finish())
            save({"planner": (state().get("planner") or {}) | {"asked": planner.asked}})
            diagnosis = state().get("planner")
            log("deploy", f"removing {poc.BASELINE}: the planner has answered")
            poc.cli("delete", poc.BASELINE, "--yes", "--wait", check=False)
            wait_for_lease_end(broker, poc.BASELINE)
        else:
            deploy_baseline()
            scales = shape_scales(RUN["shape"], poc.mooncake_rows()[:requests_total])
            sizes = {"input_scale": scales["input_scale"], "max_output": smoke.get("max_output_tokens", scales["max_output_tokens"]), "max_input": smoke.get("max_input_tokens", MAX_INPUT_TOKENS),
                     "text": text, "output_scale": scales["output_scale"]}
            traffic = replay_mooncake(requests_total, workers=96, spread_seconds=smoke.get("spread_seconds"), **sizes)
            traffic["shape"] = RUN["shape"]
            digest = capture_shape(traffic["requests"] - traffic["failed"])
            save({"traffic": traffic, "capture_digest": digest})
            # Only now the planner: the replay alone ends before the control plane has
            # measured it, so the server is held at the campaign's load while it is asked.
            planner, at_once = Planner(), settings["requests_at_once"]
            planner.hold(at_once)
            traffic["hold"] = hold_load(requests_total, at_once, until=planner.done.is_set, **sizes)
            save({"traffic": traffic})
            plan(planner.finish())
            # When the planner was asked is part of its answer: a diagnosis read after the
            # load ended can describe an idle server.
            save({"planner": (state().get("planner") or {}) | {"asked": planner.asked}})
            diagnosis = state().get("planner")
            log("deploy", f"removing {poc.BASELINE}: its traffic shape is recorded, and its server is not needed for the campaign")
            poc.cli("delete", poc.BASELINE, "--yes", "--wait", check=False)
            wait_for_lease_end(broker, poc.BASELINE)
        if planner_only:
            finish({"id": f"planner-only-{state()['run_id']}", "state": "planner_only", "candidates": []}, {}, broker)
            return
        if len(CANDIDATES) < 2:
            log("plan", "the planner chose nothing the remote GPU can measure for this traffic; no campaign runs")
            finish({"id": f"no-campaign-{state()['run_id']}", "state": "not_started", "candidates": []}, {}, broker)
            return
        eval_set = upload_task_set(RUN["task_set"]) if RUN["task_set"] else ""
        doc = proposal(digest, eval_set)
        labels = {candidate["id"]: CANDIDATES[index][0] for index, candidate in enumerate(doc["candidates"])}
        (STATE_DIR / "proposal.json").write_text(json.dumps(doc, indent=2))
        save({"labels": labels, "diagnosis": diagnosis})
        campaign = campaign_create(doc)
        save({"campaign": campaign})
        # The control plane splits the approved amount across setups and requires each share
        # to cover its rate for the whole approval window. It is the control plane's ceiling
        # at the stated rate, not the money spent; the broker cap above bounds that.
        # Each share must also cover the hour the control plane reserves for every machine
        # it replaces: the fresh server a gain is measured again on (the current setup gets
        # one for every other setup that gains) and up to two machines lost to the provider.
        # Without that room the first setup that gained failed with
        # optimization_confirmation_not_covered instead of being measured again.
        replacements = len(doc["candidates"]) - 1 + 2
        approval = round(GPU_HOURLY_USD * (APPROVAL_HOURS + replacements) * len(doc["candidates"]) * 1.05, 2)
        approved = lambda: poc.campaign_record(campaign).get("state") != "awaiting_approval"  # noqa: E731
        poc.cli("optimize", "approve", campaign, "--max-cost-usd", str(approval), "--expires-in", f"{APPROVAL_HOURS}h", repeatable=False, landed=approved)
        log("approve", f"campaign approved up to ${approval} at the stated {poc.ACCELERATOR} rate (${GPU_HOURLY_USD}/h, {APPROVAL_HOURS} h window); real spend stays under the broker cap")
        record = watch(campaign, labels)
        finish(record, labels, broker)
        if RUN["keep_endpoint_minutes"]:
            keep_endpoint(broker, RUN["keep_endpoint_minutes"], requests_total, text)
    finally:
        ledger = broker.stop()
        (OUTPUT / "broker-ledger.json").parent.mkdir(parents=True, exist_ok=True)
        (OUTPUT / "broker-ledger.json").write_text(json.dumps(ledger, indent=2))
        log("broker", "stopped; the stand-in servers ran on the laptop, nothing was spent" if RUN["stand_in"] == "local" else
            f"stopped; estimated remote spend ${ledger.get('estimated_usd', 0):.2f} (Modal billing is the authority: modal billing report --for today --show-resources)")


def keep_endpoint(broker: BrokerProcess, minutes: int, requests_total: int, text: prompt_corpus.Corpus | None) -> None:
    """After the campaign, serves the current setup again as an endpoint for `minutes`, with
    the run's traffic sent through the gateway the whole time (a map cell's own requests, or
    the trace's rows with the run's text at the campaign's load), so a dashboard shows a live
    endpoint with real numbers. Nothing of it is measured or recorded in the campaign. The
    broker's cap bounds it like every other server; the endpoint is removed at the end."""
    log("keep", f"serving {poc.BASELINE} again for {minutes} min with the run's traffic, for the dashboard; one {server_kind()}, within the broker's cap")
    # The campaign's own servers may still run (a winner kept ready to roll out); the
    # endpoint's end is waited for apart from them.
    campaign_servers = live_lease_ids(broker)
    deploy_baseline("keep")
    started = time.monotonic()
    end = started + minutes * 60
    until = lambda: time.monotonic() >= end  # noqa: E731
    # A cell's requests are counted as their answers end, so a keep stopped early (the
    # recording done, or an interrupt) still says what it served.
    tally: dict = {}
    sent = failed = 0
    try:
        while not until():
            if RUN.get("cell"):
                cell_load(RUN["cell"], until=until, tally=tally, purpose=f"until the {minutes}-minute keep ends")
            else:
                scales = shape_scales(RUN["shape"], poc.mooncake_rows()[:requests_total])
                load = hold_load(requests_total, AT_ONCE, scales["input_scale"], scales["max_output_tokens"], until=until, text=text, output_scale=scales["output_scale"])
                sent, failed = sent + load.get("requests", 0), failed + load.get("failed", 0)
    finally:
        sent, failed = sent + tally.get("sent", 0), failed + tally.get("failed", 0)
        served = (time.monotonic() - started) / 60
        log("keep", f"{sent} requests in {served:.0f} of {minutes} min, {failed} failed; removing {poc.BASELINE}")
        poc.cli("delete", poc.BASELINE, "--yes", "--wait", check=False)
        wait_for_lease_end(broker, poc.BASELINE, others=campaign_servers)
        save({"keep_endpoint": {"minutes": minutes, "served_minutes": round(served, 1), "requests": sent, "failed": failed}})


def watch(campaign: str, labels: dict) -> dict:
    """poc.watch, while a side thread keeps each live pod's network round trip."""
    import threading

    done = threading.Event()

    def sample() -> None:
        while not done.wait(30):
            try:
                network_stats()
            except Exception:  # noqa: BLE001 - optional evidence
                pass

    sampler = threading.Thread(target=sample, daemon=True)
    sampler.start()
    try:
        return poc.watch(campaign, labels, timeout_s=3 * 3600)
    finally:
        done.set()
        sampler.join(timeout=60)


# ---------------------------------------------------------------- right-size demonstration

# The demonstration's rules (tools/poc-modal/rules-right-size-demo-2026-11-28.md): the endpoint
# serves one model, the migration Proof judges a smaller one of its family against it on one task
# set, and the switch goes ahead only on a PASS. Its inputs come from right_size_demo.py prepare.
DEMO_SET_NAME, DEMO_SET_VERSION = "gsm8k-500", "seed-20261126"
DEMO_CONSISTENCY_POINTS = 0.02
DEMO_MAX_INPUT, DEMO_MAX_OUTPUT = 6000, 1024
MIGRATION_PASS = "PASS"
ACTIVATION_DONE = {"succeeded", "failed", "cancelled"}
# The product's cap on a migration canary's share of the endpoint's traffic, in basis points
# (store.MaxMigrationCanaryBasisPoints).
CANARY_MAX_BASIS_POINTS = 500


def canary_share(plan: dict, baseline_id: str) -> float | None:
    """The share of the plan's traffic, in basis points, that goes to bindings other than the
    baseline, from the plan's weights. None when the weights cannot be read or the plan does
    not keep the baseline. It is the routing share the plan sets, not traffic that was sent."""
    try:
        weights = [(binding.get("binding_id"), int(binding["weight"])) for binding in plan.get("bindings") or []]
    except (KeyError, TypeError, ValueError):
        return None
    total = sum(weight for _, weight in weights)
    if total <= 0 or baseline_id not in {binding for binding, _ in weights}:
        return None
    return sum(weight for binding, weight in weights if binding != baseline_id) * 10000 / total


def deployment_binding(endpoint: str) -> tuple[str, str]:
    """The endpoint's one deployment binding, its name and ID: the current model, the
    migration's baseline."""
    detail = poc.api("GET", f"/api/v1/endpoints/{urllib.parse.quote(endpoint, safe='')}")
    found = [(binding.get("name"), binding.get("id")) for binding in detail.get("bindings") or [] if binding.get("kind") == "deployment"]
    if len(found) != 1:
        fail(f"{endpoint} should route to one deployment, the current model; it has {len(found)} deployment bindings")
    return found[0]


def migration_capture(endpoint: str, binding: str, expected: int, max_requests: int = 200) -> str:
    """The endpoint's traffic shape through the baseline's binding, as a migration names it.
    Repeated for up to a minute, until it holds every replayed request."""
    deadline, output = time.monotonic() + 60, {}
    while True:
        try:
            output = json.loads(poc.cli("migrate", "capture", endpoint, "--binding", binding, "--window", "1h", "--max-requests", str(max_requests), "--output", "json"))
        except SystemExit:
            output = {}
        recorded = int((output.get("summary") or {}).get("requests") or output.get("request_count") or 0)
        if recorded >= expected or time.monotonic() > deadline:
            break
        time.sleep(5)
    digest = str(output.get("shape_digest") or "").removeprefix("sha256:")
    if len(digest) != 64:
        fail(f"the migration capture of {endpoint}/{binding} returned no shape digest: {json.dumps(output)[:300]}")
    log("capture", f"{endpoint}/{binding}: {recorded} requests' shape recorded without content, sha256:{digest[:12]}…")
    return digest


def build_demo_task_set(inputs: Path) -> Path:
    """Builds the task set with the product's own builder, on this machine, and registers its
    manifest (no text). The set itself is then uploaded: a migration's graded check runs in the
    control plane."""
    out = STATE_DIR / "right-size-demo"
    shutil.rmtree(out, ignore_errors=True)
    out.mkdir(parents=True)
    poc.cli("evaluation", "set", "build", "--traffic", str(inputs / "requests.jsonl"), "--grades", str(inputs / "grades.jsonl"), "--name", DEMO_SET_NAME,
            "--version", DEMO_SET_VERSION, "--no-instruction", "--out", str(out), "--register", "--output", "json")
    return out / f"{DEMO_SET_NAME}.task-set.json"


def demo_gates(verdicts: list[dict], candidates: list[dict], baseline_binding: str, eval_set: str, campaign_eval_set: str,
               reference_share: float, switch: dict) -> dict:
    """The four gates of the rules, from what the control plane recorded. A gate that cannot be
    read is not passed."""
    revisions = {candidate.get("id"): candidate.get("revision_id") for candidate in candidates}
    judged = {verdict.get("candidate_id") for verdict in verdicts}
    completed = bool(candidates) and all(candidate.get("id") in judged for candidate in candidates)
    bound = completed and campaign_eval_set == eval_set and all(
        verdict.get("binding_id") == baseline_binding and verdict.get("revision_id") == revisions.get(verdict.get("candidate_id")) for verdict in verdicts)
    measured = [float(verdict["reference_score"]) for verdict in verdicts if verdict.get("reference_score") is not None]
    consistent = bool(measured) and all(abs(score - reference_share) <= DEMO_CONSISTENCY_POINTS + 1e-12 for score in measured)
    return {
        "completed": {"pass": completed, "why": f"{len(judged & set(revisions))} of {len(revisions)} measured setups have a signed verdict"},
        "bound": {"pass": bound, "why": f"verdicts name baseline binding {baseline_binding} and each setup's revision; run eval set {campaign_eval_set or 'unknown'} against uploaded {eval_set}"},
        "consistent": {"pass": consistent, "why": f"the current model's share right {', '.join(f'{score:g}' for score in measured) or 'not read'} against the earlier reading's "
                                                  f"{reference_share:g} (at most {DEMO_CONSISTENCY_POINTS:g} apart)"},
        "switch_behaves": {"pass": bool(switch.get("behaved")), "why": switch.get("why", "the switch was not tried")},
    }


def activate(campaign: str, candidate: str, wait_minutes: int = 15) -> str:
    """Activates a setup and waits for its activation operation to end; returns its status.
    Only the activation call names the operation (the campaign read does not), so its ID is
    taken from that answer and the operation is read by it. An answer that names no operation
    (a setup already active, for one) returns "unread" at once, without waiting."""
    output = poc.cli("optimize", "activate", campaign, "--candidate", candidate, "--yes", "--output", "json")
    try:
        answer = json.loads(output or "{}")
    except json.JSONDecodeError:
        answer = {}
    operation = str((answer.get("activation_operation") or {}).get("id") or "")
    if not operation:
        return "unread"
    deadline, status = time.monotonic() + wait_minutes * 60, ""
    while True:
        status = str(poc.api("GET", f"/api/v1/operations/{urllib.parse.quote(operation, safe='')}").get("status") or "")
        if status in ACTIVATION_DONE or time.monotonic() >= deadline:
            return status or "unread"
        time.sleep(10)


def try_switch(campaign: str, endpoint: str, baseline_id: str, verdicts: list[dict]) -> dict:
    """On a PASS, activates the passing setup (its canary of at most 5%) and rolls back to the
    baseline alone. On a BLOCK or UNKNOWN, the canary must be refused with the verdict named and
    the endpoint must stay on the baseline."""
    def active() -> dict:
        return poc.api("GET", f"/api/v1/endpoints/{urllib.parse.quote(endpoint, safe='')}").get("active_plan") or {}

    def on_baseline_alone(plan: dict) -> bool:
        bindings = plan.get("bindings") or []
        return len(bindings) == 1 and bindings[0].get("binding_id") == baseline_id

    passing = [verdict for verdict in verdicts if verdict.get("verdict") == MIGRATION_PASS]
    if passing:
        status = activate(campaign, passing[0]["candidate_id"])
        canary = active()
        weighted = canary.get("routing_policy") == "weighted" and canary.get("migration_verdict_id") == passing[0]["id"]
        share = canary_share(canary, baseline_id) if weighted else None
        within = share is not None and 0 < share <= CANARY_MAX_BASIS_POINTS
        poc.cli("migrate", "rollback", endpoint, "--output", "json")
        back = on_baseline_alone(active())
        weight = "its share unread" if share is None else f"{share / 100:g}% of the traffic by its weights{'' if within else ', NOT within 0 to 5%'}"
        return {"behaved": weighted and within and back, "canary_basis_points": share,
                "why": f"PASS: activation {status}, canary {'admitted' if weighted else 'NOT admitted'} on verdict {passing[0]['id']}"
                       f"{f' at {weight}' if weighted else ''} (no traffic was sent through it); rollback {'returned to' if back else 'did NOT return to'} the baseline alone"}
    refused = []
    for verdict in verdicts:
        output = poc.cli("migrate", "canary", endpoint, "--verdict", verdict["id"], "--output", "json", check=False)
        try:
            step = json.loads(output or "{}")
        except json.JSONDecodeError:
            step = {}
        refused.append(step.get("activated") is not True)
    stayed = on_baseline_alone(active())
    return {"behaved": bool(verdicts) and all(refused) and stayed,
            "why": f"{', '.join(sorted({verdict.get('verdict', '?') for verdict in verdicts})) or 'no verdict'}: canary refused for {sum(refused)} of {len(verdicts)} verdicts; endpoint {'stayed on' if stayed else 'LEFT'} the baseline alone"}


def migration_labels(labels: dict, candidate_model: str) -> dict:
    """In a migration the setups serve the candidate model, and "your current setup" is the
    endpoint's current model, so the candidate's starting point is named by its model."""
    return {key: value.replace("A copy of your current setup", f"A copy of {candidate_model}'s first setup").replace("Your current setup", candidate_model)
            for key, value in labels.items()}


def run_migration(budget: float, requests_total: int | None, current_model: str, inputs: Path) -> None:
    """The right-size demonstration: the endpoint serves current_model; the migration Proof
    judges the run's model (--model) against it on the demonstration's task set."""
    try:
        reference_share = right_size_demo.check_inputs(inputs)
    except (OSError, KeyError, ValueError) as error:
        fail(f"the demonstration's inputs in {inputs} do not match their record: {error}")
    prepared = json.loads((inputs / "inputs.json").read_text())
    require_tools(RUN_TOOLS)
    if not state().get("model_image"):
        fail("run `poc_modal.py up` first")
    candidate_model = MODEL_ID
    if current_model == candidate_model:
        fail("the candidate is a smaller model than the one the endpoint serves; name another with --model")
    requests_total = requests_total or 200
    poc.port_forward()
    poc.reset_previous()
    remove_leftover_baseline()
    save({"network": {}, "run_started_at": time.time(), "run_id": __import__("secrets").token_hex(8), "harness": harness_version(), "laptop_at_start": laptop_load(),
          "run": {"kind": "right-size-demo", "current_model": current_model, "candidate_model": candidate_model, "stand_in": RUN["stand_in"], "engine": ENGINE_VERSION,
                  "gpu": models.ACCELERATOR.key, "inputs": prepared["files"]}})
    broker = BrokerProcess(budget, dry=RUN["stand_in"], max_starts=6)
    result: dict = {"rules": "tools/poc-modal/rules-right-size-demo-2026-11-28.md", "current_model": current_model, "candidate_model": candidate_model}
    try:
        check_broker_reachable()
        # The endpoint serves the current model: deploy it, send it traffic, record the shape.
        select_model(current_model)
        configure(models.ENGINE.key, models.ACCELERATOR.key, RUN["current_setup"])
        deploy_baseline()
        endpoint = poc.BASELINE
        binding, baseline_id = deployment_binding(endpoint)
        scales = shape_scales(RUN["shape"], poc.mooncake_rows()[:requests_total])
        # Both models get 8,192 tokens of context on one L4: prompts and answers stay inside it.
        traffic = replay_mooncake(requests_total, workers=32, input_scale=scales["input_scale"], max_output=min(scales["max_output_tokens"], DEMO_MAX_OUTPUT),
                                  max_input=DEMO_MAX_INPUT, text=None, output_scale=scales["output_scale"])
        digest = migration_capture(endpoint, binding, traffic["requests"] - traffic["failed"])
        save({"traffic": traffic, "capture_digest": digest})
        task_set = build_demo_task_set(inputs)
        eval_set = upload_task_set(task_set)
        # The candidate's setups, planned as for any run of that model; the current model stays
        # up, since the graded check asks it every item.
        select_model(candidate_model)
        configure(models.ENGINE.key, models.ACCELERATOR.key, RUN["current_setup"])
        doc = proposal(digest, eval_set, f"{endpoint}/{binding}")
        labels = migration_labels({candidate["id"]: CANDIDATES[index][0] for index, candidate in enumerate(doc["candidates"])}, candidate_model)
        (STATE_DIR / "proposal.json").write_text(json.dumps(doc, indent=2))
        campaign = campaign_create(doc)
        save({"campaign": campaign, "labels": labels})
        replacements = len(doc["candidates"]) - 1 + 2
        approval = round(GPU_HOURLY_USD * (APPROVAL_HOURS + replacements) * len(doc["candidates"]) * 1.05, 2)
        approved = lambda: poc.campaign_record(campaign).get("state") != "awaiting_approval"  # noqa: E731
        poc.cli("optimize", "approve", campaign, "--max-cost-usd", str(approval), "--expires-in", f"{APPROVAL_HOURS}h", repeatable=False, landed=approved)
        watch(campaign, labels)
        record = poc.campaign_record(campaign)
        verdicts = json.loads(poc.cli("migrate", "verdicts", campaign, "--output", "json") or "[]")
        candidates = record.get("candidates") or []
        campaign_eval_set = next((str((candidate.get("quality") or {}).get("eval_set") or "") for candidate in candidates if (candidate.get("quality") or {}).get("eval_set")), "")
        switch = try_switch(campaign, endpoint, baseline_id, verdicts)
        gates = demo_gates(verdicts, candidates, baseline_id, eval_set, campaign_eval_set, reference_share, switch)
        result |= {"campaign": campaign, "state": record.get("state"), "eval_set": eval_set, "capture": f"sha256:{digest}", "baseline_binding": binding,
                   "verdicts": verdicts, "candidates": candidates, "gates": gates, "holds": all(gate["pass"] for gate in gates.values()),
                   "consistency_note": "stand-in servers answer no item right, so the consistency gate is read only on GPUs" if RUN["stand_in"] else ""}
    finally:
        try:
            poc.cli("delete", poc.BASELINE, "--yes", "--wait", check=False)
            poc.cli("delete", poc.OPTIMIZED, "--yes", "--wait", check=False)
        finally:
            ledger = broker.stop()
            result["broker"] = {"estimated_usd": ledger.get("estimated_usd", 0), "leases": len(ledger.get("leases", []))}
            (OUTPUT / "right-size-demo-result.json").parent.mkdir(parents=True, exist_ok=True)
            (OUTPUT / "right-size-demo-result.json").write_text(json.dumps(result, indent=2))
            log("result", f"{OUTPUT / 'right-size-demo-result.json'}: holds={result.get('holds')}; estimated remote spend ${result['broker']['estimated_usd']:.2f} "
                          "(Modal billing is the authority)")


# ---------------------------------------------------------------- report


def objective_decision(row: dict) -> str | None:
    """The decision on the objective metric that counts: the measurement on fresh servers
    when there was one, otherwise the first window's."""
    metric = "output_token_throughput"
    for comparison in (row.get("confirmation"), row.get("comparison")):
        if comparison and metric in comparison:
            return comparison[metric].get("decision")
    return None


def result_footnote(settings: dict, cell: dict | None) -> list[str]:
    """The result's footnote for the run it summarises: whether requests ran with the
    model's reasoning (a map cell's own requests as the cell says; the campaign's measured
    requests with it on, as the recorded shape does not keep the switch), and how answers
    were checked (a task set's items against gold answers, or the built-in prompts' word
    overlap)."""
    if cell:
        lines = [f"Tokens per second count reasoning tokens. The map cell's own requests ran with reasoning {'on' if cell.get('reasoning') else 'off'}"
                 " while the planner was asked; the campaign's",
                 "measured requests leave it on (the recorded shape does not keep that switch)."]
    else:
        lines = ["Tokens per second count reasoning tokens; requests leave the model's reasoning on."]
    if settings.get("task_set"):
        return lines + [f"Answers: the task set {settings['task_set']}, each answer right or wrong against its gold answer and compared item by",
                        "item with the current setup's; a setup that changes answers must show them held within 1 point."]
    return lines + ["Answers: word overlap on 24 short prompts; a guard against broken answers, not a check that long answers keep their",
                    "exact text."]


def finish(record: dict, labels: dict, broker: BrokerProcess) -> None:
    """Stops at the proposal: a qualified winner is reported, never activated."""
    OUTPUT.mkdir(parents=True, exist_ok=True)
    campaign = record.get("id", "campaign")
    path = OUTPUT / f"{campaign}.json"
    path.write_text(json.dumps(record, indent=2))
    current = state()
    measured = current.get("measured", {})
    rows = []
    for candidate in record.get("candidates", []):
        label = labels.get(candidate.get("proposal_candidate_id", ""), candidate["id"][:8])
        metrics = measured.get(candidate["id"], {})
        quality = candidate.get("quality") or {}
        tps = metrics.get("output_tps")
        rows.append({"label": label, "candidate_id": candidate["id"], "state": candidate.get("state"), "failure_code": candidate.get("failure_code"),
                     "speculation": metrics.get("speculation"), "prompt_text_corpus": ((metrics.get("prompt_text") or {}).get("corpus") or {}).get("digest"),
                     "output_tokens_per_second": tps, "request_throughput": metrics.get("request_throughput"), "ttft_p95_ms": metrics.get("ttft_p95_ms"),
                     "latency_p95_ms": metrics.get("latency_p95_ms"), "tpot_p95_ms": metrics.get("tpot_p95_ms"),
                     "usd_per_million_output_tokens": (GPU_HOURLY_USD / (tps * 3600) * 1_000_000) if tps and not RUN["stand_in"] else None,
                     "answer_match": quality.get("score"), "answer_check": quality.get("state"), "answer_check_source": quality.get("source"),
                     "comparison": metrics.get("comparison"), "confirmation": metrics.get("confirmation"), "runs": metrics.get("profile_runs"), "requests_per_run": metrics.get("request_count_per_run"),
                     "concurrency": metrics.get("concurrency"), "succeeded": metrics.get("succeeded"), "failed": metrics.get("failed")})
    copy = next((row for row in rows if row["label"] == COPY[0]), None)
    copy_won = bool(copy and (copy["state"] == "qualified" or objective_decision(copy) == "improved"))
    winner = next((row for row in rows[1:] if row["state"] == "qualified" and row is not copy), None)
    decision = f"propose {winner['label']}" if winner else "keep the current setup"
    if record.get("state") == "not_started":
        decision = "no campaign: the planner chose nothing the remote GPU can measure for this traffic"
    proposals = (current.get("planner") or {}).get("setups") or []
    if record.get("state") == "planner_only":
        first = next((row for row in proposals if row.get("runnable")), None)
        decision = (f"planner asked, nothing measured: its first proposal this GPU can run is “{first['label']}”" if first else
                    "planner asked, nothing measured: it proposed nothing this GPU can run")
    if copy_won:
        decision = "no decision: the copy of the current setup measured better than the current setup, so the judge crowned a machine difference"
    settings, warnings, text_check = current.get("run") or run_settings(None), [], None
    plan_args = {row["label"]: row["args"] for row in current.get("plan") or []}
    measured_rows = [row for row in rows if row["output_tokens_per_second"] is not None]
    if settings.get("corpus"):
        # The campaign must have composed its requests from this run's corpus; a control
        # plane that fell back to synthetic text measured another workload.
        seen = sorted({row["prompt_text_corpus"] or "synthetic text" for row in measured_rows})
        text_check = {"expected": settings["corpus"]["digest"], "measured_on": seen, "ok": seen in ([], [settings["corpus"]["digest"]])}
        if not text_check["ok"]:
            decision = "no decision: the campaign did not measure on this run's prompt corpus"
    for row in measured_rows:
        if models.speculates(plan_args.get(row["label"]) or []):
            own = [arm for name, arm in (row["speculation"] or {}).items() if name.startswith("candidate/")]
            if not own:
                warnings.append(f"“{row['label']}” speculates but its runs carry no acceptance counters: a working drafter cannot be told from one that loaded and was ignored")
            elif not any(arm["accepted_tokens"] for arm in own):
                warnings.append(f"“{row['label']}” drafted tokens and none was accepted")
    asked = (current.get("planner") or {}).get("asked") or ""
    if asked.startswith("after the"):  # "after the hold ended", and "after the traffic ended" in records from before the hold existed
        warnings.append(f"the planner was asked {asked}, so its diagnosis may describe a server that was no longer loaded; its first proposal is not evidence of what it proposes under load")
    ledger = broker.ledger()
    for lease in ledger.get("leases", []):
        if lease.get("reason") == "preempted":
            warnings.append(f"Modal preempted the server behind pod {lease.get('pod')} during the run; its lease ended and the pod started a new server on another machine")
    if settings.get("stand_in"):
        decision = f"stand-in servers, no model and no GPU: “{decision}” is the pipeline's answer to scripted speeds, not a measurement"
    summary = {"schema_version": "infercrane.poc-modal-result/v3", "campaign_id": campaign, "campaign_state": record.get("state"), "decision": decision,
               "planner_only": record.get("state") == "planner_only", "harness": current.get("harness"), "run": settings, "prompt_text_check": text_check, "warnings": warnings,
               "copy_of_current_setup": {"must_not_win": True, "won": copy_won, "state": copy and copy["state"], "failure_code": copy and copy["failure_code"],
                                         "objective_decision": copy and objective_decision(copy)} if copy else None,
               "model": {"id": MODEL_ID, "revision": MODEL_REVISION, "chosen_by": MODEL.chosen_by},
               "current_setup": {"args": CONTROL[2], "env": MODEL.env, "publisher_args": list(MODEL.publisher_args), "publisher_env": MODEL.publisher_env,
                                 "added_args": list(MODEL.added_args), "added_because": MODEL.added_because, "source": MODEL.source}, "planner": current.get("planner"),
               "runtime_image": VLLM_IMAGE, "engine": models.ENGINE.key,
               "gpu": "stand-in servers on the laptop (no GPU, no model, no Modal)" if settings.get("stand_in") == "local" else "CPU stand-in servers on Modal (no GPU, no model)" if settings.get("stand_in")
                      else f"1 x {models.ACCELERATOR.description} on Modal (gpu=\"{models.ACCELERATOR.modal_gpu}\")",
               "rate": {"usd_per_hour": GPU_HOURLY_USD, "basis": f"Modal list price, {models.ACCELERATOR.description}, GPU only, read {models.ACCELERATOR.price_read}"},
               "load": {"profile": PROFILE, "requests_at_once": settings.get("requests_at_once"), "objective": OBJECTIVE,
                        "trace": (CELL_CAMPAIGN_TRACE if record.get("state") != "planner_only" else "none: the requests are a fast-track map cell's own")
                                 if (current.get("traffic") or {}).get("source") == "map_cell" else "Mooncake FAST'25 arxiv trace, first rows, lengths scaled to the run's shape and capped",
                        "shape": settings.get("shape"), "shape_medians": SHAPES.get(settings.get("shape") or "mooncake"),
                        "trace_license": None if (current.get("traffic") or {}).get("source") == "map_cell" else "Apache-2.0 (kvcache-ai/Mooncake)", "traffic": current.get("traffic"),
                        "reasoning": ((CELL_CAMPAIGN_REASONING if record.get("state") != "planner_only" else "as the map's cell says; see traffic.reasoning")
                                      if (current.get("traffic") or {}).get("source") == "map_cell" else REASONING_NOTE)},
               "measured_from": "the control plane in a kind cluster on the laptop; the stand-in servers run on the same laptop, so no request leaves it" if settings.get("stand_in") == "local"
                                else "the control plane in a kind cluster on the laptop; every request crosses the internet to Modal through a tunnel",
               "laptop": {"at_start": current.get("laptop_at_start"), "at_end": laptop_load()},
               "diagnosis": current.get("diagnosis"), "setups": rows, "network": current.get("network"), "broker": ledger}
    (OUTPUT / f"{campaign}-result.json").write_text(json.dumps(summary, indent=2))
    text_words = f"real text from “{settings['corpus']['name']}”" if settings.get("corpus") else "generated words"
    cell_traffic = current.get("traffic") if (current.get("traffic") or {}).get("source") == "map_cell" else None
    lines = [(f"Traffic: the fast-track map's cell {cell_traffic['cell']}: its own requests, {cell_traffic['requests_at_once']} at once, closed loop, reasoning {cell_traffic['reasoning']}"
              if cell_traffic else f"Traffic: Mooncake (Kimi) production trace replay, shape “{settings.get('shape') or 'mooncake'}”, {text_words}") + f" · model {MODEL_ID} · vLLM {models.ENGINE.version} · one {server_kind()} per setup{'' if settings.get('stand_in') == 'local' else ' on Modal'}", ""]
    if settings.get("stand_in"):
        lines += ["STAND-IN SERVERS: no model and no GPU ran. Every speed below is scripted; this run proves the path only.", ""]
    if copy:
        lines += [("The copy of the current setup measured better: this run proves nothing." if copy_won else
                   "The copy of the current setup did not win, as it must not."), ""]
    for row in rows:
        tps, cost = row["output_tokens_per_second"], row["usd_per_million_output_tokens"]
        match = "-" if row["answer_match"] is None else f"{row['answer_match']:.0%}"
        lines.append(row["label"])
        lines.append(f"   {('%.0f' % tps) if tps else '-'} output tok/s · p95 latency {('%.0f ms' % row['latency_p95_ms']) if row['latency_p95_ms'] else '-'} · "
                     f"p95 TTFT {('%.0f ms' % row['ttft_p95_ms']) if row['ttft_p95_ms'] else '-'} · ${('%.3f' % cost) if cost else '-'} per 1M output tokens · answers {match}")
        for name, arm in (row["speculation"] or {}).items():
            if name.startswith("candidate/") and arm["acceptance"] is not None:
                lines.append(f"   speculation ({name.split('/', 1)[1].replace('_', ' ')} window): {arm['acceptance']:.0%} of {arm['draft_tokens']:.0f} drafted tokens accepted")
        if row is not rows[0]:
            lines.append(f"   {poc.words(row['state'] or '', row['failure_code'])}")
    if record.get("state") == "planner_only":
        lines += [f"The planner was asked {asked or 'at a time that was not recorded'}. Its proposals, in its order:"]
        for row in proposals:
            lines.append(f"   {row.get('priority') or '-'} · {row['label']}" + ("" if row.get("runnable") else f" · not measurable here: {row['skipped']}"))
            lines.append(f"      {(row.get('summary') or ', '.join(row.get('rules') or []))[:200]}")
        if not proposals:
            lines.append("   none")
    lines += [f"Warning: {warning}" for warning in warnings]
    lines += ["", f"Decision: {summary['decision']}. Nothing is activated (the run stops at the proposal)."]
    if record.get("state") != "planner_only":  # a planner-only check has no speed, cost or answers to explain
        lines += ["No cost and no latency from this run means anything: the stand-in servers ran on the laptop." if settings.get("stand_in") == "local" else
                  f"Costs use Modal's {poc.ACCELERATOR} list price (${GPU_HOURLY_USD}/h, GPU only). Latency includes the laptop-to-Modal network path.",
                  *result_footnote(settings, RUN.get("cell"))]
    lines += [f"Full record: {path}"]
    width = max(len(line) for line in lines) + 2
    print("\n╭" + "─" * width + "╮")
    for line in lines:
        print("│ " + line.ljust(width - 1) + "│")
    print("╰" + "─" * width + "╯\n")
    save({"result": lines})


# ---------------------------------------------------------------- choose-model


PUBLISHERS = ("Qwen", "zai-org", "deepseek-ai")
# Weights may take this share of an H100's 80 GB; the rest is KV cache and activations.
WEIGHT_SHARE = 0.6
DTYPE_BYTES = {"F8_E4M3": 1, "F8_E5M2": 1, "BF16": 2, "F16": 2, "F32": 4, "I8": 1, "U8": 1, "I32": 4}


def get_json(url: str) -> object:
    request = urllib.request.Request(url, headers={"User-Agent": "infercrane-poc-modal"})
    with urllib.request.urlopen(request, timeout=60) as response:
        return json.loads(response.read())


def recipe_url(model_id: str) -> str:
    """vLLM's recipe for one H100 in FP8; recipes are named after the base checkpoint."""
    return f"https://recipes.vllm.ai/{model_id.removesuffix('-FP8')}.json?" + urllib.parse.urlencode({"hardware": "h100", "variant": "fp8", "strategy": "single_node_tp"})


def one_h100_command(model_id: str) -> tuple[list[str], dict] | None:
    """The publisher's vLLM arguments and environment for one H100, or None when vLLM's
    recipes have no such command without speculative decoding."""
    try:
        recipe = get_json(recipe_url(model_id))
    except (urllib.error.URLError, OSError, json.JSONDecodeError):
        return None
    argv = [str(token) for token in recipe.get("argv") or []]
    if recipe.get("hardware") != "h100" or recipe.get("variant") != "fp8" or argv[:3] != ["vllm", "serve", model_id]:
        return None  # an unknown configuration falls back to the recipe's default
    args = argv[3:]
    if dict(models.parse(args)).get("--tensor-parallel-size", "1") != "1" or any(flag == "--speculative-config" for flag, _ in models.parse(args)):
        return None
    return args, {str(key): str(value) for key, value in (recipe.get("env") or {}).items()}


def choose_model() -> None:
    rows = []
    for author in PUBLISHERS:
        rows += get_json(f"https://huggingface.co/api/models?author={author}&search=FP8&sort=downloads&direction=-1&limit=20")
    rows.sort(key=lambda row: row.get("downloads", 0), reverse=True)
    pick = None
    for row in rows[:12]:
        info = get_json(f"https://huggingface.co/api/models/{row['id']}?expand[]=safetensors&expand[]=sha")
        parameters = ((info.get("safetensors") or {}).get("parameters") or {})
        size = sum(count * DTYPE_BYTES.get(dtype, 2) for dtype, count in parameters.items())
        fits = 0 < size <= WEIGHT_SHARE * 80e9
        command = one_h100_command(row["id"]) if fits else None
        verdict = "pick" if fits and command and pick is None else ("fits, has a one-H100 command" if fits and command else
                                                                       "no published one-H100 vLLM command without speculation found" if fits else "does not fit one H100")
        if verdict == "pick":
            pick = (row["id"], info.get("sha"), command)
        print(f"{row.get('downloads', 0):>10,}  {row['id']:<48} {size / 1e9:6.1f} GB  {verdict}")
    if pick is None:
        fail("no checkpoint fits one H100 with a published one-H100 vLLM command")
    model_id, revision, (args, env) = pick
    pinned = model_id == MODEL_ID and args == list(MODEL.publisher_args) and env == (MODEL.publisher_env or {})
    log("model", f"pick: {model_id}@{revision} · {' '.join(args)} · env {env}")
    log("model", "the pinned model and command are still the pick" if pinned else
        f"the pin differs: models.py has {MODEL_ID}@{MODEL_REVISION[:12]}; update it and stage the weights before a run")


def publisher_check() -> None:
    """Warns when the publisher's command changed since it was pinned. The run uses the
    pinned command either way, and its record says which."""
    if not MODEL.source.startswith("https://recipes.vllm.ai/"):
        save({"publisher_command_now": None})
        return  # no publisher recipe to read again: the command is the engine's defaults
    command = one_h100_command(MODEL_ID)
    if command is None:
        log("model", f"could not read the publisher's one-H100 command now; running the pinned one from {MODEL.source}")
    elif command != (list(MODEL.publisher_args), MODEL.publisher_env or {}):
        log("model", f"the publisher's command changed since it was pinned ({' '.join(command[0])}, env {command[1]}); running the pinned one")
    save({"publisher_command_now": command and {"args": command[0], "env": command[1]}})


# ---------------------------------------------------------------- download, dry, down


def modal_run(*args: str) -> str:
    return sh("uv", "run", "--quiet", "--no-project", "--with", MODAL_CLIENT, "modal", "run", *args, capture=True)


def download() -> None:
    log("weights", f"staging {MODEL_ID}@{MODEL_REVISION[:12]} on the Modal volume (CPU container, no GPU)")
    out = modal_run(f"{HERE / 'modal_gpu.py'}::main", "--action", "download", "--model", MODEL_ID)
    log("weights", out.strip().splitlines()[-1] if out.strip() else "done")
    (STATE_DIR / "weights.json").write_text(out)


def dry() -> None:
    """One lease end to end on a CPU stand-in: broker, Modal tunnel, the proxy binary, and a
    streamed chat completion through it. Proves the path before any GPU runs."""
    if not state().get("api_key"):
        save({"api_key": __import__("secrets").token_hex(24)})
    binary = STATE_DIR / "bin" / "modal-gpu-proxy"
    binary.parent.mkdir(parents=True, exist_ok=True)
    sh("go", "build", "-o", str(binary), "./internal/testtools/modal-gpu-proxy", quiet=True)
    broker = BrokerProcess(0.25, dry=True, max_starts=2)
    proxy = None
    try:
        env = dict(os.environ, INFERCRANE_WORKER_API_KEY=state()["api_key"])
        proxy = subprocess.Popen([str(binary), "--broker", f"http://127.0.0.1:{BROKER_PORT}", "--port", "18099", "--model", MODEL_ID, "--", "--served-model-name", MODEL_ID],
                                 env=env, stdout=(STATE_DIR / "proxy-dry.log").open("w"), stderr=subprocess.STDOUT)
        for _ in range(180):
            try:
                with urllib.request.urlopen("http://127.0.0.1:18099/health", timeout=5) as response:
                    if response.status == 200:
                        break
            except (urllib.error.URLError, OSError):
                time.sleep(2)
        else:
            fail(f"the dry lease never became healthy: {(STATE_DIR / 'proxy-dry.log').read_text()[-1500:]}")
        body = {"model": MODEL_ID, "stream": True, "messages": [{"role": "user", "content": "hi"}]}
        request = urllib.request.Request("http://127.0.0.1:18099/v1/chat/completions", data=json.dumps(body).encode(), method="POST")
        request.add_header("Authorization", f"Bearer {state()['api_key']}")
        request.add_header("Content-Type", "application/json")
        with urllib.request.urlopen(request, timeout=60) as response:
            streamed = response.read().decode()
        if "[DONE]" not in streamed:
            fail(f"streamed response incomplete: {streamed[:300]}")
        stats = json.loads(urllib.request.urlopen("http://127.0.0.1:18099/proxy/stats", timeout=5).read())
        log("dry", f"lease served a streamed completion through the tunnel; health round trip p50 {stats['health_rtt_p50_ms']} ms over {stats['health_rtt_samples']} checks")
    finally:
        if proxy is not None:
            proxy.send_signal(signal.SIGTERM)
            try:
                proxy.wait(timeout=30)
            except subprocess.TimeoutExpired:
                proxy.kill()
        ledger = broker.stop()
        (STATE_DIR / "dry-ledger.json").write_text(json.dumps(ledger, indent=2))
        states = [lease["state"] for lease in ledger.get("leases", [])]
        log("dry", f"leases: {states}; estimated ${ledger.get('estimated_usd', 0):.4f}")


def stop_gpus() -> None:
    pid = state().get("broker_pid")
    if pid:
        try:
            os.killpg(pid, signal.SIGTERM)
        except OSError:
            pass
    log("broker", "stopped; its ephemeral Modal app stops every container it started")


def down() -> None:
    stop_gpus()
    poc.down()


def bands(campaigns: list[str]) -> None:
    """The product's band study over finished campaigns of this control plane, one per load
    (`infercrane optimize bands`, the same read as GET /api/v1/optimization/band-study). No GPU."""
    if not 2 <= len(campaigns) <= 8:
        fail("bands takes 2 to 8 campaign IDs: --campaigns ID,ID")
    poc.port_forward()
    out = poc.cli("optimize", "bands", *campaigns, "--output", "json")
    OUTPUT.mkdir(parents=True, exist_ok=True)
    path = OUTPUT / f"band-study-{'-'.join(campaign[:8] for campaign in campaigns)}.json"
    path.write_text(out)
    study = json.loads(out)
    verdict = study.get("verdict") or {}
    log("bands", f"{verdict.get('summary')}: " + "; ".join(f"{band.get('key')} {band.get('decision')}" for band in verdict.get("bands") or []) + f"; wrote {path}")


def stop_on_signals() -> list[int]:
    """TERM, HUP and INT unwind the run like Ctrl-C, so its `finally` deletes the endpoints and
    stops the broker and every server. Without this, TERM and HUP end the process at once, and
    the broker (in its own session) keeps the servers up until it sees this process gone.
    A signal this process was started ignoring stays ignored: under `nohup` HUP is, so closing
    the terminal does not end a run. A second signal while the run unwinds is ignored: the
    teardown finishes. Returns the signals it handles."""
    handled = [signum for signum in (signal.SIGTERM, signal.SIGHUP, signal.SIGINT) if signal.getsignal(signum) is not signal.SIG_IGN]

    def stopped(signum: int, _frame: object) -> None:
        for each in handled:
            signal.signal(each, lambda *_: log("stop", "already stopping: the servers are being stopped"))
        raise KeyboardInterrupt(f"stopped by {signal.Signals(signum).name}")
    for signum in handled:
        signal.signal(signum, stopped)
    return handled


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("command", choices=("choose-model", "up", "download", "dry", "run", "ask-planner", "migrate", "bands", "stop-gpus", "down"))
    parser.add_argument("--budget-usd", type=float, default=9.0, help="hard cap on the run's remote GPU spend (estimate from Modal list prices)")
    parser.add_argument("--requests", type=int, help="Mooncake rows to replay through the gateway (default 200, or 40 with --smoke)")
    parser.add_argument("--reuse-capture", action="store_true", help="skip the baseline and replay; campaign on the traffic shape the last run recorded")
    parser.add_argument("--engine", choices=sorted(models.ENGINES), default=models.ENGINE.key, help="the vLLM image every setup of the run serves with, pinned by digest")
    parser.add_argument("--gpu", choices=sorted(models.ACCELERATORS), default=models.ACCELERATOR.key, help="the GPU type every setup of the run serves on")
    parser.add_argument("--model", choices=sorted(models.MODELS), default=MODEL_ID, help="the model every setup serves; its weights must be staged (`download`)")
    parser.add_argument("--traffic", choices=TRAFFIC, default="mooncake-words", help="real-text composes every request from --corpus, so speculative setups are measured")
    parser.add_argument("--shape", choices=sorted(SHAPES), default="mooncake", help="scale the trace's lengths to a traffic shape: the trace as it is, or the medians of the product's public interactive, long-prefill and decode-heavy shapes")
    parser.add_argument("--requests-at-once", type=int, choices=LOADS, default=32, help="the load every measured run of the campaign holds (its benchmark profile's concurrency, "
                                                                                  "or the throughput profile at this target concurrency for 16 and 64); 128 is for ask-planner, and for run with --cell")
    parser.add_argument("--cell", help="one cell of the fast-track map (for example short/128): the planner is asked while that cell's own requests run at the cell's load; "
                                       "with run, the campaign then measures the shape of those requests at the cell's load, its text composed from --corpus")
    parser.add_argument("--plain-arm", action="store_true", help="with --current-setup publisher-speculation: also measure the publisher's plain command, so a result is compared with both documented setups")
    parser.add_argument("--cells", type=Path, help="with --cell: the map's cell file (fast-track-map-cells-*.json)")
    parser.add_argument("--cell-prompts", type=Path, help="with --cell: the prompt file the cell names; checked against the cell file's sha256")
    parser.add_argument("--cells-sha256", default="", help="with --cell: the sha256 the cell file must have (the map's cells are fixed by it)")
    parser.add_argument("--campaigns", default="", help="with bands: the finished campaigns of one band study, one per load, comma-separated")
    parser.add_argument("--cell-requests", type=int, default=CELL_CAPTURE_REQUESTS, help=f"with run --cell: the most of the cell's requests the campaign replays in every measured run (default {CELL_CAPTURE_REQUESTS}); "
                                                                                          "a slower GPU needs fewer for a run to end in minutes")
    parser.add_argument("--corpus", type=Path, help=f"prompt corpus for `up` and for `run --traffic real-text` (default for both: the control plane's, else {prompt_corpus.STAND_IN.name}, a rehearsal corpus too small for a measurement)")
    parser.add_argument("--driver", help="the NVIDIA driver every server of the run must have, for example 620.70.06 (default: the first host's); a host with another one is refused before the model loads")
    parser.add_argument("--current-setup", choices=CURRENT_SETUPS, default="publisher", help="the setup every other setup must beat: the publisher's command, or that command with its documented speculation option")
    parser.add_argument("--planner-setups", type=int, choices=(0, 1, 2), help="how many of the planner's setups to measure (default 1, or 2 with real text); 0, with real text only, records its plan and measures the speculation setup alone")
    parser.add_argument("--smoke", action="store_true", help="shrink the traffic so the whole path costs a few dollars; the judge keeps its rounds")
    parser.add_argument("--task-set", type=Path, help="with run: the task set the campaign checks answers on (a fast-track task set, converted, or a task eval set); "
                                                    "every setup is scored on its items against the current setup's with the product's paired rule")
    parser.add_argument("--gpu-usd-per-second", type=float, help="Modal's list price for the GPU alone, read on modal.com/pricing at launch; required for a GPU whose price "
                                                                  "models.py does not keep (L40S)")
    parser.add_argument("--gpu-timeout-minutes", type=int, default=360, help="Modal's hard limit on every GPU container of the run, 30 to 360 minutes (default 360); "
                                                                             "the lease and the dollar cap stop a server long before it")
    parser.add_argument("--keep-endpoint", type=int, default=0, metavar="MINUTES",
                        help="with run: after the campaign, serve the current setup again as an endpoint for this many minutes (at most 60) with the run's traffic "
                             "replayed through the gateway, so the dashboard shows a live endpoint; within the broker's cap")
    parser.add_argument("--current-model", choices=sorted(models.MODELS), default="Qwen/Qwen3-8B", help="with migrate: the model the endpoint serves, the migration's baseline")
    parser.add_argument("--demo-inputs", type=Path, default=right_size_demo.COMMITTED,
                        help="with migrate: the inputs right_size_demo.py prepare wrote (requests, grades, the 8B's earlier reading); default the ones committed with the rules")
    parser.add_argument("--stand-in", nargs="?", const="modal", choices=("modal", "local"),
                        help="stand-in servers instead of GPUs, and no measurement. `--stand-in` runs them as CPU containers on Modal, the same path for cents; "
                             "`--stand-in local` runs them on this machine, with no Modal at all (everything but the path through Modal)")
    args = parser.parse_args()
    stop_on_signals()
    if args.gpu_usd_per_second is not None:
        if not 0 < args.gpu_usd_per_second < 0.01:
            fail("--gpu-usd-per-second is Modal's list price for the GPU alone in dollars a second, for example 0.000542")
        # The broker and every container read it from the environment, as the GPU type.
        os.environ[models.GPU_PRICE_VARIABLE] = repr(args.gpu_usd_per_second)
    os.chdir(ROOT)
    STATE_DIR.mkdir(parents=True, exist_ok=True)
    select_model(args.model)
    configure(args.engine, args.gpu, args.current_setup)
    set_load(args.requests_at_once)
    corpus = args.corpus.resolve() if args.corpus else None
    if args.command == "up":
        up(corpus)
        return 0
    if args.command == "bands":
        bands([campaign for campaign in args.campaigns.split(",") if campaign])
        return 0
    cell = None
    if args.cell:
        if args.command not in ("ask-planner", "run") or not (args.cells and args.cell_prompts):
            fail("--cell is for ask-planner and run, with --cells and --cell-prompts")
        if args.command == "run" and (args.reuse_capture or args.smoke):
            fail("a campaign on a map cell records the cell's own traffic; it takes neither --reuse-capture nor --smoke")
        cell = load_cell(args.cells.resolve(), args.cell, args.cell_prompts.resolve(), args.cells_sha256)
        # The cell says its load and its requests; a traffic shape has no part in it. A
        # planner check needs no corpus; a campaign measures with the control plane's.
        args.requests_at_once, args.traffic = cell["requests_at_once"], "map-cell"
        if args.command == "ask-planner":
            corpus = None
        set_load(args.requests_at_once)
    if args.command == "run" and args.requests_at_once == 128 and not cell:
        fail("a campaign at 128 requests at once runs on a map cell (--cell); a Mooncake replay has not been planned at it")
    if args.plain_arm and (args.current_setup != "publisher-speculation" or args.command != "run" or args.smoke):
        fail("--plain-arm is for run with --current-setup publisher-speculation, without --smoke: the plain command is then the publisher's other setup")
    held = (state().get("corpus") or {}).get("digest")
    if args.driver and not re.fullmatch(r"\d+(\.\d+)+", args.driver):
        fail(f"--driver takes a driver version such as 620.70.06, not {args.driver!r}")
    if not 1 <= args.cell_requests <= CELL_CAPTURE_REQUESTS:
        fail(f"--cell-requests takes 1 to {CELL_CAPTURE_REQUESTS}")
    if not 30 <= args.gpu_timeout_minutes <= 360:
        fail("--gpu-timeout-minutes takes 30 to 360")
    if not 0 <= args.keep_endpoint <= 60 or (args.keep_endpoint and args.command != "run"):
        fail("--keep-endpoint takes 0 to 60 minutes, with run")
    if args.task_set and (args.command != "run" or not args.task_set.is_file()):
        fail("--task-set names a task-set file, with run")
    RUN.update(traffic=args.traffic, shape=args.shape, smoke=args.smoke, stand_in=args.stand_in or False, driver=args.driver, cell=cell, plain_arm=args.plain_arm,
               cell_requests=args.cell_requests, gpu_timeout_minutes=args.gpu_timeout_minutes, keep_endpoint_minutes=args.keep_endpoint,
               task_set=args.task_set.resolve() if args.task_set else None,
               planner_setups=args.planner_setups if args.planner_setups is not None else (2 if args.traffic == "real-text" else 1),
               corpus=corpus or (prompt_corpus.STAND_IN if args.traffic == "real-text" else None))
    if args.command in ("run", "ask-planner") and args.traffic == "real-text" and corpus is None and held and held != prompt_corpus.load(prompt_corpus.STAND_IN).digest:
        fail("the control plane holds another prompt corpus than the rehearsal one; name it with --corpus")
    if args.command == "ask-planner":
        run_campaign(args.budget_usd, args.requests, reuse_capture=False, planner_only=True)
        return 0
    if args.command == "migrate":
        if not (args.demo_inputs / "inputs.json").is_file():
            fail(f"{args.demo_inputs} holds no inputs.json from `right_size_demo.py prepare`")
        run_migration(args.budget_usd, args.requests, args.current_model, args.demo_inputs.resolve())
        return 0
    {"choose-model": choose_model, "download": download, "dry": dry, "stop-gpus": stop_gpus, "down": down}.get(args.command, lambda: run_campaign(args.budget_usd, args.requests, args.reuse_capture))()
    return 0


if __name__ == "__main__":
    try:
        raise SystemExit(main())
    except KeyboardInterrupt as stop:
        log("stop", f"{stop or 'interrupted'}: the run's teardown has run")
        raise SystemExit(130) from None
