#!/usr/bin/env bash
# InferCrane on top of llm-d, on a laptop kind cluster with CPU vLLM.
#
#   tools/llm-d-kind/run.sh up        kind cluster, llm-d v1.0.0, InferCrane control plane and agent
#   tools/llm-d-kind/run.sh agent     (re)install only the agent
#   tools/llm-d-kind/run.sh observe   what the agent reports for the engine it watches
#   tools/llm-d-kind/run.sh proof     infercrane proof compare between the two llm-d routers
#   tools/llm-d-kind/run.sh cli ARGS  the infercrane CLI against the cluster's control plane
#   tools/llm-d-kind/run.sh down      delete the cluster
#
# Needs kind, kubectl, helm, docker, uvx, and an 8-CPU, 14 GiB Docker VM to
# itself: the two CPU vLLM pods take 6 CPUs and about 11 GiB. KIND_BIN,
# INFERCRANE_BIN (the CLI for proof), and AIPERF_BIN (AIPerf 0.12.0) override
# the binaries on PATH.
#
# It spends nothing: every image and the model run on this machine's Docker.
# InferCrane installs and writes no llm-d resource here; this script installs
# llm-d the way llm-d's own optimized-baseline guide does, sized for a laptop,
# and then installs InferCrane beside it. See docs/integrations/llm-d.mdx.
set -euo pipefail

repo_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
here="$repo_dir/tools/llm-d-kind"
work=${LLMD_KIND_WORK:-"$repo_dir/.infercrane/llm-d-kind"}
cluster=${LLMD_KIND_CLUSTER:-infercrane-llmd-q}
ctx="kind-$cluster"
kind_bin=${KIND_BIN:-kind}
infercrane_bin=${INFERCRANE_BIN:-infercrane}
aiperf_bin=${AIPERF_BIN:-aiperf}

# Pinned versions. llm-d v1.0.0's guides/env.sh pins the router chart, the
# endpoint picker and the Gateway API Inference Extension CRDs; its CPU vLLM
# overlay pins the vLLM image.
llmd_tag=v1.0.0
llmd_commit=378b42d18dabe0b9c4ced4e6f3670d93b52db08e
gaie_version=v1.6.2
router_chart=oci://ghcr.io/llm-d/charts/llm-d-router-standalone
router_chart_version=v1.0.0
node_image='kindest/node:v1.36.1@sha256:3489c7674813ba5d8b1a9977baea8a6e553784dab7b84759d1014dbd78f7ebd5'
# INFERCRANE_IMAGE may name a local image of the same release (loaded with
# `kind load`); the 3.8 GB release image carries AIPerf and kubectl, which
# neither the agent nor this control plane uses.
infercrane_image=${INFERCRANE_IMAGE:-ghcr.io/infercrane/infercrane:v2.4.0}
images=(
  "$infercrane_image"
  docker.io/vllm/vllm-openai-cpu:v0.31.0
  ghcr.io/llm-d/llm-d-router-endpoint-picker:v1.0.0
  docker.io/envoyproxy/envoy:distroless-v1.33.2
  docker.io/library/postgres:17-alpine
)
model=Qwen/Qwen3-0.6B
model_revision=c1899de289a04d12100db370d81485cdf75e47ca

k() { kubectl --context "$ctx" "$@"; }
say() { printf '%s %s\n' "$(date -u +%FT%TZ)" "$*"; }

# icli runs the CLI against the control plane in a one-off pod in the cluster.
# On macOS, Go ignores SSL_CERT_FILE, so a CLI on this machine cannot trust the
# test certificate without changing the system keychain.
icli() {
  local args overrides
  args=$(python3 -c 'import json,sys; print(json.dumps(["infercrane"] + sys.argv[1:]))' "$@")
  overrides=$(cat <<EOF
{"spec":{"containers":[{"name":"icli","image":"$infercrane_image","command":$args,
 "env":[{"name":"INFERCRANE_URL","value":"https://infercrane.infercrane-system.svc:8443"},
        {"name":"SSL_CERT_FILE","value":"/tls/tls.crt"},
        {"name":"INFERCRANE_API_KEY","valueFrom":{"secretKeyRef":{"name":"control-plane","key":"api-key"}}}],
 "volumeMounts":[{"name":"tls","mountPath":"/tls","readOnly":true}]}],
 "volumes":[{"name":"tls","secret":{"secretName":"control-plane-tls"}}]}}
EOF
)
  # `run -i` drops the output of a pod that exits before it attaches: run it,
  # wait for it to finish, then read its log.
  local pod="icli-$RANDOM" phase status=0
  k -n infercrane-system run "$pod" --restart=Never --image="$infercrane_image" --overrides="$overrides" >/dev/null
  for _ in $(seq 1 120); do
    phase=$(k -n infercrane-system get pod "$pod" -o jsonpath='{.status.phase}')
    [[ "$phase" == Succeeded || "$phase" == Failed ]] && break
    sleep 1
  done
  k -n infercrane-system logs "$pod"
  [[ "$phase" == Succeeded ]] || status=1
  k -n infercrane-system delete pod "$pod" --wait=false >/dev/null
  return "$status"
}

