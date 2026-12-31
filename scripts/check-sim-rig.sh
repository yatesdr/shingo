#!/usr/bin/env bash
# tier: dev
# inputs: scripts/sim-rig.sh scripts/sim-rig-upgrade.sh scripts/check-sim-rig.sh
# check-sim-rig.sh — every verb of scripts/sim-rig.sh on a dry run (SIM_RIG_DRY_RUN=1): the
# commands it would send the stack, in the order that makes the rig the one it names (the Edge
# stopped before the hand move and started after it; Core stopped across a seed and a restore;
# the link cut, held and restored; on the upgrade, Core converted and started before any station is
# stopped, and each database converted between its service's stop and its start; on the rollback,
# the stations before Core), and none of them sent: docker and curl on the PATH here are fakes that
# record any call, and one is a failure. A malformed rig is refused before anything is printed. A
# project of its own runs on the ports it names. The leaks verdict alone runs for real, against a
# docker of its own that answers with a profile.
set -u

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
T="$(mktemp -d)"
trap 'rm -rf "$T"' EXIT
mkdir -p "$T/bin"
for c in docker curl; do
  printf '#!/bin/sh\necho "%s $*" >>"%s/called"\nexit 99\n' "$c" "$T" >"$T/bin/$c"
  chmod +x "$T/bin/$c"
done
fails=0
cases=0
fail() { echo "FAIL: $*"; fails=$((fails + 1)); }

# plan VERB ARGS...: the dry run's output, stdout and stderr, and its exit code in $rc.
plan() {
  out="$(PATH="$T/bin:$PATH" SIM_RIG_DRY_RUN=1 SIM_RIG_DIR="$T/runs" bash "$ROOT/scripts/sim-rig.sh" "$@" 2>&1)"
  rc=$?
}

# expect NAME PATTERN...: each pattern (fixed text) on a line of $out, each on a later line than
# the one before, and the run exited 0. One awk pass over $out (a fork per pattern cost a minute
# on Windows).
expect() {
  local name=$1 miss
  shift
  cases=$((cases + 1))
  [ "$rc" -eq 0 ] || { fail "$name: exit $rc; out:"$'\n'"$out"; return; }
  case "$out" in
    *"unbound variable"* | *"command not found"* | *"syntax error"* | *"bad substitution"*)
      fail "$name: the script itself failed; out:"$'\n'"$out"
      return
      ;;
  esac
  miss="$(printf '%s\n' "$out" | awk 'BEGIN { n = ARGC - 1; for (i = 1; i <= n; i++) p[i] = ARGV[i]; ARGC = 1; k = 1 }
    k <= n && index($0, p[k]) { last = NR; k++ }
    END { if (k <= n) printf "no line with [%s] after line %d", p[k], last }' "$@")"
  [ -z "$miss" ] || fail "$name: $miss; out:"$'\n'"$out"
}

# refused NAME WANT: the run exited non-zero, saying WANT, and printed no command.
refused() {
  cases=$((cases + 1))
  if [ "$rc" -eq 0 ]; then fail "$1: accepted; want refused with [$2]"; return; fi
  case "$out" in *"$2"*) ;; *) fail "$1: refused without [$2]; out:"$'\n'"$out" ;; esac
  case "$out" in *"+ "*) fail "$1: printed a command before refusing; out:"$'\n'"$out" ;; esac
}

EDGE1=http://127.0.0.1:8081
DC="docker compose -p shingo-dev -f docker-compose.dev.yml"

