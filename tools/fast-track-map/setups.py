"""The model, the engine images, the serving setups and the two measurement plans.

No Modal import: the offline tests, the report and the GPU side all read this table.
Every value here is pinned. Two plans use it:

- `h200-fast-track`: four setups on one H200, two kinds of traffic, loads 4, 12 and 32
  (rules-2026-11-23.md; measured on 2026-11-23).
- `h100-map`: the map on one H100, three kinds of traffic, loads 4, 32 and 128, plus a
  task set scored against the publisher's command (rules-h100-map-2026-11-23.md).

    python3 tools/fast-track-map/setups.py --cells h100-map    # the cell definitions as JSON
"""

from __future__ import annotations

from dataclasses import dataclass, field, replace

@dataclass(frozen=True)
class Model:
    """A model by its Hugging Face id and the commit its weights were staged at."""
    id: str
    revision: str

    @property
    def dir(self) -> str:
        """Where the weights sit on the weights volume."""
        return f"/weights/{self.id.split('/', 1)[1].lower()}-{self.revision[:12]}"


MODEL_ID = "Qwen/Qwen3.8-27B-FP8"
# The revision staged on the Modal volume `infercrane-poc-modal-weights`. September's runs
# pinned 017b9c7a; every weight file is byte-identical between the two (checked 2026-11-23
# against the Hugging Face file listing), only chat_template.jinja and tokenizer_config.json
# changed.
MODEL_REVISION = "c3a462cc3d38cf351f3b26cbd763469eeb74ef81"
MODEL_DIR = f"/weights/{MODEL_ID.split('/', 1)[1].lower()}-{MODEL_REVISION[:12]}"
QWEN38_27B = Model(MODEL_ID, MODEL_REVISION)
# Step 2 of the optimizer plan: an ordinary transformer (no recurrent state, no draft head)
# that none of the planner's rules was written from. 5,977,222 downloads on 2026-11-25,
# among the ten most downloaded Qwen models; revision as Hugging Face listed it that day.
QWEN3_8B = Model("Qwen/Qwen3-8B", "b968826d9c46dd6066d109eabc6255188de91218")

# vLLM 0.34.0, the newest release on 2026-11-23 (published 2026-11-16). linux/amd64 manifest
# of vllm/vllm-openai:v0.34.0, which is also `latest`.
VLLM_VERSION = "0.34.0"
VLLM_IMAGE = "vllm/vllm-openai@sha256:cf5b2fdd087eb4f6d261736967cc5cde974bd22ff4df50365f8fa419b6b4c484"
# September's pinned images (tools/modal-openrouter-qwen38/modal_app.py). The vLLM one is the
# fallback when the newest release cannot serve the publisher's command.
VLLM_FALLBACK_VERSION = "0.30.0"
VLLM_FALLBACK_IMAGE = "vllm/vllm-openai@sha256:5f5e535216848d0c52159c8c13a0af04be5f6fe1a84e79914300610796f76d40"
SGLANG_VERSION = "0.5.20"
SGLANG_IMAGE = "lmsysorg/sglang@sha256:06e4f2ed21afde4ff513cda65070124e727ba23ccaeff7712b8c40e1097d611f"

# SGLang 0.5.23, the newest release on 2026-11-23 (published 2026-11-02). linux/amd64
# manifest of lmsysorg/sglang:v0.5.23, which is also `latest`, the image SGLang's page for
# this model names for H200.
SGLANG_CURRENT_VERSION = "0.5.23"
SGLANG_CURRENT_IMAGE = "lmsysorg/sglang@sha256:f7876bef696ccf9cf75a2bf7ccb82970f5fac577f082fb8ca95c9a59d2160eb5"

VLLM_PORT = 8000  # vLLM's default, which the publisher's command uses
SGLANG_PORT = 30000  # September's port

# The publisher's command: vLLM's recipe for this model, FP8, one GPU. The H100 and H200
# variants of the recipe are the same command (recipe/ holds both as fetched).
RECIPE_URL = "https://recipes.vllm.ai/Qwen/Qwen3.8-27B.json?hardware=h200&variant=fp8&strategy=single_node_tp"
PUBLISHER_ARGS = ("--tensor-parallel-size", "1", "--enable-auto-tool-choice", "--tool-call-parser", "qwen3_coder",
                  "--reasoning-parser", "qwen3", "--mm-encoder-tp-mode", "data")
PUBLISHER_ENV = {"VLLM_USE_RUST_FRONTEND": "1"}
# The speculation option the recipe page documents for this checkpoint ("Native MTP head, 3
# draft tokens").
PUBLISHER_SPECULATION_ARGS = ("--speculative-config", '{"method":"mtp","num_speculative_tokens":3}')

# September's SGLang launch settings (BASE_ARGS in modal_app.py), with the model read from
# the volume instead of the Hugging Face cache.
SGLANG_BASE_ARGS = ("--tp-size", "1", "--context-length", "262144", "--mem-fraction-static", "0.90", "--kv-cache-dtype", "fp8_e4m3",
                    "--enable-metrics", "--reasoning-parser", "qwen3", "--tool-call-parser", "qwen3_coder")
