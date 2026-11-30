#!/usr/bin/env bash
# tier: dev
# inputs: scripts/gate.sh scripts/gate-lock.sh scripts/gate-timing.sh scripts/check-gate-lock.sh shared/scripts/gatetime/*
# side: linux
# check-gate-lock.sh — pins scripts/gate-lock.sh, the machine gate lock a run
# takes only when it asks (GATE_LOCK=1) and the one-gate-per-worktree record
# every heavy run holds, and their wiring into scripts/gate.sh.
#
# Every case runs against a PRIVATE lock directory (GATE_LOCK_DIR in a temp
# dir) with second-scale windows, so this guard neither waits on nor disturbs
# the real lock — which the gate running it (`gate.sh scripts` / `full`) holds
# when that gate asked for it. Cases 1-7 pin the mechanism a run opts into, so
# they run with GATE_LOCK=1; case 8 runs without it, as a gate does by default.
#
#   1. acquire writes the owner record; release removes the lock
#   1b. a bare `wait` in the holder returns (the heartbeat is no job of it)
#   2. a second acquirer waits, names the holder, and gets the lock on release
#   3. a SIGKILLed holder's heartbeat stops and a waiter takes the stale lock
#   4. a run nested inside the holder's (GATE_LOCK_HELD) does not wait on it,
#      through gate.sh too; an outsider times out and gate.sh says why
#   4b. a nested run keeps the heartbeat while it lives, the holder SIGKILLed,
#      lock-status names it, and its release removes its record (R47)
#   5. `gate.sh fmt` and `gate.sh lock-status` never take the lock
#   6. while a timed run holds the timing flag (scripts/gate-timing.sh) a heavy
#      mode refuses and names the holder, lock or no lock (GATE_LOCK unset,
#      GATE_LOCK=1, GATE_NO_LOCK=1); the timed run's own gate (its token) runs;
#      fmt, scope, order, cachescope and lock-status never refuse; a stale
#      heartbeat does not refuse; and the real writer, `gatetime run`, holds
#      the flag gate.sh reads
#   7. a heavy run writes its selection line and stamps its total line, with
#      the timed run's load under `gatetime run`, and `gatetime compare`
#      reads four such runs by their selection lines
#   8. with no GATE_LOCK a run beside a holder neither waits nor touches the
#      lock, through the library and through gate.sh; GATE_NO_LOCK=1 skips it
#      even beside GATE_LOCK=1 (owner, 2026-11-29: the lock is opt-in)
#   9. one gate per worktree, lock or no lock: while a gate is live in a
#      worktree a heavy mode there refuses at once, naming it, and leaves its
#      record as it was; the same mode in another worktree runs and releases
#      its own record; fmt and lock-status run; a gate under the holder's token
#      (a guard's) runs; a SIGKILLed holder's record goes stale and the next
#      gate takes it over, naming it
set -u
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
export ROOT
cd "$ROOT" || exit 1

TMP="$(mktemp -d 2>/dev/null || mktemp -d -t gatelock)"
trap 'rm -f "$TMP/stop"; touch "$TMP/stop"; sleep 0.5; rm -rf "$TMP"' EXIT
unset GATE_LOCK_HELD GATE_NO_LOCK GATE_LOCK_TIMEOUT
export GATE_LOCK_DIR="$TMP/gate.lock"
# The mechanism's cases ask for the lock, as a run that opts in does; case 8
# takes GATE_LOCK out of its runs' environment.
export GATE_LOCK=1
# The nested gates read a PRIVATE timing flag directory that does not exist
# (free), never the clone's: this pin runs inside timed gates, whose outer run
# holds the clone's flag, and every nested gate here was then refused ("gate:
# REFUSED — a timed run holds the timing flag"; cases 1 and 7 went red). Case 6
# plants its own flag in another private directory.
export GATE_TIMING_DIR="$TMP/gate.timing-free"
unset GATE_TIMING_TOKEN
# The nested gates these cases run are not a schedule: keep them out of the
# real tree's .gate/steps.log.
export GATE_STEPS_LOG=
export GATE_LOCK_HEARTBEAT=1 GATE_LOCK_STALE=4 GATE_LOCK_POLL=0.3 GATE_LOCK_REPORT=1
LIB="$ROOT/scripts/gate-lock.sh"