plan drop transit.bin_landed node=PLN_9 count=2
expect drop "+ curl -X POST $EDGE1/api/sim/rig -d {\"action\":\"drop\",\"kind\":\"transit.bin_landed\",\"node\":\"PLN_9\",\"count\":2}"
SIM_RIG_EDGE=edge2 plan drop order.delivered order=o-1
expect "drop on EDGE 2" "+ curl -X POST http://127.0.0.1:8082/api/sim/rig -d {\"action\":\"drop\",\"kind\":\"order.delivered\",\"order\":\"o-1\"}"
plan delay transit.bin_picked_up 2s bin=7
expect delay "+ curl -X POST $EDGE1/api/sim/rig -d {\"action\":\"delay\",\"kind\":\"transit.bin_picked_up\",\"delay\":\"2s\",\"bin\":7}"
plan delay edge.answer 1h ask=changeover.act
expect "delay of one ask's answers" "+ curl -X POST $EDGE1/api/sim/rig -d {\"action\":\"delay\",\"kind\":\"edge.answer\",\"delay\":\"1h\",\"ask\":\"changeover.act\"}"
plan kill-before-handle transit.bin_landed node=PLN_9
expect kill-before-handle "+ curl -X POST $EDGE1/api/sim/rig -d {\"action\":\"kill\",\"kind\":\"transit.bin_landed\",\"node\":\"PLN_9\"}"
plan kill-mid-poll 7
expect kill-mid-poll "+ curl -X POST $EDGE1/api/sim/rig -d {\"action\":\"kill-mid-poll\",\"statement\":7}"
plan rigs
expect rigs "+ curl -X GET $EDGE1/api/sim/rig"
plan disarm
expect disarm "+ curl -X DELETE $EDGE1/api/sim/rig"

plan drop transit.bin_landed shelf=3
refused "drop with an unknown filter" "want node=, bin=, order=, ask= or count="
plan drop transit.bin_landed bin=seven
refused "drop with a bin that is no number" "bin=seven: want a number"
plan delay transit.bin_landed
refused "delay with no duration" "sim-rig.sh <verb>"
plan link-cut soon
refused "link-cut with no duration" "want Ns or Nm"
plan kill-mid-poll 0
refused "kill-mid-poll at statement 0" "statement 0: want a number, 1 or more"
plan kill-mid-poll
refused "kill-mid-poll with no statement" "sim-rig.sh <verb>"
plan swallow
refused "an unknown verb" "sim-rig.sh <verb>"

plan link-cut 2m
expect link-cut "+ $DC ps -aq edge" "+ docker network disconnect shingo-dev_default <edge-container>" \
  "link cut: edge off shingo-dev_default for 2m" "+ sleep 120" \
  "+ docker network connect --alias edge shingo-dev_default <edge-container>" "link restored"

plan bad-rows 40s
expect bad-rows "+ docker build -t shingo-rig:tools" "+ docker network disconnect shingo-dev_default <edge-container>" \
  "SELECT COALESCE(MAX(id), 0) FROM station_log" "+ sleep 2" \
  "kind = 'reading'" "kind = 'draw' AND json_extract(body, '\$.in.parts') > 0" \
  "UPDATE station_log SET body = '[1]'" ",\"rig_note\":\"\\u0000\"}'" "+ sleep 38" \
  "+ docker network connect --alias edge shingo-dev_default <edge-container>" "link restored"
plan bad-rows 10s
refused "bad-rows shorter than 20s" "want 20s or more"

plan edge-backup before-swap
expect edge-backup "+ curl -X POST $EDGE1/api/sim/rig/edge-backup -d {\"name\":\"before-swap\"}"
plan edge-restore before-swap
expect edge-restore "+ curl -X POST $EDGE1/api/sim/rig/edge-restore -d {\"name\":\"before-swap\"}" \
  "+ $DC restart edge" "+ wait for $EDGE1/status" "edge restore before-swap applied"
plan core-backup quiet
expect core-backup "pg_dump -U shingocore -d shingocore -Fc > $T/runs/core/quiet.dump"
plan core-restore quiet
expect core-restore "+ $DC stop core" "DROP DATABASE shingocore WITH (FORCE)" \
  "CREATE DATABASE shingocore OWNER shingocore" "pg_restore -U shingocore -d shingocore --no-owner < $T/runs/core/quiet.dump" \
  "+ $DC start core" "+ wait for http://127.0.0.1:8083/login"

plan hand-move CART-1 PLN_9 CART-2 PLN_8
expect hand-move "SELECT id FROM bins WHERE label = 'CART-1'" "SELECT id FROM nodes WHERE name = 'PLN_8'" \
  "+ curl -X POST http://127.0.0.1:8083/login" "+ $DC stop edge" \
  "+ curl -X POST http://127.0.0.1:8083/api/bins/action -d {\"id\":<sql>,\"action\":\"move\",\"params\":{\"node_id\":<sql>}}" \
  "hand move at Core: bin CART-1" "hand move at Core: bin CART-2" "+ $DC start edge" "+ wait for $EDGE1/status"
