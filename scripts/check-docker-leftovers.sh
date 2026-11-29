#!/bin/sh
# Fails when Docker still holds a container, image, volume or network of the
# project PREFIX: a project named PREFIX, or PREFIX-* / PREFIX_* (its
# sub-stages, its kind cluster's nodes and compose's own names), or a volume
# the run's containers mounted (an anonymous one included), listed in LEDGER.
# Another run's or a developer's other resources never match. It fails, too,
# when Docker cannot list them. It removes nothing.
# usage: check-docker-leftovers.sh PREFIX [LEDGER]
set -eu

prefix=${1:-}
ledger=${2:-}
case "$prefix" in
  "" | *[!a-z0-9_-]*) echo "usage: $0 PROJECT_PREFIX [LEDGER] (prefix: lowercase letters, digits, - and _)" >&2; exit 2 ;;
esac

list() {
  if ! out=$("$@" 2>&1); then
    echo "cannot list Docker resources (docker $*): $out" >&2
    exit 2
  fi
  printf '%s\n' "$out"
}
containers=$(list docker ps -a --format '{{.Names}} {{.Label "com.docker.compose.project"}}')
images=$(list docker images --format '{{.Repository}}:{{.Tag}}')
volumes=$(list docker volume ls --format '{{.Name}} {{.Label "com.docker.compose.project"}}')
networks=$(list docker network ls --format '{{.Name}} {{.Label "com.docker.compose.project"}}')

matches() {
  awk -v p="$prefix" -v kind="$1" '{
    for (i = 1; i <= NF; i++) {
      if ($i == p || index($i, p "-") == 1 || index($i, p "_") == 1) { print kind " " $1; next }
    }
  }'
}

left=$(
  printf '%s\n' "$containers" | matches container
  printf '%s\n' "$images" | matches image
  printf '%s\n' "$volumes" | matches volume
  printf '%s\n' "$networks" | matches network
  if [ -n "$ledger" ] && [ -s "$ledger" ]; then
    printf '%s\n' "$volumes" | awk 'NR == FNR { mounted[$1] = 1; next } ($1 in mounted) { print "volume " $1 }' "$ledger" -
  fi
)
left=$(printf '%s\n' "$left" | grep -v '^$' | sort -u || true)
if [ -n "$left" ]; then
  echo "Docker resources of $prefix were left behind:" >&2
  printf '%s\n' "$left" >&2
  exit 1
fi