fails=0
fail() { echo "  FAIL gate-lock: $*"; fails=$((fails + 1)); }

# wait_for COND_CMD SECONDS — poll until the command succeeds.
wait_for() {
  local i=0 n=$(( $2 * 10 ))
  until eval "$1"; do
    i=$((i + 1)); [ "$i" -ge "$n" ] && return 1
    sleep 0.1
  done
}

# start_holder STEP — a background process that holds the lock until
# $TMP/stop exists. Sets HOLDER_PID.
start_holder() {
  rm -f "$TMP/stop"
  bash -c '. "$1"; trap gate_lock_release EXIT
           gate_lock_acquire "$2" || exit 1
           while [ ! -e "$3/stop" ]; do sleep 0.2; done' _ "$LIB" "$1" "$TMP" \
    >"$TMP/holder.out" 2>&1 &
  HOLDER_PID=$!
  # heartbeat, not owner: it is written last, so the holder is fully set up.
  wait_for '[ -e "$GATE_LOCK_DIR/heartbeat" ]' 10 || fail "holder never acquired"
}

# ── 1. acquire / release ────────────────────────────────────────────────
(
  . "$LIB"
  gate_lock_acquire "case-one" || exit 1
  grep -q '^steps=case-one$' "$GATE_LOCK_DIR/owner" || exit 2
  for k in user host pid worktree head started token; do
    grep -q "^$k=." "$GATE_LOCK_DIR/owner" || exit 3
  done
  [ -e "$GATE_LOCK_DIR/heartbeat" ] || exit 4
  gate_lock_release
  [ ! -e "$GATE_LOCK_DIR" ] || exit 5
)
rc=$?; [ "$rc" -eq 0 ] || fail "acquire/release (exit $rc)"

# ── 1b. a bare `wait` in the holder returns ─────────────────────────────
# gate.sh's tests step collects its module runs with a bare `wait`, which
# waits for EVERY child job of the shell; a heartbeat started as one of them
# lives as long as the holder, so the gate would wait on it forever.
rm -f "$TMP/waited"
bash -c '. "$1"; trap gate_lock_release EXIT
         gate_lock_acquire "bare-wait" || exit 1
         ( sleep 0.3 ) &
         wait
         touch "$2/waited"' _ "$LIB" "$TMP" >"$TMP/barewait.out" 2>&1 &
BW_PID=$!
wait_for '[ -e "$TMP/waited" ]' 5 || fail "a bare wait in the holder never returned (the heartbeat is a job of the gate's shell)"
wait "$BW_PID" 2>/dev/null   # it exits on its own; its EXIT trap releases
wait_for '[ ! -e "$GATE_LOCK_DIR" ]' 5 || { rm -rf "$GATE_LOCK_DIR"; fail "lock left behind after case 1b"; }

# ── 2. a second acquirer waits and names the holder ───────────────────────
start_holder "holder-step"
bash -c '. "$1"; gate_lock_acquire waiter && echo ACQUIRED; gate_lock_release' _ "$LIB" \
  >"$TMP/waiter.out" 2>&1 &
WAITER=$!
wait_for 'grep -q "waiting for .*holder-step" "$TMP/waiter.out"' 10 \
  || fail "waiter did not name the holder: $(cat "$TMP/waiter.out")"
grep -q ACQUIRED "$TMP/waiter.out" && fail "waiter acquired a held lock"
touch "$TMP/stop"
wait "$HOLDER_PID"
wait_for 'grep -q ACQUIRED "$TMP/waiter.out"' 10 || fail "waiter never acquired after release"
wait "$WAITER"
[ ! -e "$GATE_LOCK_DIR" ] || fail "lock left behind after case 2"

