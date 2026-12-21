GORELEASER_VERSION := v2.12.7
GORELEASER ?= go run github.com/goreleaser/goreleaser/v2@$(GORELEASER_VERSION)
RELEASE_CANDIDATE_TAG ?= $(shell jq -r '.candidate_tag' .release/version.json)

.PHONY: help build generate-api generate-api-check hygiene-check license-check test-automation test-automation-full npm-bootstrap-artifact docs-dev docs-check demo demo-connect demo-record test test-container test-stack test-failure test-ha test-backup-restore test-store test-store-local test-production-config test-provider-contracts test-optimizer-golden planner-gym test-simulated-clouds test-network-chaos test-kubernetes-manifests test-kubernetes-kind test-kubernetes-kwok test-kubernetes-versions test-fuzz test-reliability-soak test-acceptance-safety test-benchmark-matrix test-benchmark-concurrency-sweep test-aiconfigurator-upstream test-release-tag test-product test-product-qualification test-user-lifecycle acceptance-product verify audit deadcode release-check release-tag-check release-tag-candidate release-tag-stable snapshot candidate-artifacts release-artifacts acceptance-local acceptance-preflight acceptance-cleanup qualify-local qualify-product qualify-product-nightly qualify-product-status qualify-rc qualify-v1 qualify-contracts qualify-aws-performance build-aws-artifact-cache qualify-aws-artifact-cache cleanup-aws-artifact-cache delete-aws-artifact-cache plan-runpod-artifact-cache build-runpod-artifact-cache status-runpod-artifact-cache cleanup-runpod-artifact-cache delete-runpod-artifact-cache test-runpod-artifact-cache dev-check dev-check-full dev-up dev-down poc-local poc-local-up poc-local-run poc-local-resume poc-local-down poc-monitor poc-modal-up poc-modal-run poc-modal-down

build:
	go build ./cmd/infercrane

help:
	@printf '%s\n' \
		'build                   Build the InferCrane CLI' \
		'test                    Run Go tests with the race detector' \
		'dev-check               Run the repository verification gate' \
		'dev-check-full          Run the gate with Docker and full integration checks' \
		'docs-check              Check documentation and accessibility' \
		'docs-dev                Start the documentation development server' \
		'generate-api            Regenerate API and SDK files' \
		'test-provider-contracts Run provider contract tests' \
		'test-store-local        Run store tests against local PostgreSQL' \
		'hygiene-check           Check repository file hygiene' \
		'demo                    Run the local product demo' \
		'Maintainer targets qualify-* and build-*-artifact-cache may bill a cloud account.'

generate-api:
	go run ./tools/openapi-codegen

generate-api-check:
	go run ./tools/openapi-codegen -check

hygiene-check:
	./scripts/check-repository-hygiene.sh

license-check:
	./scripts/check-license-boundaries.sh

test-automation:
	./scripts/test-automation-clients.sh quick

test-automation-full:
	./scripts/test-automation-clients.sh full

npm-bootstrap-artifact:
	./scripts/build-npm-bootstrap-package.sh

docs-dev:
	cd docs && npm run dev

docs-check:
	cd docs && npm run check && npm run check:a11y

demo:
	./scripts/demo-product.sh

demo-connect:
	./scripts/demo-connect.sh

demo-record:
	./scripts/record-demo.sh

test:
	go test -race -count=1 ./...

test-container:
	docker compose --profile test build verifier
	docker compose --profile test rm -sf integration-test test-postgres
	docker compose --profile test up --build --abort-on-container-exit --exit-code-from integration-test integration-test

test-stack:
	./scripts/test-stack.sh

test-failure:
	./scripts/test-failure-recovery.sh

test-ha:
	./scripts/test-ha-control-plane.sh

test-backup-restore:
	./scripts/test-backup-restore-safety.sh
	./scripts/test-backup-restore-docker.sh

