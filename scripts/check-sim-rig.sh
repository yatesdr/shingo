#!/usr/bin/env bash
# tier: dev
# inputs: scripts/sim-rig.sh scripts/sim-rig-upgrade.sh scripts/check-sim-rig.sh
# check-sim-rig.sh — every verb of scripts/sim-rig.sh on a dry run (SIM_RIG_DRY_RUN=1): the
# commands it would send the stack, in the order that makes the rig the one it names (the Edge
# stopped before the hand move and started after it; Core stopped across a seed and a restore;
# the link cut, held and restored; on the upgrade, CS9's ten steps in order: the Edge stopped and
# its file read before Core is upgraded, this tree's Edge started after Core; on the rollback, both
# stopped, Core restored and the Edge's backup put back before the old pair starts), and none of
# them sent: docker and curl on the PATH here are fakes that record any call, and one is a
# failure. A malformed rig is refused before anything is printed. A project of its own runs on the
# ports it names. The upgrade's flip checks are judged from run folders made here (judge-flip): a
# flip as it should go (each HELD), today's run with no cutover row (each NO INPUT), one that went
# wrong (each RED), and a folder without the reads (NO INPUT).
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
  export SIM_RIG_PLANT_EDGE_DB="$T/plant/edge.db" SIM_RIG_PLANT_CORE_DUMP="$T/plant/core.dump"
  plan upgrade "$tag" idle
  expect "upgrade idle" "+ sha256sum $T/plant/edge.db $T/plant/core.dump" \
    "+ git archive --format=tar $tag | docker build -f Dockerfile.dev -t shingo-rig:$tag -" "+ $DC build core edge" \
    "+ $DC --profile tools down -v --remove-orphans" "+ $DC up -d --wait postgres kafka" \
    "pg_restore -U shingocore -d shingocore --no-owner --no-privileges" "old.yml run --rm --no-deps -v" \
    "old.yml up -d --no-deps --no-build core" "+ wait for http://127.0.0.1:8083/login" \
    "old.yml up -d --no-deps --no-build edge" "+ curl -X POST $EDGE1/api/sim/overrun" "+ check warm" \
    "step 0:" "old.yml pause core" "pg_dump -U shingocore -d shingocore -Fc" "old.yml unpause core" \
    "step 1:" "exec -T edge touch /run/shingo-deploy-in-progress" \
    "step 2: the line idle" "+ curl -X POST $EDGE1/api/sim/pause" \
    "step 3:" "+ curl $EDGE1/status" \
    "step 4:" "old.yml stop -t 90 edge" "+ docker inspect" "+ check 4 stop" \
    "step 5:" "SELECT msg_type, count(*) FROM outbox WHERE sent_at IS NULL GROUP BY msg_type;" \
    "AND delta > 0 AND style_id <> 0;" \
    "WHERE s.scope_kind = 'bin' AND s.epoch = (SELECT max(t.epoch) FROM inventory_delta_seq t WHERE t.scope_kind = 'bin' AND t.scope_key = s.scope_key);" \
    "FROM catid_holds WHERE resolved_at IS NULL" \
    "step 6:" "FROM inventory_delta_dedup" \
    "step 7:" "old.yml stop core" "kafka-consumer-groups.sh" "new.yml up -d --no-deps --no-build core" \
    "+ wait for http://127.0.0.1:8083/login" \
    "step 8:" "tar czf /out/edge-pre-install.tar.gz" "new.yml up -d --no-deps --no-build edge" \
    "+ wait for $EDGE1/status" \
    "step 9:" "+ check 9" "kind = 'cutover'" "+ check R1" "+ check R2" "+ check sim 11" "+ check flip reads"
  plan upgrade "$tag" running
  expect "upgrade running" "step 0:" "pg_dump" "step F2" "old.yml stop core" "step 1:" "step 2: skipped" \
    "step 3:" "step 4:" "old.yml stop -t 90 edge" "step 5:" "step 6:" "step 7:" "kafka-consumer-groups.sh" \
    "new.yml up -d --no-deps --no-build core" "step 8:" "new.yml up -d --no-deps --no-build edge" "step 9:"
  case "$out" in *"network disconnect"*) fail "upgrade running: the Edge was cut off with no SIM_RIG_UPGRADE_CUT; out:"$'\n'"$out" ;; esac
  SIM_RIG_UPGRADE_CUT=10 plan upgrade "$tag" running
  expect "upgrade running with a cut" "step 3:" "+ curl $EDGE1/status" "step L" \
    "+ docker network disconnect shingo-dev_default <edge-container>" "step 4:" "old.yml stop -t 90 edge" \
    "+ docker network connect --alias edge shingo-dev_default <edge-container>" "step 5:"
  plan rollback "$T/runs/up"
  expect rollback "step R1:" "+ $DC stop -t 90 edge" "tar czf /out/edge-after-upgrade.tar.gz" \
    "step R2:" "+ $DC stop core" "step R3:" "DROP DATABASE IF EXISTS shingocore" \
    "pg_restore -U shingocore -d shingocore --no-owner --no-privileges < $T/runs/up/core-step0.dump" \
    "+ check rollback: Core is as it was at the dump" \
    "step R4:" "tar xzf /in/edge-pre-install.tar.gz" "step R5:" "old.yml up -d --no-deps --no-build core" \
    "step R6:" "old.yml up -d --no-deps --no-build edge" "step R7:" "+ check rollback: the old pair counts again"
  plan upgrade "$tag" later
  refused "upgrade in a mode it has not" "mode later: want idle or running"
  plan upgrade "$tag"
  refused "upgrade with no mode" "sim-rig.sh <verb>"
  unset SIM_RIG_PLANT_CORE_DUMP
  plan upgrade "$tag" idle
  refused "upgrade with no plant copies" "no input: the upgrade seeds from copies of one plant's databases"
  unset SIM_RIG_PLANT_EDGE_DB
