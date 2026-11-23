"""A stand-in OpenAI-compatible server for the offline tests and the CPU dry run.

It streams a fixed number of made-up tokens at a fixed pace, answers a tool request with a
tool call, and exports a few Prometheus counters, so the whole measurement path runs
without a GPU. Nothing it produces is a result.

    python3 fake_server.py PORT MODEL [SECONDS_PER_TOKEN]
"""

from __future__ import annotations

import json
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer


def output_tokens(body: dict) -> int:
    """How many tokens the fake answer has: fixed by the prompt, capped by max_tokens."""
    content = str((body.get("messages") or [{}])[-1].get("content") or "")
    return max(1, min(int(body.get("max_tokens") or 16), 40 + len(content) % 24))


def make_handler(model: str, seconds_per_token: float):
    counts = {"generation": 0, "prompt": 0, "accepted": 0, "drafted": 0, "drafts": 0}
    lock = threading.Lock()

    class Handler(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def log_message(self, *args) -> None:
            pass

        def _send(self, code: int, body: str, kind: str = "application/json") -> None:
            data = body.encode()
            self.send_response(code)
            self.send_header("Content-Type", kind)
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)

        def do_GET(self) -> None:
            if self.path == "/health":
                return self._send(200, "")
            if self.path == "/v1/models":
                return self._send(200, json.dumps({"object": "list", "data": [{"id": model, "object": "model"}]}))
            if self.path == "/metrics":
                with lock:
                    text = ("# TYPE fake:generation_tokens_total counter\n"
                            f"fake:generation_tokens_total {counts['generation']}\n"
                            "# TYPE fake:prompt_tokens_total counter\n"
                            f"fake:prompt_tokens_total {counts['prompt']}\n"
                            "# TYPE fake:spec_decode_num_accepted_tokens_total counter\n"
                            f"fake:spec_decode_num_accepted_tokens_total {counts['accepted']}\n"
                            "# TYPE fake:spec_decode_num_draft_tokens_total counter\n"
                            f"fake:spec_decode_num_draft_tokens_total {counts['drafted']}\n"
                            "# TYPE fake:spec_decode_num_drafts_total counter\n"
                            f"fake:spec_decode_num_drafts_total {counts['drafts']}\n"
                            "# TYPE fake:num_requests_running gauge\nfake:num_requests_running 0\n")
                return self._send(200, text, "text/plain")
            self._send(404, "{}")

        def do_POST(self) -> None:
            body = json.loads(self.rfile.read(int(self.headers.get("Content-Length", "0"))) or b"{}")
            if self.path != "/v1/chat/completions":
                return self._send(404, "{}")
            if body.get("model") != model:
                return self._send(404, json.dumps({"error": "unknown model"}))
            content = str((body.get("messages") or [{}])[-1].get("content") or "")
            prompt_tokens, tokens = max(1, len(content.split())), output_tokens(body)
            usage = {"prompt_tokens": prompt_tokens, "completion_tokens": tokens, "total_tokens": prompt_tokens + tokens}
            with lock:
                counts["prompt"] += prompt_tokens
            if body.get("tools"):
                name = body["tools"][0]["function"]["name"]
                message = {"role": "assistant", "content": None,
                           "tool_calls": [{"id": "call_1", "type": "function", "function": {"name": name, "arguments": json.dumps({"city": "Paris"})}}]}
                return self._send(200, json.dumps({"object": "chat.completion", "model": model, "usage": usage,
                                                   "choices": [{"index": 0, "message": message, "finish_reason": "tool_calls"}]}))
            words = [f"w{len(content) % 97}-{index} " for index in range(tokens)]
            if not body.get("stream"):
                time.sleep(seconds_per_token * tokens)
                with lock:
                    counts["generation"] += tokens
                return self._send(200, json.dumps({"object": "chat.completion", "model": model, "usage": usage,
                                                   "choices": [{"index": 0, "message": {"role": "assistant", "content": "".join(words)}, "finish_reason": "length"}]}))
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.send_header("Transfer-Encoding", "chunked")
            self.end_headers()

            def emit(event: str) -> None:
                data = f"data: {event}\n\n".encode()
                self.wfile.write(b"%x\r\n%s\r\n" % (len(data), data))
                self.wfile.flush()

            try:
                emit(json.dumps({"choices": [{"index": 0, "delta": {"role": "assistant", "content": ""}}]}))
                for word in words:
                    time.sleep(seconds_per_token)
                    emit(json.dumps({"choices": [{"index": 0, "delta": {"content": word}}]}))
                    with lock:
                        counts["generation"] += 1
                        counts["drafts"] += 1
                        counts["drafted"] += 3
                        counts["accepted"] += 2
                emit(json.dumps({"choices": [{"index": 0, "delta": {}, "finish_reason": "length"}]}))
                if (body.get("stream_options") or {}).get("include_usage"):
                    emit(json.dumps({"choices": [], "usage": usage}))
                emit("[DONE]")
                self.wfile.write(b"0\r\n\r\n")
            except (BrokenPipeError, ConnectionResetError):
                pass  # the client stopped reading, as it does when a level ends

    return Handler


def serve(port: int, model: str, seconds_per_token: float = 0.002) -> ThreadingHTTPServer:
    server = ThreadingHTTPServer(("127.0.0.1", port), make_handler(model, seconds_per_token))
    server.daemon_threads = True
    server.handle_error = lambda request, client_address: None  # a client that hangs up is expected
    return server


if __name__ == "__main__":
    serve(int(sys.argv[1]), sys.argv[2], float(sys.argv[3]) if len(sys.argv) > 3 else 0.002).serve_forever()
