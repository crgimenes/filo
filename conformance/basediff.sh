#!/bin/bash
# basediff.sh: compare the working tree with the engine of a git revision.
set -euo pipefail

usage() {
	cat <<'USAGE'
usage: conformance/basediff.sh [-h] [rev] [go test flags...]

Runs testdata/basediff against two engines in one process: the working
tree, and the one at git revision rev (default HEAD), renamed filobase.
Every corpus case, example and generated program must give the same value,
error, position, steps and globals, as a tree and as a unit, at every step
and recursion limit swept; corrupted units must load and run alike.

Output: go test's. Exit status: go test's.

  rev               the revision to compare with (default HEAD)
  go test flags     passed on, e.g. -run TestSmall -v (default -timeout 60m)

Example: conformance/basediff.sh trunk -run 'TestSmall|TestCorpus'
USAGE
}

case "${1:-}" in
-h | --help)
	usage
	exit 0
	;;
esac

root=$(cd "$(dirname "$0")/.." && pwd)
rev=HEAD
if [ $# -gt 0 ] && [ "${1#-}" = "$1" ]; then
	rev=$1
	shift
fi
git -C "$root" rev-parse --verify --quiet "$rev^{commit}" >/dev/null || {
	echo "basediff: no such revision: $rev" >&2
	exit 2
}

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir "$work/base" "$work/run"

git -C "$root" archive "$rev" | tar -x -C "$work/base"
# one module path per engine: the base takes another name
sed -i.orig 's#^module github.com/crgimenes/filo$#module filobase#' "$work/base/go.mod"
find "$work/base" -name '*.go' -exec sed -i.orig 's#"github.com/crgimenes/filo\([/"]\)#"filobase\1#g' {} +
find "$work/base" -name '*.orig' -delete

cp "$root"/conformance/testdata/basediff/*.go "$work/run/"
goversion=$(sed -n 's/^go //p' "$root/go.mod")
cat >"$work/run/go.mod" <<MOD
module basediff

go $goversion

require (
	filobase v0.0.0
	github.com/crgimenes/filo v0.0.0
)

replace filobase => $work/base

replace github.com/crgimenes/filo => $root
MOD
cp "$root/go.sum" "$work/run/go.sum"

cd "$work/run"
go mod tidy >/dev/null
if [ $# -eq 0 ]; then
	set -- -timeout 60m
fi
echo "basediff: working tree against $rev ($(git -C "$root" rev-parse --short "$rev"))" >&2
FILO_ROOT=$root go test -count 1 "$@" .