# September's chosen setup, `sglang-0520-nextn-k4-bounded-graphs`: multi-token prediction
# with three steps and four draft tokens, and CUDA graphs captured for a bounded list of
# batch sizes.
SGLANG_CHOSEN_ARGS = ("--speculative-algorithm", "NEXTN", "--speculative-num-steps", "3", "--speculative-eagle-topk", "1",
                      "--speculative-num-draft-tokens", "4",
                      "--cuda-graph-bs-decode", "1", "2", "4", "8", "12", "16", "24", "32", "33",
                      "--cuda-graph-bs-prefill", "256", "512", "1024", "2048", "4096", "8192")

# On one H100 the publisher's command does not start: it asks for 1,024 requests at once
# and the model's recurrent-state layers leave room for 904 (product path's serving check,
# 2026-11-23). 512 is the largest power of two that fits.
H100_ADDED_ARGS = ("--max-num-seqs", "512")
H100_ADDED_BECAUSE = ("on one H100 the command as published stops at startup: it asks for 1,024 requests at once and the "
                      "recurrent-state cache holds 904 blocks; with 512 it serves")

# SGLang's own page for this model (docs/cookbook/autoregressive/Qwen/Qwen3.8-27B.mdx and
# docs/src/snippets/configs/Qwen/qwen3.8-27b.jsx at sgl-project/sglang 2be81e0d, read
# 2026-11-23): the H200 FP8 cell, the page's card of the same GPU generation as an H100
# (the page has no H100 cell), with "EAGLE" speculation (the checkpoint's own MTP head),
# the High-Throughput serving strategy and the default state precision.
SGLANG_DOCS_ARGS = ("--trust-remote-code", "--kv-cache-dtype", "fp8_e4m3", "--mem-fraction-static", "0.85", "--attention-backend", "flashinfer",
                    "--chunked-prefill-size", "32768", "--max-prefill-tokens", "32768", "--reasoning-parser", "qwen3", "--tool-call-parser", "qwen3_coder",
                    "--host", "127.0.0.1")
SGLANG_DOCS_TIER_ARGS = ("--mamba-radix-cache-strategy", "extra_buffer_lazy", "--mamba-ssm-dtype", "float32")
SGLANG_DOCS_SPECULATION_ARGS = ("--speculative-algorithm", "EAGLE", "--speculative-num-steps", "3", "--speculative-eagle-topk", "1",
                                "--speculative-num-draft-tokens", "4")
# The page says to set this flag from its calculator and leaves the request length to the
# operator. sglang_memory_ratio() is the calculator's formula.
SGLANG_STATE_SLOT_BYTES = 48 * (48 * 128 * 128 * 4 + 10240 * 3 * 2)  # one float32 state slot
SGLANG_KV_BYTES_PER_TOKEN = 16 * 4 * 256 * 2 * 1  # FP8 cache
SGLANG_SIZED_FOR_TOKENS = 3900 + 295  # the longest kind of traffic in the map: its prompt and its answer


# With 32,768-token prefill chunks SGLang 0.5.23 warms its DeepGEMM kernels for every batch
# size up to 65,536 on each start, which its own log puts at 10 to 20 minutes without a
# precompiled cache and recommends precompiling. SGLANG_CACHE_DIR is its documented place
# for compiled kernels; the run keeps that folder as one file on its volume.
SGLANG_KERNEL_CACHE_DIR = "/tmp/sglang-cache"


def sglang_memory_ratio(slots_per_request: int, draft_tokens: int, request_tokens: int) -> str:
    """--mamba-full-memory-ratio as SGLang's calculator computes it, rounded as it rounds."""
    ratio = (slots_per_request + draft_tokens) * SGLANG_STATE_SLOT_BYTES / (SGLANG_KV_BYTES_PER_TOKEN * request_tokens)
    return str(round(ratio * 100) / 100)