# ── 3. SIGKILLed holder: heartbeat stops, lock is taken as stale ─────────
start_holder "doomed"
kill -9 "$HOLDER_PID" 2>/dev/null
wait "$HOLDER_PID" 2>/dev/null
sleep 2.5   # > one heartbeat interval: the loop has seen the pid go
m1="$(stat -c %Y "$GATE_LOCK_DIR/heartbeat" 2>/dev/null)"
sleep 2.5
m2="$(stat -c %Y "$GATE_LOCK_DIR/heartbeat" 2>/dev/null)"
[ -n "$m1" ] && [ "$m1" = "$m2" ] || fail "heartbeat still moving after SIGKILL ($m1 -> $m2)"
bash -c '. "$1"; gate_lock_acquire rescuer && echo ACQUIRED; gate_lock_release' _ "$LIB" \
  >"$TMP/rescuer.out" 2>&1 &
RESCUER=$!
wait_for 'grep -q ACQUIRED "$TMP/rescuer.out"' 20 \
  || fail "stale lock never taken: $(cat "$TMP/rescuer.out")"
grep -q "taking the lock from .*doomed" "$TMP/rescuer.out" || fail "takeover did not name the dead holder: $(cat "$TMP/rescuer.out")"
wait "$RESCUER"
[ ! -e "$GATE_LOCK_DIR" ] || fail "lock left behind after case 3"

# ── 4. nested runs do not deadlock; outsiders time out ──────────────────
out="$(bash -c '. "$1"; trap gate_lock_release EXIT
  gate_lock_acquire outer || exit 1
  bash -c ". \"$1\"; GATE_LOCK_TIMEOUT=3 gate_lock_acquire inner && echo NESTED-OK"
  GATE_MODULES=protocol GATE_LOCK_TIMEOUT=30 bash "$2" vet 2>&1 | grep -E "^ok   vet|gate lock"
' _ "$LIB" "$ROOT/scripts/gate.sh" 2>&1)"
echo "$out" | grep -q NESTED-OK || fail "nested acquire waited on its own run: $out"
echo "$out" | grep -q '^ok   vet' || fail "nested gate.sh vet did not run: $out"
echo "$out" | grep -q 'gate lock' && fail "nested gate.sh waited on the lock: $out"

# ── 4b. a nested run keeps the heartbeat while it lives (R47) ─────────────
# The holder SIGKILLed (no trap), a run nested under its token keeps the
# heartbeat moving and lock-status names it; its release removes its record.
# (The run that needs it is the mirror's gate: check-gate-mirror.sh case 13
# pins the queue and the stale takeover end to end.)
start_holder "parent"
tok="$(sed -n 's/^token=//p' "$GATE_LOCK_DIR/owner")"
rm -f "$TMP/stop-nested"
GATE_LOCK_HELD="$tok" bash -c '. "$1"; trap gate_lock_release EXIT
  gate_lock_acquire nested-run || exit 1
  while [ ! -e "$2/stop-nested" ]; do sleep 0.2; done' _ "$LIB" "$TMP" >"$TMP/nested.out" 2>&1 &
NESTED_PID=$!
wait_for 'ls "$GATE_LOCK_DIR"/joined.* >/dev/null 2>&1' 10 || fail "a nested run left no record in the lock"
kill -9 "$HOLDER_PID" 2>/dev/null; wait "$HOLDER_PID" 2>/dev/null
sleep 1.5   # > one heartbeat interval: the holder's own loop has seen it go
m1="$(stat -c %Y "$GATE_LOCK_DIR/heartbeat" 2>/dev/null)"
sleep 2
m2="$(stat -c %Y "$GATE_LOCK_DIR/heartbeat" 2>/dev/null)"
[ -n "$m1" ] && [ "$m1" != "$m2" ] || fail "the heartbeat stopped with the holder while a nested run lived ($m1 -> $m2)"
out="$(bash scripts/gate.sh lock-status 2>&1)"
echo "$out" | grep -qE "a gate nested in its run holds it too: pid $NESTED_PID in .*, nested-run since " \
  || fail "lock-status did not name the nested run (pid $NESTED_PID): $out"
touch "$TMP/stop-nested"; wait "$NESTED_PID"
ls "$GATE_LOCK_DIR"/joined.* >/dev/null 2>&1 && fail "a nested run's release left its record in the lock"
rm -rf "$GATE_LOCK_DIR"   # the holder is dead: its stale takeover is case 3's

