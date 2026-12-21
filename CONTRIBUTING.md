# Contributing to InferCrane

InferCrane has one maintainer, and outside contributions are welcome: a fix to the documentation, an
error message that names the next step, a test, an example, or a larger piece such as an engine or
provider adapter. [docs/vision.mdx](docs/vision.mdx) says where the project is going.

Read [docs/index.mdx](docs/index.mdx), [docs/compatibility.md](docs/compatibility.md), and the
feature documentation for the area you change. Implementation and tests are authoritative when prose
and behavior disagree.

## Your first pull request

### What you need

| To do this | You need |
|---|---|
| Build the CLI and run Go tests | Go 1.21 or newer. `go.mod` pins the exact version, and Go downloads it on first use. With asdf, `asdf install` reads `.tool-versions` |
| Check documentation changes | Node.js 20 or newer |
| Run `make dev-check` | The above, plus `jq`, Python 3.10 or newer, and Docker with Compose v2 |
| Run `make dev-check-full` | The above, plus a running Docker daemon and free disk for the images it builds |

No GPU, cloud account or InferCrane sign-in is needed to build, test or run the
[local tour](README.md#try-it).

### Build it and run one test

Fork the repository on GitHub, then:

```bash
git clone https://github.com/YOUR_GITHUB_USER/infercrane.git
cd infercrane
go build ./cmd/infercrane
./infercrane version
go test -race -count=1 ./internal/router
```

Run a single test by name with `-run`:

```bash
go test -race -count=1 -run TestCommandUsesUpstreamPolicyAndSingleAttempt ./internal/router
```

On 30 November 2026, on an Apple-silicon laptop with empty Go caches, the module and toolchain
download took 23 seconds, the build 24 seconds and the first test of a package 13 seconds. A repeat
of the same test took 2 seconds.

### Run the check that fits your change

Run `make help` to see common contributor targets and which targets may bill a cloud account.

| You changed | Run |
|---|---|
| Go code in one package | `go test -race -count=1 ./internal/PACKAGE`, then `gofmt -l cmd internal tools` (it must print nothing) and `go vet ./...` |
| A page under `docs/` | `npm --prefix docs ci` once, then `make docs-check` |
| The control API | `make generate-api`, and commit the regenerated files. Never edit them by hand |
| A provider adapter | `make test-provider-contracts` |
| Several packages, a migration or the gateway | `make dev-check`, then `make dev-check-full` |

For a small change, the focused test is enough before you open the pull request. CI runs the whole
gate on every pull request, which takes about 17 minutes. On your first pull request from a fork,
GitHub waits for a maintainer to approve the workflow run before it starts.

`make hygiene-check` names any file the repository refuses, such as `AGENTS.md`, `CLAUDE.md`,
`docs/adr`, `docs/roadmap`, `docs/workplans` and editor backup files.

### Sign off every commit

Every commit needs a `Signed-off-by` line, and CI rejects a pull request without one. The line is
your statement that you wrote the change, or have the right to submit it, under the project's
licence. That statement is the [Developer Certificate of Origin](https://developercertificate.org/),
a short text you can read in a minute. It is not a contributor licence agreement, and you keep your
copyright. `git commit -s` adds the line from your Git `user.name` and `user.email`:

```bash
git config user.name "Your Name"
git config user.email "you@example.com"
git commit -s -m "docs: fix the broken benchmarking link"
```

CI compares the line with the commit's author, so the name and email must be the same in both. If
you forgot, `git commit --amend --signoff` fixes the last commit and `git rebase --signoff
origin/main` fixes every commit on your branch; then push with `git push --force-with-lease`. Edits
made in GitHub's web editor are signed off for you.

### What happens next

I aim to give a first answer on an issue or a pull request within three working days. If a week
passes with no answer, comment on it again: a reminder is welcome. Ask questions in
[Discussions](https://github.com/infercrane/infercrane/discussions), under Q&A.

Before you write code for a control API change, a database migration, a new dependency or a new
provider or engine adapter, open an issue or a discussion first. Those touch the
[system invariants](docs/architecture/invariants.md), and agreeing on the shape first saves you a
rewrite.

Public pages follow [docs/STYLE_GUIDE.md](docs/STYLE_GUIDE.md). A performance, availability or
price statement needs a measurement behind it; what was not measured is written as unknown.

## Engineering contract

InferCrane is a production-oriented Go control plane and OpenAI-compatible gateway. PostgreSQL is
the source of truth for control-plane state, but the inference request path must never query it.
Each gateway owns its loopback router processes, streaming responses have no server write timeout,
schema migrations are forward-only and immutable after release, and production secrets never have
defaults or enter provider metadata. Development fakes remain under `internal/testtools` and are
excluded from production images.

Behavior changes require tests and relevant feature documentation. Architecture, security,
storage, and dependency changes must update the authoritative architecture, security, ownership,
or integration page in the same pull request. Remove replaced code in the same change and validate
new configuration before review.

## Development

```bash
asdf install
go mod download
make dev-check
```

Use a focused `go test` for the seconds-scale loop. `make dev-check` runs the whole repository
verifier (formatting, hygiene, generated-code checks, every Go test with the race detector, and the
SDK checks); the same verifier takes about ten minutes on a GitHub runner. Before opening or
updating a pull request that changes behavior across packages, run `make dev-check-full` to
exercise the isolated Docker stack, failure recovery, production configuration, and
documentation. Logs are retained under `.infercrane/dev-check/`. Each run removes
the containers, volumes, networks and images it created when it ends, on success, failure or
interrupt, keeps pulled images and the build cache, and fails if anything named after the run is left.
Further signals are ignored while it cleans up, so a Docker daemon that hangs then can be stopped
only with Ctrl-\ or `kill -9`.

Provider adapters must pass `make test-provider-contracts`. Real-cloud tests are explicit paid
qualification, not part of ordinary development, and no contributor is asked to run them.
Release maintainers use `make qualify-local` for machine-readable package proof and `make
qualify-rc` only on a clean frozen commit with explicit paid-resource authorization.

PostgreSQL-backed tests run when `INFERCRANE_TEST_DATABASE_URL` is set. `docker compose up -d
postgres` starts development PostgreSQL, but it is intentionally not exposed on a host port; CI
provides an isolated test service. Locally, `make test-store-local` runs the store tests against a
throwaway PostgreSQL that it removes with its volume afterwards; pass `STORE_TEST_ARGS='-race
-count=1 -run TestName ./internal/store'` to run some of them. Remove a PostgreSQL container you
start by hand with `docker rm -f -v`: without `-v` its data stays behind as an anonymous volume.

## Release maintainers

These steps are for InferCrane maintainers. Nobody needs them to run or operate a control plane,
so they live here and not in the published documentation.

Validate packaging metadata without publishing with `make release-check`. With `syft` installed,
`make release-artifacts RELEASE_TAG=v2.4.0` creates and verifies four exact-version archives,
checksums, archive SBOMs, and a generated Homebrew formula under `dist/`. It pushes no tag, image,
package, or release. Publication follows the [publication runbook](.release/publication-runbook.md).

Qualify one pinned AWS model family at a time without rerunning unrelated runtime paths:

```console
scripts/aws-performance-qualification.sh mistral --approve-paid-resources
scripts/aws-performance-qualification.sh deepseek --approve-paid-resources
scripts/aws-performance-qualification.sh granite --approve-paid-resources
```

Each run uses the same seven-profile matrix, the fixed-workload concurrency sweep, and an
independent zero-resource inventory. These are paid, commit-bound qualification commands, not
normal developer tests and not permission to publish a cross-model performance claim.

Treat every page under `docs/` as published, whether or not it is in the navigation. Keep supplier
cost, margins, and other InferCrane unit economics, launch-decision memos, PoC reports, and
maintainer-only steps out of `docs/`. A campaign's decision record or test report belongs beside
its tool under `tools/`.

## Pull requests

Keep changes cohesive and explain the operational consequences. A pull request is complete when:

- Behavior is covered by race-enabled tests.
- `make verify` passes. CI runs it on every pull request.
- CI dead-code and vulnerability analysis passes; reported code is reviewed before removal.
- Relevant feature documentation is updated.
- Architecture, security, ownership, and integration documentation reflects the resulting design.
- Migrations are forward-only, immutable after merge, and safe for rolling deployment.
- New dependencies have a clear purpose, compatible license, and security review.
- Removed behavior has no remaining references, configuration, documentation, or deployment assets.
- Every commit includes a `Signed-off-by` line certifying the
  [Developer Certificate of Origin](https://developercertificate.org/).

Generated artifacts are review aids, not substitutes for understanding the implementation.

Sign commits with `git commit -s` ([how the sign-off works](#sign-off-every-commit)).

By contributing, you agree that your contribution is licensed under the repository's Apache
License 2.0, including its contribution and patent terms.
