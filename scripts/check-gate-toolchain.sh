#!/usr/bin/env bash
# tier: dev
# inputs: go.work */go.mod .golangci-lint-version Dockerfile.dev .github/workflows/*.yml .github/actions/*/action.yml scripts/gate.sh scripts/check-gate-toolchain.sh scripts/gate-linux-setup.sh
# side: linux
# check-gate-toolchain.sh — one Go toolchain for CI, the dev image and the
# gate's WSL steps: go.work's go line.
#
# Read from it, so nothing to hold but that they still do: every actions/setup-go
# step (`go-version-file: go.work`; a `go-version:` beside it would win over the
# file with only a warning, so none may stand), gate.sh's GATE_GO, the toolchain
# its WSL steps (race, sim) run under GOTOOLCHAIN and its format step takes gofmt
# from, and the go scripts/gate-linux-setup.sh installs.
#
# Copies, which cannot read it and are held to it: the five go.mod go lines (a
# module built alone reads its own) and Dockerfile.dev's golang image tag.
#
# Not checked: the host's own go, which a local gate's native steps run.
#
# golangci-lint the same way: .golangci-lint-version is its pin, read by every
# golangci-lint-action step (`version-file:`, joined to the step's
# working-directory; a `version:` beside it would win) and by the Linux side's
# setup. The setup checks each download against a sha256 of its own: a pin bump
# that brought no sha256 row fails here, as the setup would refuse it.
set -uo pipefail
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT" || exit 1
want="$(sed -n 's/^go[[:space:]]*//p' go.work | tr -d '\r')"
fail=0
bad() { echo "FAIL gate-toolchain: $*"; fail=1; }
[ -n "$want" ] || { echo "FAIL gate-toolchain: go.work has no go line; the check read nothing"; exit 1; }

# The copies.
mods=0
for f in */go.mod; do
  mods=$((mods + 1))
  v="$(sed -n 's/^go[[:space:]]*//p' "$f" | tr -d '\r')"
  [ "$v" = "$want" ] || bad "$f says go $v, go.work says $want: (cd ${f%/go.mod} && go mod edit -go=$want)"
done
[ "$mods" -eq 5 ] || bad "$mods */go.mod files found, want the five modules'"
v="$(sed -n 's/^FROM golang:\([^[:space:]]*\).*/\1/p' Dockerfile.dev | tr -d '\r')"
[ "$v" = "$want-alpine" ] || bad "Dockerfile.dev builds FROM golang:${v:-(no golang image)}, want golang:$want-alpine (go.work)"