start_holder "busy"
bash -c '. "$1"; GATE_LOCK_TIMEOUT=2 gate_lock_acquire outsider' _ "$LIB" >/dev/null 2>&1 \
  && fail "an outsider acquired a held lock"
out="$(GATE_MODULES=protocol GATE_LOCK_TIMEOUT=2 bash scripts/gate.sh vet 2>&1)"; rc=$?
{ [ "$rc" -ne 0 ] && echo "$out" | grep -q 'gate lock not acquired'; } \
  || fail "gate.sh vet did not queue on the lock (exit $rc): $out"

# ── 5. fmt and lock-status never take the lock ──────────────────────────
out="$(GATE_LOCK_TIMEOUT=2 bash scripts/gate.sh fmt 2>&1)"
echo "$out" | grep -q 'gate lock' && fail "gate.sh fmt touched the lock: $out"
echo "$out" | grep -qE '^(ok|FAIL) +gofmt' || fail "gate.sh fmt did not run: $out"
out="$(bash scripts/gate.sh lock-status 2>&1)"
echo "$out" | grep -q 'steps=busy' || fail "lock-status did not name the holder: $out"
touch "$TMP/stop"
wait "$HOLDER_PID"
bash scripts/gate.sh lock-status 2>&1 | grep -q 'gate lock: free' || fail "lock-status not free after release"

# ── 6. the timing flag: heavy modes refuse, the timed run's own passes ──────
# A private flag (GATE_TIMING_DIR) planted the way gatetime writes it
# (shared/scripts/gatetime, flag.go), then the real writer: `gatetime run`
# holding the flag that gate.sh reads, so the two sides of the format agree.
export GATE_TIMING_DIR="$TMP/gate.timing"
unset GATE_TIMING_TOKEN GATETIME_RUN_DIR
plant_flag() { # TOKEN HEARTBEAT-AGE-SECONDS
  mkdir -p "$GATE_TIMING_DIR"
  printf 'holder=pin@host\npid=1\ncwd=/x\nout=/y\ncmd=gatetime run -- the pin\nstarted=now\ntoken=%s\n' "$1" \
    >"$GATE_TIMING_DIR/owner"
  touch -d "@$(( $(date +%s) - $2 ))" "$GATE_TIMING_DIR/heartbeat"
}
plant_flag pin-token 0
# Lock or no lock: the default (no GATE_LOCK), a run that takes it, and one
# that skips it beside GATE_LOCK=1.
for knobs in "GATE_LOCK=" "GATE_LOCK=1" "GATE_LOCK=1 GATE_NO_LOCK=1"; do
  # shellcheck disable=SC2086 # knobs is a list of assignments
  out="$(env $knobs GATE_MODULES=protocol bash scripts/gate.sh simvet 2>&1)"; rc=$?
  { [ "$rc" -ne 0 ] && echo "$out" | grep -q 'REFUSED' && echo "$out" | grep -q 'cmd=gatetime run -- the pin'; } \
    || fail "gate.sh simvet with $knobs started beside a timed run (exit $rc): $out"
  echo "$out" | grep -q '^ok   sim compile' && fail "gate.sh simvet ($knobs) ran its step under the timing flag: $out"
done
out="$(GATE_TIMING_TOKEN=pin-token GATE_MODULES=protocol bash scripts/gate.sh simvet 2>&1)"
echo "$out" | grep -q '^ok   sim compile' || fail "the timed run's own gate (its token) was refused: $out"
for mode in "fmt" "scope -" "order" "cachescope -" "lock-status"; do
  # shellcheck disable=SC2086 # mode is a mode and its argument
  out="$(echo protocol/x.go | bash scripts/gate.sh $mode 2>&1)"
  echo "$out" | grep -q 'REFUSED' && fail "gate.sh $mode refused under the timing flag: $out"
done
bash scripts/gate.sh lock-status 2>&1 | grep -q 'timing flag: held' || fail "lock-status did not show the timing flag"
plant_flag pin-token 300
out="$(GATE_MODULES=protocol bash scripts/gate.sh simvet 2>&1)"
{ echo "$out" | grep -q '^ok   sim compile' && echo "$out" | grep -q 'its run is gone'; } \
  || fail "a flag with a 300 s old heartbeat still refused the gate: $out"
