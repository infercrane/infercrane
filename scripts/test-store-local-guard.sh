#!/bin/sh
# Hermetic test of test-store-local.sh: it removes only the container it
# started, by the id docker run printed, and never one that already had the
# name. A fake docker and go log every call.
set -eu

root=$(CDPATH= cd -- "$(dirname "$0")/.." && pwd)
temporary=$(mktemp -d)
trap 'rm -rf "$temporary"' EXIT HUP INT TERM
mkdir "$temporary/bin"
cat >"$temporary/bin/docker" <<'FAKE'
#!/bin/sh
printf '%s\n' "$*" >>"$FAKE_STATE/calls"
case "$1" in
  ps) [ ! -e "$FAKE_STATE/exists" ] || echo 0f1e2d3c4b5a ;;
  run) [ ! -e "$FAKE_STATE/run-fails" ] || { echo "Conflict. The container name is already in use" >&2; exit 125; }; echo deadbeefcafe ;;
  exec) exit 0 ;;
  port) echo 127.0.0.1:55432 ;;
  rm) exit 0 ;;
  *) echo "unexpected docker $*" >&2; exit 64 ;;
esac
FAKE
printf '%s\n' '#!/bin/sh' 'printf "go %s\n" "$*" >>"$FAKE_STATE/calls"' >"$temporary/bin/go"
chmod +x "$temporary/bin/docker" "$temporary/bin/go"
export FAKE_STATE="$temporary" PATH="$temporary/bin:$PATH" INFERCRANE_STORE_TEST_CONTAINER=developer-postgres
unset INFERCRANE_DOCKER_VOLUME_LEDGER || true
run() { : >"$temporary/calls"; "$root/scripts/test-store-local.sh" -run TestX ./internal/store >/dev/null 2>"$temporary/err"; }
fail() { echo "$1" >&2; cat "$temporary/calls" >&2; exit 1; }

# A container that already has the name: refused before anything starts, and
# nothing is removed.
touch "$temporary/exists"
if run; then fail "an existing container's name was accepted"; fi
grep -q '^rm ' "$temporary/calls" && fail "a container the script did not start was removed"
grep -q '^run ' "$temporary/calls" && fail "a container was started beside an existing one"
grep -Fq "already exists" "$temporary/err" || fail "the refusal does not say why"
rm "$temporary/exists"

# docker run fails (for example a name taken in between): nothing is removed.
touch "$temporary/run-fails"
if run; then fail "a failed start passed"; fi
grep -q '^rm ' "$temporary/calls" && fail "a container the script did not start was removed"
rm "$temporary/run-fails"

# A normal run: the tests run, and only the started container goes, by its id.
run || fail "a normal run failed"
grep -Fqx 'go test -run TestX ./internal/store' "$temporary/calls" || fail "the tests did not run as asked"
grep -Fqx 'rm -f --volumes deadbeefcafe' "$temporary/calls" || fail "the started container was not removed with its volume"
[ "$(grep -c '^rm ' "$temporary/calls")" -eq 1 ] || fail "more than the started container was removed"
echo "test-store-local: removes only the container it started, never one that had the name."
