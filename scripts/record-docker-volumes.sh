#!/bin/sh
# Appends the volumes mounted by a compose project's containers, and by the
# named containers, to $INFERCRANE_DOCKER_VOLUME_LEDGER, so the leftovers check
# can see an anonymous volume, which carries no name or label of the run.
# Called just before a stage removes those containers. Does nothing when the
# ledger is unset, and never fails the cleanup that calls it.
# usage: record-docker-volumes.sh PROJECT [CONTAINER...] (a name or an id)
ledger=${INFERCRANE_DOCKER_VOLUME_LEDGER:-}
[ -n "$ledger" ] && [ "$#" -ge 1 ] || exit 0
project=$1
shift
{
  docker ps -aq --filter "label=com.docker.compose.project=$project"
  for container in "$@"; do docker inspect --format '{{.Id}}' "$container"; done
} 2>/dev/null | sort -u | while IFS= read -r id; do
  docker inspect --format '{{range .Mounts}}{{if eq .Type "volume"}}{{println .Name}}{{end}}{{end}}' "$id" 2>/dev/null
done | grep -v '^$' >>"$ledger" || true
exit 0