rm -rf "$GATE_TIMING_DIR"
# The real writer, built once (go caches the build). bash by its full path: a
# native program looking up "bash" on Windows may find the WSL launcher.
BASH_BIN="$(cygpath -w "$BASH" 2>/dev/null || echo "$BASH")"
GT="$TMP/gatetime$(go env GOEXE 2>/dev/null | tr -d '\r')"
if ( cd "$ROOT/shared" && go build -o "$GT" ./scripts/gatetime ) >"$TMP/gtbuild.log" 2>&1; then
  out="$("$GT" run -out "$TMP/run1" -every 200ms -repo "$ROOT" -- "$BASH_BIN" -c \
    'GATE_TIMING_TOKEN= GATE_MODULES=protocol bash scripts/gate.sh simvet' 2>&1)"
  grep -q 'REFUSED' "$TMP/run1/cmd.log" 2>/dev/null \
    || fail "a gate without the token ran inside gatetime run: $out $(cat "$TMP/run1/cmd.log" 2>/dev/null)"
  out="$("$GT" run -out "$TMP/run2" -every 200ms -repo "$ROOT" -- "$BASH_BIN" -c \
    'GATE_MODULES=protocol bash scripts/gate.sh simvet' 2>&1)"
  grep -q '^ok   sim compile' "$TMP/run2/cmd.log" 2>/dev/null \
    || fail "gatetime run's own gate was refused: $out $(cat "$TMP/run2/cmd.log" 2>/dev/null)"
  [ -e "$GATE_TIMING_DIR" ] && fail "gatetime run left its timing flag behind"
else
  fail "could not build shared/scripts/gatetime: $(cat "$TMP/gtbuild.log")"
fi
export GATE_TIMING_DIR="$TMP/gate.timing-free"

# ── 7. the steps log's selection line and total stamps, and their reader ────
# A heavy run writes one `selection` line and stamps its total line; under
# `gatetime run` the stamps carry the run's load judgement (clean, void, or vm-only
# for a run inside WSL with no Windows host reader beside $GT), and `gatetime
# compare` reads the selection lines of four such runs. The nested gates read
# the private free flag set at the top, never the clone's.
unset GATE_TIMING_TOKEN GATETIME_RUN_DIR
out="$(GATE_STEPS_LOG="$TMP/steps7.log" GATE_MODULES=protocol bash scripts/gate.sh simvet 2>&1)"
grep -qE '^[^ ]+ simvet selection - [^ ]+ tier=step docker=out modules=protocol p=- guards=- reused=0$' "$TMP/steps7.log" \
  || fail "no selection line, or not the one simvet chose: $(cat "$TMP/steps7.log" 2>/dev/null) $out"
grep -qE '^[^ ]+ simvet total [0-9.]+ [^ ]+ ac=(on|off|unknown) samples=1 standby=([0-9]+|unread) load=unmeasured$' "$TMP/steps7.log" \
  || fail "the total line carries no load stamps outside gatetime run: $(cat "$TMP/steps7.log" 2>/dev/null)"
if [ -x "$GT" ]; then
  export GATE_TIMING_DIR="$TMP/gate.timing7"
  for n in 1 2 3 4; do
    "$GT" run -out "$TMP/cmp$n" -every 200ms -repo "$ROOT" -- "$BASH_BIN" -c \
      "GATE_STEPS_LOG='$TMP/steps7-$n.log' GATE_MODULES=protocol bash scripts/gate.sh simvet" >/dev/null 2>&1
    grep -qE ' simvet total [0-9.]+ [^ ]+ ac=[a-z]+ samples=[0-9]+ standby=[0-9a-z]+ load=(clean|void|vm-only) foreign30=[0-9.]+' "$TMP/steps7-$n.log" \
      || fail "under gatetime run the total line does not carry the run's load: $(cat "$TMP/steps7-$n.log" 2>/dev/null)"
    cp "$TMP/steps7-$n.log" "$TMP/cmp$n/steps.tsv" 2>/dev/null   # the gate logged to a private file, not .gate/steps.log
  done
  out="$("$GT" compare "$TMP/cmp1" "$TMP/cmp2" "$TMP/cmp3" "$TMP/cmp4" 2>&1)"
  { echo "$out" | grep -q '^selection: by the selection line' && ! echo "$out" | grep -q 'selection differs'; } \
    || fail "gatetime compare did not compare four equal selection lines: $out"
  export GATE_TIMING_DIR="$TMP/gate.timing-free"
