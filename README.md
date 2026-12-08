<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/infercrane-logo-dark.svg">
    <img alt="InferCrane" src="docs/assets/infercrane-logo-light.svg" width="420">
  </picture>
</p>

<p align="center">
  <strong>Same model. Less compute. Proven on your own traffic.</strong>
</p>

<p align="center">
  Open-source platform for running open-weight models on GPUs you control: serve them with less
  compute, and prove every change on your own traffic before your users see it.
</p>

<p align="center">
  <a href="LICENSE"><img alt="License: Apache-2.0" src="https://img.shields.io/badge/license-Apache--2.0-111111.svg"></a>
  <a href="https://github.com/infercrane/infercrane/releases/latest"><img alt="Latest release" src="https://img.shields.io/github/v/release/infercrane/infercrane?color=235ee7"></a>
  <a href="https://github.com/infercrane/infercrane/actions/workflows/quality.yml"><img alt="Quality checks" src="https://github.com/infercrane/infercrane/actions/workflows/quality.yml/badge.svg?branch=main"></a>
  <a href="https://docs.infercrane.com"><img alt="Documentation" src="https://img.shields.io/badge/docs-infercrane.com-235ee7.svg"></a>
  <a href="https://discord.gg/JQcgr4mPwg"><img alt="Chat on Discord" src="https://img.shields.io/badge/chat-Discord-5865f2.svg?logo=discord&logoColor=white"></a>
  <a href="https://github.com/infercrane/infercrane/stargazers"><img alt="GitHub stars" src="https://img.shields.io/github/stars/infercrane/infercrane?style=social"></a>
</p>

<p align="center">
  <a href="#quickstart"><strong>Quickstart</strong></a>
  · <a href="https://docs.infercrane.com">Docs</a>
  · <a href="https://discord.gg/JQcgr4mPwg">Discord</a>
  · <a href="https://github.com/infercrane/infercrane/discussions/335">Roadmap</a>
  · <a href="docs/vision.mdx">Vision</a>
  · <a href="#contributing">Contributing</a>
</p>

<p align="center">
  <img alt="The InferCrane dashboard: First steps on Home, a starting setup from a described workload, the model picker and the Workbench (demo workspace)" src="docs/images/product/dashboard.gif" width="960">
  <br>
  <sub>The hosted dashboard (private beta), in a demo workspace. The control plane, CLI and SDKs in this repository are open source.</sub>
</p>

## Why InferCrane

Open-weight models are good enough for a lot of real work. Running one well is still hard: which
model, which GPU, which engine settings, and how do you know a change that made it faster didn't
make the answers worse?

- **Open models you own.** Deploy vLLM, SGLang or your own image on Kubernetes, AWS, RunPod or
  your own machines, behind one OpenAI-compatible endpoint. Or connect a server you already run.
- **Less compute for the same model.** Engine settings, the model's own speculation, and FP8
  weights and KV cache, proposed for the bottleneck InferCrane measured on your setup.