@dataclass(frozen=True)
class Setup:
    id: str
    number: int
    engine: str  # "vllm" or "sglang"
    label: str
    image: str
    engine_version: str
    port: int
    args: tuple
    env: dict = field(default_factory=dict)
    speculation: bool = False
    # The setup on the same engine that differs only by speculation; answers must match it.
    answers_must_match: str = ""
    # Arguments added to the source command because the server cannot start or serve
    # without them, and why. Empty unless a serving check forced a change.
    added_args: tuple = ()
    added_because: str = ""
    # "serve": start SGLang as `sglang serve`, the form its documentation uses today;
    # otherwise `python -m sglang.launch_server`, September's form.
    launcher: str = ""
    # September's SGLang setups carried three one-line fixes from two upstream pull
    # requests that are in no release (runner.apply_gdn_patch).
    gdn_patch: bool = False
    # The engine's compiled-kernel cache as one file on the run's volume: restored into
    # `kernel_cache_dir` before the server starts, saved after a start that had none
    # (runner.restore_kernel_cache). Empty: every start compiles from nothing.
    kernel_cache: str = ""
    kernel_cache_dir: str = ""
    # In a serving check only: how long a start without that cache may take, and the
    # container's limit for it. 0: the plan's.
    cold_start_seconds: int = 0
    check_limit_seconds: int = 0
    model: Model = QWEN38_27B

    @property
    def command(self) -> list[str]:
        """The server command after the engine's executable (see runner.server_command)."""
        if self.engine == "vllm":
            return ["serve", self.model.dir, *self.args, *self.added_args, "--served-model-name", self.model.id, "--host", "127.0.0.1", "--port", str(self.port)]
        return ["--model-path", self.model.dir, "--served-model-name", self.model.id, *self.args, *self.added_args, "--port", str(self.port)]

    @property
    def flags(self) -> list[str]:
        return [token for token in self.command if token.startswith("--")]

    def describe(self) -> dict:
        return {"id": self.id, "number": self.number, "engine": self.engine, "engine_version": self.engine_version, "label": self.label,
                "image": self.image, "command": self.command, "env": dict(self.env), "speculation": self.speculation,
                "answers_must_match": self.answers_must_match, "added_args": list(self.added_args), "added_because": self.added_because,
                "launcher": self.launcher, "gdn_patch": self.gdn_patch, "kernel_cache": self.kernel_cache, "model": {"id": self.model.id, "revision": self.model.revision}}


SETUPS = {setup.id: setup for setup in (
    Setup("vllm-publisher", 1, "vllm", "Publisher's command, vLLM 0.34.0", VLLM_IMAGE, VLLM_VERSION, VLLM_PORT,
          PUBLISHER_ARGS, PUBLISHER_ENV),
    Setup("vllm-publisher-mtp", 2, "vllm", "Publisher's command plus its documented speculation option", VLLM_IMAGE, VLLM_VERSION, VLLM_PORT,
          (*PUBLISHER_ARGS, *PUBLISHER_SPECULATION_ARGS), PUBLISHER_ENV, speculation=True, answers_must_match="vllm-publisher"),
    Setup("sglang-fp8", 3, "sglang", "SGLang 0.5.20, FP8, no speculation (September's control)", SGLANG_IMAGE, SGLANG_VERSION, SGLANG_PORT,
          SGLANG_BASE_ARGS, gdn_patch=True),
    Setup("sglang-mtp-bounded-graphs", 4, "sglang", "September's chosen setup: SGLang, multi-token prediction, bounded CUDA graphs",
          SGLANG_IMAGE, SGLANG_VERSION, SGLANG_PORT, (*SGLANG_BASE_ARGS, *SGLANG_CHOSEN_ARGS), speculation=True, answers_must_match="sglang-fp8",
          gdn_patch=True),
    # The map on one H100.
    Setup("h100-vllm-publisher", 1, "vllm", "Publisher's command, vLLM 0.34.0", VLLM_IMAGE, VLLM_VERSION, VLLM_PORT,
          PUBLISHER_ARGS, PUBLISHER_ENV, added_args=H100_ADDED_ARGS, added_because=H100_ADDED_BECAUSE),
    Setup("h100-vllm-publisher-mtp3", 2, "vllm", "Publisher's command plus its documented speculation option (3 draft tokens)", VLLM_IMAGE, VLLM_VERSION,
          VLLM_PORT, (*PUBLISHER_ARGS, *PUBLISHER_SPECULATION_ARGS), PUBLISHER_ENV, speculation=True, answers_must_match="h100-vllm-publisher",
          added_args=H100_ADDED_ARGS, added_because=H100_ADDED_BECAUSE),
    Setup("h100-vllm-publisher-mtp1", 3, "vllm", "Publisher's command plus the same option with 1 draft token", VLLM_IMAGE, VLLM_VERSION, VLLM_PORT,
          (*PUBLISHER_ARGS, "--speculative-config", '{"method":"mtp","num_speculative_tokens":1}'), PUBLISHER_ENV, speculation=True,
          answers_must_match="h100-vllm-publisher", added_args=H100_ADDED_ARGS, added_because=H100_ADDED_BECAUSE),
    Setup("h100-sglang-docs-mtp", 4, "sglang", "SGLang 0.5.23 with speculation as its documentation recommends", SGLANG_CURRENT_IMAGE,
          SGLANG_CURRENT_VERSION, SGLANG_PORT,
          (*SGLANG_DOCS_ARGS, *SGLANG_DOCS_TIER_ARGS, *SGLANG_DOCS_SPECULATION_ARGS,
           "--mamba-full-memory-ratio", sglang_memory_ratio(4, 4, SGLANG_SIZED_FOR_TOKENS)),
          {"SGLANG_CACHE_DIR": SGLANG_KERNEL_CACHE_DIR},
          speculation=True, added_args=("--enable-metrics",), added_because="the run reads the engine's own counters; the flag changes no serving path",
          launcher="serve", kernel_cache="sglang-0.5.23-h100-prefill-32768.tar", kernel_cache_dir=SGLANG_KERNEL_CACHE_DIR,
          cold_start_seconds=25 * 60, check_limit_seconds=36 * 60),
)}
# Setups 5 and 6 of the map are reserved for what the product's planner proposes under a
# held load, where that differs from setups 1 to 4. planner_setups.py exists only once the
# product path's planner-only records do; the rules file says how a record becomes a setup.
try:
    import planner_setups
