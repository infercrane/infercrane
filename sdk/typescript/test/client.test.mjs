import assert from "node:assert/strict";
import test from "node:test";

import {
  ApiError,
  InferCrane,
  OperationFailed,
  OperationTimeout,
  StreamError,
} from "../dist/index.js";

const json = (body, status = 200) =>
  new Response(JSON.stringify(body), { status, headers: { "content-type": "application/json" } });

test("deploy preserves explicit idempotency and wait reaches terminal state", async () => {
  const calls = [];
  const operations = [
    { id: "op-1", kind: "deployment.converge", status: "running", progress: 50 },
    {
      id: "op-1",
      kind: "deployment.converge",
      status: "succeeded",
      progress: 100,
      result: { endpoint_name: "support-production" },
    },
  ];
  const fetch = async (url, options = {}) => {
    calls.push({ url: String(url), options });
    if (String(url).endsWith("/deployments"))
      return json(
        { operation: { id: "op-1", kind: "deployment.converge", status: "pending", progress: 0 } },
        202,
      );
    return json(operations.shift());
  };
  const client = new InferCrane({
    apiKey: "secret",
    baseUrl: "https://control.example",
    timeoutMs: 100,
    pollIntervalMs: 1,
    fetch,
  });
  const operation = await client.deploy({
    model: "Qwen/Qwen3-8B",
    name: "qwen",
    endpointName: "support-production",
    cloud: "runpod",
    gpu: "L40S",
    providerAdapter: "skypilot",
    idempotencyKey: "stable",
  });
  assert.equal(operation.id, "op-1");
  assert.equal(calls[0].options.headers["Idempotency-Key"], "stable");
  assert.equal(JSON.parse(calls[0].options.body).provider_adapter, "skypilot");
  assert.equal(JSON.parse(calls[0].options.body).endpoint_name, "support-production");
  const completed = await client.wait(operation.id);
  assert.equal(completed.status, "succeeded");
  assert.equal(completed.result.endpoint_name, "support-production");
});

test("deploy preserves portable runtime workload intent", async () => {
  let body;
  const fetch = async (_url, options = {}) => {
    body = JSON.parse(options.body);
    return json(
      { operation: { id: "op-oci", kind: "deployment.converge", status: "pending", progress: 0 } },
      202,
    );
  };
  const client = new InferCrane({ apiKey: "secret", fetch });
  const workload = {
    image: `registry.example/runtime@sha256:${"a".repeat(64)}`,
    command: ["serve", "--model", "${MODEL}"],
    protocol: "openai",
    port: 8000,
    readiness_path: "/health",
    models_path: "/v1/models",
    metrics_path: "/metrics",
    cancellation: "http-disconnect",
    drain: "connection",
    shutdown_grace_seconds: 30,
  };
  await client.deploy({
    model: "org/model",
    cloud: "runpod",
    gpu: "L40S",
    runtime: "custom-oci",
    runtimeVersion: "1",
    runtimeArgs: ["--safe"],
    workload,
  });
  assert.deepEqual(body.workload, workload);
  assert.deepEqual(body.runtime_args, ["--safe"]);
  assert.equal(body.runtime_version, "1");
});

test("wait timeout never sends cancellation", async () => {
  const paths = [];
  const fetch = async (url) => {
    paths.push(String(url));
    return json({ id: "op-1", kind: "deployment.converge", status: "waiting", progress: 55 });
  };
  const client = new InferCrane({ apiKey: "secret", timeoutMs: 100, pollIntervalMs: 1, fetch });
  await assert.rejects(() => client.wait("op-1", { timeoutMs: 3 }), OperationTimeout);
  assert.equal(
    paths.some((path) => path.endsWith("/cancel")),
    false,
  );
});

test("terminal and API errors are typed", async () => {
  let mode = "operation";
  const fetch = async () =>
    mode === "operation"
      ? json({
          id: "op-1",
          kind: "deployment.converge",
          status: "failed",
          progress: 55,
          error_code: "provider_denied",
        })
      : json({ error: { code: "forbidden", message: "denied", retryable: false } }, 403);
  const client = new InferCrane({ apiKey: "secret", timeoutMs: 20, pollIntervalMs: 1, fetch });
  await assert.rejects(() => client.wait("op-1"), OperationFailed);
  mode = "api";
  await assert.rejects(() => client.getDeployment("qwen"), ApiError);
});

test("control-plane membership exposes mixed-version protocol evidence", async () => {
  const fetch = async () =>
    json({ data: [{ id: "node-a", binary_version: "1.6.0", protocol_min: 1, protocol_max: 2 }] });
  const client = new InferCrane({ apiKey: "secret", fetch });
  const instances = await client.controlPlaneInstances();
  assert.equal(instances[0].id, "node-a");
  assert.equal(instances[0].protocol_max, 2);
});

test("recipe and lab helpers preserve immutable measured evidence", async () => {
  const fetch = async (url, options = {}) => {
    if (String(url).includes("/recipes?"))
      return json({ data: [{ name: "balanced", version: "1.0.0" }] });
    if (String(url).endsWith("/recipes"))
      return json({ recipe: { name: "balanced", version: "1.0.0", digest: "a".repeat(64) } }, 201);
    if (String(url).endsWith("/lab/evaluations"))
      return json({ evaluation: { id: "lab-1", results: [{ evidence_class: "measured" }] } }, 201);
    throw new Error(`unexpected ${url} ${options.method}`);
  };
  const client = new InferCrane({ apiKey: "secret", fetch });
  assert.equal(
    (await client.captureRecipe("qwen prod", "balanced", "1.0.0", "bench-1")).digest,
    "a".repeat(64),
  );
  assert.equal((await client.recipes("bal", 1))[0].name, "balanced");
  assert.equal(
    (await client.lab("org/model@commit", { maxTtftP95Ms: 250 })).results[0].evidence_class,
    "measured",
  );
});

