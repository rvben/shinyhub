#!/usr/bin/env bash
# The API race suite spends about half its time in tests starting with A-L.
# A pattern without slashes selects whole trees, including their subtests.
set -euo pipefail
shard=$1
shift
pattern='^Test[A-L]'
case "$shard" in
    all) ;;
    first)  set -- "$@" -run "$pattern" ;;
    second) set -- "$@" -skip "$pattern" ;;
    *) echo "expected test shard all, first or second" >&2; exit 2 ;;
esac
exec go test "$@"