else
  fail "no v* tag in the clone: the upgrade's dry run was not checked"
fi
plan upgrade v0.0.0-none idle
refused "upgrade of a tag that does not exist" "no tag v0.0.0-none"
SIM_RIG_EDGE=edge2 plan upgrade v0.22.0 idle
refused "upgrade aimed at EDGE 2" "the upgrade runs EDGE 1's pair"

# The flip's checks judged from a run folder's files (judge-flip; no dry run: the fake docker records
# any call). flip_fixture DIR: a run whose flip went as it should: of three carried scopes Core adds
# one (cart 11: its net -5 less the -3 applied, declared at 40 - 2) and lists two (cart 12 at
# another generation, flagged; cart 13 gone); two seats' open holds dropped by the migration.
flip_fixture() {
  local d=$1
  mkdir -p "$d"
  printf 'edge1.line1\n' >"$d/station"
  printf 'idle\n' >"$d/mode"
  printf '11\t2\t9\t-5\n12\t1\t4\t-4\n13\t1\t2\t-1\n' | tee "$d/step5-3.tsv" >"$d/flip-carried.tsv"
  printf '21\tPART-A\t4\t2\n22\tPART-B\t3\t1\n' >"$d/step5-holds.tsv"
  printf '3\t480\n' >"$d/step5-loghead.tsv"
  printf 'ledger_max\t900\n' >"$d/step7.tsv"
  printf '11\t40\t2\n12\t30\t2\n' >"$d/step7-bins.tsv"
  printf '11\t2\t7\t-3\n12\t1\t4\t-1\n' >"$d/step7-dedup.tsv"
  printf '3\t500\t2026-01-01 10:00:00.000000\n' >"$d/flip-cutover.tsv"
  printf '%s\n' \
    "core_handler: station edge1.line1's cutover row 3/500: cart 12's carry (epoch 1, net -4) listed for a look: the cart is at generation 2, the carry at 1" \
    "core_handler: station edge1.line1's cutover row 3/500: cart 13's carry (epoch 1, net -1) listed for a look: no such cart" \
    "core_handler: station edge1.line1 counts from its log above row 3/500: 3 carries, 1 applied (-2 parts), 2 listed; 2 carts declared [11 12]" \
    >"$d/flip-core-log.txt"
  printf '11\tNULL\tPLN_1\n12\t2026-01-01 10:00:00.000000\tPLN_2\n' >"$d/flip-anomaly.tsv"
  printf '11\t38\t1\n12\t30\t1\n' >"$d/flip-declared.tsv"
  : >"$d/flip-moved.tsv"
  printf '0\t6\n' >"$d/flip-after.tsv"
  : >"$d/flip-due.tsv"
  printf 'due_wait_s\t0\n' >"$d/flip.tsv"
  printf '3\t498\thold_dropped\t21\tPART-A\t4\tflip\n3\t499\thold_dropped\t22\tPART-B\t3\tflip\n3\t500\tcutover\t0\t\t0\t\n' \
    >"$d/flip-migration.tsv"
  printf '3\t498\n3\t499\n3\t500\n' >"$d/flip-core-mig.tsv"
}
# judge WANT WORK: judge-flip on WORK; $rc is 0 when it exited WANT.
judge() {
  local want=$1
  shift
  out="$(PATH="$T/bin:$PATH" SIM_RIG_DIR="$T/runs" bash "$ROOT/scripts/sim-rig.sh" judge-flip "$@" 2>&1)"
  rc=$?
  if [ "$rc" = "$want" ]; then rc=0; elif [ "$rc" = 0 ]; then rc=98; fi
}
flip_fixture "$T/flip/held"
judge 0 "$T/flip/held"
expect "judge-flip of a flip that went as it should" "flip forecast (flip-carried.tsv): 3 scope(s) carried: 1 to add -2 part(s), 2 to list" \
  "HELD flip counts line: station edge1.line1 counts from its log above row 3/500" "HELD flip listed: Core listed 2 carried cart(s)" \
  "HELD flip carry once: each of 1 carried cart(s)" "HELD flip era -2" "HELD flip corrections" \
  "HELD flip hold-dropped: 2 row(s) at 2 seat(s), 7 part(s)" "judge-flip: 6 held, 0 red, 0 no input"
