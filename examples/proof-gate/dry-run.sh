#!/bin/sh
# Dry run of the proof gate: the real CLI and the real GitHub Action against a
# fake control plane. No GPU, no spend, no GitHub. It reads one finished run
# per verdict, then proves current.yaml -> proposed.yaml the way a pull
# request does, proves the engine upgrade current.yaml -> upgraded.yaml with
# proof: upgrade, and verifies the signed report offline.
set -eu

root=$(CDPATH= cd -- "$(dirname "$0")/../.." && pwd)
here="$root/examples/proof-gate"
work=$(mktemp -d)
fake_pid=
cleanup() {
  [ -n "$fake_pid" ] && kill "$fake_pid" 2>/dev/null || true
  rm -rf "$work"
}
trap cleanup EXIT HUP INT TERM

(cd "$root" && go build -o "$work/infercrane" ./cmd/infercrane && go build -o "$work/fakeproofcontrol" ./internal/testtools/fakeproofcontrol)
"$work/fakeproofcontrol" -api-key dry-run-key -on-create pass -running-reads 0 -ready-file "$work/ready.json" >/dev/null 2>"$work/fake.log" &
fake_pid=$!
tries=0
until [ -s "$work/ready.json" ]; do
  tries=$((tries + 1))
  if [ "$tries" -gt 100 ]; then
    echo "fake control plane did not start" >&2
    cat "$work/fake.log" >&2
    exit 1
  fi
  sleep 0.1
done
field() { node -e 'process.stdout.write(JSON.parse(require("fs").readFileSync(process.argv[1], "utf8"))[process.argv[2]])' "$work/ready.json" "$1"; }
INFERCRANE_URL=$(field url)
INFERCRANE_API_KEY=dry-run-key
INFERCRANE_CONFIG="$work/no-config.json"
export INFERCRANE_URL INFERCRANE_API_KEY INFERCRANE_CONFIG
public_key=$(field public_key)

# run_action NAME [VAR=VALUE ...] runs the action as GitHub would and prints
# the verdict line of its job summary. The run it is part of is fixed here, so
# a dry run inside a GitHub Actions job does not take that job's event,
# repository, run or attempt.
run_action() {
  name=$1
  shift
  status=0
  env INPUT_MODE=proof-gate INPUT_CLI_PATH="$work/infercrane" INPUT_COMMENT=false \
    INPUT_VERSION=v0.0.0 INPUT_ON_WATCH=neutral INPUT_PROOF_TIMEOUT=1m \
    INPUT_OUTPUT_PATH="$work/$name.json" INPUT_REPORT_PATH="$work/$name.report.json" \
    GITHUB_OUTPUT="$work/$name.out" GITHUB_STEP_SUMMARY="$work/$name.md" RUNNER_TEMP="$work" \
    GITHUB_EVENT_PATH= GITHUB_REPOSITORY=acme/serving GITHUB_RUN_ID=1 GITHUB_RUN_ATTEMPT=1 \
    "$@" node "$root/actions/infercrane/index.js" >"$work/$name.log" 2>&1 || status=$?
  verdict=$(grep -m1 '^### ' "$work/$name.md" 2>/dev/null | sed 's/^### //' || true)
  printf '%-16s exit %s  %s\n' "$name" "$status" "${verdict:-$(tail -n 1 "$work/$name.log")}"
  echo "$status" >"$work/$name.status"
}

expect() {
  actual=$(cat "$work/$1.status")
  if [ "$actual" != "$2" ]; then
    echo "$1: exit $actual, want $2" >&2
    cat "$work/$1.log" >&2
    exit 1
  fi
}

echo "== Read a finished run's verdict by ID"
for scenario in pass gain watch block answers-blocked unknown; do
  run_action "$scenario" INPUT_CAMPAIGN="run-$scenario" INPUT_PUBLIC_KEY="$public_key"
done
expect pass 0
expect gain 0
expect watch 0
expect block 1
expect answers-blocked 1
expect unknown 1