up() {
  mkdir -p "$work"
  say "other kind clusters: $("$kind_bin" get clusters 2>/dev/null | tr '\n' ' ')"
  if [[ ! -d "$work/llm-d" ]]; then
    git clone -q --depth 1 --branch "$llmd_tag" https://github.com/llm-d/llm-d.git "$work/llm-d"
  fi
  [[ "$(git -C "$work/llm-d" rev-parse HEAD)" == "$llmd_commit" ]] || { echo "llm-d $llmd_tag is not $llmd_commit" >&2; exit 1; }
  if [[ ! -f "$work/models/Qwen3-0.6B/model.safetensors" ]]; then
    uvx --from 'huggingface_hub[cli]' hf download "$model" --revision "$model_revision" --local-dir "$work/models/Qwen3-0.6B"
  fi
  if [[ ! -f "$work/tls.crt" ]]; then
    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 7 \
      -subj "/CN=infercrane.infercrane-system.svc" \
      -addext "subjectAltName=DNS:infercrane.infercrane-system.svc,DNS:localhost,IP:127.0.0.1" \
      -keyout "$work/tls.key" -out "$work/tls.crt" 2>/dev/null
    printf '%s' "$(openssl rand -hex 32)" >"$work/api-key"
  fi

  cat >"$work/kind.yaml" <<EOF
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
  - role: control-plane
    extraMounts:
      - {hostPath: $(cd "$work/models" && pwd -P), containerPath: /models, readOnly: true}
EOF
  local previous
  previous=$(kubectl config current-context 2>/dev/null || true)
  if ! "$kind_bin" get clusters 2>/dev/null | grep -qx "$cluster"; then
    "$kind_bin" create cluster --name "$cluster" --config "$work/kind.yaml" --image "$node_image" --wait 180s
    [[ -n "$previous" ]] && kubectl config use-context "$previous" >/dev/null
  fi
  # The node pulls public images itself: `kind load` goes through `docker
  # save`, which took over 30 minutes for one 3.8 GB image on a busy Mac. One
  # layer at a time: containerd's parallel layer downloads stalled for hours
  # here while a single connection ran at 2 to 6 MB/s.
  # Local-only images (no registry host) are loaded with kind.
  local tries
  for image in "${images[@]}"; do
    if docker exec "$cluster-control-plane" crictl inspecti "$image" >/dev/null 2>&1; then
      say "present $image"; continue
    fi
    if [[ "$image" == infercrane-local/* ]]; then
      "$kind_bin" load docker-image --name "$cluster" "$image"
    else
      for tries in 1 2 3 4 5; do
        docker exec "$cluster-control-plane" ctr -n k8s.io images pull --local --platform "linux/$(docker exec "$cluster-control-plane" uname -m | sed 's/aarch64/arm64/;s/x86_64/amd64/')" \
          --max-concurrent-downloads 1 "$image" >/dev/null && break
        [[ "$tries" == 5 ]] && { echo "could not pull $image" >&2; exit 1; }
        sleep 10
      done
    fi
    say "pulled $image"
  done
  say "images loaded"

  # llm-d, as its optimized-baseline guide installs it (standalone mode).
  k apply -f "https://github.com/kubernetes-sigs/gateway-api-inference-extension/releases/download/$gaie_version/v1-manifests.yaml"
  k create namespace llmd
  # The overlay reads HF_TOKEN from this Secret. The model is public and served
  # from the local copy with HF_HUB_OFFLINE, so the value is never used.
  k -n llmd create secret generic llm-d-hf-token --from-literal=HF_TOKEN=unused
  local replica cores
  for replica in a b; do
    cores=0-2
    [[ "$replica" == b ]] && cores=3-5
    mkdir -p "$work/vllm-$replica"
    sed "s/@@CORES@@/$cores/" "$here/manifests/vllm-patch.yaml" >"$work/vllm-$replica/patch.yaml"
    cat >"$work/vllm-$replica/kustomization.yaml" <<EOF
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
# llm-d's CPU vLLM overlay for the optimized-baseline guide, one pod each.
resources:
  - ../llm-d/guides/optimized-baseline/modelserver/cpu/vllm/base
nameSuffix: -$replica
labels:
  - pairs:
      infercrane.dev/replica: "$replica"
      llm-d.ai/model: Qwen3-0.6B
    includeSelectors: true
    includeTemplates: true
patches:
  - path: patch.yaml
    target:
      kind: Deployment
EOF
    k apply -n llmd -k "$work/vllm-$replica"
  done
  k apply -f "$here/manifests/vllm-services.yaml"
  local base="$work/llm-d/guides/recipes/router/base.values.yaml"
  local guide="$work/llm-d/guides/optimized-baseline/router/optimized-baseline.values.yaml"
  helm --kube-context "$ctx" install optimized-baseline "$router_chart" --version "$router_chart_version" -n llmd \
    -f "$base" -f "$guide" -f "$here/values/laptop.values.yaml"
  helm --kube-context "$ctx" install random "$router_chart" --version "$router_chart_version" -n llmd \
    -f "$base" -f "$guide" -f "$here/values/random.values.yaml" -f "$here/values/laptop.values.yaml"

  # InferCrane: a control plane for the agent to dial (test values), then the agent.
  k create namespace infercrane-system
  k -n infercrane-system create secret generic control-plane --from-file=api-key="$work/api-key" \
    --from-literal=postgres-password="$(openssl rand -hex 16)"
  k -n infercrane-system create secret tls control-plane-tls --cert="$work/tls.crt" --key="$work/tls.key"
  sed "s#@@IMAGE@@#$infercrane_image#" "$here/manifests/control-plane.yaml" | k apply -f -
  k -n infercrane-system rollout status deploy/postgres --timeout 300s
  k -n infercrane-system rollout status deploy/infercrane --timeout 300s
  say "control plane ready; waiting for vLLM"
  k -n llmd rollout status deploy/optimized-baseline-cpu-vllm-decode-a --timeout 1800s
  k -n llmd rollout status deploy/optimized-baseline-cpu-vllm-decode-b --timeout 1800s
  k -n llmd rollout status deploy/optimized-baseline-epp --timeout 600s
  k -n llmd rollout status deploy/random-epp --timeout 600s
  say "llm-d ready"
  agent
}

# agent installs the InferCrane agent, observe-only, on the Service of one vLLM pod.
agent() {
  local agent_key
  agent_key=$(icli agent create llmd-kind --output json | python3 -c 'import json,sys; print(json.load(sys.stdin)["key"], end="")')
  k create namespace models --dry-run=client -o yaml | k apply -f -
  k -n models create secret generic infercrane-agent-key --from-literal=key="$agent_key" --dry-run=client -o yaml | k apply -f -
  helm --kube-context "$ctx" upgrade --install agent "$repo_dir/deploy/helm/infercrane-agent" -n models \
    --set image.repository="${infercrane_image%:*}" --set image.tag="${infercrane_image##*:}" \
    --set controlPlane.url=https://infercrane.infercrane-system.svc:8443 \
    --set-file controlPlane.caBundle="$work/tls.crt" \
    --set 'agent.servers[0]=http://vllm-a.llmd.svc:8000' \
    --set agent.endpointName=current-stack --set agent.model="$model" \
    --set resources.requests.cpu=50m --set resources.requests.memory=128Mi \
    --wait --timeout 300s
  say "agent installed"
}

observe() {
  k -n models logs deploy/agent-infercrane-agent --tail 40
  icli agent list
  icli endpoint list
  icli endpoint inspect current-stack
}

proof() {
  local out="$work/proof-$(date -u +%Y%m%dT%H%M%SZ)"
  mkdir -p "$out"
  # kubectl port-forward exits when a stream breaks, which failed one AIPerf
  # run of the first proof here: restart it whenever it stops.
  forward() { while true; do k -n llmd port-forward "svc/$1" "$2:80" >/dev/null 2>&1; sleep 0.5; done; }
  forward random-epp 18181 &
  local pf_current=$!
  forward optimized-baseline-epp 18182 &
  local pf_new=$!
  trap 'kill $pf_current $pf_new 2>/dev/null; pkill -f "port-forward svc/(random|optimized-baseline)-epp" || true' RETURN
  for port in 18181 18182; do
    for _ in $(seq 1 50); do nc -z 127.0.0.1 "$port" 2>/dev/null && break; sleep 0.2; done
  done
  [[ -f "$work/proof.key" ]] || "$infercrane_bin" evaluation keygen --file "$work/proof.key"
  local status=0
  "$infercrane_bin" proof compare \
    --baseline http://127.0.0.1:18181 --candidate http://127.0.0.1:18182 --model "$model" \
    --requests "${PROOF_REQUESTS:-40}" --concurrency "${PROOF_CONCURRENCY:-4}" \
    --input-tokens "${PROOF_INPUT_TOKENS:-256}" --output-tokens "${PROOF_OUTPUT_TOKENS:-64}" \
    --divergence --aiperf "$aiperf_bin" --key "$work/proof.key" --out "$out/proof.json" \
    2> >(tee "$out/progress.log" >&2) | tee "$out/proof.txt" || status=$?
  "$infercrane_bin" proof verify "$out/proof.json" || true
  say "proof compare exit status $status; files in $out"
}

down() {
  local previous
  previous=$(kubectl config current-context 2>/dev/null || true)
  "$kind_bin" delete cluster --name "$cluster"
  [[ -n "$previous" && "$previous" != "$ctx" ]] && kubectl config use-context "$previous" >/dev/null || true
}

case "${1:-}" in
  up | agent | observe | proof | down) "$1" ;;
  cli) shift; icli "$@" ;;
  *) echo "usage: $0 up|agent|observe|proof|down|cli ARGS" >&2; exit 2 ;;
esac
