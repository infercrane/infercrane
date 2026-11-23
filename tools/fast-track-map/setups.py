"""The model, the engine images and the four serving setups of the fast-track map.

No Modal import: the offline tests, the report and the GPU side all read this table.
Every value here is pinned. rules-2026-11-23.md states where each one comes from.
"""

from __future__ import annotations

from dataclasses import dataclass, field

MODEL_ID = "Qwen/Qwen3.8-27B-FP8"
# The revision staged on the Modal volume `infercrane-poc-modal-weights`. September's runs
# pinned 017b9c7a; every weight file is byte-identical between the two (checked 2026-11-23
# against the Hugging Face file listing), only chat_template.jinja and tokenizer_config.json
# changed.
MODEL_REVISION = "c3a462cc3d38cf351f3b26cbd763469eeb74ef81"
MODEL_DIR = f"/weights/{MODEL_ID.split('/', 1)[1].lower()}-{MODEL_REVISION[:12]}"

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

    @property
    def command(self) -> list[str]:
        """The server command after the engine's executable (see runner.server_command)."""
        if self.engine == "vllm":
            return ["serve", MODEL_DIR, *self.args, *self.added_args, "--served-model-name", MODEL_ID, "--host", "127.0.0.1", "--port", str(self.port)]
        return ["--model-path", MODEL_DIR, "--served-model-name", MODEL_ID, *self.args, *self.added_args, "--port", str(self.port)]

    @property
    def flags(self) -> list[str]:
        return [token for token in self.command if token.startswith("--")]

    def describe(self) -> dict:
        return {"id": self.id, "number": self.number, "engine": self.engine, "engine_version": self.engine_version, "label": self.label,
                "image": self.image, "command": self.command, "env": dict(self.env), "speculation": self.speculation,
                "answers_must_match": self.answers_must_match, "added_args": list(self.added_args), "added_because": self.added_because}


SETUPS = {setup.id: setup for setup in (
    Setup("vllm-publisher", 1, "vllm", "Publisher's command, vLLM 0.34.0", VLLM_IMAGE, VLLM_VERSION, VLLM_PORT,
          PUBLISHER_ARGS, PUBLISHER_ENV),
    Setup("vllm-publisher-mtp", 2, "vllm", "Publisher's command plus its documented speculation option", VLLM_IMAGE, VLLM_VERSION, VLLM_PORT,
          (*PUBLISHER_ARGS, *PUBLISHER_SPECULATION_ARGS), PUBLISHER_ENV, speculation=True, answers_must_match="vllm-publisher"),
    Setup("sglang-fp8", 3, "sglang", "SGLang 0.5.20, FP8, no speculation (September's control)", SGLANG_IMAGE, SGLANG_VERSION, SGLANG_PORT,
          SGLANG_BASE_ARGS),
    Setup("sglang-mtp-bounded-graphs", 4, "sglang", "September's chosen setup: SGLang, multi-token prediction, bounded CUDA graphs",
          SGLANG_IMAGE, SGLANG_VERSION, SGLANG_PORT, (*SGLANG_BASE_ARGS, *SGLANG_CHOSEN_ARGS), speculation=True, answers_must_match="sglang-fp8"),
)}
ORDER = list(SETUPS)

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


def measure_schedule(servers: int = SERVERS_PER_SETUP, batch: int = BATCH_SIZE) -> list[list[tuple[str, int]]]:
    """Server jobs in batches. Every batch holds different setups, and the setups rotate, so
    no setup has all its servers at one time of day."""
    jobs = [(setup, index) for index in range(1, servers + 1) for setup in ORDER]
    return [jobs[start:start + batch] for start in range(0, len(jobs), batch)]
