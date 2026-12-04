# Production operations

InferCrane is designed to run as multiple stateless gateway replicas backed by PostgreSQL.
Each replica has a stable `INFERCRANE_INSTANCE_ID` and supervises its own loopback vLLM Router
processes. Router generations are scoped by instance, so one replica never publishes another
replica's loopback endpoint.

Required configuration:

- `INFERCRANE_ENV=production`: enables production security validation.
- `INFERCRANE_DATABASE_URL`: PostgreSQL URL with TLS enabled outside a trusted private network.
- `INFERCRANE_API_KEY`: at least 32 characters, supplied by the workload secret manager; no production default exists.
- `INFERCRANE_URL`: absolute HTTP(S) control-plane base URL used by lifecycle CLI commands.
- `INFERCRANE_TLS_CERT_FILE` and `INFERCRANE_TLS_KEY_FILE`: optional native server identity. Both are
  required together. Add `INFERCRANE_TLS_CLIENT_CA_FILE` to require and verify client certificates.
- `INFERCRANE_PASSPORT_SIGNING_KEY_FILE`: optional mounted Ed25519 private-key file for issuing
  Inference Passports, signing the built-in answer check's quality evidence, and signing the reports
  of finished optimization runs. It must be readable only by its owner (`0600`); the private key is
  never persisted in PostgreSQL. Back it up and rotate it through the workload secret manager.
  Without it, Inference Passports are unavailable, optimization run reports are served unsigned, and
  each process signs built-in quality evidence with a key it generates at startup, so that key ID
  changes on restart. On platforms that inject secrets as environment variables, set
  `INFERCRANE_PASSPORT_SIGNING_KEY` to the key file's contents instead. The container entrypoint
  writes it to an owner-only file under `/tmp/infercrane-secrets`, points the file variable at it,
  and removes the value from the server's environment. Setting both variables is an error.

## Hosted control plane on Fly.io

`deploy/fly/control-plane.toml` is the maintained single-machine hosted-control-plane profile. It
runs the Go API, gateway, reconciler, and durable-operation worker on a small CPU machine. It does
not run model inference and does not make Fly.io a GPU supplier. Managed model APIs, RunPod
Serverless, bounded Modal experiments, BYOC deployments, and connected endpoints remain behind
InferCrane's provider contracts.

Use a Supabase **session pooler** connection string on port 5432 for this persistent IPv4 backend.
Keep `sslmode=require` in the URL. Direct database URLs may require IPv6; transaction pooling is
intended for transient or serverless clients and can change prepared-statement/session behavior.

The profile deliberately keeps one machine running. Auto-stop is unsafe for the background
reconciler and would interrupt durable work until another request arrived. Start with one machine
to minimize fixed cost; move to two machines only after completing the database-failover and
rolling-upgrade qualifications described below.

Configure secrets without printing or committing them:

```sh
fly secrets set -a YOUR_APP_NAME \
  INFERCRANE_DATABASE_URL='postgres://...pooler.supabase.com:5432/postgres?sslmode=require' \
  INFERCRANE_API_KEY='at-least-32-random-characters' \
  INFERCRANE_URL='https://YOUR_APP_NAME.fly.dev' \
  INFERCRANE_HOSTED_AUTH_ISSUER='https://YOUR-CLERK-DOMAIN' \
  INFERCRANE_HOSTED_AUTH_AUDIENCE='infercrane-control-api' \
  INFERCRANE_HOSTED_AUTH_JWT_KEY='-----BEGIN PUBLIC KEY-----...-----END PUBLIC KEY-----' \
  INFERCRANE_HOSTED_AUTH_AUTHORIZED_PARTIES='https://console.infercrane.com' \
  INFERCRANE_HOSTED_AUTH_AUTO_PROVISION='true' \
  INFERCRANE_STRIPE_SECRET_KEY='sk_test_...' \
  INFERCRANE_STRIPE_WEBHOOK_SECRET='whsec_...' \
  INFERCRANE_STRIPE_LIVEMODE='false' \
  INFERCRANE_BILLING_RETURN_URL='https://console.infercrane.com/usage?view=billing' \
  INFERCRANE_STRIPE_PRICE_IDS_JSON='{"25":"price_...","50":"price_...","100":"price_...","250":"price_...","500":"price_..."}'
fly deploy -a YOUR_APP_NAME -c deploy/fly/control-plane.toml
fly checks list -a YOUR_APP_NAME
```

