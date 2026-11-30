#!/usr/bin/env bash
# tier: dev
# inputs: scripts/gate*.sh scripts/gate-skips.txt scripts/gate-os-tests.txt scripts/golangci-run.sh scripts/check-gate-logs.sh
# side: linux
# check-gate-logs.sh — pins scripts/gate-logs.sh: the rule that says which test
# printed each line of a go test log, the readers in scripts/gate.sh that take
# a failing test's lines through it (excerpt_failures, harness_verdict, read
# out of gate.sh and run here), and the skip check every test step ends with
# (the owner's rule, 2026-11-28: no green over a test a tier skipped).
#
# The logs are real: a fixture module of two packages, run by `go test` once
# plain and once verbose (-v). A plain log prints a failing test's lines after
# its report, and no skip at all; a verbose one prints them before it, under
# the test's own headers, with parallel tests interleaved.
#
#   1. excerpt_failures names each failing leaf with its assertion lines, in
#      both logs: a parallel test, a parallel subtest; not a line of another
#      test, nor of a test of the same name in the other package
#   2. harness_verdict counts the connect-shaped failure and quotes an
#      "other" failure's own assertions, in both logs, never a neighbour's;
#      TestC fails beside a connect-shaped TestConnect and stays "other" (the
#      reader before this one matched `--- FAIL: TestC` by prefix and counted
#      TestC as connect-shaped: a real failure told to re-run)
#   3. skips_of records each skip with its package and its own message: a
#      planted tool-skip interleaved with a failing test, a parallel subtest,
#      two in the other package; none from a plain log
#   4. skips_judge: a listed skip and a listed test's subtest are quiet; a test
#      gate-os-tests.txt names for the other side is quiet, for this side red;
#      a listed test skipping for a reason its line does not name is red; a
#      line with no phrase or no why is malformed; with no list, all are red
#   5. skips_check fails the step naming the test, its message and the fix,
#      kept for the run's logs; green when all are listed, counting them; red
#      on a plain log, which cannot show a skip
#   6. a tier end to end: a fixture tree's `gate.sh test` is red over a planted
#      tool-skip, naming it and the kept report on its last line; green with
#      it listed, the count in its ok line; a failing assertion's line in the
#      excerpt of a verbose run
#   7. every line of the real scripts/gate-skips.txt parses, and its test and
#      phrase are in its package's _test.go files as written (an expiry by
#      symbol: renaming the test or rewording the skip fails here)
set -u
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT" || exit 1
TMP="$(mktemp -d 2>/dev/null || mktemp -d -t gatelogs)"
trap 'rm -rf "$TMP"' EXIT
# Nothing of a gate this pin may be running inside reaches case 6's.
unset GATE_SIDE GATE_LOCK GATE_LOCK_HELD GATE_NO_LOCK GATE_IN_MIRROR GATE_MIRROR_TREE GATE_MIRROR_SOURCE \
      GATE_TIMING_TOKEN GATE_LINUX_SETUP GATETIME_BIN GATE_MODULES GATE_DOCKER_ORDER_LOG \
      GATE_RUN_KEPT GATE_TIER GATE_TESTSET GATE_TESTSET_DIR

fails=0
fail() { echo "  FAIL gate-logs: $*"; fails=$((fails + 1)); }

. "$ROOT/scripts/gate-logs.sh"
for fn in excerpt_failures harness_verdict; do
  src="$(sed -n "/^$fn() {\$/,/^}\$/p" "$ROOT/scripts/gate.sh")"
  [ -n "$src" ] || { echo "  FAIL gate-logs: scripts/gate.sh has no $fn() to read"; exit 1; }
  eval "$src"
done

# ── The fixture ──────────────────────────────────────────────────────────
F="$TMP/fixture"
mkdir -p "$F/a" "$F/b"
printf 'module fixture\n\ngo 1.25.0\n' >"$F/go.mod"
cat >"$F/a/a_test.go" <<'EOF'
package a

