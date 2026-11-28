#!/usr/bin/env bash
# tier: dev
# inputs: scripts/gate-logs.sh scripts/gate.sh scripts/check-gate-logs.sh
# side: linux
# check-gate-logs.sh — pins scripts/gate-logs.sh, the rule that says which test
# printed each line of a go test log, and the readers in scripts/gate.sh that
# take a failing test's lines through it (excerpt_failures, harness_verdict),
# read out of gate.sh and run here.
#
# The logs are real: a fixture module of two packages, run by `go test` once
# plain and once verbose (-v). A plain log prints a failing test's lines after
# its report; a verbose one before it, under the test's own headers, with
# parallel tests interleaved.
#
#   1. excerpt_failures names each failing leaf with its assertion lines, in
#      both logs: a parallel test, a parallel subtest; not a line of another
#      test, nor of a test of the same name in the other package
#   2. harness_verdict counts the connect-shaped failure and quotes an
#      "other" failure's own assertions, in both logs, never a neighbour's;
#      TestC fails beside a connect-shaped TestConnect and stays "other" (the
#      reader before this one matched `--- FAIL: TestC` by prefix and counted
#      TestC as connect-shaped: a real failure told to re-run)
set -u
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT" || exit 1
TMP="$(mktemp -d 2>/dev/null || mktemp -d -t gatelogs)"
trap 'rm -rf "$TMP"' EXIT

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
ln() { echo "a_test.go:$(grep -n -F "$1" "$F/a/a_test.go" | head -1 | cut -d: -f1): $2"; }
A1="$(ln 't.Log("chatter in A")' 'chatter in A')" A2="$(ln 't.Errorf("boom in A")' 'boom in A')"
C1="$(ln 't.Run("sub2"' 'log in sub2')" C2="$(ln 't.Run("sub2"' 'sub2 fails')"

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

if [ "$fails" -eq 0 ]; then
  echo "ok   gate-logs (a failing test's lines, from plain and verbose go test logs alike: the excerpt and the docker classifier)"
  exit 0
fi
exit 1