plan hand-move CART-1
refused "hand-move with no node" "sim-rig.sh <verb>"

plan move-in-cut 30s CART-1 PLN_9
expect move-in-cut "SELECT id FROM bins WHERE label = 'CART-1'" "SELECT id FROM nodes WHERE name = 'PLN_9'" \
  "+ curl -X POST http://127.0.0.1:8083/login" "+ $DC ps -aq edge" \
  "+ docker network disconnect shingo-dev_default <edge-container>" "link cut: edge off shingo-dev_default for 30s" "+ sleep 10" \
  "+ curl -X POST http://127.0.0.1:8083/api/bins/action -d {\"id\":<sql>,\"action\":\"move\",\"params\":{\"node_id\":<sql>}}" \
  "moved at Core: bin CART-1" "+ sleep 20" "+ docker network connect --alias edge shingo-dev_default <edge-container>" \
  "link restored"
plan move-in-cut 10s CART-1 PLN_9
refused "move-in-cut shorter than 20s" "want 20s or more"
plan move-in-cut 30s CART-1
refused "move-in-cut with no node" "sim-rig.sh <verb>"

plan page-fault edge1.line1 nth=2
expect page-fault "+ curl -X POST http://127.0.0.1:8083/api/sim/rig/log-page -d {\"station\":\"edge1.line1\",\"nth\":2}"
plan page-fault edge1.line1 first=41 count=2
expect "page-fault at a first id" "+ curl -X POST http://127.0.0.1:8083/api/sim/rig/log-page -d {\"station\":\"edge1.line1\",\"first\":41,\"count\":2}"
plan page-rigs
expect page-rigs "+ curl -X GET http://127.0.0.1:8083/api/sim/rig/log-page"
plan page-disarm
expect page-disarm "+ curl -X DELETE http://127.0.0.1:8083/api/sim/rig/log-page"
plan page-fault edge1.line1 era=2
refused "page-fault with an unknown filter" "want nth=, first= or count="
plan page-fault
refused "page-fault with no station" "sim-rig.sh <verb>"

# A fresh stack's fake PLC boots at CATID 0, and a RUN the line never counted under is not proven, so every
# other CATID would count as RUN's part: the dry run's read of the line names no load under 1001,
# and the verb proves RUN (forced onto 1001, a load counted under it) before the wrong CATID.
plan wrong-style
expect wrong-style "+ curl -s -m 10 $EDGE1/api/sim/line" \
  "+ curl -X POST $EDGE1/api/sim/program-change -d {\"plc_name\":\"WELD-6\",\"tag_name\":\"MES_WELD_6.Prod_Counter_01\",\"value\":1001,\"mode\":\"forced\"}" \
  "+ wait for WELD-6 to count a load under CATID 1001" \
  "+ curl -X POST $EDGE1/api/sim/program-change -d {\"plc_name\":\"WELD-6\",\"tag_name\":\"MES_WELD_6.Prod_Counter_01\",\"value\":1002,\"mode\":\"forced\"}"

# A counter that fails its reads while its line counts on, and readable again.
plan unreadable PRESS-1 PRESS-1_COUNTER on
expect unreadable "+ curl -X POST $EDGE1/api/sim/unreadable -d {\"plc_name\":\"PRESS-1\",\"tag_name\":\"PRESS-1_COUNTER\",\"on\":true}"
plan unreadable PRESS-1 PRESS-1_COUNTER off
expect "unreadable off" "+ curl -X POST $EDGE1/api/sim/unreadable -d {\"plc_name\":\"PRESS-1\",\"tag_name\":\"PRESS-1_COUNTER\",\"on\":false}"
plan unreadable PRESS-1 PRESS-1_COUNTER maybe
refused "unreadable neither on nor off" "want on or off"