fi

# ── 8. no GATE_LOCK: a run beside a holder neither waits nor touches it ────
# The lock is opt-in (owner, 2026-11-29). A run that did not ask for it starts
# at once beside a holder that did, through the library and through gate.sh,
# says nothing of the lock, and leaves it as it found it: the same owner, no
# record of its own (joined.*), nothing taken over. GATE_NO_LOCK=1 skips the
# lock even beside GATE_LOCK=1, as it always has.
start_holder "opted-in"
lock_state() { cat "$GATE_LOCK_DIR/owner" 2>/dev/null; ls -A "$GATE_LOCK_DIR" 2>/dev/null; }
before="$(lock_state)"
out="$(env -u GATE_LOCK GATE_LOCK_TIMEOUT=2 bash -c '. "$1"; gate_lock_acquire bystander && echo ACQUIRED; gate_lock_release' _ "$LIB" 2>&1)"
echo "$out" | grep -q '^ACQUIRED$' || fail "with no GATE_LOCK, acquire beside a holder waited for it: $out"
echo "$out" | grep -q 'gate lock' && fail "with no GATE_LOCK, acquire beside a holder spoke of the lock: $out"
out="$(env -u GATE_LOCK GATE_MODULES=protocol GATE_LOCK_TIMEOUT=2 bash scripts/gate.sh vet 2>&1)"; rc=$?
{ [ "$rc" -eq 0 ] && echo "$out" | grep -q '^ok   vet'; } \
  || fail "with no GATE_LOCK, gate.sh vet beside a holder did not run at once (exit $rc): $out"
echo "$out" | grep -q 'gate lock' && fail "with no GATE_LOCK, gate.sh vet beside a holder spoke of the lock: $out"
out="$(GATE_NO_LOCK=1 GATE_LOCK_TIMEOUT=2 bash -c '. "$1"; gate_lock_acquire skipper && echo ACQUIRED; gate_lock_release' _ "$LIB" 2>&1)"
echo "$out" | grep -q '^ACQUIRED$' || fail "GATE_NO_LOCK=1 beside GATE_LOCK=1 waited for the holder: $out"
after="$(lock_state)"
[ "$after" = "$before" ] || fail "a run that did not take the lock changed the holder's: before [$before] after [$after]"
touch "$TMP/stop"
wait "$HOLDER_PID"
[ ! -e "$GATE_LOCK_DIR" ] || fail "lock left behind after case 8"

# ── 9. one gate per worktree ─────────────────────────────────────────────
# Two fixture worktrees, A and B, each with its own copy of the gate scripts
# (the record lives in a tree's own .gate/). The holder is the library's
# acquire in A, standing in for a running gate.
for t in A B; do
  mkdir -p "$TMP/wt$t/scripts" "$TMP/wt$t/protocol"
  cp "$ROOT"/scripts/gate*.sh "$ROOT"/scripts/golangci-run.sh "$ROOT"/scripts/gate-os-tests.txt "$TMP/wt$t/scripts/"
  printf 'module fixture/protocol\n\ngo 1.25.0\n' >"$TMP/wt$t/protocol/go.mod"
  printf 'package protocol\n' >"$TMP/wt$t/protocol/p.go"
done
A="$TMP/wtA" B="$TMP/wtB"
rm -f "$TMP/stop"
ROOT="$A" bash -c '. "$ROOT/scripts/gate-lock.sh"; mkdir -p "$ROOT/.gate"; trap gate_live_release EXIT
  gate_live_acquire "live-holder" || exit 1
  while [ ! -e "$1/stop" ]; do sleep 0.2; done' _ "$TMP" >"$TMP/live.out" 2>&1 &
