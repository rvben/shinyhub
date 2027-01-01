#!/usr/bin/env bash
# Exercise Go's actual filtering, including subtests and fuzz seed tests.
set -euo pipefail
script="$(cd "$(dirname "$0")" && pwd)/go-test-shard.sh"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
cd "$work"
export GOWORK=off
printf 'module example.org/shards\n\ngo 1.24\n' >go.mod
cat > shard_test.go <<'GO'
package shards

import "testing"

func TestAlpha(t *testing.T) { t.Run("TestZulu", func(t *testing.T) {}) }
func TestL(t *testing.T) {}
func TestM(t *testing.T) {}
func TestZulu(t *testing.T) { t.Run("TestAlpha", func(t *testing.T) {}) }
func Test_Extra(t *testing.T) {}
func FuzzInput(f *testing.F) {
    f.Add("example")
    f.Fuzz(func(t *testing.T, s string) {})
}
GO
# An explicit selection can include a package with no tests on one shard.
mkdir other
cat > other/other_test.go <<'GO'
package other

import "testing"

func TestZuluOther(t *testing.T) {}
GO
for shard in all first second; do
    bash "$script" "$shard" -count=1 -v . ./other >"$shard.log"
    grep '^=== RUN' "$shard.log" | sort >"$shard.tests"
done
grep -qx '=== RUN   TestL' first.tests
grep -qx '=== RUN   TestM' second.tests
grep -qx '=== RUN   TestZuluOther' second.tests
grep -qx '=== RUN   FuzzInput/seed#0' second.tests
sort first.tests second.tests | diff -u all.tests -
if bash "$script" invalid .; then
    echo "invalid shard accepted" >&2
    exit 1
fi