# The press held at a count: loading paused short of N (the seat's count lags the PLC), then let
# go a load at a time to N, held until the seat's swap is staged, RELEASE pressed (again while the Edge holds it), and the
# loading resumed once the cart has left.
plan release-at 3 12 28 PRESS-1 PRESS-1_COUNTER
expect release-at "+ curl -s -m 10 $EDGE1/api/operator-stations/3/view" "+ curl -s -m 10 $EDGE1/api/sim/line" \
  "+ wait for seat 12's cart to count 26, the loads in flight on PRESS-1 PRESS-1_COUNTER included" \
  "+ curl -X POST $EDGE1/api/sim/pause-loading -d {\"plc_name\":\"PRESS-1\",\"tag_name\":\"PRESS-1_COUNTER\",\"paused\":true}" \
  "+ step PRESS-1 PRESS-1_COUNTER a load at a time until seat 12's cart counts 28" \
  "+ wait for seat 12's swap to stage" \
  "+ curl -X POST $EDGE1/api/process-nodes/12/release-staged -d {\"called_by\":\"sim-rig\"}" \
  "+ wait for seat 12's cart to leave" \
  "+ curl -X POST $EDGE1/api/sim/pause-loading -d {\"plc_name\":\"PRESS-1\",\"tag_name\":\"PRESS-1_COUNTER\",\"paused\":false}"
plan release-at 3 12 28 PRESS-1 PRESS-1_COUNTER send_partial_back
expect "release-at with a disposition" \
  "+ curl -X POST $EDGE1/api/process-nodes/12/release-staged -d {\"called_by\":\"sim-rig\",\"disposition\":\"send_partial_back\"}"
plan release-at 3 12 twenty PRESS-1 PRESS-1_COUNTER
refused "release-at a count that is no number" "twenty: want a number"

plan up
expect up "+ $DC --profile tools down -v --remove-orphans" "+ bash scripts/sim-anchor.sh mint" \
  "+ $DC up -d postgres kafka core edge edge2" "+ wait for http://127.0.0.1:8083/login" "+ $DC stop core" \
  "+ $DC run --no-deps --rm seed" \
  "+ $DC run --no-deps --rm seed-edge2" "+ $DC start core" "+ $DC restart edge edge2"