except ImportError:
    planner_setups = None
for _position, _proposal in enumerate((planner_setups.PROPOSALS if planner_setups else [])[:2]):
    _vllm = _proposal["engine"] == "vllm"
    _name = _proposal.get("id") or f"h100-planner-{_position + 1}"
    SETUPS[_name] = Setup(
        _name, 5 + _position, _proposal["engine"], _proposal["label"],
        VLLM_IMAGE if _vllm else SGLANG_CURRENT_IMAGE, VLLM_VERSION if _vllm else SGLANG_CURRENT_VERSION, VLLM_PORT if _vllm else SGLANG_PORT,
        tuple(_proposal["args"]), dict(_proposal.get("env") or {}), speculation=bool(_proposal.get("speculation")),
        answers_must_match="h100-vllm-publisher" if _vllm else "", added_args=tuple(_proposal.get("added_args") or ()),
        added_because=_proposal.get("added_because", ""), launcher="" if _vllm else "serve")
PLANNER_SETUPS = tuple(name for name in SETUPS if name.startswith("h100-planner-"))
# The four setups of the H200 fast track; the report and the evidence of that run read it.
ORDER = ["vllm-publisher", "vllm-publisher-mtp", "sglang-fp8", "sglang-mtp-bounded-graphs"]

# Traffic. Both shapes cap the answer at the Chutes trace's median output length; the long
# shape's input is sized to its median input length (tools/modal-kernel-poc/
# chutes-public-workload-poc.md: 3,919 input and 295 output tokens at p50).
MAX_TOKENS = 295
LONG_CONTENT_TOKENS = 3900
SHAPES = ("short", "long")
LEVELS = (4, 12, 32)
WARMUP_SECONDS = 30.0
WINDOW_SECONDS = 120.0
COOLDOWN_MAX_SECONDS = 60.0
ANSWER_PROMPTS = 24  # per shape
SERVERS_PER_SETUP = 3
BATCH_SIZE = 3


def measure_schedule(servers: int = SERVERS_PER_SETUP, batch: int = BATCH_SIZE, order: list[str] | tuple = ()) -> list[list[tuple[str, int]]]:
    """Server jobs in batches. Every batch holds different setups, and the setups rotate, so
    no setup has all its servers at one time of day. With fewer setups than the batch size
    a batch is one server of each, so a batch that cannot start leaves every setup with the
    same number of servers."""
    order = list(order or ORDER)
    batch = min(batch, len(order))
    jobs = [(setup, index) for index in range(1, servers + 1) for setup in order]
    return [jobs[start:start + batch] for start in range(0, len(jobs), batch)]


@dataclass(frozen=True)
class Cell:
    """One kind of traffic at one load: which requests, how many at once."""
    key: str
    kind: str
    level: int
    file: str  # which prompt file (PROMPT_FILES)
    path: tuple  # where the cell's own requests sit in that file
    max_tokens: int = 0  # 0: every request carries its own limit, set in the prompt file
    thinking: bool = False  # False: the request switches reasoning off, as on H200
    cooldown_max_seconds: float = COOLDOWN_MAX_SECONDS
    setups: tuple = ()  # empty: every setup of the plan
    more_paths: tuple = ()  # further parts of the same file, read after `path`
    warmup_seconds: float = 0.0  # 0: the plan's
    slice: tuple = ()  # (first, end) within the requests the paths hold; empty: all of them
    window_seconds: float = 0.0  # 0: the plan's

    @property
    def paths(self) -> tuple:
        return (self.path, *self.more_paths)

    def describe(self) -> dict:
        return {"key": self.key, "kind": self.kind, "requests_at_once": self.level, "file": self.file, "paths": [list(path) for path in self.paths],
                "max_tokens": self.max_tokens or "per request, in the file", "reasoning": "on (the server's default)" if self.thinking else "off",
                "setups": list(self.setups) or "all", **({"warmup_seconds": self.warmup_seconds} if self.warmup_seconds else {}),
                **({"slice": list(self.slice)} if self.slice else {}), **({"window_seconds": self.window_seconds} if self.window_seconds else {})}