test("streaming parses fragmented SSE without replay", async () => {
  let calls = 0;
  const body = new ReadableStream({
    start(controller) {
      controller.enqueue(
        new TextEncoder().encode('data: {"choices":[{"delta":{"content":"hi"}}]}\n'),
      );
      controller.enqueue(new TextEncoder().encode("\ndata: [DONE]\n\n"));
      controller.close();
    },
  });
  const fetch = async () => {
    calls += 1;
    return new Response(body, { status: 200, headers: { "content-type": "text/event-stream" } });
  };
  const client = new InferCrane({ apiKey: "secret", fetch });
  const chunks = [];
  for await (const chunk of client.streamChat("qwen", [{ role: "user", content: "hi" }]))
    chunks.push(chunk);
  assert.equal(chunks[0].choices[0].delta.content, "hi");
  assert.equal(calls, 1);
});

test("stream requires a terminal done event", async () => {
  const fetch = async () => new Response('data: {"choices":[]}\n\n', { status: 200 });
  const client = new InferCrane({ apiKey: "secret", fetch });
  await assert.rejects(async () => {
    for await (const _ of client.streamChat("qwen", [])) void _;
  }, StreamError);
});

test("SLO and recommendation helpers preserve explicit evidence policy", async () => {
  const calls = [];
  const fetch = async (url, options = {}) => {
    calls.push({ url: String(url), options });
    if (options.method === "DELETE") return new Response(null, { status: 204 });
    if (String(url).includes("/recommendations?"))
      return json({ data: [{ status: "recommended" }] });
    if (String(url).endsWith("/slo-policy"))
      return json({ policy: options.body ? JSON.parse(options.body) : { max_ttft_p95_ms: 250 } });
    return json(
      { recommendation: { status: "recommended", selected_evidence_id: "bench-1" } },
      201,
    );
  };
  const client = new InferCrane({ apiKey: "secret", fetch });
  assert.equal(
    (await client.setSloPolicy("qwen prod", { max_ttft_p95_ms: 250 })).max_ttft_p95_ms,
    250,
  );
  assert.equal((await client.getSloPolicy("qwen prod")).max_ttft_p95_ms, 250);
  assert.equal((await client.recommend("qwen prod")).selected_evidence_id, "bench-1");
  assert.equal((await client.recommendations("qwen prod", 1))[0].status, "recommended");
  await client.deleteSloPolicy("qwen prod");
  assert.match(calls[0].url, /\/slo-policy$/);
  assert.match(calls[0].url, /qwen%20prod/);
  await assert.rejects(
    () => client.setSloPolicy("qwen", { max_ttft_p95_ms: Number.NaN }),
    TypeError,
  );
});

test("the control URL defaults to the hosted service and reads both variables", async () => {
  const saved = {
    control: process.env["INFERCRANE_CONTROL_URL"],
    cli: process.env["INFERCRANE_URL"],
  };
  const urlsFor = async (env, options = {}) => {
    for (const [name, value] of Object.entries(env)) {
      if (value === undefined) delete process.env[name];
      else process.env[name] = value;
    }
    const seen = [];
    const fetch = async (url) => {
      seen.push(String(url));
      return url.toString().endsWith("/chat/completions")
        ? json({ choices: [] })
        : json({ data: [] });
    };
    const client = new InferCrane({ apiKey: "secret", fetch, ...options });
    await client.api.listDeployments();
    await client
      .streamChat("m", [{ role: "user", content: "hi" }])
      .next()
      .catch(() => undefined);
    return seen;
  };
  try {
    assert.deepEqual(
      await urlsFor({ INFERCRANE_CONTROL_URL: undefined, INFERCRANE_URL: undefined }),
      [
        "https://api.infercrane.com/api/v1/deployments",
        "https://api.infercrane.com/v1/chat/completions",
      ],
    );
    assert.deepEqual(
      await urlsFor({ INFERCRANE_CONTROL_URL: "", INFERCRANE_URL: "http://127.0.0.1:8080" }),
      ["http://127.0.0.1:8080/api/v1/deployments", "http://127.0.0.1:8080/v1/chat/completions"],
    );
    assert.equal(
      (
        await urlsFor({
          INFERCRANE_CONTROL_URL: "https://control.example",
          INFERCRANE_URL: "http://127.0.0.1:8080",
        })
      )[0],
      "https://control.example/api/v1/deployments",
    );
    assert.deepEqual(
      await urlsFor(
        { INFERCRANE_CONTROL_URL: "https://control.example", INFERCRANE_URL: "http://127.0.0.1:8080" },
        { baseUrl: "https://argument.example", gatewayUrl: "https://gateway.example" },
      ),
      ["https://argument.example/api/v1/deployments", "https://gateway.example/v1/chat/completions"],
    );
    // A key from the environment never goes to the hosted service unasked.
    const savedKey = process.env["INFERCRANE_API_KEY"];
    delete process.env["INFERCRANE_CONTROL_URL"];
    delete process.env["INFERCRANE_URL"];
    process.env["INFERCRANE_API_KEY"] = "operator-key";
    try {
      assert.throws(() => new InferCrane(), /INFERCRANE_URL/);
    } finally {
      if (savedKey === undefined) delete process.env["INFERCRANE_API_KEY"];
      else process.env["INFERCRANE_API_KEY"] = savedKey;
    }
  } finally {
    for (const [name, value] of [
      ["INFERCRANE_CONTROL_URL", saved.control],
      ["INFERCRANE_URL", saved.cli],
    ]) {
      if (value === undefined) delete process.env[name];
      else process.env[name] = value;
    }
  }
});
