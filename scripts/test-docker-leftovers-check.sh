#!/bin/sh
# Hermetic test of check-docker-leftovers.sh: a fake docker lists resources of
# this run, of its sub-stages and kind cluster, and of other runs and projects.
set -eu

root=$(CDPATH= cd -- "$(dirname "$0")/.." && pwd)
temporary=$(mktemp -d)
trap 'rm -rf "$temporary"' EXIT HUP INT TERM
mkdir "$temporary/bin"
cat >"$temporary/bin/docker" <<'FAKE'
#!/bin/sh
[ ! -e "$FAKE_DOCKER/unreachable" ] || { echo "Cannot connect to the Docker daemon" >&2; exit 1; }
case "$1 $2" in
  "ps -a") cat "$FAKE_DOCKER/containers" ;;
  "images --format") cat "$FAKE_DOCKER/images" ;;
  "volume ls") cat "$FAKE_DOCKER/volumes" ;;
  "network ls") cat "$FAKE_DOCKER/networks" ;;
  *) echo "unexpected docker $*" >&2; exit 64 ;;
esac
FAKE
chmod +x "$temporary/bin/docker"
export FAKE_DOCKER="$temporary" PATH="$temporary/bin:$PATH"
run=infercrane-devcheck-20261129t092900z-4156
ledger="$temporary/ledger"
: >"$ledger"
check() { "$root/scripts/check-docker-leftovers.sh" "$run" "$ledger" 2>"$temporary/err"; }
fail() { echo "$1" >&2; cat "$temporary/err" >&2; exit 1; }

# Other runs (one whose pid starts with this one's), a long-lived kind cluster
# of another run, other projects, and anonymous volumes this run never
# mounted are never this run's. Anonymous volumes carry no compose label.
printf '%s\n' "infercrane-devcheck-20261129t092900z-41569-infercrane-1 infercrane-devcheck-20261129t092900z-41569" \
  "infercrane-20261117044547-84889-control-plane " "postgres-dev " >"$temporary/containers"
printf '%s\n' "infercrane-devcheck-20261129t092900z-41569-infercrane:latest" "postgres:17-alpine" "infercrane-runtime:dev" >"$temporary/images"
printf '%s\n' "3f2a9c0d " "infercrane_postgres-data infercrane" >"$temporary/volumes"
printf '%s\n' "bridge " "kind " "infercrane-ha-20261128-77_default infercrane-ha-20261128-77" >"$temporary/networks"
check || fail "another run's resources counted as this run's"

# This run's image, its kind cluster's node, a sub-stage network, and an
# anonymous volume one of its containers mounted (named in the ledger).
printf '%s\n' "$run-worker-a:latest" >>"$temporary/images"
printf '%s\n' "$run-control-plane " >>"$temporary/containers"
printf '%s\n' "9bd01e77 " >>"$temporary/volumes"
printf '%s\n' "9bd01e77" "already-gone-volume" >"$ledger"
printf '%s\n' "${run}-restore_default $run-restore" >>"$temporary/networks"
if check; then fail "this run's leftovers were not reported"; fi
for expected in "image $run-worker-a:latest" "container $run-control-plane" "volume 9bd01e77" "network ${run}-restore_default"; do
  grep -Fqx "$expected" "$temporary/err" || fail "missing: $expected"
done
for unexpected in 41569 84889 3f2a9c0d already-gone-volume; do
  if grep -Fq "$unexpected" "$temporary/err"; then fail "reported what is not this run's: $unexpected"; fi
done

# An unreachable daemon fails the check instead of reading as nothing left.
: >"$ledger"
printf '%s\n' "postgres:17-alpine" >"$temporary/images"
printf '%s\n' "postgres-dev " >"$temporary/containers"
printf '%s\n' "3f2a9c0d " >"$temporary/volumes"
printf '%s\n' "bridge " >"$temporary/networks"
check || fail "a clean state was reported as leftovers"
touch "$temporary/unreachable"
status=0
check || status=$?
[ "$status" -eq 2 ] || fail "an unreachable daemon gave exit $status, want 2"
grep -Fq "cannot list Docker resources" "$temporary/err" || fail "an unreachable daemon was not named"
rm "$temporary/unreachable"

# A prefix that is not a plain project name is refused.
if "$root/scripts/check-docker-leftovers.sh" 'infercrane-*' 2>/dev/null; then
  echo "a pattern prefix was accepted" >&2
  exit 1
fi
echo "Docker leftovers check: this run's resources reported, other runs' never, an unreachable daemon fails."