tag="$(git -C "$ROOT" tag --list 'v*' | head -1)"
if [ -n "$tag" ]; then
  plan upgrade "$tag"
  expect upgrade "+ git archive --format=tar $tag | docker build -f Dockerfile.dev -t shingo-rig:$tag -" \
    "+ docker build -f Dockerfile.dev -t shingo-rig:this ." "+ $DC --profile tools down -v --remove-orphans" \
    "old.yml up -d postgres kafka core edge edge2" "old.yml --profile tools run --no-deps --rm seed" \
    "old.yml --profile tools run --no-deps --rm seed-edge2" "old.yml restart edge edge2" "+ check 0" \
    "step 1:" "pg_dump -U shingocore -d shingocore -Fc" \
    "step 2:" "old.yml stop core" "+ curl -X POST $EDGE1/api/orders/<sqlite>/cancel" \
    "new.yml run --rm --no-deps -T core shingocore migrate -config /etc/shingo/rig/shingocore.yaml up" \
    "new.yml up -d --no-deps --no-build core" "+ wait for http://127.0.0.1:8083/login" \
    "step 3:" "+ check 3 edge is heard" "+ check 3 edge2 is heard" "+ check 3 an order cancelled while Core was down" \
    "step 4:" "+ check 4 a swap cancelled while its robot waits" "+ check 4 an old station on the new Core: edge2" \
    "step 5 edge:" "old.yml stop -t 90 edge" "tar czf /out/edge-before.tar.gz" \
    "new.yml run --rm --no-deps -T edge shingoedge migrate -config /etc/shingo/rig/edge.yaml up" \
    "+ check 5 edge's counters are the same across v85" "new.yml up -d --no-deps --no-build edge" \
    "+ check 5 edge's strokes while it was down are counted once" "step 5 edge2:" "old.yml stop -t 90 edge2" \
    "step 6:" "new.yml stop core" "/record-count" "new.yml start core" "+ check 6 a press made with Core stopped" \
    "new.yml stop core" "/record-count" "new.yml restart edge" "new.yml start core" "+ check 6 a press waiting over the station's restart" \
    "FOR UPDATE; SELECT pg_sleep(25)" "new.yml restart -t 5 core" "+ check 6 a press waiting over Core's restart" "+ check plant size"
  export SIM_RIG_PLANT_EDGE_DB="$T/plant/edge.db"
  plan upgrade "$tag"
  refused "upgrade with one of a plant's two copies" "a plant's copies are a pair"
  export SIM_RIG_PLANT_CORE_DUMP="$T/plant/core.dump"
  plan upgrade "$tag"
  expect "upgrade on a plant's copies" "+ cp $T/plant/edge.db" "+ cp $T/plant/core.dump" "old.yml up -d --wait postgres kafka" \
    "pg_restore -U shingocore -d shingocore --no-owner --no-privileges" "-c DELETE FROM admin_users" \
    "/seed/edge.db DELETE FROM admin_users" "SELECT station_uid FROM edge_registry" "cp /seed/edge.db /data/shingoedge.db" \
    "old.yml up -d --no-deps --no-build core edge" "step 2:" "step 5 edge:" "+ check plant size"
  case "$out" in *"step 5 edge2"* | *"run --no-deps --rm seed"*) fail "upgrade on a plant's copies: it seeded, or ran EDGE 2; out:"$'\n'"$out" ;; esac
  unset SIM_RIG_PLANT_EDGE_DB SIM_RIG_PLANT_CORE_DUMP
  plan rollback "$T/runs/up"
  expect rollback "step R1:" "FOR UPDATE; SELECT pg_sleep(40)" "+ check R1 an open press shows at Core" \
    "step R2 edge:" "new.yml stop -t 90 edge" "shingoedge migrate -config /etc/shingo/rig/edge.yaml down" "old.yml up -d --no-deps --no-build edge" \
    "+ check R2 no press is open" "step R2 edge2:" "new.yml stop -t 90 edge2" "old.yml up -d --no-deps --no-build edge2" \
    "step R3:" "new.yml stop core" "shingocore migrate -config /etc/shingo/rig/shingocore.yaml down" "old.yml up -d --no-deps --no-build core" \
    "+ check R3 the <tag> pair works on"
  plan lost-core
  expect lost-core "step L1:" "pg_dump" "step L2:" "new.yml stop -t 90 edge edge2 core" "DELETE FROM station_log" \
    "DROP DATABASE IF EXISTS shingocore" "pg_restore" "new.yml up -d --no-deps --no-build core edge edge2" \
    "+ check L2 a Core older than the station's oldest row" "/record-count" "+ check L2 a press on the Core put back" \
    "step L3:" "DROP DATABASE IF EXISTS shingocore" "shingocore migrate -config /etc/shingo/shingocore.dev.yaml up" "+ check L3 an empty Core"
  plan upgrade "$tag" idle
  refused "upgrade with a word too many" "sim-rig.sh <verb>"
else
  fail "no v* tag in the clone: the upgrade's dry run was not checked"
fi
plan upgrade v0.0.0-none
refused "upgrade of a tag that does not exist" "no tag v0.0.0-none"

SIM_RIG_PROJECT=shingo-x plan rigs
refused "a project of its own on the dev stack's ports" "a project of its own needs ports of its own"
SIM_RIG_PROJECT=shingo-x SIM_RIG_PORT_BASE=port plan rigs
refused "a port base that is no number" "SIM_RIG_PORT_BASE=port: want a port number"
SIM_RIG_PROJECT=shingo-x SIM_RIG_PORT_BASE=18380 plan link-cut 1m
expect "link-cut on a project of its own" "+ write $T/runs/ports-shingo-x.yml" \
  "+ docker compose -p shingo-x -f docker-compose.dev.yml -f $T/runs/ports-shingo-x.yml ps -aq edge" \
  "+ docker network disconnect shingo-x_default <edge-container>"