LIVE_PID=$!
wait_for '[ -e "$A/.gate/live/heartbeat" ]' 10 || fail "the worktree holder never took its record: $(cat "$TMP/live.out")"
live_was="$(cat "$A/.gate/live/owner" 2>/dev/null)"
for knobs in "GATE_LOCK=" "GATE_LOCK=1"; do
  # shellcheck disable=SC2086 # knobs is a list of assignments
  out="$(cd "$A" && env $knobs GATE_MODULES=protocol bash scripts/gate.sh simvet 2>&1)"; rc=$?
  { [ "$rc" -ne 0 ] && echo "$out" | grep -q "REFUSED — another gate is running in this worktree" \
      && echo "$out" | grep -qE "pid $LIVE_PID, live-holder, since [0-9]{4}-"; } \
    || fail "a gate ($knobs) started in a worktree where a gate is live, or refused without naming it (exit $rc): $out"
  echo "$out" | grep -q '^ok   sim compile' && fail "a gate ($knobs) ran its step beside the live gate in its worktree: $out"
done
[ "$(cat "$A/.gate/live/owner" 2>/dev/null)" = "$live_was" ] || fail "a refused gate changed the live gate's record"
[ -e "$GATE_LOCK_DIR" ] && { fail "a refused gate took the machine lock"; rm -rf "$GATE_LOCK_DIR"; }
out="$(cd "$B" && GATE_MODULES=protocol bash scripts/gate.sh simvet 2>&1)"; rc=$?
{ [ "$rc" -eq 0 ] && echo "$out" | grep -q '^ok   sim compile'; } \
  || fail "a gate in another worktree did not run beside the live one (exit $rc): $out"
[ -e "$B/.gate/live" ] && fail "a gate left its worktree's record behind: $(cat "$B/.gate/live/owner" 2>&1)"
out="$(cd "$A" && bash scripts/gate.sh fmt 2>&1)"
{ ! echo "$out" | grep -q REFUSED && echo "$out" | grep -qE '^(ok|FAIL) +gofmt'; } \
  || fail "gate.sh fmt did not run beside a live gate: $out"
out="$(cd "$A" && bash scripts/gate.sh lock-status 2>&1)"
{ ! echo "$out" | grep -q REFUSED && echo "$out" | grep -q '^gate lock: '; } \
  || fail "gate.sh lock-status did not run beside a live gate: $out"
tok="$(sed -n 's/^token=//p' "$A/.gate/live/owner")"
out="$(cd "$A" && GATE_LIVE_HELD="$tok" GATE_MODULES=protocol bash scripts/gate.sh simvet 2>&1)"; rc=$?
{ [ "$rc" -eq 0 ] && echo "$out" | grep -q '^ok   sim compile'; } \
  || fail "a gate under the holder's token (a guard's) was refused in its worktree (exit $rc): $out"
[ "$(cat "$A/.gate/live/owner" 2>/dev/null)" = "$live_was" ] || fail "a gate under the holder's token changed or released the holder's record"
kill -9 "$LIVE_PID" 2>/dev/null; wait "$LIVE_PID" 2>/dev/null
wait_for '[ "$(( $(date +%s) - $(stat -c %Y "$A/.gate/live/heartbeat" 2>/dev/null || echo 0) ))" -ge 5 ]' 15 \
  || fail "a SIGKILLed holder's heartbeat kept moving"
out="$(cd "$A" && GATE_MODULES=protocol bash scripts/gate.sh simvet 2>&1)"; rc=$?
{ [ "$rc" -eq 0 ] && echo "$out" | grep -q '^ok   sim compile' \
    && echo "$out" | grep -q "the gate that ran in this worktree is gone (pid $LIVE_PID, live-holder,"; } \
  || fail "a SIGKILLed holder's stale record was not taken over, naming it (exit $rc): $out"
ls -d "$A"/.gate/live* >/dev/null 2>&1 && fail "the gate that took a stale record over left a record behind: $(ls -d "$A"/.gate/live*)"

if [ "$fails" -eq 0 ]; then
  echo "ok   gate-lock (acquire, wait, SIGKILL takeover, nested, fmt exempt, timing flag, selection and stamps, opt-in, one gate per worktree)"
  exit 0
fi
exit 1
