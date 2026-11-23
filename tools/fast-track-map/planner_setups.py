"""Setups the product's planner proposed under a held load, for slots 5 and 6 of the map.

rules-h100-map-2026-11-23.md says how a planner-only record becomes an entry here. Each
entry is the record's own argument list, word for word; setups.py numbers them from 5.
"""

PROPOSALS = [
    {
        # planner.setups[0] of the product path's record planner-only-073cd3bd0ca20114
        # (2026-11-23 11:11 to 11:21 CET; harness commit 42295636; record sha256
        # 2aa3d433513b015572ac5005ed58e2372e88d8f759261b4c3b66080397465e54): one H100, vLLM
        # 0.34.0, the publisher's command with --max-num-seqs 512, reasoning on, a trace
        # replay of about 9,500 input tokens per request, asked while held at 32 at once.
        # The planner saw the engine evict running requests and named a full KV cache.
        "label": "Publisher's command plus an FP8 KV cache (the planner's proposal under a full KV cache)",
        "engine": "vllm",
        "args": ["--tensor-parallel-size", "1", "--enable-auto-tool-choice", "--tool-call-parser", "qwen3_coder", "--reasoning-parser", "qwen3",
                 "--mm-encoder-tp-mode", "data", "--max-num-seqs", "512", "--kv-cache-dtype", "fp8"],
        "env": {"VLLM_USE_RUST_FRONTEND": "1"},
        "speculation": False,
        "record": "planner-only-073cd3bd0ca20114-result.json",
        "record_sha256": "2aa3d433513b015572ac5005ed58e2372e88d8f759261b4c3b66080397465e54",
        "planner_args": ["--kv-cache-dtype", "fp8"],
    },
]
