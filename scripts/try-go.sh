#!/usr/bin/env bash
# try-go.sh — what another Go would say of this tree, before the go line moves:
#
#   bash scripts/try-go.sh go1.28rc1
#
# Under that Go, in each module: build, vet, gofmt -l and go mod tidy -diff; and
# the GODEBUG settings each binary would carry. The go line decides those, so
# under a newer toolchain each one named is a default that Go has changed since,
# and the move of the go line takes the new one. It changes no file. Exit 0 = nothing to do, 1 = something was printed, 2 = no such Go.
# .github/workflows/upkeep.yml runs it against the newest Go of a newer minor.
set -uo pipefail
cd "$(dirname "$0")/.." || exit 2
[ $# -eq 1 ] || { echo "usage: bash scripts/try-go.sh goX.Y[.Z|rcN]" >&2; exit 2; }
export GOTOOLCHAIN="$1"
got="$(go env GOVERSION 2>&1 | tail -1 | tr -d '\r')"
[ "$got" = "$1" ] || { echo "try-go: GOTOOLCHAIN=$1 go is '$got'"; exit 2; }
gofmt="$(go env GOROOT | tr -d '\r' | tr '\\' '/')/bin/gofmt"
T="$(mktemp -d)" || exit 2
trap 'rm -rf "$T"' EXIT

# try NAME DIR CMD...: CMD in DIR, beside the others; a failure or any output is
# something to do. Its lines go to a file of its own, printed in order after.
n=0
try() {
  n=$((n + 1))
  local name=$1 dir=$2 o; shift 2
  o="$T/$(printf %03d "$n")"
  ( rc=0
    (cd "$dir" && "$@") >"$o.all" 2>&1 || rc=$?
    grep -v '^go: downloading ' "$o.all" >"$o.said"
    if [ "$rc" = 0 ] && [ ! -s "$o.said" ]; then echo "ok   $dir: $name"
    else echo "TODO $dir: $name (exit $rc)"; head -40 "$o.said" | sed 's/^/       /'; fi ) >"$o.txt" &
}
echo "try-go: $got"
mods=0
for f in */go.mod; do
  m="${f%/go.mod}"; mods=$((mods + 1))
  try build "$m" go build ./...
  try vet "$m" go vet ./...
  try "gofmt -l" "$m" "$gofmt" -l .
  try "go mod tidy -diff" "$m" go mod tidy -diff
done
wait
[ "$mods" -gt 0 ] || { echo "try-go: no module found"; exit 2; }
cat "$T"/*.txt
todo=0
[ "$(cat "$T"/*.txt | grep -c '^ok   ')" = "$n" ] || todo=1
for main in shingo-core/cmd/shingocore shingo-edge/cmd/shingoedge; do
  (cd "${main%%/*}" && go list -f '{{.ImportPath}}: DefaultGODEBUG={{.DefaultGODEBUG}}' "./${main#*/}") || todo=1
done
exit "$todo"