# The readers. steps_of ACTION KEY...: one line per step that uses ACTION,
# "<file>:<line> <KEY's value>...", "-" for a key the step does not have. A step
# ends where the next list item at its own indent, or anything left of it,
# begins; comments and blank lines end nothing. What it did not see is not
# vouched for: it says so, and fails, when it read none or fewer than there are.
ci_files() { ls .github/workflows/*.yml .github/actions/*/action.yml; }
steps_of() {
  local action=$1 out uses steps; shift
  # shellcheck disable=SC2046
  out="$(awk -v action="$action" -v keys="$*" '
    function val(s) { sub(/^[^:]*:[[:space:]]*/, "", s); sub(/[[:space:]]+#.*$/, "", s); gsub(/["\047\r]/, "", s); gsub(/[[:space:]]/, "", s); return s == "" ? "(empty)" : s }
    function flush(i, l) { if (use) { l = at; for (i = 1; i <= nk; i++) l = l " " ((k[i] in v) ? v[k[i]] : "-"); print l } use = 0; split("", v) }
    BEGIN { nk = split(keys, k, " ") }
    FNR == 1 { flush(); ind = -1 }
    /^[[:space:]]*(#|\r?$)/ { next }
    { match($0, /^ */); n = RLENGTH; item = ($0 ~ /^ *- /) }
    n < ind || (item && n == ind) { flush(); ind = -1 }
    item && ind < 0 { ind = n }
    { key = $0; sub(/^[[:space:]]*(- )?/, "", key) }
    key ~ /^uses:/ && index(val(key), action "@") == 1 { use = 1; at = FILENAME ":" FNR }
    { for (i = 1; i <= nk; i++) if (index(key, k[i] ":") == 1) v[k[i]] = val(key) }
    END { flush() }' $(ci_files))"
  # shellcheck disable=SC2046
  uses="$(grep -hE "^[^#]*$action@" $(ci_files) | wc -l | tr -d ' ')"
  steps="$(printf '%s' "$out" | grep -c .)"
  [ "$steps" -gt 0 ] || { echo "no $action step found in .github; the check read nothing" >&2; return 1; }
  [ "$uses" = "$steps" ] || { echo "$uses lines use $action and the check read $steps steps: write the step as the others are" >&2; return 1; }
  printf '%s\n' "$out"
}
setups="$(steps_of actions/setup-go go-version-file go-version 2>&1)" || { bad "$setups"; setups=""; }
while read -r at file ver; do
  [ -n "$at" ] || continue
  [ "$file" = go.work ] || bad "$at: this setup-go step has go-version-file $file: give it \`go-version-file: go.work\`"
  [ "$ver" = - ] || bad "$at: this setup-go step has go-version $ver, which wins over go-version-file: delete the line"
done <<<"$setups"
grep -q '^GATE_GO="go$(sed -n .*"$ROOT/go.work"' scripts/gate.sh || bad "gate.sh no longer reads GATE_GO from go.work"
grep -q 'bin="$(GOTOOLCHAIN="$GATE_GO" go env GOROOT' scripts/gate.sh || bad "gate.sh's step_fmt no longer takes gofmt from GATE_GO's GOROOT"

# golangci-lint's readers and the Linux setup's pins.
lint="$(tr -d ' \r\n' <.golangci-lint-version 2>/dev/null)"; lint="${lint#v}"
case "$lint" in [0-9]*.[0-9]*.[0-9]*) ;; *) bad ".golangci-lint-version holds '$lint', want a full version such as 2.16.0" ;; esac
lints="$(steps_of golangci/golangci-lint-action version-file version working-directory 2>&1)" || { bad "$lints"; lints=""; }
while read -r at file ver dir; do
  [ -n "$at" ] || continue
  home=.golangci-lint-version; [ "$dir" = - ] || home=../$home
  [ "$file" = "$home" ] || bad "$at: this golangci-lint-action step has version-file $file: give it \`version-file: $home\`"
  [ "$ver" = - ] || bad "$at: this golangci-lint-action step has version $ver, which wins over version-file: delete the line"
done <<<"$lints"
setup="$(bash scripts/gate-linux-setup.sh --pins 2>&1)" || bad "scripts/gate-linux-setup.sh --pins failed: $setup"
rows=0
while read -r tool pin file sha; do
  [ -n "${tool:-}" ] || continue
  rows=$((rows + 1))
  case "$tool" in
    go) [ "$pin" = "$want" ] || bad "gate-linux-setup.sh installs go $pin, go.work's go line is $want" ;;
    golangci-lint) [ "$pin" = "$lint" ] || bad "gate-linux-setup.sh installs golangci-lint $pin, .golangci-lint-version is $lint" ;;
  esac
  [ "$sha" != none ] || bad "gate-linux-setup.sh has no sha256 for $file: add its row to SHA256 there, from the vendor's checksum list its header names"
done <<<"$setup"
[ "$rows" -eq 3 ] || bad "gate-linux-setup.sh --pins printed $rows rows, want 3 (go, golangci-lint, node)"
lines() { printf '%s' "$1" | grep -c .; }
[ "$fail" -eq 0 ] && echo "ok   gate-toolchain (go $want, go.work's: read by $(lines "$setups") CI setup-go steps, gate.sh's WSL steps and the Linux setup; held in $mods go.mod and Dockerfile.dev. golangci-lint $lint, .golangci-lint-version's: read by $(lines "$lints") CI steps and the Linux setup, which has a sha256 for each of its downloads)"
exit "$fail"