import (
	"os/exec"
	"testing"
	"time"
)

// aLogged and bLogged interleave TestA's lines with TestB's in a verbose log
// whatever the scheduler does: A logs, B logs and skips, A fails.
var aLogged, bLogged = make(chan struct{}), make(chan struct{})

func wait(t *testing.T, c chan struct{}) {
	select {
	case <-c:
	case <-time.After(20 * time.Second):
		t.Log("the other test never came")
	}
}

func TestA(t *testing.T) {
	t.Parallel()
	t.Log("chatter in A")
	close(aLogged)
	wait(t, bLogged)
	t.Errorf("boom in A")
}

func TestB(t *testing.T) {
	t.Parallel()
	defer close(bLogged)
	wait(t, aLogged)
	if _, err := exec.LookPath("shingo-fixture-tool-xyz"); err != nil {
		t.Skip("shingo-fixture-tool-xyz not on PATH")
	}
}

func TestC(t *testing.T) {
	t.Run("sub1", func(t *testing.T) { t.Parallel(); t.Skip("sub1 skips by design") })
	t.Run("sub2", func(t *testing.T) { t.Parallel(); t.Log("log in sub2"); t.Fatal("sub2 fails") })
}

func TestConnect(t *testing.T) {
	t.Parallel()
	t.Fatalf("open the store: dial tcp 127.0.0.1:1: connect: connection refused")
}
EOF
cat >"$F/b/b_test.go" <<'EOF'
package b

import "testing"

func TestA(t *testing.T) { t.Log("the other package's TestA passes") }

func TestListed(t *testing.T) { t.Skip("FIXTURE_LISTED not set; run it by hand") }

func TestOnlyOnOther(t *testing.T) { t.Skip("this side cannot run it") }
EOF
# -parallel 4: TestA and TestB wait on each other, so both must run at once.
( cd "$F" && GOWORK=off GOFLAGS= go test -count=1 -parallel 4 ./... >"$TMP/plain.log" 2>&1 )
( cd "$F" && GOWORK=off GOFLAGS= go test -v -count=1 -parallel 4 ./... >"$TMP/v.log" 2>&1 )
for shape in plain v; do
  grep -q -- '--- FAIL: TestA' "$TMP/$shape.log" \
    || { echo "  FAIL gate-logs: the fixture's $shape run did not run (no --- FAIL: TestA):"; sed 's/^/    /' "$TMP/$shape.log" | head -20; exit 1; }
done
grep -q '^=== NAME  TestA' "$TMP/v.log" || fail "the verbose fixture log does not interleave TestA with TestB (no === NAME  TestA): case 1 proves less than it says"
# The fixture's own line numbers, as the logs print them.
# at FILE SOURCE-TEXT MESSAGE — "FILE:N: MESSAGE", N being the line of FILE
# (under the fixture) that holds SOURCE-TEXT.
at() { echo "${1##*/}:$(grep -n -F "$2" "$F/$1" | head -1 | cut -d: -f1): $3"; }
A1="$(at a/a_test.go 't.Log("chatter in A")' 'chatter in A')" A2="$(at a/a_test.go 't.Errorf("boom in A")' 'boom in A')"
C1="$(at a/a_test.go 't.Run("sub2"' 'log in sub2')" C2="$(at a/a_test.go 't.Run("sub2"' 'sub2 fails')"