@dataclass(frozen=True)
class Plan:
    id: str
    gpu: str
    rules: str
    setups: tuple
    cells: tuple
    files: tuple  # the prompt files a container must hold, by key
    warmup_seconds: float
    window_seconds: float
    answers: tuple  # (kind, file, path, how many, max_tokens): asked one at a time, texts kept
    limit_seconds: dict  # a container's own limit per mode; the caller cancels two minutes later
    startup_seconds: dict
    function_timeout_seconds: int
    baseline: str  # the setup every other one is compared with
    quality_at_once: int = 0  # 0: no task set
    check_levels: tuple = (4,)  # the loads a serving check holds for a few seconds
    # 0: every worker starts with a whole request, as on H200. Otherwise the seed that cuts
    # each worker's first answer short by a different share (stagger_shares).
    stagger_seed: int = 0
    # The NVIDIA driver every server must run on, and how often a server that lands on a
    # host with another one is started again. Empty: any. When the restarts are used up the
    # server is taken on whatever host it gets (`driver_take_any`, part A of the map) or is
    # left unmeasured and named.
    driver: str = ""
    driver_restarts: int = 0
    driver_take_any: bool = False
    model: Model = QWEN38_27B
    # A screen (runner.run_screen) measures each cell for this long, every setup in turn on
    # one server, the first setup again at the end.
    screen_window_seconds: float = 60.0

    def cells_for(self, setup_id: str) -> list[Cell]:
        return [cell for cell in self.cells if not cell.setups or setup_id in cell.setups]


# Where each prompt file sits on the run's Modal volume, and the manifest that pins it.
PROMPT_FILES = {"v1": {"path": "/fasttrack/prompts/prompts-v1.json", "manifest": "prompts-manifest.json", "manifest_key": ""},
                "v2": {"path": "/fasttrack/prompts/prompts-v2.json", "manifest": "prompts-v2-manifest.json", "manifest_key": "prompts"},
                "quality": {"path": "/fasttrack/prompts/quality-v1.json", "manifest": "prompts-v2-manifest.json", "manifest_key": "quality"}}

# The few prompts of each kind that serving checks and a server's first, unmeasured
# requests use; no measured level reads them.
CHECK_SLICES = {"short": ("v1", ("shapes", "short", "check")), "long": ("v1", ("shapes", "long", "check")),
                "prefix": ("v2", ("kinds", "prefix", "check")), "output": ("v2", ("kinds", "output", "check"))}

H200_PLAN = Plan(
    id="h200-fast-track", gpu="H200", rules="rules-2026-11-23.md", setups=tuple(ORDER),
    cells=tuple(Cell(f"{shape}/{level}", shape, level, "v1", ("shapes", shape, "levels", str(level)), MAX_TOKENS) for shape in SHAPES for level in LEVELS),
    files=("v1",), warmup_seconds=WARMUP_SECONDS, window_seconds=WINDOW_SECONDS,
    answers=tuple((shape, "v1", ("shapes", shape, "answers"), ANSWER_PROMPTS, MAX_TOKENS) for shape in SHAPES),
    limit_seconds={"check": 12 * 60, "measure": 33 * 60}, startup_seconds={"check": 9 * 60, "measure": 14 * 60}, function_timeout_seconds=35 * 60,
    baseline="vllm-publisher")

# The map on one H100. Short chat at 4 and 32 are the H200 run's own prompts. Long context
# without a shared prefix is measured at 32 on the H200 run's own prompts and at 128 on the
# two slices of prompt set v1 the map does not use elsewhere. The answer of a long-output request may be 1,377 tokens on
# average, the public trace's p95; a request that sits behind 100 others can need minutes,
# hence the longer wait after the window.
MAP_LEVELS = (4, 32, 128)
MAP_KINDS = ("short", "prefix", "long", "output")
MAP_WINDOW_SECONDS = 90.0
MAP_SETUPS = ("h100-vllm-publisher", "h100-vllm-publisher-mtp3", "h100-vllm-publisher-mtp1", "h100-sglang-docs-mtp")
MAP_BRIDGE = Cell("short/32/reasoning", "short", 32, "v1", ("shapes", "short", "levels", "12"), MAX_TOKENS, thinking=True,
                  setups=("h100-vllm-publisher", "h100-vllm-publisher-mtp3"))
