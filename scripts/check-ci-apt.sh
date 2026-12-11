#!/usr/bin/env bash
# check-ci-apt.sh fails when a workflow or composite action refreshes apt
# without first running scripts/ci-apt-sources.sh, on the same line or the
# line above. apt-get update (and playwright install --with-deps, which runs
# it) fetches every configured source, so one unreachable third-party
# repository on the runner fails or stalls the step.
set -euo pipefail

cd "$(dirname "$0")/.."
status=0
checked=0
while IFS= read -r f; do
  out=$(awk -v file="$f" '
    /apt-get update|--with-deps/ && !/^[[:space:]]*#/ {
      checked++
      if ($0 !~ /ci-apt-sources\.sh/ && prev !~ /ci-apt-sources\.sh/) {
        printf "%s:%d: refreshes apt without scripts/ci-apt-sources.sh first\n", file, NR
        bad++
      }
    }
    { prev = $0 }
    END { printf "#checked %d\n", checked; exit bad > 0 }
  ' "$f") || status=1
  printf '%s\n' "$out" | grep -v '^#checked' || true
  checked=$((checked + $(printf '%s\n' "$out" | sed -n 's/^#checked //p')))
done < <(git ls-files '.github/*.yml' '.github/*.yaml')

if [ "$checked" -eq 0 ]; then
  echo "check-ci-apt: found no apt refresh in .github; the pattern no longer matches" >&2
  exit 1
fi
if [ "$status" -ne 0 ]; then
  echo "check-ci-apt: run scripts/ci-apt-sources.sh before each apt refresh" >&2
  exit 1
fi
echo "check-ci-apt: ok ($checked apt refreshes guarded)"