# ── 1. the failure excerpt ───────────────────────────────────────────────
# block OUT TEST — the lines excerpt_failures printed under TEST's header,
# joined with |.
block() {
  awk -v h="  --- FAIL: $2 (" 'index($0, h) == 1 { on = 1; next } on && /^      / { sub(/^ +/, ""); s = s (s == "" ? "" : "|") $0; next } { on = 0 } END { print s }' <<<"$1"
}
for shape in plain v; do
  out="$(excerpt_failures "$TMP/$shape.log")"
  [ "$(block "$out" TestA)" = "$A1|$A2" ] \
    || fail "$shape log: the excerpt does not show TestA's two lines and only those (got [$(block "$out" TestA)]): $out"
  [ "$(block "$out" TestC/sub2)" = "$C1|$C2" ] \
    || fail "$shape log: the excerpt does not show TestC/sub2's two lines and only those (got [$(block "$out" TestC/sub2)]): $out"
  case "$out" in
    *"shingo-fixture-tool-xyz"*|*"the other package"*) fail "$shape log: the excerpt holds a line of another test: $out" ;;
  esac
done

# ── 2. the docker failure classifier ─────────────────────────────────────
for shape in plain v; do
  out="$(harness_verdict "$TMP/$shape.log")"
  echo "$out" | grep -q '^HARNESS: 1 of 3 failing tests are connect failures' \
    || fail "$shape log: harness_verdict did not count 1 connect failure of 3: $out"
  echo "$out" | awk '/^    TestA$/ { a = 1; next } /^    [A-Z]/ { a = 0 } a && /boom in A/ { ok = 1 } END { exit !ok }' \
    || fail "$shape log: harness_verdict does not quote TestA's own assertion: $out"
  case "$out" in
    *"shingo-fixture-tool-xyz"*|*"TestConnect"*) fail "$shape log: harness_verdict quotes a neighbour's line, or counts the connect failure as other: $out" ;;
  esac
done

# ── 3. every skip, with its package and its own message ──────────────────
T=$'\t'
TOOL="$(at a/a_test.go 't.Skip("shingo-fixture-tool-xyz' 'shingo-fixture-tool-xyz not on PATH')"
recs="$(skips_of "$TMP/v.log")"
for want in "fixture/a${T}TestB${T}$TOOL" \
            "fixture/a${T}TestC/sub1${T}$(at a/a_test.go 't.Run("sub1"' 'sub1 skips by design')" \
            "fixture/b${T}TestListed${T}$(at b/b_test.go 'FIXTURE_LISTED' 'FIXTURE_LISTED not set; run it by hand')" \
            "fixture/b${T}TestOnlyOnOther${T}$(at b/b_test.go 'this side cannot' 'this side cannot run it')"; do
  printf '%s\n' "$recs" | grep -qxF -- "$want" || fail "skips_of did not record [$want]: $recs"
done
[ "$(printf '%s\n' "$recs" | sed '/^$/d' | wc -l | tr -d ' ')" = 4 ] || fail "skips_of recorded other than the 4 skips: $recs"
[ -z "$(skips_of "$TMP/plain.log")" ] || fail "skips_of found a skip in a plain log, which prints none"

# ── 4. the lists ─────────────────────────────────────────────────────────
printf '%s\n' "$recs" >"$TMP/recs"
cat >"$TMP/list" <<'EOF'
# a comment, and a blank line

fixture/b TestListed FIXTURE_LISTED not set | run by hand
fixture/a TestC sub1 skips by design | a subtest goes with its test
EOF
printf 'fixture/b TestOnlyOnOther windows it runs on the other side\n' >"$TMP/os"
judge() { skips_judge "$1" "$2" "$3" <"$TMP/recs"; }
out="$(judge linux "$TMP/list" "$TMP/os")"
{ [ "$(printf '%s\n' "$out" | grep -c '^BAD')" = 1 ] && printf '%s\n' "$out" | grep -qxF "BAD${T}fixture/a TestB: $TOOL"; } \
  || fail "the planted tool-skip is not the one red skip: $out"
printf '%s\n' "$out" | grep -qx "SUM${T}4${T}3" || fail "the judge did not count 4 skips, 3 of them listed: $out"
judge windows "$TMP/list" "$TMP/os" | grep -qF "BAD${T}fixture/b TestOnlyOnOther: " \
  || fail "a test gate-os-tests.txt names for windows skipped on windows, and was quiet"