MAP_CELLS = (
    Cell("short/4", "short", 4, "v1", ("shapes", "short", "levels", "4"), MAX_TOKENS),
    Cell("short/32", "short", 32, "v1", ("shapes", "short", "levels", "32"), MAX_TOKENS),
    Cell("short/128", "short", 128, "v2", ("kinds", "short", "levels", "128"), MAX_TOKENS),
    *(Cell(f"prefix/{level}", "prefix", level, "v2", ("kinds", "prefix", "levels", str(level)), cooldown_max_seconds=90.0) for level in MAP_LEVELS),
    Cell("long/32", "long", 32, "v1", ("shapes", "long", "levels", "32"), MAX_TOKENS, cooldown_max_seconds=90.0),
    # 128 prompts of 3,900 tokens take over ten seconds just to read, hence the longer warm-up.
    Cell("long/128", "long", 128, "v1", ("shapes", "long", "levels", "4"), MAX_TOKENS, cooldown_max_seconds=120.0,
         more_paths=(("shapes", "long", "levels", "12"),), warmup_seconds=60.0),
    *(Cell(f"output/{level}", "output", level, "v2", ("kinds", "output", "levels", str(level)), cooldown_max_seconds=150.0) for level in MAP_LEVELS),
    MAP_BRIDGE,
)
H100_PLAN = Plan(
    id="h100-map", gpu="H100", rules="rules-h100-map-2026-11-23.md", setups=MAP_SETUPS, cells=MAP_CELLS, files=("v1", "v2", "quality"),
    warmup_seconds=WARMUP_SECONDS, window_seconds=MAP_WINDOW_SECONDS,
    answers=(("short", "v1", ("shapes", "short", "answers"), ANSWER_PROMPTS, MAX_TOKENS),),
    limit_seconds={"check": 15 * 60, "measure": 47 * 60}, startup_seconds={"check": 9 * 60, "measure": 14 * 60}, function_timeout_seconds=49 * 60,
    baseline="h100-vllm-publisher", quality_at_once=32, check_levels=(128,), stagger_seed=20261123,
    # The driver of all twelve H200 servers and of three of the four H100 serving checks. Part
    # A ran with three restarts and a fourth start taken as it is (never needed). From part
    # B on: eight restarts, and no start on another driver is measured.
    driver="620.70.06", driver_restarts=8)
# Where between 32 and 128 short requests at once the documented speculation option stops
# paying off: the map's three vLLM setups at 48, 64 and 96, on fresh servers. Decided after
# part A of the map (rules-h100-crossover-2026-11-23.md). Its prompts are parts of the
# files the map's own short cells use: nothing is sent twice to a server.
CROSSOVER_PLAN = Plan(
    id="h100-crossover", gpu="H100", rules="rules-h100-crossover-2026-11-23.md", setups=MAP_SETUPS[:3],
    cells=(Cell("short/48", "short", 48, "v1", ("shapes", "short", "levels", "32"), MAX_TOKENS),
           Cell("short/64", "short", 64, "v2", ("kinds", "short", "levels", "128"), MAX_TOKENS, slice=(0, 2500)),
           Cell("short/96", "short", 96, "v2", ("kinds", "short", "levels", "128"), MAX_TOKENS, slice=(2500, 5000))),
    files=("v1", "v2"), warmup_seconds=WARMUP_SECONDS, window_seconds=MAP_WINDOW_SECONDS, answers=(),
    limit_seconds={"check": 15 * 60, "measure": 18 * 60}, startup_seconds={"check": 9 * 60, "measure": 10 * 60}, function_timeout_seconds=20 * 60,
    baseline="h100-vllm-publisher", check_levels=(128,), stagger_seed=H100_PLAN.stagger_seed, driver=H100_PLAN.driver,
    driver_restarts=H100_PLAN.driver_restarts)
# Step 2 of the optimizer plan (rules-l4-qwen3-8b-2026-11-25.md): Qwen3-8B in BF16 on one L4
# (24 GB, native FP8), vLLM 0.34.0. The weights leave about a fifth of the memory for the
# cache, so cache room limits the server at a moderate load: the case where an FP8 KV cache
# and FP8 weights should help, the opposite side of what the H100 map showed.
L4_8B_ADDED_ARGS = ("--max-model-len", "8192")
L4_8B_ADDED_BECAUSE = ("the model's own context (40,960 tokens) needs more KV cache than one L4 holds next to BF16 weights, and vLLM refuses to "
                       "start then; the longest request of the plan is under 5,000 tokens")
L4_8B_NGRAM = ("--speculative-config", '{"method":"ngram","num_speculative_tokens":3,"prompt_lookup_max":4,"prompt_lookup_min":2}')
for _number, (_name, _label, _args) in enumerate((
        ("l4-8b-defaults", "vLLM 0.34.0 defaults (the current setup)", ()),
        ("l4-8b-fp8-weights", "FP8 weights", ("--quantization", "fp8")),
        ("l4-8b-fp8-kv", "FP8 KV cache", ("--kv-cache-dtype", "fp8")),
        ("l4-8b-fp8-both", "FP8 weights and an FP8 KV cache", ("--quantization", "fp8", "--kv-cache-dtype", "fp8")),
        ("l4-8b-ngram", "Prompt-lookup speculation, 3 draft tokens", L4_8B_NGRAM)), start=1):
    SETUPS[_name] = Setup(_name, _number, "vllm", _label, VLLM_IMAGE, VLLM_VERSION, VLLM_PORT, _args, speculation="ngram" in str(_args),
                          answers_must_match="" if _number == 1 else "l4-8b-defaults", added_args=L4_8B_ADDED_ARGS, added_because=L4_8B_ADDED_BECAUSE,
                          model=QWEN3_8B)
