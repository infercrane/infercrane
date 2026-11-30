---
title: RunPod
description: Configure the RunPod elastic and provider-native Serverless adapter.
---

# RunPod

RunPod is one registered infrastructure provider with separate executable adapters. Built-in vLLM
elastic deployments use SkyPilot. Immutable custom OCI workloads use the native `runpod-pods` REST
adapter, which does not require SSH inside the runtime image. Serverless deployments use RunPod's
native endpoint lifecycle. InferCrane's base production stack does not require RunPod; enable it
explicitly with `compose.production.runpod.yaml`.

Native Pods and Serverless endpoints use RunPod's
[REST API v2](https://docs.runpod.io/api-reference-v2/migrate-from-v1) at `https://api.runpod.io/v2`.
InferCrane requests on-demand Secure Cloud Pods. RunPod no longer offers Spot (interruptible) Pods,
so there is no interruptible option or price to choose.

AMD Instinct MI300X and MI350X run through `runpod-pods` with the pinned ROCm vLLM image; SkyPilot and
Serverless stay NVIDIA-only. See [AMD Instinct GPUs](/integrations/amd-instinct).

<Note>
This guide configures RunPod on a control plane you run yourself. On the hosted service you only
connect your RunPod account in the dashboard under **Settings → Connections**; see
[Your first open model](/first-model).
</Note>

<Warning>
The commands in this guide can create billable GPU resources. The RunPod adapters have hermetic
contract coverage, but the current elastic path remains **experimental** until the exact release,
image, model, GPU, and RunPod environment pass the credentialed qualification suite. A successful
plan or local simulation is not real-provider qualification.
</Warning>

## Before the first deployment

<Steps>
  <Step title="Store a scoped RunPod key">
    Give the key only the Pod and Serverless permissions you intend this control plane to use. Keep
    it outside the repository and restrict the file:

    ```bash
    mkdir -p "$HOME/.config/infercrane"
    chmod 700 "$HOME/.config/infercrane"
    # Save the key without printing it to the terminal.
    chmod 600 "$HOME/.config/infercrane/runpod-key"
    ```
  </Step>

  <Step title="Start the explicit RunPod production profile">
    Copy `.env.production.example` to a private path, replace its placeholder values, and add the
    key-file path from `.env.runpod.example`. The Serverless template ID is optional unless you use
    provider-native Serverless.

    ```bash
    docker compose --env-file /private/path/infercrane.env \
      -f compose.production.yaml \
      -f compose.production.runpod.yaml config --quiet

    docker compose --env-file /private/path/infercrane.env \
      -f compose.production.yaml \
      -f compose.production.runpod.yaml up -d
    ```

    The base production profile is provider-neutral. The additional overlay mounts the key
    read-only and enables native RunPod Pods and optional provider-native Serverless. SkyPilot is
    not enabled implicitly by a RunPod credential.

    Large custom OCI workloads may need more than the default 100 GiB container disk. Set, for
    example, `INFERCRANE_RUNPOD_CONTAINER_DISK_GIB=500` in the same private environment file. Disk
    size is validated before the control plane starts and may affect provider cost.

    Native Pods can instead reuse a model-specific RunPod network volume. Create the volume in the
    intended data center and name it `infercrane-artifact-` followed by the first 20 hexadecimal
    characters of SHA-256 over the exact `model@commit` identity. Then configure the exact mapping:

    ```bash
    MODEL_IDENTITY='org/model@0123456789abcdef0123456789abcdef01234567'
    MODEL_DIGEST="$(printf %s "$MODEL_IDENTITY" | shasum -a 256 | awk '{print $1}')"
    # Name the existing volume infercrane-artifact-${MODEL_DIGEST:0:20} in RunPod.
    export INFERCRANE_RUNPOD_ARTIFACT_CACHE_POLICY='required'
    export INFERCRANE_RUNPOD_NETWORK_VOLUMES_JSON="{\"$MODEL_IDENTITY\":\"volume_1234\"}"
    ```

    For gated repositories, create a scoped RunPod secret and configure only its name:

    ```bash
    export INFERCRANE_RUNPOD_HF_TOKEN_SECRET='huggingface-read-token'
    ```

    Native Pod requests contain RunPod's secret reference syntax, never the Hugging Face token.
    InferCrane fails closed on an invalid secret name and cannot verify the secret value without
    launching a workload.

    A workspace that deploys a private model with its own sealed token (`model_secret_reference_id`)
    does not need this setting: before creating the Pod, InferCrane stores the token as a RunPod
    secret named `infercrane_model_<hash>` in the account that runs the Pod, through
    `/v2/account/secrets`, and the Pod names only that secret. Through a compute connection that is
    the workspace's own RunPod account, so its key must be allowed to manage secrets. InferCrane
    keeps the secret's value current; remove it in the RunPod console when you no longer need it.
    RunPod Pods have no cloud identity, so weights in S3 or GCS need Kubernetes or AWS; LoRA
    adapters from Hugging Face are fetched in the Pod at their pinned commit.

    To populate a new identity-named volume with a resumable transfer, first set the exact
    model/commit, data center, size, current provider rates, retention window, and watchdog, then run
    `make plan-runpod-artifact-cache`. Review its JSON worst-case cost before setting
    `INFERCRANE_RUNPOD_MAX_COST_USD` and using `make build-runpod-artifact-cache`. The build command is
    billable; its hermetic safety test is `make test-runpod-artifact-cache`.

    Before creating a Pod, InferCrane performs a read-only volume lookup, verifies its ID, exact
    identity-derived name, positive size, and data center, then mounts it at `/workspace`. Standard
    Hugging Face downloads and filesystem-materialized model profiles use that persistent path.
    The first deployment may still download the model; `required` proves the persistent volume was
    attached, not that its bytes were already warm. Runtime readiness remains the proof that the
    exact model became serveable. Deleting a Pod does not delete this operator-owned volume.
  </Step>

  <Step title="Connect and run read-only checks">
    Use the same URL and API key configured in the private environment file:

    ```bash
    infercrane init \
      --url https://infercrane.example \
      --api-key "$INFERCRANE_API_KEY"

    infercrane doctor --cloud
    infercrane integrations
    ```

    `doctor` checks local dependencies and credentials without creating a Pod. Stop here if a
    required check fails.
  </Step>

  <Step title="Plan before paying">
    ```bash
    infercrane plan Qwen/Qwen3-8B \
      --name qwen-production \
      --cloud runpod \
      --gpu L40S \
      --min 1 \
      --max 4
    ```

    Confirm the model, immutable artifact identity, GPU, compute mode, and replica bounds. RunPod
    stock can change after a read-only availability check, and InferCrane never fabricates a price
    when the provider has not supplied trustworthy cost data.
  </Step>
</Steps>

## Deploy and follow durable state

<Tabs>
  <Tab title="Elastic">
    ```bash
    infercrane deploy Qwen/Qwen3-8B \
      --name qwen-production \
      --cloud runpod \
      --gpu L40S \
      --min 1 \
      --max 4 \
      --idempotency-key qwen-production-v1
    ```
  </Tab>
  <Tab title="Custom OCI">
    ```bash
    infercrane workload init ./custom-runtime \
      --recipe glm-5.3-flash \
      --profile custom-oci-hopper-tp8 \
      --name glm-production \
      --cloud runpod \
      --provider-adapter runpod-pods

    infercrane workload validate ./custom-runtime
    infercrane workload plan ./custom-runtime
    infercrane workload deploy ./custom-runtime --wait
    ```

    The generated DeploymentSpec preserves the upstream image digest, complete argv, model
    revision, and exact GPU count. The GLM profile's provider-neutral bootstrap materializes the
    complete pinned snapshot to a local container path before replacing itself with vLLM. Configure
    storage for the roughly 306 GiB FP8 checkpoint plus runtime overhead, preferably through an
    identity-bound network volume. Provider stock and real runtime behavior still require paid
    qualification of that exact tuple. A four-B200 Blackwell candidate exists as
    `custom-oci-blackwell-tp4`, but remains unqualified until exact-tuple evidence is recorded.
  </Tab>
  <Tab title="Serverless">
    ```bash
    infercrane doctor --serverless
    infercrane deploy Qwen/Qwen3-8B \
      --name qwen-production \
      --compute serverless \
      --cloud runpod \
      --gpu L40S \
      --max 4 \
      --idempotency-key qwen-production-serverless-v1
    ```
  </Tab>
</Tabs>

The command returns a durable operation ID. Closing the terminal does not cancel the operation. Use
the ID from the deploy response to reattach, or inspect the deployment timeline:

```bash
infercrane operation watch <operation-id> --wait-timeout 15m
infercrane status qwen-production
infercrane events qwen-production
infercrane inspect qwen-production
```

Do not submit another deployment because allocation is slow. Reuse the same idempotency key and
inspect RunPod inventory before retrying an unresolved create response.

## Delete and verify cleanup

Deletion is also a durable operation. Preview it, confirm explicitly, then follow provider cleanup:

```bash
infercrane delete qwen-production --plan
infercrane delete qwen-production \
  --yes \
  --wait \
  --idempotency-key delete-qwen-production-v1

infercrane orphans
```

The final `orphans` check proves InferCrane has no known unmanaged resource. For a credentialed
qualification, also verify the RunPod inventory itself: zero run-owned Pods and zero run-owned
Serverless endpoints. Never erase the PostgreSQL state while provider cleanup is unresolved.

## Check for leftover resources

RunPod retired REST API v1 on 2026-11-15. A control plane built before InferCrane moved to REST v2
could not create, stop, or delete RunPod Pods or Serverless endpoints from that date. Each deletion it
tried failed with `provider_delete_failed` and, once its retries ran out, ended as
`attempts_exhausted`. The RunPod resource kept running and billing. Upgrade the control plane first,
then:

1. In the RunPod console, open the Pods and Serverless pages. InferCrane names every Pod
   `infercrane-…` and every endpoint `infercrane-…-serverless`. Note each one's status and age.
2. Compare them with `infercrane deployments`, `infercrane status <name>`, and `infercrane orphans`.
   A Pod or endpoint whose deployment was deleted, or whose deletion failed, is a leftover.
3. Retry the deletion through InferCrane so its records stay correct, using a new idempotency key:
   `infercrane delete <name> --yes --wait --idempotency-key <new-key>`. Delete in the RunPod console
   only a resource InferCrane no longer tracks.

The same inventory through the API:

```bash
runpod_key=$(tr -d '\r\n' < "$RUNPOD_KEY_FILE")
curl -fsS -H "Authorization: Bearer $runpod_key" 'https://api.runpod.io/v2/pods?limit=1000' |
  jq '[.pods[] | select(.name | startswith("infercrane-")) | {id,name,status,cost,createdAt}]'
curl -fsS -H "Authorization: Bearer $runpod_key" 'https://api.runpod.io/v2/serverless?limit=1000' |
  jq '[.endpoints[] | select(.name | startswith("infercrane-")) | {id,name,workers,createdAt}]'
unset runpod_key
```

RunPod's v2 delete also removes an endpoint's bound template. After deleting a Serverless endpoint
that was created before the upgrade, run `infercrane doctor --serverless` to confirm the configured
template still exists. Network volumes named `infercrane-artifact-…` are operator-owned caches that
deletion keeps on purpose.

See [provider setup](../provider-setup.md) for the credential boundary, [production operations](../production.md)
for self-hosting, [serverless lifecycle](../features/serverless.md) for worker-zero behavior, and
[compatibility and qualification](../compatibility.md) for the current real-provider evidence boundary.