flip_fixture "$T/flip/today"
for f in flip-cutover.tsv flip-carried.tsv flip-core-log.txt flip-anomaly.tsv flip-declared.tsv flip-due.tsv \
  flip-migration.tsv flip-core-mig.tsv flip.tsv; do : >"$T/flip/today/$f"; done
printf '0\t0\n' >"$T/flip/today/flip-after.tsv"
judge 1 "$T/flip/today"
expect "judge-flip of today's upgrade, no cutover row" "flip forecast (step5-3.tsv)" \
  "NO INPUT flip counts line: no cutover row at Core" "NO INPUT flip listed" "NO INPUT flip carry once" \
  "NO INPUT flip era -2" "NO INPUT flip corrections" "NO INPUT flip hold-dropped: the upgraded Edge's migration wrote no cutover row" \
  "judge-flip: 0 held, 0 red, 6 no input"
flip_fixture "$T/flip/noholds"
: >"$T/flip/noholds/step5-holds.tsv"
judge 1 "$T/flip/noholds"
expect "judge-flip of a flip with no open hold" "HELD flip carry once" "NO INPUT flip hold-dropped: the Edge held no open catid hold"
mkdir -p "$T/flip/short" && printf 'edge1.line1\n' >"$T/flip/short/station"
judge 1 "$T/flip/short"
expect "judge-flip of a folder without the reads" "NO INPUT flip counts line: the run folder $T/flip/short has no step5-3.tsv" \
  "NO INPUT flip hold-dropped: the run folder"
flip_fixture "$T/flip/broken"
sed -i '/cart 13/d' "$T/flip/broken/flip-core-log.txt"
printf '11\t40\t1\n12\t30\t1\n' >"$T/flip/broken/flip-declared.tsv"
printf '2\t6\n' >"$T/flip/broken/flip-after.tsv"
printf '7\t21\tPLN_1\tdraw\t3\t510\n' >"$T/flip/broken/flip-due.tsv"
sed -i '1s/\tflip$/\tcutover/' "$T/flip/broken/flip-migration.tsv"
judge 1 "$T/flip/broken"
expect "judge-flip of a flip that went wrong" \
  "RED flip counts line: the line reads row, carries, listed as '3/500 3 2'; want '3/500 3 1'" \
  "RED flip listed: of the forecast's listings, not listed: 13 (no such cart)" \
  "RED flip carry once: of 1 carried cart(s) (-2 part(s) to add): 11 (declared 40, want 40 + -2 = 38)" \
  "RED flip era -2: 2 era -2 row(s)" "RED flip corrections: 1 correction(s) still due" \
  "RED flip hold-dropped: 2 row(s) at 2 seat(s), 7 part(s), reasons" "judge-flip: 0 held, 6 red"
judge 2 "$T/flip/held" extra
expect "judge-flip with two folders" "sim-rig.sh <verb>"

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

if [ -s "$T/called" ]; then
  fail "a dry run called the stack:"$'\n'"$(cat "$T/called")"
fi

if [ "$fails" -gt 0 ]; then
  echo "check-sim-rig: $fails of $cases cases failed"
  exit 1
fi
echo "ok   sim-rig ($cases dry-run cases, no command sent)"
