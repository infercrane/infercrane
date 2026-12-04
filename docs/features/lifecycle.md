---
title: Deployment lifecycle
description: How durable operations survive disconnects, retries, restarts, updates, and deletion.
---

import SafeRetry from "/snippets/safe-retry.mdx";

# Deployment lifecycle

<SafeRetry />

Create and apply requests are validated and persisted before external provisioning begins. A leased worker resumes incomplete steps after a control-plane restart. Each replica intent has one deterministic provider identity, so replay adopts the same resource rather than submitting another.

Readiness requires the provisioned runtime to serve the expected model. Updates create immutable candidates, Release Guard records a deterministic decision, promotion switches routing generations atomically, and old capacity drains before termination. A bad candidate never replaces the active revision.

A production endpoint combines this lifecycle with stable endpoint identity, admission, distributed
tenant quotas, and qualified autoscaling. Follow the self-contained,
[version-controlled production service recipe](/runbooks/production-service) for those commands,
their safe order, isolated bad-candidate testing, and the mandatory real-provider gate. Test
failures against isolated candidate/staging traffic; the active route does not become a safe test
target merely because its lifecycle is durable.

## Recover a failed worker or replace a deployment

InferCrane has no imperative `restart` command. If an owned provider resource disappears, the
reconciler uses the persisted replica intent and provider identity to observe, adopt, or recreate it;
closing the CLI is not a reason to submit another deployment. Follow the same durable work:

```bash
infercrane status coder-production
infercrane events coder-production
infercrane inspect coder-production --output json
infercrane operation watch OPERATION_ID --wait-timeout 15m
```

If the desired serving configuration itself must change, create an immutable replacement through a
version-controlled DeploymentSpec:

```bash
infercrane plan deployment-recovery.yaml
infercrane apply deployment-recovery.yaml \
  --idempotency-key coder-recovery-v1 \
  --wait
infercrane rollout inspect coder-production
```

The active revision remains routed until the candidate passes readiness and Release Guard. After the
operation converges, verify the stable data path and inspect the exact request attribution:

```bash
infercrane request coder-production --message "recovery probe"
infercrane request inspect REQUEST_ID --output json
infercrane observe coder-production
```

Use the `X-Request-Id` response header as `REQUEST_ID`. Provider-native systems may not expose a
physical replica identity; the inspection leaves that field unavailable instead of guessing.

### Decide whether provider drift is recoverable

Compare the persisted provider identity, intent digest, ownership tags, revision, and replica
ordinal from `inspect` with a read-only provider inventory before allowing reconciliation:

| Provider observation | Safe decision |
| --- | --- |
| Exact identity and configuration match | Let the existing durable operation adopt and continue. |
| Resource is missing and provider inventory is complete | Let the original replica intent recreate it; do not submit a new deployment. |
| Resource exists but mutable health/readiness changed | Keep the identity, preserve events, and let reconciliation recover or surface a terminal runtime failure. |
| Name matches but intent digest, ownership, revision, or ordinal differs | Pause mutation. Do not adopt, recreate, or delete; resolve ownership manually. |
| Resource was deleted outside InferCrane while delete/create is active | Pause until persisted desired state and provider absence are both established; never guess which operation won. |
| Inventory is stale, incomplete, unauthorized, or returns an unknown state | Manual intervention required. Preserve PostgreSQL and retry read-only observation; no create or cleanup. |

An empty `infercrane orphans` result is not enough when provider credentials cannot see the full
account or namespace. Manual intervention ends only when one authoritative provider identity can be
matched to one durable replica intent - or absence is proven by the owning provider boundary.

Delete first withdraws desired routing, then drains and removes external resources. Restarting midway resumes cleanup. Completion requires provider absence, removed targets and replicas, and a deployment tombstone. Operators should still verify provider inventory after paid acceptance tests.

Cancelling a deployment's first deploy while it runs uses the same cleanup. It removes any capacity
the deploy started and finishes with the same tombstone, so the name is released exactly as after a
delete. A deploy cancelled before any work started leaves the deployment in place; delete it to
release the name.

## Delete without losing recovery state

Preview the exact effect before mutation. Confirm explicitly, give the request a stable retry key,
and wait for the durable provider cleanup operation:

```bash
infercrane inspect coder-production --output json
infercrane rollout inspect coder-production --output json
infercrane endpoints --output json
infercrane delete coder-production --plan

# Stop here and review dependencies before confirmation.

infercrane delete coder-production \
  --yes \
  --wait \
  --idempotency-key delete-coder-production-v1
```

Before `--yes`, verify the plan names only the intended deployment, revisions, targets, replicas,
and provider identities. Inspect every endpoint binding that references the deployment and decide
whether it needs a replacement plan. Confirm ownership mode: observe-only and traffic-managed
adoptions do not grant lifecycle deletion of the upstream; lifecycle-managed capacity must have
matching durable provider ownership. Also check external fallback, async jobs, active streams, and
retained release evidence required by your policy. InferCrane will not guess how an application
should replace a deleted endpoint dependency.