printf 'fixture/b TestListed run it by hand, because | the phrase is not its message\n' >"$TMP/list2"
judge linux "$TMP/list2" /dev/null | grep -qF "BAD${T}fixture/b TestListed: " \
  || fail "a listed test that skipped for a reason its line does not name was quiet"
printf 'fixture/b TestListed FIXTURE_LISTED not set\nfixture/b TestListed | no phrase\n' >"$TMP/list3"
[ "$(judge linux "$TMP/list3" /dev/null | grep -c '^LIST')" = 2 ] || fail "a line with no why, or with no phrase, was read as a line"
judge linux "$TMP/nothere" /dev/null | grep -qx "SUM${T}4${T}0" || fail "with no list to read, not every skip was red"

# ── 5. the step's check ──────────────────────────────────────────────────
mkdir -p "$TMP/root/.gate" "$TMP/root/scripts"
cp "$TMP/list" "$TMP/root/scripts/gate-skips.txt"; cp "$TMP/os" "$TMP/root/scripts/gate-os-tests.txt"
out="$(ROOT="$TMP/root" skips_check unit linux "$TMP/v.log")"; rc=$?
{ [ "$rc" -ne 0 ] && echo "$out" | grep -qxF "FAIL unit — 1 skipped test on the linux side that this tier is meant to run:" \
    && echo "$out" | grep -qxF "    fixture/a TestB: $TOOL" && echo "$out" | grep -q '^  fix: give the linux side what each message names' \
    && [ "$out" = "$(cat "$TMP/root/.gate/skips-unit.out" 2>/dev/null)" ]; } \
  || fail "skips_check did not fail the step naming the test, its message and the fix, kept in .gate/skips-unit.out (exit $rc): $out"
echo 'fixture/a TestB shingo-fixture-tool-xyz not on PATH | listed for this case' >>"$TMP/root/scripts/gate-skips.txt"
out="$(ROOT="$TMP/root" skips_check unit linux "$TMP/v.log" && echo "note=$SKIPS_NOTE")"; rc=$?
{ [ "$rc" -eq 0 ] && [ "$out" = "note=4 skipped, each listed by design" ] && [ ! -e "$TMP/root/.gate/skips-unit.out" ]; } \
  || fail "with every skip listed the check was not green and quiet, counting 4 (exit $rc): $out"
out="$(ROOT="$TMP/root" skips_check unit linux "$TMP/plain.log")"; rc=$?
{ [ "$rc" -ne 0 ] && echo "$out" | grep -q 'cannot show which tests skipped'; } \
  || fail "a plain log (no -v) was read as no skips (exit $rc): $out"

# ── 6. a tier, end to end ────────────────────────────────────────────────
# A fixture tree with this tree's gate scripts and no list of its own runs
# `gate.sh test protocol`: the unit step, as every tier runs it.
if command -v go >/dev/null 2>&1 && command -v node >/dev/null 2>&1; then
  G="$TMP/gate"
  mkdir -p "$G/scripts" "$G/protocol"
  cp "$ROOT"/scripts/gate*.sh "$ROOT"/scripts/golangci-run.sh "$ROOT"/scripts/gate-os-tests.txt "$G/scripts/"
  printf 'module fixture/protocol\n\ngo 1.25.0\n' >"$G/protocol/go.mod"
  cat >"$G/protocol/p_test.go" <<'EOF'
package protocol

import (
	"os/exec"
	"testing"
)

func TestAnswer(t *testing.T) {
	if 6*7 != 42 {
		t.Fatal("wrong answer")
	}
}