test-production-config:
	sh -n ./scripts/bootstrap-stripe-prepaid.sh
	./scripts/test-production-compose.sh
	./scripts/test-fly-config.sh
	./scripts/test-control-plane-host-contract.sh
	./scripts/test-entrypoint.sh

test-provider-contracts:
	go test -count=1 -run ProviderContract ./internal/provision

test-optimizer-golden:
	go test -race -count=1 -run 'Golden|Baseline' ./internal/optimizationevidence
	go test -race -count=1 -run 'Golden|Diagnosis' ./internal/optimizer

# The planner's first choice against measured cells. See docs/testing/optimizer-golden-suite.mdx.
planner-gym:
	go test -count=1 -run '^TestPlannerGym$$' -v ./internal/optimizer
	go run ./cmd/infercrane optimize evidence golden --file internal/optimizationevidence/testdata/golden/manifest.json
	go run ./cmd/infercrane optimize evidence golden --file internal/optimizationevidence/testdata/golden/planning.json

test-simulated-clouds:
	./scripts/test-simulated-clouds.sh

test-network-chaos:
	./scripts/test-network-chaos.sh

test-kubernetes-manifests:
	./scripts/test-kubernetes-manifests.sh

test-kubernetes-kind:
	./scripts/test-kubernetes-kind.sh

test-kubernetes-kwok:
	./scripts/test-kubernetes-kwok.sh

test-kubernetes-versions:
	./scripts/test-kubernetes-versions.sh

test-fuzz:
	./scripts/test-fuzz.sh

test-reliability-soak:
	./scripts/test-reliability-soak.sh

test-acceptance-safety:
	./scripts/test-acceptance-safety.sh

test-benchmark-matrix:
	./scripts/test-benchmark-matrix.sh

test-benchmark-concurrency-sweep:
	./scripts/test-benchmark-concurrency-sweep.sh

test-aiconfigurator-upstream:
	./scripts/test-aiconfigurator-upstream.sh

test-release-tag:
	./scripts/test-release-tag.sh

qualify-aws-performance:
	./scripts/aws-performance-qualification.sh $(MODEL) --approve-paid-resources

build-aws-artifact-cache:
	./scripts/aws-artifact-cache-build.sh build --approve-paid-resources

qualify-aws-artifact-cache:
	./scripts/aws-artifact-cache-qualification.sh $(MODEL) --approve-paid-resources

cleanup-aws-artifact-cache:
	./scripts/aws-artifact-cache-build.sh cleanup

delete-aws-artifact-cache:
	./scripts/aws-artifact-cache-build.sh delete-snapshot --approve-snapshot-deletion

plan-runpod-artifact-cache:
	./scripts/runpod-artifact-cache-build.sh plan

build-runpod-artifact-cache:
	./scripts/runpod-artifact-cache-build.sh build --approve-paid-resources

status-runpod-artifact-cache:
	./scripts/runpod-artifact-cache-build.sh status

cleanup-runpod-artifact-cache:
	./scripts/runpod-artifact-cache-build.sh cleanup

delete-runpod-artifact-cache:
	./scripts/runpod-artifact-cache-build.sh delete-volume --approve-volume-deletion

test-runpod-artifact-cache:
	./scripts/test-runpod-artifact-cache-build.sh

test-product-qualification:
	./scripts/test-product-qualification.sh

test-user-lifecycle:
	./scripts/qualify-user-lifecycle.sh run

test-store:
	test -n "$$INFERCRANE_TEST_DATABASE_URL"
	go test -race -count=1 -v ./internal/store

test-store-local:
	./scripts/test-store-local.sh $(STORE_TEST_ARGS)

verify:
	./scripts/verify-repository.sh

audit:
	go run golang.org/x/vuln/cmd/govulncheck@v1.6.0 ./...
	cd integrations/terraform && go run golang.org/x/vuln/cmd/govulncheck@v1.6.0 ./...
	npm --prefix docs audit --audit-level=moderate
	npm --prefix sdk/typescript audit --audit-level=high

deadcode:
	./scripts/check-dead-code.sh

