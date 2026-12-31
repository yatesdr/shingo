#!/usr/bin/env bash
# tier: dev
# check-image-tags.sh — one tag for each container image the repo names in more
# than one file: a test, the gate and the dev stack then run the same Postgres,
# and the image CI pulls ahead is the one its tests ask for. The copies stay
# where they are read (a Go const, a compose file, a shell script cannot share
# one); this holds them to the home the row names. A mention in a comment is a
# copy too. CHANGELOG.md is a record and is not read.
#
# EXEMPT is a second pin on purpose: "<file> <image:tag> <why>". One that no
# longer stands fails, so the list only names what is there.
set -uo pipefail
cd "$(dirname "$0")/.." || exit 1
fail=0
bad() { echo "FAIL image-tags: $*"; fail=1; }

EXEMPT='shingo-core/internal/schemadump/restore_runbook_docker_test.go postgres:16.15-alpine the last minor without pg_attver, which the runbook test restores into
shingo-edge/deploy/db-migration-guard-test.sh alpine:3.20 the installers'"'"' own test, moved with them'

# copies IMAGE — "<file>:<line>:<image:tag>" for every mention in the tree. A
# tag opens with a one or two digit version, or is latest or alpine: a port
# (postgres:5432) is not one.
copies() {
  local tag='([0-9]{1,2}(\.[0-9]+)*(-[[:alnum:]._-]*[[:alnum:]])?|latest|alpine[0-9.]*)'
  git grep -noE "(^|[^[:alnum:]_./-])$1:$tag(\$|[^[:alnum:]])" -- . ':!CHANGELOG.md' ':!scripts/check-image-tags.sh' |
    sed -E "s/^([^:]*:[0-9]+:).?($1:$tag).?\$/\1\2/"
}
# row IMAGE HOME VALUE — VALUE is IMAGE's tag, read from HOME.
row() {
  local image=$1 home=$2 want=$3 all n=0 at tag file
  [ -n "$want" ] || { bad "$home names no $image image; the row read nothing"; return; }
  all="$(copies "$image")"
  while IFS= read -r at; do
    [ -n "$at" ] || continue
    file="${at%%:*}" tag="$image:${at##*:}"
    if printf '%s\n' "$EXEMPT" | grep -qF "$file $tag "; then continue; fi
    n=$((n + 1))
    [ "$tag" = "$want" ] || bad "${at%":$tag"} names $tag, $home names $want: write $want there, or move them all"
  done <<<"$all"
  [ "$n" -ge 2 ] || bad "$n copies of $image found, want at least two: the row holds nothing"
  summary="${summary:+$summary; }$want in $n places"
}
summary=""
row postgres scripts/gate.sh "$(sed -n 's/^PG_IMAGE="\(postgres:[^"]*\)".*/\1/p' scripts/gate.sh)"
row alpine Dockerfile.dev "$(sed -n 's/^FROM \(alpine:[^[:space:]]*\).*/\1/p' Dockerfile.dev)"
while read -r file tag _; do
  git grep -qF "$tag" -- "$file" || bad "EXEMPT names $tag in $file, which is not there: delete its line here"
done <<<"$EXEMPT"
[ "$fail" -eq 0 ] && echo "ok   image-tags ($summary; $(printf '%s\n' "$EXEMPT" | grep -c .) exempt by name)"
exit "$fail"