// TestPlanted is a tool-skip no list names, as a new one would be.
func TestPlanted(t *testing.T) {
	if _, err := exec.LookPath("shingo-fixture-tool-xyz"); err != nil {
		t.Skip("shingo-fixture-tool-xyz not on PATH")
	}
}
EOF
  fgate() {
    ( cd "$G" && GATE_STEPS_LOG= GATE_LOCK_DIR="$TMP/gate.lock" GATE_TIMING_DIR="$TMP/gate.timing" GATE_SIDE=windows \
        GOWORK=off bash scripts/gate.sh test protocol 2>&1 )
  }
  side="$(skips_side)"
  PL="p_test.go:$(grep -n -F 't.Skip("shingo-fixture-tool-xyz' "$G/protocol/p_test.go" | cut -d: -f1): shingo-fixture-tool-xyz not on PATH"
  out="$(fgate)"; rc=$?
  { [ "$rc" -ne 0 ] && echo "$out" | grep -qxF "    fixture/protocol TestPlanted: $PL" \
      && echo "$out" | grep -q '^  fix: ' && echo "$out" | grep -q '^gate: FAILED — unit: skips-unit.out\.'; } \
    || fail "a tier did not fail over a planted tool-skip, naming it and its kept report (exit $rc): $out"
  echo "fixture/protocol TestPlanted shingo-fixture-tool-xyz not on PATH | listed for this case" >"$G/scripts/gate-skips.txt"
  out="$(fgate)"; rc=$?
  { [ "$rc" -eq 0 ] && echo "$out" | grep -qx 'ok   tests (1 skipped, each listed by design)'; } \
    || fail "with the skip listed the tier was not green, counting it (exit $rc): $out"
  sed -i 's/!= 42/!= 41/' "$G/protocol/p_test.go"
  out="$(fgate)"; rc=$?
  WA="p_test.go:$(grep -n -F 't.Fatal("wrong answer")' "$G/protocol/p_test.go" | cut -d: -f1): wrong answer"
  { [ "$rc" -ne 0 ] && echo "$out" | awk -v w="      $WA" '/^  --- FAIL: TestAnswer / { getline; if ($0 == w) ok = 1 } END { exit !ok }'; } \
    || fail "a failing assertion's line is not under its test in a verbose run's excerpt (exit $rc): $out"
  [ "$side" = linux ] || [ "$side" = windows ] || fail "skips_side said '$side'"
else
  fail "case 6 needs go and node on PATH"
fi

# ── 7. the real list ─────────────────────────────────────────────────────
out="$(skips_judge linux "$ROOT/scripts/gate-skips.txt" /dev/null </dev/null | grep '^LIST')"
[ -z "$out" ] || fail "scripts/gate-skips.txt has lines that are not <package> <test> <phrase> | <why>: $out"
n=0
while IFS= read -r l; do
  case "$l" in ''|'#'*) continue ;; esac
  n=$((n + 1))
  head="${l%% | *}" pkg="${l%% *}"; rest="${head#* }"; test="${rest%% *}" phrase="${rest#* }"
  dir="${pkg#shingo/}"
  # Core's and the Edge's module paths are not their directories.
  case "$dir" in
    shingocore/*) dir="shingo-core/${dir#shingocore/}" ;;
    shingoedge/*) dir="shingo-edge/${dir#shingoedge/}" ;;
  esac
  grep -qs "^func $test(" "$ROOT/$dir"/*_test.go \
    || fail "gate-skips.txt names $pkg $test, and $dir has no func $test: take its line out with the test"
  grep -qsF -- "$phrase" "$ROOT/$dir"/*_test.go \
    || fail "gate-skips.txt names $pkg $test skipping with \"$phrase\", which no _test.go in $dir says: reword the line with the skip"
done <"$ROOT/scripts/gate-skips.txt"
[ "$n" -gt 0 ] || fail "scripts/gate-skips.txt names no skip; the census of 2026-11-28 found 16 by design on the Linux side"

if [ "$fails" -eq 0 ]; then
  echo "ok   gate-logs (a failing test's lines and every skip, from plain and verbose go test logs alike; a planted tool-skip fails a tier, a listed one does not; the $n lines of gate-skips.txt name tests and messages that exist)"
  exit 0
fi
exit 1