L4_8B_PLAN = Plan(
    id="l4-qwen3-8b", gpu="L4", rules="rules-l4-qwen3-8b-2026-11-25.md",
    setups=("l4-8b-defaults", "l4-8b-fp8-weights", "l4-8b-fp8-kv", "l4-8b-fp8-both", "l4-8b-ngram"),
    # Every cell reads requests no other cell of the plan reads, so a server never sees a
    # prompt twice and its prefix cache does not carry one cell into the next.
    cells=(Cell("short/16", "short", 16, "v1", ("shapes", "short", "levels", "32"), MAX_TOKENS),
           Cell("short/64", "short", 64, "v2", ("kinds", "short", "levels", "128"), MAX_TOKENS, slice=(0, 2500)),
           Cell("long/4", "long", 4, "v1", ("shapes", "long", "levels", "4"), MAX_TOKENS, cooldown_max_seconds=90.0),
           Cell("long/16", "long", 16, "v1", ("shapes", "long", "levels", "12"), MAX_TOKENS, cooldown_max_seconds=120.0, warmup_seconds=45.0),
           Cell("output/16", "output", 16, "v2", ("kinds", "output", "levels", "32"), cooldown_max_seconds=150.0)),
    files=("v1", "v2", "quality"), warmup_seconds=WARMUP_SECONDS, window_seconds=MAP_WINDOW_SECONDS, answers=(),
    limit_seconds={"check": 15 * 60, "measure": 40 * 60, "screen": 150 * 60}, startup_seconds={"check": 9 * 60, "measure": 9 * 60, "screen": 9 * 60},
    function_timeout_seconds=152 * 60, baseline="l4-8b-defaults", quality_at_once=32, check_levels=(16,), stagger_seed=20261125,
    model=QWEN3_8B, screen_window_seconds=60.0)
# The confirmation of step 2's finalists (rules-l4-qwen3-8b-confirm-2026-11-25.md): the
# current setup and the two setups the screen put ahead in every cell, each on three fresh
# L4s, the cells and the task set of the screen. The long cells measure for 180 s, so the
# current setup sends 20 or more requests inside each window (the screen's 60 s and phase
# B's 90 s held 9 to 18 there, under the 20 the product's readiness check needs).
L4_8B_LONG_WINDOW_SECONDS = 180.0
L4_8B_CONFIRM_PLAN = Plan(
    id="l4-qwen3-8b-confirm", gpu="L4", rules="rules-l4-qwen3-8b-confirm-2026-11-25.md",
    setups=("l4-8b-defaults", "l4-8b-fp8-weights", "l4-8b-fp8-both"),
    cells=tuple(replace(cell, window_seconds=L4_8B_LONG_WINDOW_SECONDS) if cell.kind in ("long", "output") else cell for cell in L4_8B_PLAN.cells),
    files=L4_8B_PLAN.files, warmup_seconds=WARMUP_SECONDS, window_seconds=MAP_WINDOW_SECONDS, answers=(),
    limit_seconds={"check": 15 * 60, "measure": 40 * 60}, startup_seconds={"check": 9 * 60, "measure": 9 * 60},
    function_timeout_seconds=42 * 60, baseline="l4-8b-defaults", quality_at_once=32, check_levels=(16,), stagger_seed=20261125,
    driver="610.57.04", driver_restarts=2, driver_take_any=True, model=QWEN3_8B, screen_window_seconds=0.0)
# The L4 confirmation repeated on one rented NVIDIA GeForce RTX 4090 (24 GB, Ada, native FP8)
# on RunPod (rules-rtx4090-qwen3-8b-2026-12-03.md): the same three setups, cells, task set
# and limits, two fresh servers per setup one after another on one pod (runpod_pod.py), in
# the order defaults, FP8 weights, both, both, FP8 weights, defaults.
for _number, (_name, _label, _args) in enumerate((
        ("4090-8b-defaults", "vLLM 0.34.0 defaults (the current setup)", ()),
        ("4090-8b-fp8-weights", "FP8 weights", ("--quantization", "fp8")),
        ("4090-8b-fp8-both", "FP8 weights and an FP8 KV cache", ("--quantization", "fp8", "--kv-cache-dtype", "fp8"))), start=1):
    SETUPS[_name] = Setup(_name, _number, "vllm", _label, VLLM_IMAGE, VLLM_VERSION, VLLM_PORT, _args,
                          answers_must_match="" if _number == 1 else "4090-8b-defaults", added_args=L4_8B_ADDED_ARGS,
                          added_because=L4_8B_ADDED_BECAUSE.replace("one L4", "one 24 GB GPU"), model=QWEN3_8B)
RTX4090_8B_PLAN = Plan(
    id="rtx4090-qwen3-8b", gpu="RTX 4090", rules="rules-rtx4090-qwen3-8b-2026-12-03.md",
    setups=("4090-8b-defaults", "4090-8b-fp8-weights", "4090-8b-fp8-both"),
    cells=L4_8B_CONFIRM_PLAN.cells, files=L4_8B_CONFIRM_PLAN.files, warmup_seconds=WARMUP_SECONDS, window_seconds=MAP_WINDOW_SECONDS, answers=(),
    limit_seconds={"check": 15 * 60, "measure": 40 * 60}, startup_seconds={"check": 9 * 60, "measure": 9 * 60},
    function_timeout_seconds=42 * 60, baseline="4090-8b-defaults", quality_at_once=32, check_levels=(16,), stagger_seed=20261125,
    model=QWEN3_8B, screen_window_seconds=0.0)