To enable the first self-serve InferCrane Cloud lane on Fly after its real-provider qualification,
add `RUNPOD_API_KEY`, `INFERCRANE_WORKER_CREDENTIAL_KEY`, and
`INFERCRANE_MANAGED_DEPLOYMENTS_ENABLED=true` as Fly secrets. The RunPod
key is the platform's supply credential, not a tenant BYOC credential. The worker credential key
gives each managed Pod its own credential; the control plane refuses to start with the flag set and
the key missing. Leave the flag absent or
false until current price ingestion, Stripe funding, auto-stop, provider deletion, and settlement
are all operational.

To let the dashboard and CLI deploy and optimize open Hugging Face models outside the reviewed
catalog, set `INFERCRANE_HUGGING_FACE_METADATA_ENABLED=true`. The control plane then needs outbound
HTTPS to `huggingface.co` and reads model metadata only when someone plans, checks, or proposes such
a model, or deploys a Hugging Face model whose engine arguments set no context length (to size it). Leave it unset to keep planning to reviewed models; see
[Check any model automatically](/features/model-catalog#check-any-model-automatically).

Give the control plane a stable signing key so built-in quality evidence keeps one key ID across
restarts and Inference Passports can be issued. Generate the key on a trusted machine, import it as
a Fly secret without printing it, then delete the local copy once it is backed up in your secret
manager:

```sh
infercrane passport keygen --file ./passport-signing-key
printf 'INFERCRANE_PASSPORT_SIGNING_KEY=%s\n' "$(cat ./passport-signing-key)" \
  | fly secrets import --stage -a YOUR_APP_NAME
```

The next deploy applies it. Startup no longer logs that quality evidence is signed with a key
generated for the process.

To enable customer-owned RunPod Pods, inject separate random
`INFERCRANE_CREDENTIAL_ENCRYPTION_KEY` and `INFERCRANE_WORKER_CREDENTIAL_KEY` values of at least 32
bytes each. The first encrypts tenant provider credentials and optimization run notification
destinations at rest; the second derives
tenant-and-deployment-scoped worker credentials. Neither is a RunPod credential. Back them up and
rotate them through an explicit credential migration and controlled worker replacement. Keep the
operator `RUNPOD_API_KEY` separate. Customer deployments never receive the control plane's global
API key.

The same worker credential key scopes every Pod on the operator's own RunPod account, including
InferCrane Cloud Pods and the bootstrap operator's own. Set it on any control plane that uses the
RunPod supply key.

Pods started before the key was set, or by a release that did not yet scope operator Pods, still
hold the control-plane API key. They keep serving and are still reached with that credential. To
finish the change, replace those deployments' Pods (redeploy, or delete and create), confirm no Pod
on the RunPod account predates the change, and then rotate `INFERCRANE_API_KEY`. Rotating first
makes the older Pods unreachable.

The Fly Machine hostname is the default replica identity. Do not set `INFERCRANE_INSTANCE_ID` to
one shared value: two live replicas with the same identity would violate lease ownership and route
generation isolation. Set the variable only when the host supplies a different stable, unique
value for every replica.

The provider-neutral runtime requirements, scale-out gates, and Fly-to-ECS/Kubernetes exit path are
defined in [Control-plane hosting](/architecture/control-plane-hosting). The maintained Fly
profile remains deliberately single-machine until those real failure and rolling-upgrade gates are
recorded as passing.

`INFERCRANE_BILLING_RETURN_URL` is the dashboard's billing page. Stripe Checkout returns there with
the URL's own query kept and `checkout=success&session_id={CHECKOUT_SESSION_ID}` added, which Stripe
replaces with the Checkout session ID, or with `checkout=cancelled` added.

Use test-mode Stripe keys until the complete checkout, signed webhook, idempotent ledger-credit,
refund, and replay journey passes. The hosted verifier accepts either
`INFERCRANE_HOSTED_AUTH_JWT_KEY` from a secret manager or the file variant used by mounted-secret
platforms, never both. A static Clerk PEM avoids a network dependency during request verification;
rotate it when the Clerk signing key changes.

Public hosted signup also requires `INFERCRANE_HOSTED_AUTH_AUTO_PROVISION=true`. After Clerk verifies
the session and active organization, InferCrane atomically creates a dedicated tenant for a new
organization, grants its first member administrator access, and maps later verified members without
changing existing roles or restoring revoked access. Leave this setting disabled for invite-only
or manually provisioned installations.

### Abuse limits on the hosted control plane

These limits are in memory on each control-plane process and read no database on the request path.
Each variable is optional; `0` or unset means the default.

| Variable | Default | What it bounds |
| --- | --- | --- |
| `INFERCRANE_HOSTED_MODEL_API_REQUESTS_PER_MINUTE` | `300` | Hosted Model API requests per workspace per minute. Bursts of a fifth of that pass at once |
| `INFERCRANE_HOSTED_MODEL_API_CONCURRENT_REQUESTS` | `32` | Hosted Model API requests one workspace may have running. A caller that hangs up frees its slot at once |
| `INFERCRANE_HOSTED_SIGNUPS_PER_MINUTE` | `120` | New workspaces created by first sign-ins, across everyone |
| `INFERCRANE_HOSTED_SIGNUP_BURST` | `300` | New workspaces that may be created at once before that rate applies. Unset with a configured rate: two and a half minutes' worth |
| `INFERCRANE_HOSTED_SIGNUPS_PER_USER_PER_HOUR` | `5` | New workspaces one signed-in Clerk user can create per hour |

A request over a workspace limit answers `429` with code `rate_limit_exceeded` and `Retry-After`. A
sign-in over the sign-up limit answers `429 signup_rate_limited` with a message the person can read
("Many people are signing up right now … reload the page in a minute"); existing workspaces are not
affected. The sign-up limit is global and per user, not per IP, because the control plane sees only
the dashboard server's address.

A sign-in the control plane could not check, because PostgreSQL did not answer, answers
`503 identity_unavailable` with `Retry-After: 5` instead of `401`. Look for the log line "hosted
sign-in could not be checked" with its error; other refused hosted sign-ins log "hosted sign-in not
accepted" with a reason, at most once a minute per reason.

An operator suspends a workspace with the bootstrap key:

```bash
curl -sS -X POST "$INFERCRANE_URL/api/v1/admin/workspaces/$WORKSPACE_ID/suspension" \
  -H "Authorization: Bearer $INFERCRANE_API_KEY" -H "Content-Type: application/json" \
  -d '{"reason":"what happened, for the audit log"}'
```

Within a second, every API key and dashboard session of that workspace answers `403
workspace_suspended`, so it can make no model calls. Requests already running finish. `DELETE` on
the same path with a `reason` lifts the suspension; `GET /api/v1/admin/workspaces/suspensions` lists
them. Both are written to the workspace's audit log, with the reason, so the workspace's admins can
read it once access returns. The operator's own workspace cannot be suspended.

Suspension blocks new calls only. It does not stop what the workspace already runs: delete its
managed deployments and sandboxes separately if they keep spending. An InferCrane agent of the
workspace exits when its key is refused and needs a restart after the suspension is lifted.

Counters on `/metrics`, without workspace or model names:
`infercrane_model_api_refusals_total{reason}` (`insufficient_balance`, `invalid_request`,
`rate_limited`, `concurrency_limited`, `not_entitled`),
`infercrane_model_api_supplier_errors_total{code}`,
`infercrane_model_api_hold_evidence_total{outcome}`, and
`infercrane_stripe_webhook_failures_total{reason}` (`invalid_signature`, `livemode_mismatch`,
`invalid_event`, `conflict`, `processing_failed`, `unconfigured`, `invalid_body`). The log carries
one `hosted model API request refused` line per workspace and reason per minute, with request ID,
workspace, model and, for a refused field, the field name; one `Stripe webhook refused` line per
failed verified delivery, with the Stripe event ID, and at most one a minute per reason for
deliveries that fail verification; and at most one `hosted sign-in refused` line a minute. Neither ever includes prompts, answers or keys.

Leave `INFERCRANE_OPERATOR_COMPUTE_TENANTS` unset on the hosted control plane. It lets workspaces use
the control plane's own provider accounts, which only fits a control plane that serves one
customer. Startup rejects the `*` value together with hosted sign-up or managed capacity.

On the hosted control plane, set `INFERCRANE_ENV_SECRET_TENANTS` only to the operator's own workspace
IDs that keep `env` secret references, or leave it unset. Every other workspace is refused, because
an `env` reference reads this process's environment, which holds the operator's keys. Before turning
on a release with this rule, list the existing `env` references by workspace: those outside the
operator's workspaces stop resolving and should be replaced.

For a test-mode Stripe account authenticated with the Stripe CLI, create or verify the fixed-price
prepaid catalog with `scripts/bootstrap-stripe-prepaid.sh`. The command is idempotent by product
name and denomination and prints the non-secret `INFERCRANE_STRIPE_PRICE_IDS_JSON` value. It never
creates recurring prices and never runs in live mode. Keep secret keys and webhook signing secrets
in the deployment secret manager.

The default Model API catalog is a deliberately small discovery shelf. It publishes model identity
and explicit unknown states, not managed availability or price claims. A hosted operator can load a
strict `model-api-catalog/v1` file with `INFERCRANE_MODEL_API_CATALOG_FILE` to attach internal supply
contracts and InferCrane rate cards. Treat that file as an operational secret: it names the upstream
offers behind each model. The customer API collapses it to one `infercrane-standard` service offer,
standardizes price provenance, and omits internal offer IDs, regions, adapters, URLs, credentials,
and supplier identities. Invalid or incomplete priced entries fail control-plane startup.

Customer-wallet bindings additionally require a complete rate card with an RFC3339 expiry; the
control API rejects an incomplete one. Authorization fails before supplier transmission when the
immutable rate card has expired. Public catalog responses also stop emitting expired pricing and
downgrade availability to unknown until a fresh contract is installed. See
[Managed Model API architecture](/architecture/managed-model-apis) for supply lanes, prepaid
credit, and the evidence boundary for capacity-derived pricing.

For a single-host first installation, copy `.env.production.example` to a private path, replace
every example secret and URL, then render and start the maintained production stack:

The example pins the published `v2.3.1` image. Hosted documentation follows `main`, which may
describe work scheduled for the next release. Do not combine a release image with a newer schema
or configuration contract without following [upgrade and compatibility](/upgrade).

```sh
docker compose --env-file /private/path/infercrane.env \
  -f compose.production.yaml config --quiet
docker compose --env-file /private/path/infercrane.env \
  -f compose.production.yaml up -d
```

Unlike `compose.yaml`, this stack contains no fake workers or development router. Unlike
`compose.runpod-acceptance.yaml`, it contains no fault proxy or acceptance credential. PostgreSQL
is private to the Compose network; only the InferCrane API port is published. The bundled database
generates a persistent, self-signed server certificate and requires an encrypted
`sslmode=require` connection across that bridge. This encrypts the single-host transport but does
not provide CA-backed server identity; use managed PostgreSQL with `verify-full`, external secret
management, and multiple control-plane instances for a production service that must survive a host
failure.

The base production stack is provider-neutral: it does not require a RunPod credential and does
not start SkyPilot. Provider adapters remain dormant until a DeploymentSpec selects them. The
image contains pinned AWS CLI v2, Google Cloud CLI, and `kubectl` clients because those are the
explicit process boundaries used by the AWS, GCP, and Kubernetes adapters; credentials and
kubeconfig are always supplied by the operator at runtime.

For RunPod, add the explicit production overlay and the variables from `.env.runpod.example`:

```sh
docker compose --env-file /private/path/infercrane.env \
  -f compose.production.yaml \
  -f compose.production.runpod.yaml config --quiet
docker compose --env-file /private/path/infercrane.env \
  -f compose.production.yaml \
  -f compose.production.runpod.yaml up -d
```

The overlay mounts the RunPod key read-only and persists only the provider client's local state.
The entrypoint writes the RunPod client configuration (`~/.runpod/config.toml`, mode 600) without
printing the key; it no longer runs `runpod config`, which the `runpod` 2.x CLI removed. Native
RunPod Pods remain available while `INFERCRANE_SKYPILOT_API=disabled`; SkyPilot starts only for an
explicit provider manifest in an operator-owned overlay.

Native RunPod Pods and Serverless endpoints use RunPod's REST API v2 at `https://api.runpod.io/v2`.
`INFERCRANE_RUNPOD_REST_URL` overrides that base, for example to route through the acceptance
fault proxy; leave it unset in production. RunPod retired REST v1 (`https://rest.runpod.io/v1`) on
2026-11-15 and that host no longer resolves, so a control plane built before this change cannot
create, observe, or delete RunPod resources. Upgrade it, then check the RunPod inventory for
resources it could not delete (see [RunPod](/integrations/runpod#check-for-leftover-resources)).
RunPod's GPU price feed and stock check use `https://api.runpod.io/graphql`, which is a separate API.

InferCrane-paid GPU deployments remain disabled unless
`INFERCRANE_MANAGED_DEPLOYMENTS_ENABLED=true` is set explicitly in that private environment file.
When enabled, RunPod becomes internal InferCrane Cloud supply: the API requires a current exact
price, atomically holds sufficient prepaid wallet credit before queueing provider work, limits the
first self-serve product to one elastic GPU for 1–24 hours, and deletes resources before settling
actual runtime and releasing unused credit. BYOC requests cannot use this platform-owned provider
connection. See [Managed deployments](/architecture/managed-deployments).

AWS and Kubernetes follow the same explicit composition pattern:

```sh
# AWS: values from .env.aws.example and a read-only AWS config directory
docker compose --env-file /private/path/infercrane-aws.env \
  -f compose.production.yaml -f compose.production.aws.yaml up -d

# GCP: complete INFERCRANE_GCP_* values and read-only Application Default Credentials
docker compose --env-file /private/path/infercrane-gcp.env \
  -f compose.production.yaml -f compose.production.gcp.yaml up -d

# Kubernetes: values from .env.kubernetes.example and a read-only kubeconfig
docker compose --env-file /private/path/infercrane-kubernetes.env \
  -f compose.production.yaml -f compose.production.kubernetes.yaml up -d
```

The AWS overlay exposes only the complete adapter configuration and mounts the source profile
read-only; each provider call still assumes the configured role and keeps temporary STS credentials
in the child process. The GCP overlay mounts Application Default Credentials read-only. The
Kubernetes overlay mounts one kubeconfig read-only and preserves the explicit
context/namespace/RBAC boundary. Never combine overlays merely because their clients are present in
the image; enable only providers this control-plane instance is intended to operate.

The real RunPod qualification stack is isolated from the development Compose stack. It persists
PostgreSQL and RunPod client configuration across control-plane restarts:

```sh
export RUNPOD_KEY_FILE=/absolute/path/to/runpod-key
# Required only for the Serverless acceptance demo:
export INFERCRANE_RUNPOD_SERVERLESS_TEMPLATE_ID=immutable-vllm-template-id
docker compose -p infercrane-runpod -f compose.runpod-acceptance.yaml up --build -d
```

This command starts the control plane but does not provision a GPU or create a Serverless endpoint.
Provider mutation begins only after a deployment is submitted. The key file is mounted read-only;
the entrypoint configures the RunPod client and passes the key only to its runtime child processes
so Serverless API calls work without declaring the secret value in Compose environment metadata.

The production image still includes the executables required by the optional SkyPilot execution
path. The normal RunPod overlay executes InferCrane directly with no SkyPilot subprocess. An
operator that enables SkyPilot must provide `INFERCRANE_SKYPILOT_PROVIDERS_JSON`; the entrypoint
then supervises its foreground API server and exits if that required subprocess stops.

- `INFERCRANE_INSTANCE_ID`: stable and unique per control-plane replica.
- `INFERCRANE_DATABASE_MAX_OPEN` and `INFERCRANE_DATABASE_MAX_IDLE`: size these with the total
  replica count below PostgreSQL's connection budget or place PgBouncer in transaction mode.
- `INFERCRANE_REQUEST_RETENTION_HOURS`: bounds high-volume request-accounting storage; the
  default is 24 hours and cleanup runs in small batches.

Startup applies embedded migrations transactionally under a PostgreSQL advisory lock. The ledger
records migration SHA-256 checksums and startup rejects modified, gapped, or newer unknown histories.
Back up the database before deploying a release that contains a new migration. Roll forward after a
migration; do not run mixed application versions unless the release notes explicitly allow it. See
[Upgrade and compatibility](/upgrade).

Health and telemetry endpoints:

- `/livez`: process liveness; it does not depend on downstream services.
- `/readyz`: PostgreSQL connectivity with a bounded timeout.
- `/metrics`: Prometheus-format gateway request, failure, active request, byte, duration histogram,
  and operation claim, completion, failure, retry, and cancellation counters. It needs no
  credential and names no deployment, endpoint, or workspace.
- `/api/v1/metrics`: one workspace's Release Guard verdicts, rollbacks, canary traffic shares, and
  optimization results, for an API key with read permission. See
  [Grafana and Prometheus](/integrations/grafana).

Import the baseline rules at `deploy/prometheus-rules.yaml` from the repository, then tune thresholds
from real model latency and traffic. The dashboard is `deploy/grafana/infercrane-dashboard.json`. Follow the [compatibility policy](compatibility.md) and perform
the [backup/restore drill](runbooks/backup-restore.md) for every release containing migrations.

Use a disruption budget, topology spread constraints, anti-affinity across failure domains, and
at least two replicas. Termination grace must exceed `INFERCRANE_SHUTDOWN_TIMEOUT_SECONDS` so
streaming requests and buffered request accounting can drain. Do not configure an HTTP server
write timeout: it would terminate legitimate long-running streaming inference responses.

Each replica publishes its live binary and protocol interval. Use
`infercrane system instances --output json` before and during a rolling upgrade. Membership does not
elect a leader: durable operation claims are independently fenced in PostgreSQL. Configure CLI mTLS
with `INFERCRANE_CLIENT_TLS_CA_FILE`, `INFERCRANE_CLIENT_TLS_CERT_FILE`, and
`INFERCRANE_CLIENT_TLS_KEY_FILE`; Python SDK callers can pass `ca_file`, `cert_file`, and `key_file`.
Put private DNS, firewalls, and workload identity at the deployment boundary; TLS does not replace
network policy.

The production image includes InferCrane, the pinned upstream vLLM Router, the pinned SkyPilot
RunPod client, AWS CLI v2, and `kubectl`. Including provider clients does not select or configure a
provider. Development
workers and the simple development router exist only in the `development` image target and are
not performance or reliability substitutes for vLLM and vLLM Router.

Before rollout, qualify the exact PostgreSQL, vLLM, vLLM Router, model, GPU, and provider versions
with sustained load, streaming cancellation, worker loss, database failover, pod termination,
and soak tests. Capacity limits must be based on those measurements rather than defaults.

The control-plane API accepts the bootstrap bearer secret or hashed tenant-scoped credentials:

- `GET /api/v1/operations/{id}`
- `POST /api/v1/operations/{id}/cancel`
- `POST /api/v1/deployments/apply`
- `POST /api/v1/deployments`
- `DELETE /api/v1/deployments/{name}`
- `GET /api/v1/deployments`
- `GET|POST /api/v1/targets`
- `GET /api/v1/orphans`
- `GET /api/v1/audit-events`
- `PUT /api/v1/tenant/quota`
- principal creation, rotation, and revocation endpoints

Do not expose it publicly without TLS and network policy. Store the bootstrap key as a restricted
break-glass credential and use scoped principals for normal automation. Request-rate quotas are
reserved transactionally per UTC minute and consumed from instance-local leases, keeping PostgreSQL
off the inference request path. A configured zero limit blocks requests; a missing tenant quota is
unlimited. Policy refresh is eventually visible within one second and lease prefetch fails closed.
A decrease cannot revoke leases already consumed or issued to another gateway, so the lower
aggregate ceiling is fully effective at the next UTC-minute boundary; setting zero is observed as
an immediate local deny after refresh.