echo
echo "== Prove a pull request's change: current.yaml on the base commit, proposed.yaml at the head"
repo="$work/repo"
mkdir -p "$repo/deploy"
cp "$here/current.yaml" "$repo/deploy/qwen.yaml"
git -C "$repo" init -q
git -C "$repo" -c user.email=dry-run@example.invalid -c user.name=dry-run add deploy/qwen.yaml
git -C "$repo" -c user.email=dry-run@example.invalid -c user.name=dry-run commit -q -m "current setup"
base=$(git -C "$repo" rev-parse HEAD)
cp "$here/proposed.yaml" "$repo/deploy/qwen.yaml"
(cd "$repo" && run_action pull-request INPUT_SPEC=deploy/qwen.yaml INPUT_BASE_REF="$base" INPUT_MAX_COST_USD=20 INPUT_APPROVAL_WINDOW=3h INPUT_OBJECTIVE=latency INPUT_PUBLIC_KEY="$public_key")
expect pull-request 0
grep -q '^run-pass$' "$work/pull-request.out"

echo
echo "== Prove an engine upgrade: vLLM 0.22.1 on the base commit, 0.34.0 at the head"
cp "$here/upgraded.yaml" "$repo/deploy/qwen.yaml"
(cd "$repo" && run_action upgrade INPUT_PROOF=upgrade INPUT_SPEC=deploy/qwen.yaml INPUT_BASE_REF="$base" INPUT_MAX_COST_USD=20 INPUT_APPROVAL_WINDOW=3h INPUT_OBJECTIVE=latency INPUT_PUBLIC_KEY="$public_key")
expect upgrade 0
grep -q '^run-pass$' "$work/upgrade.out"
"$work/infercrane" optimize upgrade "$here/current.yaml" "$here/upgraded.yaml" --plan

echo
echo "== The upgrade gate skips a pull request that changes nothing it measures, and spends nothing"
{ cat "$here/current.yaml"; echo "# reviewed for the 0.34.0 upgrade"; } >"$repo/deploy/qwen.yaml"
(cd "$repo" && run_action no-upgrade INPUT_PROOF=upgrade INPUT_SPEC=deploy/qwen.yaml INPUT_BASE_REF="$base" INPUT_MAX_COST_USD=20 INPUT_OBJECTIVE=latency)
expect no-upgrade 0
grep -q '^skipped$' "$work/no-upgrade.out"

echo
echo "== The upgrade gate fails a pull request that is no upgrade, says why, and spends nothing"
cp "$here/proposed.yaml" "$repo/deploy/qwen.yaml"
(cd "$repo" && run_action not-upgrade INPUT_PROOF=upgrade INPUT_SPEC=deploy/qwen.yaml INPUT_BASE_REF="$base" INPUT_MAX_COST_USD=20 INPUT_OBJECTIVE=latency)
expect not-upgrade 1
grep -q '^failure$' "$work/not-upgrade.out"
grep -q 'changes runtime.args, not the engine release or the model' "$work/not-upgrade.log"
grep -q 'Prove it with proof: change' "$work/not-upgrade.log"

echo
echo "== The upgrade gate fails a new version label on the same image and says to name a new release"
sed 's/version: 0.22.1/version: v0.22.1/' "$here/current.yaml" >"$repo/deploy/qwen.yaml"
(cd "$repo" && run_action same-image INPUT_PROOF=upgrade INPUT_SPEC=deploy/qwen.yaml INPUT_BASE_REF="$base" INPUT_MAX_COST_USD=20 INPUT_OBJECTIVE=latency)
expect same-image 1
grep -q '^failure$' "$work/same-image.out"
grep -q 'would not run a new engine release' "$work/same-image.log"
grep -q 'name another release' "$work/same-image.log"
if grep -q 'proof: change' "$work/same-image.log"; then
  echo "the same-image failure points to proof: change" >&2
  exit 1
fi

echo
echo "== Check the saved report offline, without the control plane"
"$work/infercrane" optimize report verify "$work/pull-request.report.json" --public-key "$public_key"
"$work/infercrane" optimize gate --file "$work/pull-request.report.json" --public-key "$public_key" | head -n 2

echo
echo "== The pull-request comment"
cat "$work/pull-request.md"