RTX4090_ORDER = ("4090-8b-defaults", "4090-8b-fp8-weights", "4090-8b-fp8-both", "4090-8b-fp8-both", "4090-8b-fp8-weights", "4090-8b-defaults")
# Attempt 4 (the rules' attempt 4 amendment): one server per setup on Secure Cloud.
RTX4090_ORDER_ONE = ("4090-8b-defaults", "4090-8b-fp8-weights", "4090-8b-fp8-both")
PLANS = {plan.id: plan for plan in (H200_PLAN, H100_PLAN, CROSSOVER_PLAN, L4_8B_PLAN, L4_8B_CONFIRM_PLAN, RTX4090_8B_PLAN)}


# How a cell's entry in its file becomes a request. Every request is one user message at
# temperature 0, streamed; a session's requests go out one after another from one worker.
REQUEST_RULES = {
    "short": "one request per prompt: the prompt's `content`; max_tokens 295",
    "long": "one request per prompt: the prompt's `content`; max_tokens 295",
    "prefix": "a session is eight requests, sent in order, each `context` + two newlines + one question's `text`; max_tokens is that question's `max_tokens`",
    "output": "one request per prompt: the prompt's `content`; max_tokens is the prompt's `max_tokens`",
}


def limit_seconds(plan: Plan, setup_id: str, mode: str) -> int:
    """A container's own time limit: the plan's, or a setup's longer one for a serving check
    that may have to start without its kernel cache."""
    return max(plan.limit_seconds[mode], SETUPS[setup_id].check_limit_seconds if mode == "check" else 0)


def driver_wait_seconds(refusals: int) -> int:
    """How long the caller waits before it starts a server again after its nth refused
    host: 15 seconds more each time, a minute at most. A start made at once can land in
    the same place."""
    return min(60, 15 * refusals)


def stagger_shares(workers: int, seed: str) -> list[float]:
    """The share of its answer limit each worker's first request gets: evenly spaced between
    0 and 1, in a seeded order. With a fixed limit and a closed loop, workers that start
    together end together and move in waves, and a window then holds a whole number of
    waves only by luck. Cut like this, the first answers end at evenly spread moments, and
    the requests after them stay spread whatever a request's duration is."""
    import random

    shares = [(position + 0.5) / workers for position in range(workers)]
    random.Random(seed).shuffle(shares)
    return shares


def cell_definitions(plan: Plan, folder: str = "") -> dict:
    """The plan's cells for another harness to replay: which file, which part, which limits.
    With `folder`, the manifests in it supply each file's sha256."""
    import json
    from pathlib import Path

    files = {}
    for key in plan.files:
        entry = dict(PROMPT_FILES[key], volume="infercrane-fast-track-map")
        manifest = Path(folder) / entry["manifest"] if folder else None
        if manifest and manifest.exists():
            pinned = json.loads(manifest.read_text())
            pinned = pinned[entry["manifest_key"]] if entry["manifest_key"] else pinned
            entry.update(sha256=pinned["sha256"], bytes=pinned["bytes"])
        files[key] = entry
    return {"schema": "infercrane.fast-track-map-cells/v1", "plan": plan.id, "gpu": plan.gpu, "model": {"id": plan.model.id, "revision": plan.model.revision},
            "warmup_seconds": plan.warmup_seconds, "window_seconds": plan.window_seconds, "temperature": 0, "streamed": True,
            "closed_loop": "a fixed number of workers; each sends its next request when its last answer ends, so `requests_at_once` are in flight",
            "sessions_start_staggered": "worker number n starts its first session at question n modulo 8",
            "first_requests_cut": ("the first request of worker n gets max_tokens times stagger_shares(workers, '<seed>:<cell key>')[n], at least 1"
                                   if plan.stagger_seed else "no"), "stagger_seed": plan.stagger_seed or None,
            "files": files, "request": {kind: REQUEST_RULES[kind] for kind in sorted({cell.kind for cell in plan.cells})},
            "cells": [cell.describe() for cell in plan.cells],
            "task_set": {"file": "quality", "requests_at_once": plan.quality_at_once, "request": "the item's `prompt`; max_tokens is the item's `max_tokens`; reasoning off"}
            if plan.quality_at_once else None}


if __name__ == "__main__":
    import json
    import sys
    from pathlib import Path

    if len(sys.argv) == 3 and sys.argv[1] == "--cells" and sys.argv[2] in PLANS:
        print(json.dumps(cell_definitions(PLANS[sys.argv[2]], str(Path(__file__).resolve().parent)), indent=1))
    else:
        raise SystemExit(f"usage: setups.py --cells {{{','.join(PLANS)}}}")
