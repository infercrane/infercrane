#!/bin/sh
# Fails when Docker still holds a container, image, volume or network of the
# project PREFIX: a project named PREFIX, or PREFIX-* / PREFIX_* (its
# sub-stages and compose's own names). Another run's or a developer's other
# resources never match, and nothing is removed here.
set -eu

prefix=${1:-}
case "$prefix" in
  "" | *[!a-z0-9_-]*) echo "usage: $0 PROJECT_PREFIX (lowercase letters, digits, - and _)" >&2; exit 2 ;;
esac

matches() {
  awk -v p="$prefix" -v kind="$1" '{
    for (i = 1; i <= NF; i++) {
      if ($i == p || index($i, p "-") == 1 || index($i, p "_") == 1) { print kind " " $1; next }
    }
  }'
}

left=$(
  docker ps -a --format '{{.Names}} {{.Label "com.docker.compose.project"}}' | matches container
  docker images --format '{{.Repository}}:{{.Tag}}' | matches image
  docker volume ls --format '{{.Name}} {{.Label "com.docker.compose.project"}}' | matches volume
  docker network ls --format '{{.Name}} {{.Label "com.docker.compose.project"}}' | matches network
)
if [ -n "$left" ]; then
  echo "Docker resources of $prefix were left behind:" >&2
  printf '%s\n' "$left" >&2
  exit 1
fi