- **Proof, not a benchmark.** Each change runs on its own server beside a copy of your current
  one, is confirmed again on fresh servers, and has its answers checked. A precision change also
  gets a token-level check: both servers read the same text, and the KL divergence of their
  next-token distributions is measured
  ([how](https://docs.infercrane.com/features/semantic-quality#divergence-of-a-precision-change)).
  A change that is faster but makes answers worse is refused.
- **Safe rollouts.** The new setup takes traffic with your current server as the fallback, and
  traffic switches back automatically if a regression shows up.
- **Open source.** The control plane, CLI, SDKs and Terraform provider are Apache-2.0, written in
  Go. It runs your engine as it is; it doesn't replace it.

The aim is for InferCrane to become an open-source lab for open-weight models: one place, in
public, where anyone can start a model, try ways to make it cheaper to run, from engine flags down
to GPU kernels, and see each one tested on real traffic before it ships. Read the
[vision](docs/vision.mdx).

## Quickstart

### Try it locally: no account, no GPU

```bash
git clone https://github.com/infercrane/infercrane.git
cd infercrane
make demo
```

<p align="center">
  <img alt="make demo in a terminal: a request through the local control plane, then Release Guard rejecting an unready candidate while the active revision stays" src="docs/images/product/cli-local-tour.gif" width="860">
</p>

The tour starts a local control plane with a fake engine, sends a request through it, has Release
Guard refuse an unready candidate, checks that production traffic didn't move, and removes
everything. It needs Docker with Compose v2, Python 3, curl and jq, and it proves the control
plane's behaviour, not GPU speed or model quality. The first run builds the images locally: about
5 minutes on a 2021 MacBook Pro that already had the base images. After that, the tour takes 18
seconds.

Plan a model for your own workload on the same local stack, still with no account:

```bash
docker compose up --build -d
docker compose exec infercrane infercrane start
docker compose down
```

`start` answers with starting setups for chat traffic, each with its source, memory fit, license
and engine command. With no cloud connected, prices read `unknown` and nothing can be deployed from
the answer.

### Hosted service (private beta)

[Request access](https://console.infercrane.com/request-access). Once your request is approved:

```bash
brew install infercrane/tap/infercrane
infercrane login
infercrane start
```

Set your own workload with `--peak`, `--input-tokens`, `--output-tokens` and `--budget`
([Start from your workload](docs/start.mdx)). Planning starts no machine and reserves no capacity.
In a browser, use [console.infercrane.com](https://console.infercrane.com).

## What you can do

| Job | Works today | Planned |
|---|---|---|
| **[Start](docs/start.mdx)**: run an open model in your own cloud | Describe your workload, latency target and budget with `infercrane start` and get a starting setup that names the source of every number; deploy vLLM, SGLang or your own image on Kubernetes, AWS, RunPod or GCP (self-hosted control plane) behind one OpenAI-compatible endpoint; or connect a server you already run | |
| **[Optimize](docs/features/optimization.mdx)**: serve it with less compute | Engine settings, the model's own speculation, and FP8 weights and KV cache, proposed for your measured bottleneck | Drafts trained on your traffic and load-adaptive speculation (lab-proven); tuned MoE kernels (in testing) |
| **[Prove](docs/features/proof-report.mdx)**: show a change holds before it ships | Each setup on its own server beside a copy of your current one, a gain measured again on fresh servers, answers checked on your eval set, refusals recorded, and a signed Proof Report | |
| **[Operate](docs/features/release-guard.md)**: change it safely | Rollout with your current server as the fallback and automatic rollback, a proof gate on pull requests, re-checks with Stay optimized, and [upgrade Proofs](docs/features/upgrade-proof.mdx) for a new engine release or another model | |
| **[Own](docs/features/migration.mdx)**: keep the model, data and evals yours | Leave a closed API with a migration Proof and a 5% canary, or check a smaller open model against the one you serve; build [eval sets from your own traffic](docs/features/evals-from-your-traffic.mdx) or bring your own, and fine-tuned weights; keep prompts in your cluster with the agent | Automatic right-sizing proposals, and a named offline mode ([what works offline today](docs/offline.mdx)) |

InferCrane runs [vLLM](https://github.com/vllm-project/vllm) and
[SGLang](https://github.com/sgl-project/sglang) as they are, drives load with
[AIPerf](https://github.com/ai-dynamo/aiperf), and sits beside
[NVIDIA Dynamo](docs/integrations/dynamo.mdx), [AIBrix](docs/integrations/aibrix.mdx) and
[llm-d](docs/integrations/llm-d.mdx).

## How a change is proven

1. **Measured against your current setup.** Each setup runs on its own server under the same
   traffic, in the same time window, beside a copy of your current setup, so the run knows its own
   noise instead of assuming it.
2. **Again on fresh servers.** A gain counts only when it holds on machines that didn't produce it.
3. **Answers checked.** A setup that changes answers must hold within 1 point on a graded task set,
   or it is refused, however fast it is.
4. **Rolled out with a fallback.** The new setup takes traffic first, your current server stays up as
   the fallback, and traffic switches back automatically if Release Guard sees a regression.

A result the evidence doesn't show is reported as "not shown", never as a win. See
[how a run measures and confirms a gain](docs/features/optimization.mdx) and
[how answers are checked](docs/features/semantic-quality.mdx).

### Results, with receipts

Every result links to its receipt: the rules written before the run, the machines, and every
server's results. Some changes were refused. FP8 weights with an FP8 KV cache served 62% to 159%
more output than vLLM's defaults on an NVIDIA L4, but lost 1.1 points on 1,000 graded tasks, so
the run refused it
([receipt](docs/testing/qwen3-8b-fp8-l4-confirmation-2026-11-26.md)).

<details>
<summary><strong>Every result so far, with what it does and doesn't cover</strong></summary>

| Result | Measured on | Status |
|---|---|---|
| A speculation draft trained on public chat prompts (OpenAssistant) served **54% more output** at one request at a time and **13% more** at 32 at once on held-out prompts of the same dataset, with answers held within 1 point. The published community draft served 41% and 6% more. ([receipt](docs/features/trained-drafts.mdx)) | Qwen3-8B with FP8 weights on one NVIDIA H100, confirmed on a second H100; vLLM 0.34.0; 26 Nov 2026 | Lab-proven, coming to InferCrane. The trainer image and prompt capture aren't built yet |
| On an NVIDIA L4 at 32 requests at once, both drafts were **slower** than no speculation (−3% and −7%), on both machines for the trained draft, so speculation stays off there. ([receipt](docs/features/trained-drafts.mdx)) | Qwen3-8B FP8 on one L4; the trained draft again on a second L4 (−2.7%); vLLM 0.34.0 | Measured. This is why every result is per GPU and per load |
| The model publisher's documented speculation setting served **32.1% more output** than its plain command at 32 requests at once, and **33.1% more** on two fresh servers. A copy of the current setup measured −0.1% and was rejected as no measurable difference. p95 time to first token was 31.4% worse on the fresh servers. ([receipt](docs/testing/qwen38-27b-fp8-h100-campaign-2026-11-23.md)) | Qwen3.8-27B FP8, one NVIDIA H100 per setup, short real-text chat; 23 Nov 2026 | Measured by the product's judge; proposed, not activated |
| FP8 weights with an FP8 KV cache served **62% to 159% more output** than vLLM's defaults, but scored 85.07% against 86.17% on 1,000 graded tasks (−1.10 points, interval −2.20 to −0.002), so the change was **refused**. ([receipt](docs/testing/qwen3-8b-fp8-l4-confirmation-2026-11-26.md); published FP8 checkpoints: [receipt](docs/testing/qwen3-8b-fp8-checkpoints-l4-2026-11-26.md)) | Qwen3-8B on NVIDIA L4, three fresh servers per setup; vLLM 0.34.0; 26 Nov 2026 | Refused by the run's rules, written before it started; InferCrane's 1-point rule reads it the same way |
| Qwen3-4B passed the migration Proof against Qwen3-8B on 500 GSM8K items. Answer quality only: speed and cost were not compared. ([receipt](docs/testing/qwen3-8b-to-4b-migration-l4-2026-11-29.md)) | Qwen3-8B and Qwen3-4B on NVIDIA L4, one server each; vLLM 0.34.0; 29 Nov 2026 | Passed under the run's rules, written before it started; one task set |
| A September screen of one speculation setting, on synthetic prompts that repeat one sentence, is withdrawn. Re-run on real text with three fresh servers per setup, the same change ranged from 22% slower to 68% faster, and the publisher's documented setup was faster than September's in every case. ([receipt](docs/testing/qwen38-27b-fp8-h200-rerun-2026-11-23.md)) | Qwen3.8-27B FP8 on NVIDIA H200; vLLM 0.34.0 and SGLang 0.5.20; 23 Nov 2026 | **Withdrawn** and re-measured |

What the trained-draft result does and doesn't cover:
- Each speedup is the smaller of two H100s' measurements, each beyond a measured noise floor under
  2.5%. The comparison with the published draft (`RedHatAI/Qwen3-8B-speculator.eagle3`) was measured
  on the first H100 only.
- Answers: 85.5% correct without speculation and 86.4% with the trained draft on 500 GSM8K and MMLU
  items, three servers per setup (95% interval of the difference −0.2 to +2.1 points). Greedy text
  differs even without speculation on this GPU, so exact text isn't the test; the task score is.
- One model, one GPU type, answers up to 256 tokens, 3 draft tokens. The prompts are OpenAssistant
  chat (thinking off) standing in for a customer's traffic: trained on its training split, measured
  on its held-out split. Other models, GPUs and kinds of traffic weren't measured.

</details>

## How it fits

```text
Applications and agents
          │  OpenAI-compatible endpoint
          ▼
InferCrane: endpoint · measure · prove · roll out · roll back
          │
          ├── deploys vLLM, SGLang or your own image
          ├── or observes and serves the servers you already run (agent, outbound only)
          └── or sits beside AIBrix, llm-d or Dynamo
          ▼
Kubernetes · AWS · GCP · RunPod · your own machines
```

The control plane can run hosted or in your own cluster. The agent runs beside your model servers,
dials out only, and keeps prompts and answers in your network
([what leaves your cloud](docs/architecture/agent.mdx)). See the
[architecture](https://docs.infercrane.com/architecture/system) and
[system invariants](docs/architecture/invariants.md).

## Start here

| You want to… | Start here |
|---|---|
| serve a model you already run with less compute, on Kubernetes | [Install on your GPU cluster](docs/integrations/kubernetes-install.mdx) |
| start from your workload and budget, never having served an open model | [Start from your workload](docs/start.mdx) |
| run an open model in your own cloud | [Build new inference](docs/showcase/build-inference.mdx) |
| leave a closed API | [Migrate from a closed API](docs/features/migration.mdx) |
| check a model or setting change in CI | [Proof gate GitHub Action](docs/integrations/github-actions.mdx) |
| keep prompts and answers inside your network | [The InferCrane agent](docs/architecture/agent.mdx) |
| prove changes to AIBrix, llm-d or Dynamo | [AIBrix](docs/integrations/aibrix.mdx), [llm-d](docs/integrations/llm-d.mdx), [Dynamo](docs/integrations/dynamo.mdx) |
| run with no outside connection | [Run with no outside connection](docs/offline.mdx) |
| work in a dashboard | [console.infercrane.com](https://console.infercrane.com): [Request access (private beta)](https://console.infercrane.com/request-access) |

## Install

Install the `v2.4.0` CLI with Homebrew, or the SDKs from the release:

```bash
brew install infercrane/tap/infercrane
python3 -m venv .venv
.venv/bin/python -m pip install \
  'https://github.com/infercrane/infercrane/releases/download/v2.4.0/infercrane-2.4.0-py3-none-any.whl'
npm install '@infercrane/sdk@2.4.0'
```

Then sign in with `infercrane login` (the hosted service by default, or
`infercrane login --url https://YOUR_CONTROL_PLANE` for your own) and check with `infercrane doctor`.
The SDKs read `INFERCRANE_URL` and `INFERCRANE_API_KEY`. See [Sign in the CLI](docs/features/cli-login.mdx).

Release archives and Terraform provider binaries are on the
[`v2.4.0` release](https://github.com/infercrane/infercrane/releases/tag/v2.4.0). Other interfaces:
the control API, a [GitHub Action](docs/integrations/github-actions.mdx), a
[Terraform provider](docs/integrations/terraform.mdx), and a read-only [MCP server](docs/integrations/mcp.mdx).
`main` holds work for the next release; the hosted documentation follows `main`.

## Status

`v2.4.0` is the current stable release. Every model, engine, GPU and provider combination has its own
qualification state, and absence from the evidence means unqualified, not incompatible:

- Local race, PostgreSQL, fault-injection, Docker, Kind, KWOK, package, migration, security, and
  documentation gates are automated.
- Real-GPU evidence covers the receipts above, AWS (vLLM, SGLang, custom images), and one install on
  Amazon EKS with an NVIDIA A10G.
- AMD, Google TPU and Intel accelerators are recognized but not measured. A result never extends
  beyond the exact tuple and workload that produced it.

See [compatibility and qualification](docs/compatibility.md) and the
[feature qualification matrix](docs/testing/feature-qualification-matrix.md).

## Documentation

- [Quickstart](https://docs.infercrane.com/quickstart) and [concepts](https://docs.infercrane.com/concepts)
- [Install on your GPU cluster](docs/integrations/kubernetes-install.mdx)
- [Optimization](docs/features/optimization.mdx) and the [Proof Report](docs/features/proof-report.mdx)
- [Release Guard](docs/features/release-guard.md) and [migration from a closed API](docs/features/migration.mdx)
- [Compared with other tools](docs/compare.mdx)
- [CLI reference](docs/cli.mdx) and [production operations](docs/production.md)

Every public documentation page is also available as Markdown by appending `.md` to its URL, and
Mintlify generates [`llms.txt`](https://docs.infercrane.com/llms.txt) from the public documentation.

## Community

- **[Discord](https://discord.gg/JQcgr4mPwg)**: questions, what you're running, and what you'd like
  InferCrane to try next.
- **[Discussions](https://github.com/infercrane/infercrane/discussions)** and the
  **[roadmap](https://github.com/infercrane/infercrane/discussions/335)**: every roadmap item has a
  status, and anyone can comment on it.
- **[Vision](docs/vision.mdx)**: what InferCrane is for, where it is going, and what it will not do.

If InferCrane is useful to you, starring the repository helps other people find it.

## Contributing

InferCrane has one maintainer, and outside contributions are welcome. A first build needs only Go
and takes about a minute:

```bash
go build ./cmd/infercrane
go test -race -count=1 ./internal/router
```

Good places to start:

- Issues labelled
  [good first issue](https://github.com/infercrane/infercrane/issues?q=is%3Aopen+label%3A%22good+first+issue%22),
  sized for a first change.
- [Your first pull request](CONTRIBUTING.md#your-first-pull-request): the tools, the one check to
  run for your change, and the sign-off every commit needs (`git commit -s`).
- Try the local tour or `infercrane start` and open an issue for anything that confused you.

The aim is a first answer on every issue and pull request within three working days. Changes include tests and
the documentation they affect, and everyone follows the [Code of Conduct](CODE_OF_CONDUCT.md).

## Security and support

Never disclose credentials, prompts, model responses, private endpoints, or suspected
vulnerabilities in a public issue. Use the private reporting process in [SECURITY.md](SECURITY.md).
Questions and reproducible defects follow [SUPPORT.md](SUPPORT.md).

## License

InferCrane Community is available under the [Apache License 2.0](LICENSE). Hosted and enterprise products
are separate distributions and are not licensed by this repository. Release archives also include
[third-party notices](THIRD_PARTY_NOTICES.md) and a release-specific SPDX SBOM. The InferCrane name
and crane logo remain subject to the [trademark policy](TRADEMARKS.md).
