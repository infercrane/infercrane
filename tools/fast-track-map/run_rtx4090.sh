#!/usr/bin/env bash
# The paid chain of rules-rtx4090-qwen3-8b-2026-12-03.md. Stops at the first failed step and
# terminates the pod on any exit once one was created.
#
#   RUNPOD_API_KEY=... bash tools/fast-track-map/run_rtx4090.sh STATE_DIR [COMMUNITY|SECURE] [RUN_ID]
set -euo pipefail

STATE="${1:?state folder}"
CLOUD="${2:-COMMUNITY}"
RUN_ID="${3:-rtx4090-8b-4}"
# Attempt 3: only hosts whose driver supports CUDA 13.1 or newer (see the rules' attempt 3 amendment).
export FT_MIN_CUDA="${FT_MIN_CUDA:-13.1}"
WALL="${FT_WALL:-$((3 * 3600 + 15 * 60))}"
HERE="$(cd "$(dirname "$0")" && pwd)"
RUN="python3 $HERE/runpod_run.py"
MAX=0.60
if [ "$CLOUD" = "SECURE" ]; then MAX=0.75; fi
MAX="${FT_MAX_RATE:-$MAX}"
mkdir -p "$STATE"

cleanup() {
  status=$?
  if [ -f "$STATE/state.json" ] && grep -q '"pod_id"' "$STATE/state.json"; then
    $RUN collect --state "$STATE" || true
    $RUN terminate --state "$STATE" || echo "TERMINATE FAILED: check the RunPod console now"
    $RUN billing --state "$STATE" > /dev/null || true
    $RUN pods --state "$STATE" > "$STATE/pods-after.json" || true
  fi
  echo "$(date -u +%Y-%m-%dT%H:%M:%SZ) chain ended with status $status" | tee -a "$STATE/driver.log"
}
trap cleanup EXIT

$RUN balance --state "$STATE" > "$STATE/balance-before.json"
$RUN price --state "$STATE" > "$STATE/price-before.json" 2>&1 || true  # the key may lack catalog:read
$RUN budget --state "$STATE" --max-usd-per-hour "$MAX" --wall-seconds "$WALL" --cap "${FT_CAP:-3.0}"
$RUN launch --state "$STATE" --cloud "$CLOUD" --max-usd-per-hour "$MAX" --wall-seconds "$WALL" --run-id "$RUN_ID"
$RUN upload --state "$STATE"
$RUN wait --state "$STATE"
