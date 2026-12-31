#!/usr/bin/env bash
# tier: push
# check-go-fix.sh — `go fix` has nothing left to change.
#
# Since Go 1.26 `go fix` rewrites code to what the go line's language and
# library offer: new(v), errors.AsType, range over an int, slices, maps, min
# and max. It keeps behaviour; a fix that would not is an alternative it names
# and does not take. A tree it finds nothing in has one way to write each of
# those, and the next Go's rewrites arrive with the go line, in its own change.
#
# Every tag a //go:build line names is in one of two sets: SIM, for the
# packages that name one of its tags, and MAIN, for every package. A tag in
# neither fails here, since its files would be read by nothing. A file for
# another operating system is not read.
#
# A package's fixes are all taken or none: when two of them touch, `go fix`
# writes neither and says "skipped" on stderr, with an empty diff. That is a
# finding too. Run one analyzer at a time there: go fix -NAME (names: go tool
# fix help).
#
# Exit 0 = nothing to change; 1 = something to change, or a package did not load.
set -uo pipefail

ROOT="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
MODULES="protocol shared shingo-core shingo-edge integration"
MAIN="docker,lockcheck,explain,shots,deps,measure,probe"
SIM="sim,race"
PLATFORM=" ignore gc cgo unix windows linux darwin freebsd amd64 arm64 arm 386 "

T="$(mktemp -d)"
trap 'rm -rf "$T"' EXIT
failed=0

# one MODULE TAGS PACKAGE...: what go fix would change there, in $T/<module>.<tags>/, with its exit
# code: 1 on a diff, a skipped fix or a package that did not load.
one() {
  local m=$1 tags=$2 d="$T/$1.$2"; shift 2
  mkdir "$d"
  echo "cd $m && go fix -tags $tags $*" >"$d/cmd"
  (cd "$ROOT/$m" && go fix -diff -tags "$tags" "$@") >"$d/diff" 2>"$d/err"
  echo $? >"$d/rc"
}

for m in $MODULES; do
  lines="$(cd "$ROOT/$m" && grep -rE --include='*.go' --exclude-dir=node_modules -m1 '^//go:build ' .)"
  while read -r tag; do
    [ -n "$tag" ] || continue
    case ",$MAIN,$SIM,$PLATFORM" in *",$tag,"* | *" $tag "*) ;; *)
      echo "FAIL go fix: $m has a //go:build line naming $tag, in neither tag set of scripts/check-go-fix.sh: add it to one"
      failed=1 ;;
    esac
  done <<<"$(printf '%s\n' "$lines" | sed -n 's#^[^:]*://go:build ##p' | grep -oE '[A-Za-z_][A-Za-z0-9_.]*' | sort -u)"
  one "$m" "$MAIN" ./... &
  pkgs="$(printf '%s\n' "$lines" | grep -E "[ (!](${SIM//,/|})([ )]|\$)" | sed 's#/[^/]*:.*##' | sort -u)"
  # shellcheck disable=SC2086 # pkgs is a list of package directories
  [ -z "$pkgs" ] || one "$m" "$SIM" $pkgs &
done
wait

read_sets=0
for d in "$T"/*/; do
  read_sets=$((read_sets + 1))
  [ "$(cat "$d/rc")" = 0 ] && [ ! -s "$d/diff" ] && continue
  failed=1
  echo "FAIL go fix has changes. Take them, read the diff, and move out any comment it left inside a call:"
  sed 's/^/  /' "$d/cmd"
  grep -v '^go: downloading' "$d/err" | cat - "$d/diff" | sed 's/^/    /' | head -60
done
[ "$read_sets" -ge 5 ] || { echo "FAIL go fix: read $read_sets module sets, want at least one for each of: $MODULES"; failed=1; }
[ "$failed" -eq 0 ] && echo "ok   go fix ($read_sets module sets, nothing to change)"
exit "$failed"
