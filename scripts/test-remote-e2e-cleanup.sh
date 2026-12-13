#!/usr/bin/env bash
# Run the real EXIT trap and failure diagnostics against a disposable Docker CLI.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
fixture="$(mktemp -d)"
trap 'rm -rf "$fixture"' EXIT
export fixture CI=true PATH="$fixture:$PATH"
unset E2E_KEEP

cat > "$fixture/docker" <<'STUB'
#!/usr/bin/env bash
set -eu
case "$1" in
  context) echo "unix://$fixture/docker.sock" ;;
  info) [ "$scenario" != offline ] ;;
  ps)
    case "$scenario" in
      unreadable) exit 1 ;;
      occupied|offline) echo unrelated ;;
      arriving) if [ -f "$fixture/built" ]; then echo unrelated; fi ;;
      deploy|partial|success|leak)
        [ -f "$fixture/slug" ] || exit 0
        if [ "$scenario" = partial ]; then echo incomplete; exit 1; fi
        # A foreign managed container arrives after preflight. Only a
        # filter for the deployed slug excludes it.
        slug="$(cat "$fixture/slug")"
        case " $* " in
          *" label=shinyhub.slug=$slug "*) ;;
          *) echo unrelated ;;
        esac
        case " $* " in
          *" label=shinyhub.managed=true "*) ;;
          *) echo unmanaged ;;
        esac
        echo owned
        if [ -f "$fixture/late" ]; then echo late; fi
        ;;
    esac ;;
  logs|rm)
    echo "$*" >> "$fixture/actions"
    [ "$scenario" != leak ] ;;
  *) exit 2 ;;
esac
STUB
cat > "$fixture/go" <<'STUB'
#!/usr/bin/env bash
set -eu
case "$scenario" in
  offline|occupied|unreadable) echo "unexpected build" >> "$fixture/actions"; exit 1 ;;
esac
cp "$fixture/shinyhub" "$3"
touch "$fixture/built"
STUB
cat > "$fixture/shinyhub" <<'STUB'
#!/usr/bin/env bash
set -eu
if [ "$scenario" = deploy ] && [ "$1" != deploy ]; then
  # Model a final write or container create as each child shuts down.
  sleep 15 &
  child=$!
  if [ "$1" = serve ]; then
    trap 'kill "$child"; test -f "$3" && touch "$fixture/closed"; exit 0' TERM
  else
    trap 'kill "$child"; touch "$fixture/late"; exit 0' TERM
  fi
fi
case "$1" in
  serve)
    echo 'recovery: re-adopted remote replica'
    echo 'lose replica' ;;
  worker)
    echo "$*" > "$fixture/worker"
    echo 'worker joined control plane'
    echo 'bundle: pulled'
    echo 'worker data-plane ready' ;;
  deploy)
    [ "$3" = --slug ]
    echo "$4" > "$fixture/slug"
    [ "$scenario" != deploy ]
    exit 0 ;;
esac
if [ "$scenario" = deploy ]; then wait "$child"; exit 1; fi
exec sleep 15
STUB
cat > "$fixture/curl" <<'STUB'
#!/usr/bin/env bash
echo "$*" >> "$fixture/http"
if [[ "$*" == *"/app/"* && ! -f "$fixture/served" ]]; then
  echo 'shinyhub remote-worker E2E'
  touch "$fixture/served"
fi
STUB
printf '#!/usr/bin/env bash\nexit 1\n' > "$fixture/ipconfig"
cp "$fixture/ipconfig" "$fixture/hostname"
chmod +x "$fixture/docker" "$fixture/go" "$fixture/shinyhub" "$fixture/curl" "$fixture/ipconfig" "$fixture/hostname"

run_case() {
  export scenario="$1"
  : > "$fixture/actions"
  : > "$fixture/http"
  rm -f "$fixture/slug" "$fixture/built" "$fixture/worker" "$fixture/late" "$fixture/served" "$fixture/closed"
  "$root/scripts/remote-e2e.sh" >"$fixture/output" 2>&1
}

expect_failure() {
  if run_case "$1"; then
    echo "$scenario unexpectedly passed in CI" >&2
    exit 1
  fi
  grep -qF "$2" "$fixture/output" || { cat "$fixture/output" >&2; exit 1; }
}

expect_preflight_failure() {
  expect_failure "$@"
  if [ -s "$fixture/actions" ]; then
    echo "$scenario started work before preflight succeeded" >&2
    cat "$fixture/actions" >&2
    exit 1
  fi
}
expect_preflight_failure offline 'docker daemon not reachable'
expect_preflight_failure occupied 'existing ShinyHub containers'
expect_preflight_failure unreadable 'cannot list ShinyHub containers'
expect_preflight_failure arriving 'existing ShinyHub containers'
[ -f "$fixture/built" ] && [ ! -f "$fixture/worker" ] || { echo "missed workload during build" >&2; exit 1; }

check_failed_deploy() {
  expect_failure deploy 'E2E FAIL: deploy'
  [ -f "$fixture/closed" ] || { echo "removed work directory during shutdown" >&2; exit 1; }
  slug="$(cat "$fixture/slug")"
  grep -qF -- "--docker-socket $fixture/docker.sock" "$fixture/worker"
  grep -qF -- "--advertise-addr 127.0.0.1:" "$fixture/worker"
  grep -qF "\"slug\":\"$slug\"" "$fixture/http"
  grep -qF "/api/apps/$slug" "$fixture/http"
  diff -u - "$fixture/actions" <<'EXPECTED'
logs --tail 40 owned
rm -f owned
rm -f late
EXPECTED
}
check_failed_deploy
first="$slug"
check_failed_deploy
[ "$slug" != "$first" ] || { echo "reused app slug $slug" >&2; exit 1; }

run_case success || { cat "$fixture/output" >&2; exit 1; }
grep -qF 'E2E PASS' "$fixture/output"
diff -u - "$fixture/actions" <<< 'rm -f owned'
expect_failure leak 'E2E cleanup: cannot remove'
if grep -qF 'E2E PASS' "$fixture/output"; then
  echo "reported success before cleanup finished" >&2
  exit 1
fi
expect_failure partial 'E2E cleanup: cannot list containers'
if [ -s "$fixture/actions" ]; then
  echo "used incomplete Docker inventory" >&2
  cat "$fixture/actions" >&2
  exit 1
fi