release-check:
	$(GORELEASER) check
	ruby -c packaging/homebrew/infercrane.rb

release-tag-check:
	./scripts/release-tag.sh check

release-tag-candidate:
	./scripts/release-tag.sh candidate

release-tag-stable:
	./scripts/release-tag.sh stable

snapshot: release-check
	@command -v syft >/dev/null || { echo "syft is required to generate archive SBOMs; install it from https://github.com/anchore/syft" >&2; exit 1; }
	GORELEASER_CURRENT_TAG=$(RELEASE_CANDIDATE_TAG) $(GORELEASER) release --snapshot --clean

candidate-artifacts: release-check
	@command -v syft >/dev/null || { echo "syft is required to generate archive SBOMs; install it from https://github.com/anchore/syft" >&2; exit 1; }
	@case "$(RELEASE_CANDIDATE_TAG)" in v*-rc.*) ;; *) echo "RELEASE_CANDIDATE_TAG must be an RC tag" >&2; exit 1;; esac
	./scripts/build-release-candidate.sh $(RELEASE_CANDIDATE_TAG) $(GORELEASER_VERSION)
	./scripts/verify-release-artifacts.sh dist $(RELEASE_CANDIDATE_TAG)
	./scripts/generate-homebrew-formula.sh dist $(RELEASE_CANDIDATE_TAG)

release-artifacts: release-check
	@command -v syft >/dev/null || { echo "syft is required to generate archive SBOMs; install it from https://github.com/anchore/syft" >&2; exit 1; }
	@printf '%s\n' "$(RELEASE_TAG)" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+$$' || { echo "RELEASE_TAG must be a stable semantic version" >&2; exit 1; }
	./scripts/build-release-candidate.sh $(RELEASE_TAG) $(GORELEASER_VERSION)
	./scripts/verify-release-artifacts.sh dist $(RELEASE_TAG)
	./scripts/generate-homebrew-formula.sh dist $(RELEASE_TAG)

acceptance-local:
	./scripts/release-acceptance.sh local

acceptance-preflight:
	./scripts/release-acceptance.sh preflight

acceptance-cleanup:
	./scripts/release-acceptance.sh cleanup

qualify-local:
	./scripts/qualify-release.sh local

qualify-product:
	./scripts/qualify-product.sh local

qualify-product-nightly:
	./scripts/qualify-product.sh nightly

qualify-product-status:
	./scripts/qualify-product.sh status

qualify-rc:
	./scripts/qualify-release.sh rc --approve-paid-resources

qualify-v1:
	./scripts/v1-acceptance.sh qualify --approve-paid-resources

qualify-contracts:
	go run ./tools/contract-qualifier --output .infercrane/contract-qualification/$$(git rev-parse HEAD)/qualification.json

dev-check:
	./scripts/dev-check.sh quick

dev-check-full:
	./scripts/dev-check.sh full

test-product:
	./scripts/product-acceptance.sh first-value

acceptance-product:
	./scripts/product-acceptance.sh local

dev-up:
	docker compose up --build -d

dev-down:
	docker compose down

# Local end-to-end optimization PoC on a kind cluster (CPU only, no spend).
# See tools/poc-local/README.md.
poc-local:
	python3 tools/poc-local/poc.py all

poc-local-up:
	python3 tools/poc-local/poc.py up

poc-local-run:
	python3 tools/poc-local/poc.py run

poc-local-resume:
	python3 tools/poc-local/poc.py resume

poc-local-down:
	python3 tools/poc-local/poc.py down

# Development only: one campaign with each setup on a Modal H100. See tools/poc-modal/README.md.
poc-modal-up:
	python3 tools/poc-modal/poc_modal.py up

poc-modal-run:
	python3 tools/poc-modal/poc_modal.py run

poc-modal-down:
	python3 tools/poc-modal/poc_modal.py down

poc-monitor:
	python3 tools/poc-monitor/monitor.py --context kind-infercrane-poc --namespace infercrane-system --simulated-resource infercrane.dev/simulated-accelerator