The endpoint InferCrane created for the deployment (its own name, or the `endpoint_name` it
published) is deleted together with the deployment, because nothing else can serve it. If you bound
another backend to that endpoint, InferCrane keeps it and leaves the replacement plan to you.
Endpoints you created and bound yourself are never deleted with a deployment.

If the terminal disconnects, do not submit a new intent with a new key. Reattach with the operation
ID returned by `delete`, or inspect the persisted deployment events. After completion, verify both
InferCrane state and the provider boundary:

```bash
infercrane deployments --output json
infercrane orphans --output json
```

The deployment must be absent from the first result and no run-owned orphan may appear in the
second. For a paid or real-cluster operation, independently inspect the provider inventory too.
Provider deletion is not proven solely by a missing database row. Never erase PostgreSQL or use
`--keep-resources` while cleanup is unresolved unless you intentionally accept external ownership.

### Delete a deploy that never finished

A delete does not wait for an unfinished deploy, such as one whose server never becomes ready. It
cancels the deploy operation in the same transaction that queues the deletion, and the deletion's
cleanup removes what the deploy started. The cancellation is recorded as `operation cancel` records
it: the operation ends `cancelled`, and the audit log has an `operation.cancel` entry. The delete
response names it in `cancelled_operation`.

A delete is still refused, with nothing changed, in two cases. The error (`unresolved_operation`,
HTTP 409) names the operation:

- A worker is running the deploy at that moment. Deleting then could race the provider calls it is
  making. Delete again when it waits between attempts, usually within a minute.
- The unfinished operation is not a deploy, for example a scale or a rollout. It changes a
  deployment that may be serving traffic, so InferCrane leaves it to you: wait for it, or cancel it
  with `infercrane operation cancel ID`, then delete.

The cleanup of an InferCrane Cloud deployment at the end of its prepaid runtime follows the same rule:
it cancels an unfinished deploy no worker holds and deletes the deployment, and otherwise tries again
on its next pass. See [managed deployments](/architecture/managed-deployments).

### Retry a delete that failed

A delete withdraws the deployment from routing before its cleanup runs. If that cleanup then fails or
is cancelled, the deployment no longer appears in `infercrane deployments`, but its records stay
until a delete finishes. Run `infercrane delete NAME --yes` again: InferCrane queues the same cleanup
again (`retried_stalled_delete: true` in the response) instead of answering `not_found`.

### Delete a deployment on a provider this control plane cannot reach

Each replica is deleted through the replica backend registered for its provider. A deployment
created by another build or configuration of InferCrane can name a provider that has no backend
here. Its delete then fails with `provider_backend_unavailable`, and the message says that nothing at
the provider was touched.

Delete first; forget only after that delete has failed. `--forget-unreachable` acts only on a
deployment whose delete already failed or was cancelled. It never touches a live deployment: the
name may by then belong to a new deployment that reuses it, and a normal delete would remove that
deployment's compute. A live name is refused with `forget_requires_stalled_delete` (HTTP 409) and
nothing is changed.

```bash
# 1. A normal delete. It fails with provider_backend_unavailable for such a deployment.
infercrane delete mistral-7b-instruct-production --yes --wait

# 2. Only then, remove it from InferCrane's records.
infercrane delete mistral-7b-instruct-production --plan --forget-unreachable
infercrane delete mistral-7b-instruct-production --yes --wait --forget-unreachable
```

For each replica whose provider has no backend here, InferCrane removes its record without any
provider call. Nothing at that provider is touched, so a server or cluster it started may still be
running and billing there. The command lists those replicas with their provider resource IDs, and
the operation result lists them under `records_only`. Check the provider and delete what is left
there yourself. Replicas on a provider that does have a backend here are still deleted at the
provider and verified absent. The API form is `DELETE /api/v1/deployments/{name}?forget_unreachable=true`.

The list survives retries: if the delete waits on another provider or its worker restarts, the
finished operation still lists every replica it removed from the records only. Two cases are
refused, with nothing changed: a replica with no recorded provider (created before InferCrane
recorded provider identity), because it may be on a provider registered here
(`provider_backend_ambiguous`); and a serverless deployment, whose cleanup always runs through its
serverless backend (HTTP 400).

## Deploy a deleted name again

Once a delete, or the cleanup after a cancelled first deploy, has finished, the same name can be
deployed again. The new deployment gets a new ID, a new endpoint, and, for a managed deployment, a
new prepaid hold. The deleted deployment keeps its events, revisions, evidence, and settled hold
under its old ID, so history from the two deployments is never mixed. Lookups by name, such as the
deployment page, its benchmarks, and its quality evidence, show only the live deployment. An
optimization report reads its candidates' evidence by record ID, so it still shows results measured
on candidate deployments that cleanup deleted.

A name stays taken while its deletion is still running. Submitting it again returns a conflict that
says the deletion is in progress; wait for the delete operation to finish. A name is also taken while
another live endpoint uses it, for example one you created yourself or one InferCrane kept because
you bound another backend to it. Delete that endpoint or choose another deployment name.