SIM_RIG_PROJECT=shingo-x SIM_RIG_PORT_BASE=18380 plan core-restore quiet
expect "core-restore on a project of its own" "+ docker compose -p shingo-x -f docker-compose.dev.yml -f $T/runs/ports-shingo-x.yml stop core" \
  "+ wait for http://127.0.0.1:18383/login"
SIM_RIG_PROJECT=shingo-x SIM_RIG_PORT_BASE=18380 SIM_RIG_EDGE=edge2 plan rigs
expect "rigs on a project of its own's EDGE 2" "+ curl -X GET http://127.0.0.1:18382/api/sim/rig"

plan leaks
expect leaks "+ $DC ps --services --status running" "+ $DC exec -T core wget -q -T 30 -O - http://127.0.0.1:6060/debug/pprof/goroutineleak?debug=1" "leaks: core holds 0" \
  "+ $DC exec -T edge wget" "+ $DC exec -T edge2 wget"
plan leaks core
refused "leaks with a word too many" "sim-rig.sh <verb>"

# The leaks verdict: its answers come from $T/run (the running services) and $T/<service> (its
# profile). A leak in any one service fails the run; a service that says nothing is no pass.
mkdir -p "$T/answers"
cat >"$T/answers/docker" <<'EOF'
#!/bin/sh
all="$*"
case "$all" in
  *" ps --services "*) cat "$ANSWERS/run" ;;
  *" exec -T "*) s="${all##* exec -T }"; cat "$ANSWERS/${s%% *}" ;;
  *) exit 99 ;;
esac
EOF
chmod +x "$T/answers/docker"
# leaks NAME WANT-EXIT WANT-TEXT RUNNING CORE EDGE EDGE2: the last three are each profile's text.
leaks() {
  local got
  cases=$((cases + 1))
  # shellcheck disable=SC2086
  printf '%s\n' $4 >"$T/run"
  printf '%s\n' "$5" >"$T/core"; printf '%s\n' "$6" >"$T/edge"; printf '%s\n' "$7" >"$T/edge2"
  got="$(ANSWERS="$T" PATH="$T/answers:$PATH" bash "$ROOT/scripts/sim-rig.sh" leaks 2>&1)"
  rc=$?
  [ "$rc" -eq "$2" ] || fail "leaks, $1: exit $rc, want $2; out:"$'\n'"$got"
  case "$got" in *"$3"*) ;; *) fail "leaks, $1: no [$3]; out:"$'\n'"$got" ;; esac
}
steady="$(sed -n 's/^LEAKS_STEADY=\([0-9]*\)$/\1/p' "$ROOT/scripts/sim-rig.sh")"
ok="goroutineleak profile: total ${steady:?no LEAKS_STEADY in sim-rig.sh}"
over="goroutineleak profile: total $((steady + 1))
1 @ 0x47 0x12
#	0x8f	shingocore/engine.stuck+0x1f	/src/engine.go:12"
leaks "at the steady state" 0 "edge2 holds $steady" "core edge edge2" "$ok" "$ok" "$ok"
leaks "one more at Core" 1 "FAIL core holds $((steady + 1))" "core edge edge2" "$over" "$ok" "$ok"
leaks "one more at the last Edge, its stack printed" 1 "engine.stuck" "core edge edge2" "$ok" "$ok" "$over"
leaks "an Edge that is not up" 0 "edge holds $steady" "core edge" "$ok" "$ok" ""
leaks "an Edge that answers nothing" 3 "edge2 gave no goroutineleak profile" "core edge edge2" "$ok" "$ok" ""
leaks "a Core with no such profile" 3 "core gave no goroutineleak profile" "core edge" "Unknown profile" "$ok" ""
leaks "Core down" 3 "Core is not running" "edge edge2" "$ok" "$ok" "$ok"
leaks "no Edge up" 3 "no Edge is running" "postgres core" "$ok" "$ok" "$ok"

if [ -s "$T/called" ]; then
  fail "a dry run called the stack:"$'\n'"$(cat "$T/called")"
fi

if [ "$fails" -gt 0 ]; then
  echo "check-sim-rig: $fails of $cases cases failed"
  exit 1
fi
echo "ok   sim-rig ($cases cases, no command sent)"
