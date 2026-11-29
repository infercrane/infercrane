#!/bin/sh
# Hermetic test of check-docker-leftovers.sh: a fake docker lists resources of
# this run, of its sub-stages, and of other runs and projects.
set -eu

root=$(CDPATH= cd -- "$(dirname "$0")/.." && pwd)
temporary=$(mktemp -d)
trap 'rm -rf "$temporary"' EXIT HUP INT TERM
mkdir "$temporary/bin"
cat >"$temporary/bin/docker" <<'FAKE'
#!/bin/sh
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
check() { "$root/scripts/check-docker-leftovers.sh" "$run" 2>"$temporary/err"; }

# Other runs (one whose pid starts with this one's), other projects and
# unlabelled volumes are never this run's.
printf '%s\n' "infercrane-devcheck-20261129t092900z-41569-infercrane-1 infercrane-devcheck-20261129t092900z-41569" "postgres-dev " >"$temporary/containers"
printf '%s\n' "infercrane-devcheck-20261129t092900z-41569-infercrane:latest" "postgres:17-alpine" "infercrane-runtime:dev" >"$temporary/images"
printf '%s\n' "3f2a9c " "infercrane_postgres-data infercrane" >"$temporary/volumes"
printf '%s\n' "bridge " "infercrane-ha-20261128-77_default infercrane-ha-20261128-77" >"$temporary/networks"
check || { cat "$temporary/err" >&2; echo "another run's resources counted as this run's" >&2; exit 1; }

# This run's image, a sub-stage's anonymous volume, and a sub-stage network.
printf '%s\n' "$run-worker-a:latest" >>"$temporary/images"
printf '%s\n' "9bd01e $run-ha" >>"$temporary/volumes"
printf '%s\n' "${run}-restore_default $run-restore" >>"$temporary/networks"
if check; then
  echo "this run's leftovers were not reported" >&2
  exit 1
fi
for expected in "image $run-worker-a:latest" "volume 9bd01e" "network ${run}-restore_default"; do
  grep -Fqx "$expected" "$temporary/err" || { echo "missing: $expected" >&2; cat "$temporary/err" >&2; exit 1; }
done
if grep -Fq 41569 "$temporary/err"; then
  echo "another run's resources were reported" >&2
  exit 1
fi

# A prefix that is not a plain project name is refused.
if "$root/scripts/check-docker-leftovers.sh" 'infercrane-*' 2>/dev/null; then
  echo "a pattern prefix was accepted" >&2
  exit 1
fi
echo "Docker leftovers check: this run's resources reported, other runs' and projects' never."
