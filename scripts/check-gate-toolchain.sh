#!/usr/bin/env bash
# tier: dev
# inputs: go.work */go.mod Dockerfile.dev .github/workflows/*.yml .github/actions/*/action.yml scripts/gate.sh scripts/check-gate-toolchain.sh scripts/gate-linux-setup.sh
# side: linux
# check-gate-toolchain.sh — one Go toolchain for CI, the dev image and the
# gate's WSL steps: go.work's go line.
#
# Read from it, so nothing to hold but that they still do: every actions/setup-go
# step (`go-version-file: go.work`; a `go-version:` beside it would win over the
# file with only a warning, so none may stand), gate.sh's GATE_GO, the toolchain
# its WSL steps (race, sim) run under GOTOOLCHAIN, and the go
# scripts/gate-linux-setup.sh installs.
#
# Copies, which cannot read it and are held to it: the five go.mod go lines (a
# module built alone reads its own) and Dockerfile.dev's golang image tag.
#
# Not checked: the host's own go, which a local gate's native steps run.
#
# The Linux side's setup (scripts/gate-linux-setup.sh --pins) also installs the
# golangci-lint every golangci-lint-action in CI downloads, and checks each
# download against a sha256 of its own: this holds that pin to CI's and fails a
# pin bump that brought no sha256 row, which the setup would refuse.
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

# The readers. One line per setup-go step: "<file>:<line> <go-version-file> <go-version>",
# "-" for an input the step does not have. A step ends where the next list item
# at its own indent, or anything left of it, begins; comments and blank lines
# end nothing.
setups="$(awk '
  function val(s) { sub(/^[^:]*:[[:space:]]*/, "", s); sub(/[[:space:]]+#.*$/, "", s); gsub(/["\047\r]/, "", s); return s == "" ? "(empty)" : s }
  function flush() { if (use) print at, (file == "" ? "-" : file), (ver == "" ? "-" : ver); use = 0; file = ver = "" }
  FNR == 1 { flush(); ind = -1 }
  /^[[:space:]]*(#|\r?$)/ { next }
  { match($0, /^ */); n = RLENGTH; item = ($0 ~ /^ *- /) }
  n < ind || (item && n == ind) { flush(); ind = -1 }
  item && ind < 0 { ind = n }
  /^[[:space:]]*(- )?uses:[[:space:]]*["\047]?actions\/setup-go@/ { use = 1; at = FILENAME ":" FNR }
  /^[[:space:]]*(- )?go-version-file:/ { file = val($0) }
  /^[[:space:]]*(- )?go-version:/ { ver = val($0) }
  END { flush() }' .github/workflows/*.yml .github/actions/*/action.yml)"
[ -n "$setups" ] || { echo "FAIL gate-toolchain: no actions/setup-go step found in .github; the check read nothing"; exit 1; }
# What the step reader above did not see is not vouched for.
uses="$(grep -hE '^[^#]*actions/setup-go@' .github/workflows/*.yml .github/actions/*/action.yml | wc -l | tr -d ' ')"
steps="$(printf '%s\n' "$setups" | wc -l | tr -d ' ')"
[ "$uses" = "$steps" ] || bad "$uses lines use actions/setup-go and the check read $steps steps: write the step as the others are"
while read -r at file ver; do
  [ "$file" = go.work ] || bad "$at: this setup-go step has go-version-file $file: give it \`go-version-file: go.work\`"
  [ "$ver" = - ] || bad "$at: this setup-go step has go-version $ver, which wins over go-version-file: delete the line"
done <<<"$setups"
grep -q '^GATE_GO="go$(sed -n .*"$ROOT/go.work"' scripts/gate.sh || bad "gate.sh no longer reads GATE_GO from go.work"

# The Linux setup's pins. lint_pins: "<workflow>: <version>" for every
# golangci-lint-action step's version, v dropped.
lint_pins="$(awk 'FNR == 1 { n = 0 }
  /golangci\/golangci-lint-action@/ { n = 8; next }
  n > 0 && /^[[:space:]]*version:/ { v = $2; gsub(/["\047]/, "", v); sub(/^v/, "", v); print FILENAME ": " v; n = 0; next }
  n > 0 { n-- }' .github/workflows/*.yml | tr -d '\r')"
[ -n "$lint_pins" ] || bad "no golangci-lint-action version found in .github/workflows; the check read nothing"
setup="$(bash scripts/gate-linux-setup.sh --pins 2>&1)" || bad "scripts/gate-linux-setup.sh --pins failed: $setup"
rows=0 setup_lint=""
while read -r tool pin file sha; do
  [ -n "${tool:-}" ] || continue
  rows=$((rows + 1))
  case "$tool" in
    go) [ "$pin" = "$want" ] || bad "gate-linux-setup.sh installs go $pin, go.work's go line is $want" ;;
    golangci-lint)
      setup_lint="$pin"
      while IFS= read -r lp; do
        [ -n "$lp" ] && [ "${lp##* }" != "$pin" ] && bad "${lp%%: *}: golangci-lint-action version ${lp##* }, gate-linux-setup.sh installs $pin (lint.yml is its pin)"
      done <<<"$lint_pins" ;;
  esac
  [ "$sha" != none ] || bad "gate-linux-setup.sh has no sha256 for $file: add its row to SHA256 there, from the vendor's checksum list its header names"
done <<<"$setup"
[ "$rows" -eq 3 ] || bad "gate-linux-setup.sh --pins printed $rows rows, want 3 (go, golangci-lint, node)"
[ "$fail" -eq 0 ] && echo "ok   gate-toolchain (go $want, go.work's: read by $steps CI setup-go steps, gate.sh's WSL steps and the Linux setup; held in $mods go.mod and Dockerfile.dev. golangci-lint ${setup_lint:-?} ($(printf '%s\n' "$lint_pins" | wc -l | tr -d ' ') CI pins), a sha256 for each of the Linux setup's downloads)"
exit "$fail"
