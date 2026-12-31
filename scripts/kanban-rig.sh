#!/usr/bin/env bash
# bash scripts/kanban-rig.sh <R1..R6|W|W5|W6|P1..P6|L1|L2> — one run of the Kanban certification rig
# on the visible dev stack: compose project shingo-dev, plants/master.yaml (R and W: its [kanban]
# section; P1..P6: its [kanban5]; L1 and L2: its [lane-kanban]), Core :8083, Edge :8081.
# docs/dev-env/kanban-rig.md says what each run injects and catches. The master's other sections
# run beside the loop, so every order count below is the loop's own (orders_count).
#
# It brings the stack up from nothing, seeds with Core stopped (docs/dev-env/sim.md),
# presses the run's buttons over Core and Edge HTTP, waits to the event plus settle,
# and writes under $KANBAN_RIG_OUT (default ../kanban-rig-runs/<run>-<stamp>):
#
#   verdict.txt         PASS / FAIL per criterion of the run; the exit code is theirs
#   long-orders.tsv     every order over 10 sim-min: id, payload, cause, route, minutes
#   stranded.txt        soakstat -stranded, read the moment the run ends
#   leaks.txt           sim-rig.sh leaks: the goroutines nothing can wake, with their stacks
#   soakstat.txt        soakstat's full read
#   no-door.txt         carts standing on a window with no order to leave by
#   kanban-cards.jsonl  $KANBAN_API every 30 s
#   windows.tsv         each window's cart every 30 s, with its live orders
#   lit.jsonl           the unloader's board every 30 s, its assignments among it
#   log.txt             what the run pressed, and when
#   orders.tsv          every order at the run's end, order-history.tsv every history row: a
#                       long order is read from these, the database goes with the next run
#   family-watch.tsv    every 3 s, K's families: pool, slot, line, window, flight, found
#   cart-watch.tsv      every 3 s, each cart of the loop: where it stands, its hard claim, its
#                       live orders, its live legs, the last order that named it
#
# W, W5 and W6, the walk, add, every 3 wall-seconds from the run's start:
#
#   walk.tsv            wall time, sim clock, and each carrier of the press's loop: label,
#                       type, node, its group, claimed order
#   walk-orders.tsv     each order touching K, the positions or the windows, live or just
#                       ended: id, type, payload, source, delivery, status, cause, age
#   walk-cards.jsonl    K's card and the unloader's board view (assignment per window)
#   walk-log.txt        the steps' marker lines
#
# L1 and L2, the lane kanban, add:
#
#   calls.tsv           each call: number, phase, the order id it counts from, the sim time
#                       pressed, and whether a REQUEST had to be pressed again (staggered)
#   pulls.tsv           each pull by id: its call, position, status, and created, sent, entry,
#                       robot, lift, stopped and ended in sim-seconds from the first call; the
#                       slot and depth it lifted from, its cart, its waiting spot, its order type
#   topups.tsv          each keeper top-up into the lane by id: asked, sent, entry, ended, its
#                       slot, and the pulls whose cart was sent for and unlifted when it was
#                       asked and when it entered
#   holds.tsv           each cart carried from the hold to the supermarket during a call
#   keeper-ticks.tsv    each keeper tick: logged (wall), fired (sim), waited (sim), took (wall)
#   lane-watch.tsv      about every second, on the sim clock: the lane front to back (depth:cart,
#                       *order when claimed), the live pulls, the lane's reservations, the live
#                       top-ups and K's card
#   core-lane.log       Core's log lines naming the lane, the kanban or a keeper ask
#   cancel.tsv          the cancel: the front order, the other, the front cart and its slot
#   sent-at-once.tsv    per call: whether the second pull was sent before the first lifted
#   entry-order.tsv     per call: which pull entered first, the depths they lifted from, and
#                       whether the second entered only after the first had lifted
#
# The stack stays up afterwards, for the pages. A run owns the stack: this script
# refuses while shingo-dev has containers running, because its first act is `down -v`.
# KANBAN_RIG_REPLACE=1 says the running stack is yours to drop. With GATE_LOCK=1 it takes
# the gate lock, so it and a gate that takes the lock too never overlap; without it (the
# default since 2026-11-29, scripts/gate-lock.sh) it takes none.
#
# Env: KANBAN_RIG_OUT, KANBAN_RIG_REPLACE, KANBAN_RIG_NO_BUILD=1 (reuse the images),
#      SHINGO_BIND (default 127.0.0.1), KANBAN_RIG_P5_CANCEL_ON_ROBOT=1 (P5's CANCEL waits
#      for a 32x30 on a robot bound for press 2), KANBAN_RIG_L_CALLS (L1 and L2's sustained
#      calls, default 20).
set -uo pipefail
export MSYS_NO_PATHCONV=1

# ── THE NAMES, in one place: the rename pass moves these ────────────────────────────────
KANBAN_API=/api/nodes/kanban/levels
FAMILY_API=/api/nodes/kanban/families
CARD_GROUP=group_node
CARD_TYPE=bin_type_code
K=PRESS-KANBAN
K2=WELD-KANBAN
SM=KP-SM
UNLOAD_GROUP=PRESS-UNLOAD
PRESS_OPS=KP-PRESS-OPS
UNLOAD_OPS=KP-UNLOAD-OPS
SMALL=SMALL-45
BIG=BIG-45
TOTES=TOTES-45
C32=CART-32
STYLE_SMALL=KP-SMALL
STYLE_BIG=KP-BIG
STYLE_TOTES=KP-TOTES
STYLE_32=KP-32
POSITIONS="'PLN_021','PLN_022','PLN_023','PLN_024'"
# The weld's own loop beside the press's, in the [kanban] section: its nodes and its unloader.
WELD_NODES="'ALN_021','SLN_021'"
WELD_UNLOAD=WELD-UNLOAD
LIT_NONE_SHORT='"none_short":true'  # the card's "no group is short", on a tile's assignment
PARKED_AT_LEVEL=ngrp-at-level       # dispatch.CauseNGRPAtLevel, a stranger refused at a level
PARKED_NO_SLOT=waiting_for_slot     # the history code of a push no slot admits
NO_EMPTY=finder-no-empty-of-type    # the queue cause of an ask with nothing to fetch

SIM_SPEED=10            # shingo-*/*.dev.yaml sim.speed; 1 sim-minute is 6 wall-seconds
CORE=http://127.0.0.1:8083
EDGE=http://127.0.0.1:8081
PLANT=/plants/master.yaml
PROJECT=shingo-dev
PRESS_WINDOWS=1         # collect checks the press's four windows (ULN_02*); L1 and L2 have none

RUN="${1:-}"
case "$RUN" in
  R1|R2|R3|R4|R5|R6|W|W5|W6) ;;
  P1|P2|P3|P4|P5|P6)
    # [kanban5]: the five presses' loop. Its raid supermarket is [kanban]'s KP-SM.
    K=P5-KANBAN
    K2=""
    WELD_NODES="''"
    WELD_UNLOAD=""
    UNLOAD_GROUP=P5-UNLOAD
    PRESS_OPS=P5-PRESS-1-OPS
    UNLOAD_OPS=P5-UNLOAD-OPS
    POSITIONS="$(for p in 1 2 3 4 5; do for i in 1 2 3 4; do printf "'PLN_5%d%d'," "$p" "$i"; done; done | sed 's/,$//')"
    ;;
  L1|L2)
    # [lane-kanban]: one lane of one type behind its waiting spots (L1's has one, L2's two), a
    # two-off line drawing from it and a supermarket its keeper tops it up from. No unloader
    # window is ever used and no press window exists, so the four-windows check is not run.
    n="${RUN#L}"
    K="LK$n-KANBAN"
    K2=""
    SM="LK$n-SM"
    UNLOAD_GROUP="LK$n-UNLOAD"
    WELD_NODES="''"
    WELD_UNLOAD=""
    PRESS_OPS="LK$n-PRESS-OPS"
    UNLOAD_OPS="LK$n-UNLOAD-OPS"
    LANE="LK${n}_L1"
    CART="LK$n-CART"
    HOLD="LK$n-HOLD"
    POS_L="LK${n}P_L"
    POS_R="LK${n}P_R"
    POSITIONS="'$POS_L','$POS_R'"
    PRESS_WINDOWS=0
    ;;
  *) echo "usage: bash scripts/kanban-rig.sh <R1..R6|W|W5|W6|P1..P6|L1|L2>" >&2; exit 2 ;;
esac

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT" || exit 1
STAMP="$(date -u +%Y%m%dT%H%M%SZ)"
OUT="${KANBAN_RIG_OUT:-$ROOT/../kanban-rig-runs/$RUN-$STAMP}"
mkdir -p "$OUT" || exit 1
OUT="$(cd "$OUT" && { pwd -W 2>/dev/null || pwd; })"
COOKIES="$OUT/.core-cookies"
FAILED=0

export SHINGO_PLANT="$PLANT"
dc() { docker compose -p "$PROJECT" -f docker-compose.dev.yml "$@"; }

say() { echo "$(date -u +%H:%M:%SZ) +$(( $(date +%s) - ${START_S:-$(date +%s)} ))s $*" | tee -a "$OUT/log.txt"; }
die() { say "STOP: $*"; exit 3; }
sim_min() { sleep $(( $1 * 60 / SIM_SPEED )); }

# pass/fail write the run's verdict; the exit code at the end is theirs.
pass() { echo "PASS  $*" | tee -a "$OUT/verdict.txt"; }
fail() { echo "FAIL  $*" | tee -a "$OUT/verdict.txt"; FAILED=1; }
# no_input: a criterion with nothing to judge, which is neither a pass nor a failure.
no_input() { echo "NO INPUT  $*" | tee -a "$OUT/verdict.txt"; }
check() { # check <description> <got> <want>
  if [ "$2" = "$3" ]; then pass "$1 ($2)"; else fail "$1: got $2, want $3"; fi
}
check_zero() { check "$1" "$2" 0; }

# ── READS ───────────────────────────────────────────────────────────────────────────────
sql() { dc exec -T postgres psql -U shingocore -d shingocore -At -F $'\t' -c "$1"; }
# sql_in <statement>: sql through psql's stdin, for a statement too long for an argument list
# (the lane verdicts' VALUES read off Core's log run to hundreds of rows).
sql_in() { printf '%s\n' "$1" | dc exec -T postgres psql -U shingocore -d shingocore -At -F $'\t' -v ON_ERROR_STOP=1; }

# empties <group> <type>: empty carts of a type standing in a group.
empties() {
  sql "SELECT count(*) FROM bins b JOIN nodes n ON n.id = b.node_id JOIN nodes g ON g.id = n.parent_id
       JOIN bin_types t ON t.id = b.bin_type_id
       WHERE g.name = '$1' AND t.code = '$2' AND b.payload_code = ''"
}
node_id() { sql "SELECT id FROM nodes WHERE name = '$1'"; }

# step_node <order alias> <step expr>: the SQL for where a plan step happens, as Core's
# helpers.StepNodeSQL spells it (an order's carts are its order_bins rows, one per lift, and a
# row names steps, not nodes): the step's node, else its group; a plain order's 0 and 1 are where
# it lifts from (source_at) and its delivery.
step_node() {
  local o="$1" i="$2"
  printf "(CASE WHEN (%s) IS NULL OR (%s) < 0 THEN '' WHEN left(COALESCE(%s.steps_json,''),1) = '[' AND jsonb_array_length(%s.steps_json::jsonb) > 0 THEN COALESCE(NULLIF(%s.steps_json::jsonb->(%s)->>'node',''), %s.steps_json::jsonb->(%s)->>'group','') WHEN (%s) = 0 THEN COALESCE(%s,'') WHEN (%s) = 1 THEN COALESCE(%s.delivery_node,'') ELSE '' END)" \
    "$i" "$i" "$o" "$o" "$o" "$i" "$o" "$i" "$i" "$(source_at "$o")" "$i" "$o"
}
# source_at <order alias>: the SQL for where an order lifts from, as helpers.SourceNodeSQL spells
# it: its source_node, or the node its bin stands on while a plain order waits for its robot.
source_at() {
  local o="$1"
  printf "(CASE WHEN %s.status IN ('pending','queued') AND NOT %s.coordinated AND %s.parent_order_id IS NULL AND %s.named_bin_id IS NULL THEN COALESCE((SELECT sn_n.name FROM order_bins sn_ob JOIN bins sn_b ON sn_b.id = sn_ob.bin_id JOIN nodes sn_n ON sn_n.id = sn_b.node_id WHERE sn_ob.order_id = %s.id ORDER BY sn_ob.pick_step LIMIT 1), %s.source_node) ELSE %s.source_node END)" \
    "$o" "$o" "$o" "$o" "$o" "$o" "$o"
}
bin_id() { sql "SELECT id FROM bins WHERE label = '$1'"; }

# oldest_empty <group> <type>: the label of one such cart nothing has claimed.
oldest_empty() {
  sql "SELECT b.label FROM bins b JOIN nodes n ON n.id = b.node_id JOIN nodes g ON g.id = n.parent_id
       JOIN bin_types t ON t.id = b.bin_type_id
       WHERE g.name = '$1' AND t.code = '$2' AND b.payload_code = '' AND b.claimed_by IS NULL
       ORDER BY b.id LIMIT 1"
}

# free_child <group> [type]: a child of the group holding no bin and with nothing coming to
# it, and with a type, one that allows it: 10 of K's 16 slots refuse a 32x30 and 6 of them
# everything else.
free_child() {
  local allows=""
  [ -n "${2:-}" ] && allows="AND (NOT EXISTS (SELECT 1 FROM node_bin_types a WHERE a.node_id = n.id)
         OR EXISTS (SELECT 1 FROM node_bin_types a JOIN bin_types t ON t.id = a.bin_type_id
                    WHERE a.node_id = n.id AND t.code = '$2'))"
  sql "SELECT n.name FROM nodes n JOIN nodes g ON g.id = n.parent_id
       WHERE g.name = '$1' AND n.enabled
         AND NOT EXISTS (SELECT 1 FROM bins b WHERE b.node_id = n.id)
         AND NOT EXISTS (SELECT 1 FROM orders o WHERE o.delivery_node = n.name
                         AND o.status NOT IN ('confirmed','failed','cancelled','skipped'))
         $allows
       ORDER BY n.name LIMIT 1"
}

# card <group> <type> <field>: one number off the kanban's row in $KANBAN_API.
card() {
  curl -s -m 10 "$CORE$KANBAN_API" | tr '{' '\n' \
    | grep "\"$CARD_GROUP\":\"$1\"" | grep "\"$CARD_TYPE\":\"$2\"" \
    | sed -n "s/.*\"$3\":\([0-9-]*\).*/\1/p" | head -1
}

# card_said <group> <type or ""> <pattern>: yes or no, whether any sampled card of that
# line carried the pattern. A count, not grep -q: under pipefail an early-exiting grep -q
# kills the writer upstream with SIGPIPE, and the pipeline answers no to a match.
card_said() {
  local n
  n="$(tr '{' '\n' <"$OUT/kanban-cards.jsonl" | grep "\"$CARD_GROUP\":\"$1\"" | grep "\"$CARD_TYPE\":\"$2" \
       | grep -c "$3" || true)"
  [ "${n:-0}" -gt 0 ] && echo yes || echo no
}

# wait_for <wall seconds> <description> <shell test>: polls every 2 s; false on timeout.
wait_for() {
  local budget=$1 what=$2 deadline=$(( $(date +%s) + $1 ))
  shift 2
  while [ "$(date +%s)" -lt "$deadline" ]; do
    if eval "$*"; then say "ok: $what"; return 0; fi
    sleep 2
  done
  say "TIMED OUT after ${budget}s: $what"
  return 1
}

# ── THE STACK ───────────────────────────────────────────────────────────────────────────
bring_up() {
  if [ -n "$(dc ps -q 2>/dev/null)" ] && [ "${KANBAN_RIG_REPLACE:-0}" != 1 ]; then
    echo "$PROJECT has containers running, and this run starts with down -v." >&2
    echo "Set KANBAN_RIG_REPLACE=1 if that stack is yours to drop." >&2
    exit 3
  fi
  dc --profile tools down -v --remove-orphans >"$OUT/down.log" 2>&1
  bash scripts/sim-anchor.sh mint >>"$OUT/log.txt"
  if [ "${KANBAN_RIG_NO_BUILD:-0}" != 1 ]; then
    say "build core edge seed"
    dc --profile tools build core edge seed >"$OUT/build.log" 2>&1 || die "build failed, see build.log"
  fi
  say "up postgres kafka core edge"
  SHINGO_BIND="${SHINGO_BIND:-127.0.0.1}" dc up -d postgres kafka core edge >"$OUT/up.log" 2>&1 || die "up failed, see up.log"
  # Core first and then stopped: Edge migrates its database at boot and the seeder
  # writes into a migrated schema. docs/dev-env/sim.md, "Seed with Core STOPPED".
  # Core is stopped only once it answers, after its baseline commits: stopped while
  # the baseline runs, its orphaned backend commits it while the seeder applies its
  # own, and the seed fails ("apply the baseline to an empty database").
  wait_for 120 "Edge up" "curl -s -m 3 $EDGE/status >/dev/null" || die "Edge did not come up"
  wait_for 120 "Core up" "curl -s -m 3 $CORE/login >/dev/null" || die "Core did not come up"
  dc stop core >>"$OUT/up.log" 2>&1
  say "seed $PLANT"
  dc run --no-deps --rm seed >"$OUT/seed.log" 2>&1 || die "seed failed, see seed.log"
  dc start core >>"$OUT/up.log" 2>&1
  dc restart edge >>"$OUT/up.log" 2>&1
  wait_for 120 "Core up" "curl -s -m 3 $CORE/login >/dev/null" || die "Core did not come up"
  wait_for 120 "Edge up" "curl -s -m 3 $EDGE/status >/dev/null" || die "Edge did not come up"
  local login
  login="$(curl -s -m 10 -o "$OUT/.last" -w '%{http_code}' -c "$COOKIES" -d "username=admin&password=admin" "$CORE/login")"
  case "$login" in 30*) ;; *) die "Core login refused ($login)" ;; esac
}

# station_id <code>: the Edge's id of the operator station with that code. The master seeds
# about 40 stations on EDGE 1 and [lane-kanban]'s come after the twentieth, so the search
# runs to 80.
station_id() {
  local id
  for id in $(seq 1 80); do
    case "$(curl -s -m 10 "$EDGE/api/operator-stations/$id/view")" in
      *"\"code\":\"$1\""*) echo "$id"; return 0 ;;
    esac
  done
  return 1
}

# station_view <code>: the Edge's public view of the operator station with that code.
station_view() {
  local id
  id="$(station_id "$1")" || return 1
  curl -s -m 10 "$EDGE/api/operator-stations/$id/view"
}

# Edge ids: a process's id and a style's, off the press's station view. The view is the
# screen's, so what it offers is what a person can press.
resolve_edge_ids() {
  local view
  view="$(station_view "$PRESS_OPS")" || die "no operator station $PRESS_OPS on the Edge"
  PROCESS_ID="$(printf '%s' "$view" | grep -o '"process":{"id":[0-9]*' | grep -o '[0-9]*$' | head -1)"
  [ -n "$PROCESS_ID" ] || die "the press's view names no process"
  say "$PRESS_OPS is Edge process $PROCESS_ID"
}
style_id() {
  station_view "$PRESS_OPS" | grep -o "\"id\":[0-9]*,\"name\":\"$1\"" | head -1 | sed 's/"id":\([0-9]*\).*/\1/'
}

# ── THE BUTTONS ─────────────────────────────────────────────────────────────────────────
edge_post() { curl -s -m 30 -o "$OUT/.last" -w '%{http_code}' -X POST -H 'Content-Type: application/json' -d "$2" "$EDGE$1"; }
core_post() { curl -s -m 30 -o "$OUT/.last" -w '%{http_code}' -b "$COOKIES" -X POST -H 'Content-Type: application/json' -d "$2" "$CORE$1"; }

http_ok() { case "$1" in 2*) return 0 ;; *) return 1 ;; esac; }

# start <style>: the station's START, pressed again while the screen refuses it: "a
# carrier is on its way" and a staged swap both clear on their own here, because the
# sim operator releases a staged swap when its bin is done (10 sim-min at the most).
start() {
  local id code deadline=$(( $(date +%s) + 180 ))
  id="$(style_id "$1")"
  [ -n "$id" ] || die "the press offers no style $1"
  while :; do
    code="$(edge_post "/api/processes/$PROCESS_ID/changeover/start" "{\"to_style_id\":$id,\"called_by\":\"kanban-rig\"}")"
    say "START $1: $code $(cut -c1-200 "$OUT/.last")"
    http_ok "$code" && return 0
    [ "$(date +%s)" -lt "$deadline" ] || return 1
    sleep 5
  done
}
cancel_changeover() {
  local code; code="$(edge_post "/api/processes/$PROCESS_ID/changeover/cancel" '{}')"
  say "CANCEL: $code $(cut -c1-200 "$OUT/.last")"
  http_ok "$code"
}
gate_open() {
  case "$(curl -s -m 10 "$EDGE/api/processes/$PROCESS_ID/changeover/gate-status")" in
    *'"can_complete":true'*) return 0 ;;
    *) return 1 ;;
  esac
}

# cutover <wall budget>: CUTOVER once the changeover's own gate allows it.
cutover() {
  wait_for "$1" "changeover gate open" gate_open || {
    curl -s -m 10 "$EDGE/api/processes/$PROCESS_ID/changeover/gate-status" >"$OUT/gate-at-timeout.json"
    return 1
  }
  local code; code="$(edge_post "/api/processes/$PROCESS_ID/changeover/cutover" '{}')"
  say "CUTOVER: $code $(cut -c1-200 "$OUT/.last")"
  http_ok "$code"
}

# changeover_to <style>: START, then CUTOVER, then 10 sim-min of settle.
changeover_to() {
  start "$1" || { fail "START $1 refused"; return 1; }
  cutover 600 || { fail "changeover to $1 did not reach its cutover"; return 1; }
  pass "changeover to $1 cut over"
  sim_min 10
}

# move_bin <label> <node>: the bin page's move, a person carrying a cart.
move_bin() {
  local id node code
  id="$(bin_id "$1")"; node="$(node_id "$2")"
  [ -n "$id" ] && [ -n "$node" ] || die "move_bin: no bin $1 or node $2"
  code="$(core_post /api/bins/action "{\"id\":$id,\"action\":\"move\",\"params\":{\"node_id\":$node}}")"
  say "move $1 -> $2: $code $(cut -c1-160 "$OUT/.last")"
  http_ok "$code"
}

# stand_on_window <label>: a person standing a cart on a free window of the press's
# unloader. free_child reads the windows free and a cart can land on one before the move
# reaches Core, which answers 400 "already has 1 bin(s)". So it tries again on whichever
# window is free next, and is a failure only after 120 s of that.
stand_on_window() {
  local window deadline=$(( $(date +%s) + 120 ))
  while [ "$(date +%s)" -lt "$deadline" ]; do
    window="$(free_child "$UNLOAD_GROUP")"
    if [ -n "$window" ] && move_bin "$1" "$window"; then return 0; fi
    sleep 3
  done
  say "no window of $UNLOAD_GROUP took $1 in 120 s"
  return 1
}

# ── THE SAMPLERS AND THE COLLECTION ─────────────────────────────────────────────────────
sample_loop() {
  local unload_id
  unload_id="$(station_id "$UNLOAD_OPS")"
  while :; do
    printf '{"at":"%s","cards":%s,"families":%s}\n' "$(date -u +%H:%M:%SZ)" "$(curl -s -m 10 "$CORE$KANBAN_API")" \
      "$(curl -s -m 10 "$CORE$FAMILY_API?group_node_id=$K_ID")" >>"$OUT/kanban-cards.jsonl"
    [ -n "$unload_id" ] && printf '{"at":"%s","view":%s}\n' "$(date -u +%H:%M:%SZ)" \
      "$(curl -s -m 10 "$EDGE/api/operator-stations/$unload_id/view")" >>"$OUT/lit.jsonl"
    sql "SELECT to_char(now(),'HH24:MI:SS'), n.name, COALESCE(b.label,''), COALESCE(t.code,''), COALESCE(b.payload_code,''),
                (SELECT count(*) FROM order_bins ob JOIN orders o ON o.id = ob.order_id WHERE ob.bin_id = b.id
                  AND o.status NOT IN ('confirmed','failed','cancelled','skipped'))
           FROM nodes n JOIN nodes g ON g.id = n.parent_id
           LEFT JOIN bins b ON b.node_id = n.id LEFT JOIN bin_types t ON t.id = b.bin_type_id
          WHERE g.name IN ('$UNLOAD_GROUP','WELD-UNLOAD') ORDER BY n.name" >>"$OUT/windows.tsv" 2>/dev/null
    sleep 30
  done
}

# loop_watcher: found by place and every cart, every 3 s. Found is read before the carts, so a
# row of family-watch.tsv reads against the cart-watch.tsv rows with the same `at`.
loop_watcher() {
  local at
  printf 'at\tfamily\tpool\tslot\tline\twindow\tflight\tfound\n' >"$OUT/family-watch.tsv"
  printf 'at\ttype\tfamily\tlabel\tnode\tgroup\tclaimed_order\tlive_orders\tlive_legs\tlast_named\n' >"$OUT/cart-watch.tsv"
  while :; do
    at="$(date -u +%H:%M:%SZ)"
    curl -s -m 5 "$CORE$FAMILY_API?group_node_id=$K_ID" \
      | grep -o '"family":"[^"]*","family_id":[0-9]*,"pool":[0-9]*,"pool_declared":[a-z]*,"minimum":[0-9]*,"mix":[0-9]*,"slot":[0-9]*,"line":[0-9]*,"window":[0-9]*,"flight":[0-9]*,"found":[0-9]*' \
      | sed -E "s/.*\"family\":\"([^\"]*)\".*\"pool\":([0-9]+),.*\"slot\":([0-9]+),\"line\":([0-9]+),\"window\":([0-9]+),\"flight\":([0-9]+),\"found\":([0-9]+)/$at\t\1\t\2\t\3\t\4\t\5\t\6\t\7/" \
      >>"$OUT/family-watch.tsv"
    sql "SELECT '$at', t.code, f.code, b.label, COALESCE(n.name,''), COALESCE(g.name,''), COALESCE(b.claimed_by::text,''),
                COALESCE((SELECT string_agg(o.id||':'||o.status||':'||COALESCE($(source_at o),'')||'>'||COALESCE(o.delivery_node,''), ',')
                            FROM orders o WHERE (o.named_bin_id = b.id
                                 OR EXISTS (SELECT 1 FROM order_bins ob WHERE ob.order_id = o.id AND ob.bin_id = b.id))
                             AND o.status NOT IN ('confirmed','failed','cancelled','skipped')),''),
                COALESCE((SELECT string_agg(o.id||':'||o.status||':'||$(step_node o ob.pick_step)||'>'||$(step_node o ob.drop_step), ',')
                            FROM order_bins ob JOIN orders o ON o.id = ob.order_id WHERE ob.bin_id = b.id
                             AND o.status NOT IN ('confirmed','failed','cancelled','skipped')),''),
                COALESCE((SELECT x.id||':'||x.status||':'||x.s||'>'||x.d FROM (
                            SELECT o.id, o.status, COALESCE(o.source_node,'') s, COALESCE(o.delivery_node,'') d
                              FROM orders o WHERE o.named_bin_id = b.id
                                AND NOT EXISTS (SELECT 1 FROM order_bins ob WHERE ob.order_id = o.id)
                            UNION ALL
                            SELECT o.id, o.status, $(step_node o ob.pick_step), $(step_node o ob.drop_step)
                              FROM order_bins ob JOIN orders o ON o.id = ob.order_id WHERE ob.bin_id = b.id
                          ) x ORDER BY x.id DESC LIMIT 1),'')
           FROM bins b JOIN bin_types t ON t.id = b.bin_type_id JOIN carrier_families f ON f.id = t.family_id
           LEFT JOIN nodes n ON n.id = b.node_id LEFT JOIN nodes g ON g.id = n.parent_id
          WHERE b.label NOT LIKE '%-SM-%' ORDER BY f.code, b.label" >>"$OUT/cart-watch.tsv" 2>/dev/null
    sleep 3
  done
}

# orders over 10 sim-min: minutes on the orders' own clock, the newest stamp as now. A
# cancelled order has no completed_at, so a terminal order ends at its last update; only a
# live one ages to the end of the run.
long_orders() {
  sql "WITH clock AS (SELECT max(updated_at) AS now FROM orders),
            aged AS (SELECT o.*, COALESCE(o.completed_at,
                       CASE WHEN o.status IN ('confirmed','failed','cancelled','skipped')
                            THEN o.updated_at ELSE clock.now END) AS ended
                       FROM orders o, clock)
       SELECT id, COALESCE(NULLIF(payload_code,''),'-'), status,
              COALESCE(NULLIF(queue_cause,''), NULLIF(error_detail,''), '-'),
              source_node || ' -> ' || delivery_node,
              round((EXTRACT(EPOCH FROM (ended - created_at)) / 60)::numeric, 1) AS minutes
         FROM aged
        WHERE ended - created_at > interval '10 minutes'
        ORDER BY minutes DESC" >"$OUT/long-orders.tsv"
}

collect() {
  say "collect"
  long_orders
  sql "SELECT id, order_type, status, COALESCE(source_node,''), COALESCE(delivery_node,''), COALESCE(queue_cause,''),
              COALESCE(error_detail,''), created_at, updated_at, completed_at,
              COALESCE((SELECT string_agg(ob.bin_id::text, '+' ORDER BY ob.id) FROM order_bins ob WHERE ob.order_id = orders.id),''),
              COALESCE(parent_order_id::text,''), COALESCE(edge_uuid,'') FROM orders ORDER BY id" >"$OUT/orders.tsv"
  sql "SELECT * FROM order_history ORDER BY order_id, id" >"$OUT/order-history.tsv"
  ( cd shingo-core && GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o "$OUT/soakstat" ./cmd/soakstat ) \
    || { fail "soakstat did not build"; return; }
  local cid; cid="$(dc ps -q core)"
  docker cp "$OUT/soakstat" "$cid:/tmp/soakstat" >/dev/null 2>&1 || { fail "could not place soakstat"; return; }
  docker exec "$cid" /tmp/soakstat -config /etc/shingo/shingocore.dev.yaml -stranded >"$OUT/stranded.txt" 2>&1
  docker exec "$cid" /tmp/soakstat -config /etc/shingo/shingocore.dev.yaml >"$OUT/soakstat.txt" 2>&1
  rm -f "$OUT/soakstat"

  # A STRANDED ORDER AND A WINDOW WITH NO DOOR ARE EVERY RUN'S STOPS (the brief's U9).
  local stranded
  stranded="$(sed -n 's/^VERDICT //p' "$OUT/stranded.txt" | head -1)"
  say "stranded verdict: ${stranded:-unread}"
  case "$stranded" in
    PASS*) pass "no order stranded with no releaser ($stranded)" ;;
    *) fail "stranded orders: ${stranded:-the table did not read}, see stranded.txt" ;;
  esac
  bash scripts/sim-rig.sh leaks >"$OUT/leaks.txt" 2>&1
  case $? in
    0) pass "no goroutine nothing can wake" ;;
    *) fail "goroutines nothing can wake: $(grep -m1 'FAIL\|STOP' "$OUT/leaks.txt"), see leaks.txt" ;;
  esac

  # An empty cart on a window with no live order to leave by, in 4 samples running (20
  # sim-min), that the operator is not about to work: nothing will ever move it.
  awk -F'\t' '$3 != "" && $5 == "" && $6 == 0 { run[$3]++; if (run[$3] >= 4 && !said[$3]++) print $2, $3, $4 }
              $3 == "" || $5 != "" || $6 != 0 { run[$3] = 0 }' "$OUT/windows.tsv" >"$OUT/no-door.txt"
  check_zero "carts on a window with no door" "$(wc -l <"$OUT/no-door.txt" | tr -d ' ')"

  # The process's fulls always have a window (R10): all four windows held, 2 samples running.
  # A filter that names no sampled window checked nothing, and says so: never a PASS.
  [ "$PRESS_WINDOWS" = 1 ] || return 0
  local held
  held="$(full_windows "$OUT/windows.tsv" '^ULN_02')"
  if [ "$held" = none ]; then
    no_input "the press's four windows (^ULN_02): no sampled window matched, so nothing was checked"
  else
    check_zero "the press's four windows all held across two samples" "$held"
  fi
}

# full_windows <windows.tsv> <pattern>: 1 when the four windows the pattern names all held a
# cart two samples running, 0 when they never did, none when the pattern named no sampled window.
full_windows() {
  awk -F'\t' -v p="$2" '$2 ~ p { m++; if ($1 != at) { if (n == 4) hit++; else hit = 0; if (hit >= 2) bad = 1; at = $1; n = 0 } if ($3 != "") n++ }
                        END { if (!m) print "none"; else print bad + 0 }' "$1"
}

# orders_count <where>: the loop's orders matching a condition, since the run began. The
# master runs every other section beside the loop, so an order is the loop's when it starts
# or ends at one of its nodes (loop_nodes).
orders_count() { sql "SELECT count(*) FROM orders WHERE ($1) AND (source_node IN $(loop_nodes) OR delivery_node IN $(loop_nodes))"; }

# loop_nodes: the SQL list of the loop's nodes: the press's positions, the weld's, and every
# node of its kanbans, its supermarket and its unloaders, two levels down as in_group reads.
loop_nodes() {
  local groups="'$K','$K2','$SM','$UNLOAD_GROUP','$WELD_UNLOAD'"
  # The blank names a P or L run leaves (no K2, no weld) are dropped: an order with no
  # delivery node (a dig's parked leg, another section's) is not the loop's.
  echo "(SELECT x FROM unnest(ARRAY[$POSITIONS,$WELD_NODES,$groups]) AS x WHERE x <> ''
         UNION SELECT n.name FROM nodes n JOIN nodes g ON g.id = n.parent_id WHERE g.name IN ($groups)
         UNION SELECT n.name FROM nodes n JOIN nodes l ON l.id = n.parent_id
                                          JOIN nodes g ON g.id = l.parent_id WHERE g.name IN ($groups))"
}

# in_group <group>: the SQL list of a group's own name, its children's and, for a group of
# lanes, its lanes' slots: SM's orders deliver two levels down.
in_group() {
  echo "(SELECT '$1'
         UNION SELECT n.name FROM nodes n JOIN nodes g ON g.id = n.parent_id WHERE g.name = '$1'
         UNION SELECT n.name FROM nodes n JOIN nodes l ON l.id = n.parent_id
                                          JOIN nodes g ON g.id = l.parent_id WHERE g.name = '$1')"
}

never_to_sm() { check_zero "no order delivered to $SM" "$(orders_count "delivery_node IN $(in_group "$SM")")"; }

# lit_other_than <type>: unloader assignments naming any other type, across the samples. A blank
# assignment is "no group is short", which lights nothing.
lit_other_than() {
  grep -o '"assignment":{"bin_type":"[^"]*"' "$OUT/lit.jsonl" 2>/dev/null | grep -v '"bin_type":""' | grep -vc "\"$1\"" || true
}

# ── THE RUNS. A criterion the fixture must meet stays a check, failing if it fails. ──────

# mix_is <small> <big> <totes> <32x30>: K stands exactly that many empties of each.
mix_is() {
  [ "$(empties "$K" "$SMALL")" = "$1" ] && [ "$(empties "$K" "$BIG")" = "$2" ] \
    && [ "$(empties "$K" "$TOTES")" = "$3" ] && [ "$(empties "$K" "$C32")" = "$4" ]
}
# mix_with_spares <small+big> <totes> <32x30>: P5-KANBAN's 45x48 is ten over its minimum, and a
# spare stands as whatever it was last set, so small and big are exact only together, each
# holding its mix of 2. Totes and 32x30 are exact.
mix_with_spares() {
  local small big
  small="$(empties "$K" "$SMALL")"
  big="$(empties "$K" "$BIG")"
  [ "${small:-0}" -ge 2 ] && [ "${big:-0}" -ge 2 ] && [ "$(( ${small:-0} + ${big:-0} ))" = "$1" ] \
    && [ "$(empties "$K" "$TOTES")" = "$2" ] && [ "$(empties "$K" "$C32")" = "$3" ]
}
mix_said() {
  echo "K S$(empties "$K" "$SMALL") B$(empties "$K" "$BIG") T$(empties "$K" "$TOTES") C$(empties "$K" "$C32")"
}
# expect_mix <what> <small> <big> <totes> <32x30>: waited for, a refill's carts leave K between two
# samples.
expect_mix() {
  local what=$1; shift
  if wait_for 180 "$what: K S$1 B$2 T$3 C$4" "mix_is $1 $2 $3 $4"; then
    pass "$what: K S$1 B$2 T$3 C$4"
  else
    fail "$what: $(mix_said), want S$1 B$2 T$3 C$4"
  fi
}

# expect_on_press <what> <type> <n>: waited for, a swap takes a position's cart between two samples.
expect_on_press() {
  if wait_for 180 "$1" "[ \"\$(on_press \"$2\")\" = \"$3\" ]"; then
    pass "$1 ($3)"
  else
    fail "$1: got $(on_press "$2"), want $3"
  fi
}

# found_of <family>: K's found for one family, now, off the families read.
found_of() {
  curl -s -m 10 "$CORE$FAMILY_API?group_node_id=$K_ID" \
    | grep -o "\"family\":\"$1\",\"family_id\":[0-9]*,\"pool\":[0-9]*,\"pool_declared\":[a-z]*,\"minimum\":[0-9]*,\"mix\":[0-9]*,\"slot\":[0-9]*,\"line\":[0-9]*,\"window\":[0-9]*,\"flight\":[0-9]*,\"found\":[0-9]*" \
    | sed -n 's/.*"found":\([0-9]*\)$/\1/p' | head -1
}

# found_held: found equals the pool at every sample of the run, per (kanban, family).
found_held() {
  local bad
  bad="$(grep -o '"family":"[^"]*","family_id":[0-9]*,"pool":[0-9]*,"pool_declared":[a-z]*,"minimum":[0-9]*,"mix":[0-9]*,"slot":[0-9]*,"line":[0-9]*,"window":[0-9]*,"flight":[0-9]*,"found":[0-9]*' \
    "$OUT/kanban-cards.jsonl" 2>/dev/null \
    | sed -E 's/.*"family":"([^"]*)".*"pool":([0-9]+),.*"found":([0-9]+)/\1 \2 \3/' \
    | awk '$2 != $3 { n++ } END { print n + 0 }')"
  check_zero "samples where found differs from the pool" "$bad"
  check_zero "3 s samples where found differs from the pool" \
    "$(awk -F'\t' 'NR > 1 && $3 != $8 { n++ } END { print n + 0 }' "$OUT/family-watch.tsv")"
}

# sm_unchanged: the plain supermarket stands the 4 carts its plant file stocks it with.
sm_unchanged() {
  check "$SM still holds what it was stocked with" "$(sql "SELECT count(*) FROM bins b JOIN nodes n ON n.id = b.node_id
      JOIN nodes l ON l.id = n.parent_id JOIN nodes g ON g.id = l.parent_id WHERE g.name = '$SM' AND b.label LIKE '%-SM-%'")" 4
  check_zero "no keeper's ask outside the loop" "$(orders_count "edge_uuid LIKE 'core-mnt-%'")"
}

run_R1() {
  say "R1: steady state on small, 20 wall-minutes"
  sleep $(( 20 * 60 ))
  check "K wants small 6" "$(card "$K" "$SMALL" want)" 6
  check "K2 wants small 3" "$(card "$K2" "$SMALL" want)" 3
  check_zero "unloader carts lit anything but small" "$(lit_other_than "$SMALL")"
  if wait_for 120 "K's small rests at 2" '[ "$(card "$K" "$SMALL" resident)" = 2 ]'; then
    pass "K's small line rests at want 6, resident 2, held on the line"
  else
    fail "K's small line never rested at 2: resident $(card "$K" "$SMALL" resident)"
  fi
  check "K's small reads short 0" "$(card "$K" "$SMALL" gap)" 0
  check_zero "pushes parked at a level" "$(orders_count "queue_cause = '$PARKED_AT_LEVEL'")"
  check_zero "orders live and queued on a kanban at the end" \
    "$(orders_count "status IN ('queued','sourcing') AND delivery_node IN $(in_group "$K")")"
  found_held
  sm_unchanged
  never_to_sm
}

run_R2() {
  say "R2: small -> totes, to cutover + 10 sim-min"
  sim_min 20
  start "$STYLE_TOTES" || { fail "START refused"; return; }
  sleep 12
  check "cover moved at START: K wants totes 6" "$(card "$K" "$TOTES" want)" 6
  check "cover moved at START: K wants small 2" "$(card "$K" "$SMALL" want)" 2
  cutover 600 || { fail "the changeover did not reach its cutover"; return; }
  pass "cut over to totes"
  sim_min 10
  expect_mix "on totes" 2 2 2 6
  expect_on_press "the 4 positions hold totes" "$TOTES" 4
  check_zero "K2's keeper took from K" "$(orders_count "delivery_node IN $(in_group "$K2") AND source_node IN $(in_group "$K")")"
  found_held
  sm_unchanged
  never_to_sm
}

run_R3() {
  say "R3: totes -> 32x30 -> totes, each to cutover + 10 sim-min"
  sim_min 10
  changeover_to "$STYLE_TOTES" || return
  changeover_to "$STYLE_32" || return
  check "K wants 32x30 6" "$(card "$K" "$C32" want)" 6
  if wait_for 120 "the positions hold 32x30" '[ "$(on_press "$C32")" = 4 ]'; then
    pass "the 4 positions hold 32x30"
  else
    fail "the positions hold $(on_press "$C32") of 4 32x30"
  fi
  # The 4 off the positions have no level to land on and land all the same: a return is never
  # refused at a level. Their slots stand free for them.
  expect_mix "on 32x30, the family's extras stand as what they came off as" 2 2 6 2
  check_zero "carts parked at K's level on the windows under $STYLE_32" "$(parked_on_windows)"
  changeover_to "$STYLE_TOTES" || return
  expect_mix "back on totes" 2 2 2 6
  check_zero "carts parked at K's level on the windows, back on $STYLE_TOTES" "$(parked_on_windows)"
  expect_on_press "the 4 positions hold totes" "$TOTES" 4
  found_held
  sm_unchanged
  never_to_sm
}

# parked_on_windows: the pushes standing parked at a level, off the press's windows.
parked_on_windows() {
  orders_count "status = 'queued' AND queue_cause = '$PARKED_AT_LEVEL' AND source_node IN $(in_group "$UNLOAD_GROUP")"
}

run_R4() {
  say "R4: flip-flop: small -> totes, two positions fill, CANCEL, small -> big, cutover"
  sim_min 10
  start "$STYLE_TOTES" || { fail "START refused"; return; }
  wait_for 300 "two positions hold totes" '[ "$(on_press "$TOTES")" -ge 2 ]' || fail "two positions never filled"
  cancel_changeover || fail "CANCEL refused"
  sleep 12
  check "CANCEL reverts cover within a tick: K wants small 6" "$(card "$K" "$SMALL" want)" 6
  check "CANCEL reverts cover within a tick: K wants totes 2" "$(card "$K" "$TOTES" want)" 2
  check_zero "changeover legs left live after the CANCEL settled" \
    "$(sim_min 2; orders_count "status NOT IN ('confirmed','failed','cancelled','skipped') AND queue_cause ILIKE '%changeover%'")"
  check_zero "carts parked at K's level after the CANCEL" "$(parked_on_windows)"
  start "$STYLE_BIG" || { fail "START big refused"; return; }
  cutover 600 || { fail "small -> big did not reach its cutover"; return; }
  pass "cut over to big"
  sim_min 10
  check_zero "totes left on the positions: the next START lifts them" "$(on_press "$TOTES")"
  found_held
  sm_unchanged
  never_to_sm
}

# on_press <type>: carts of a type on the press's four positions.
on_press() {
  sql "SELECT count(*) FROM bins b JOIN nodes n ON n.id = b.node_id JOIN bin_types t ON t.id = b.bin_type_id
       WHERE n.name IN ($POSITIONS) AND t.code = '$1'"
}

# plant_at_rest: no order of the loop moving and none on its way, staged swaps aside. A cart stood on a slot by
# hand ahead of a cart already filed to it holds that cart on its robot (STOPS 15).
plant_at_rest() {
  wait_for 300 "the plant at rest" \
    '[ "$(orders_count "status NOT IN ('"'"'confirmed'"'"','"'"'failed'"'"','"'"'cancelled'"'"','"'"'skipped'"'"','"'"'staged'"'"')")" = 0 ]' \
    || fail "the plant never came to rest"
}

# hand_register <label prefix> <type> [node]: a person bringing a new cart in, by the bin page's
# door. The label it answers is the prefix and 0001.
hand_register() {
  local bt node_json="" node code
  bt="$(sql "SELECT id FROM bin_types WHERE code = '$2'")"
  if [ -n "${3:-}" ]; then node="$(node_id "$3")"; node_json=",\"node_id\":$node"; fi
  code="$(core_post /api/bins/bulk-register "{\"bin_type_id\":$bt,\"count\":1,\"prefix\":\"$1\"$node_json}")"
  say "register $1 ($2) ${3:-off the floor}: $code"
  http_ok "$code"
}

# hand_register_in <label prefix> <type> <group>: hand_register on the group's first free slot
# that allows the type. free_child can read a slot free a moment before a delivery is filed to
# it, and Core refuses a cart on a drop a robot is heading to ("... on its way to it"). On that
# refusal it tries again on whichever slot is free next, logging Core's sentence each time, up
# to 5 tries; any other refusal fails as hand_register does.
hand_register_in() {
  local slot try
  for try in 1 2 3 4 5; do
    slot="$(free_child "$3" "$2")"
    [ -n "$slot" ] || die "no free slot in $3 for a $2"
    if hand_register "$1" "$2" "$slot"; then return 0; fi
    grep -qE 'on (its|their) way to it' "$OUT/.last" || return 1
    say "try $try of 5 refused, a delivery is heading to $slot: $(cut -c1-200 "$OUT/.last")"
    [ "$try" -lt 5 ] && sleep 3
  done
  say "no slot of $3 took $1 in 5 tries"
  return 1
}

# R5: every slot admitting the family taken, the next cart parks visible and lands when a slot
# frees. Then a cart carried out of the loop: the family is one short, and its keeper takes one
# from SM, one ask for one cart, and nothing ever repays SM.
run_R5() {
  say "R5: K full parks the next cart; a cart lost is one ask; SM is not repaid"
  sim_min 10

  local i
  for i in 1 2 3 4; do
    plant_at_rest
    hand_register_in "KB-HAND-$i-" "$SMALL" "$K" || fail "could not register KB-HAND-$i- in $K"
  done
  if wait_for 180 "K holds 6 small" '[ "$(card "$K" "$SMALL" resident)" = 6 ]'; then
    pass "K over-handed reads resident 6"
  else
    fail "K never read 6: resident $(card "$K" "$SMALL" resident)"
  fi
  check_zero "asks outside with K above its pool" "$(orders_count "edge_uuid LIKE 'core-mnt-%'")"

  # The next cart: one more stood on a window, as the next off the process would. The card stands
  # only while the cart is on its window, so the board is read every second here.
  hand_register "KB-HAND-5-" "$SMALL" || fail "could not register the next cart"
  stand_on_window "KB-HAND-5-0001" || fail "could not stand the cart on a window"
  local unload_id saw=no parked=""
  unload_id="$(station_id "$UNLOAD_OPS")"
  for _ in $(seq 1 120); do
    case "$(curl -s -m 5 "$EDGE/api/operator-stations/$unload_id/view")" in *"$LIT_NONE_SHORT"*) saw=yes ;; esac
    # From the order's history: a park can last seconds, and a slot freeing ends it between samples.
    parked="$(sql "SELECT o.id FROM orders o JOIN bins b ON (b.id = o.named_bin_id
                     OR b.id IN (SELECT ob.bin_id FROM order_bins ob WHERE ob.order_id = o.id))
                     JOIN order_history h ON h.order_id = o.id
                   WHERE b.label = 'KB-HAND-5-0001' AND h.status = 'queued' AND h.code = '$PARKED_NO_SLOT'
                     AND h.detail LIKE 'No slot of $K admits%' LIMIT 1")"
    [ -n "$parked" ] && [ "$saw" = yes ] && break
    sleep 1
  done
  check "the card says no group is short" "$saw" yes
  check "the cart parks named at K, no slot" "$([ -n "$parked" ] && echo yes || echo no)" yes
  if [ -n "$parked" ]; then
    if wait_for 180 "the parked cart left when a slot freed" \
        "[ \"\$(sql \"SELECT status NOT IN ('queued','pending','sourcing') FROM orders WHERE id = $parked\")\" = t ]"; then
      pass "the parked cart left when a slot freed"
    else
      fail "the parked cart stayed parked: $(sql "SELECT status, queue_cause FROM orders WHERE id = $parked")"
    fi
  fi
  check_zero "pushes parked at a level" "$(orders_count "queue_cause = '$PARKED_AT_LEVEL'")"
  never_to_sm

  # The over-hand leaves the floor, each once it stands free, so the family is whole; then one
  # cart is carried out of the loop.
  local left=""
  for _ in $(seq 1 150); do
    sql "UPDATE bins SET node_id = NULL WHERE label LIKE 'KB-HAND-%' AND claimed_by IS NULL
          AND node_id IN (SELECT id FROM nodes WHERE parent_id = (SELECT id FROM nodes WHERE name = '$K'))" >/dev/null
    left="$(sql "SELECT count(*) FROM bins WHERE label LIKE 'KB-HAND-%' AND node_id IS NOT NULL")"
    [ "$left" = 0 ] && break
    sleep 2
  done
  check_zero "over-hand carts still on the floor" "$left"
  sim_min 2
  local asks; asks="$(orders_count "edge_uuid LIKE 'core-mnt-%'")"
  local cart spot
  for _ in $(seq 1 30); do
    cart="$(oldest_empty "$K" "$SMALL")"; spot="$(free_child_lane)"
    if [ -n "$cart" ] && [ -n "$spot" ] && move_bin "$cart" "$spot"; then break; fi
    cart=""
    sleep 2
  done
  [ -n "$cart" ] || die "could not carry a cart to $SM"
  if wait_for 180 "K's keeper asked for the one it lost" \
      '[ "$(orders_count "edge_uuid LIKE '"'"'core-mnt-%'"'"' AND status = '"'"'confirmed'"'"'")" -gt '"$asks"' ]'; then
    pass "K's keeper took one off $SM: $(sql "SELECT source_node || ' -> ' || delivery_node FROM orders WHERE edge_uuid LIKE 'core-mnt-%' ORDER BY id DESC LIMIT 1")"
  else
    fail "K's keeper never fetched the cart it lost"
  fi
  sim_min 2
  never_to_sm
  check_zero "asks standing queued on an empty that does not exist" \
    "$(orders_count "status = 'queued' AND queue_cause = '$NO_EMPTY' AND delivery_node IN $(in_group "$K")")"
}

# carry_small <from group> <to group>: a person taking one unclaimed small from one group to a
# free slot of another that allows it. A robot can claim the cart between the read and the move,
# so it asks again until a cart is taken.
carry_small() {
  local cart slot
  for _ in $(seq 1 30); do
    cart="$(oldest_empty "$1" "$SMALL")"; slot="$(free_child "$2" "$SMALL")"
    if [ -n "$cart" ] && [ -n "$slot" ] && move_bin "$cart" "$slot"; then return 0; fi
    sleep 2
  done
  say "could not carry a small from $1 to $2"
  return 1
}

# R6: a cart in the wrong buffer goes home. K2's two carried into K, K stands above its pool and
# K2 below. K2's keeper takes what stands above K's pool before any other cart, and nothing K owns;
# K never drops below its pool. SM holds carts too and gives none: K ends at 10 of 10.
run_R6() {
  say "R6: K2's carts carried into K: K2's keeper takes K's carts above its pool first"
  sim_min 10
  carry_small "$K2" "$K" || fail "could not take K2's first cart"
  carry_small "$K2" "$K" || fail "could not take K2's second cart"
  if wait_for 240 "K2 whole again" '[ "$(empties "$K2" "$SMALL")" = 2 ]'; then
    pass "K2 fetched back what it lost"
  else
    fail "K2 holds $(empties "$K2" "$SMALL"), want 2"
  fi
  check_zero "a cart K owns given away: K below its pool of small" \
    "$([ "$(empties "$K" "$SMALL")" -lt 2 ] && echo 1 || echo 0)"
  sim_min 10
  check "K's 45x48 ends at its pool" "$(found_of 45x48)" 10
  check "$SM gave none: K's extras went first" "$(sql "SELECT count(*) FROM bins b JOIN nodes n ON n.id = b.node_id
      JOIN nodes l ON l.id = n.parent_id JOIN nodes g ON g.id = l.parent_id WHERE g.name = '$SM' AND b.label LIKE '%-SM-%'")" 4
  never_to_sm
}

# free_child_lane: a mouth in SM, where a cart taken out of the loop stands.
free_child_lane() {
  sql "SELECT n.name FROM nodes n JOIN nodes l ON l.id = n.parent_id JOIN nodes g ON g.id = l.parent_id
       WHERE g.name = '$SM' AND NOT EXISTS (SELECT 1 FROM bins b WHERE b.node_id = n.id)
         AND NOT EXISTS (SELECT 1 FROM orders o WHERE o.delivery_node = n.name AND o.status NOT IN ('confirmed','failed','cancelled','skipped'))
       ORDER BY n.depth, n.name LIMIT 1"
}

# ── THE WALK. Cart by cart, and its acceptance. No step's failure stops it. ────────
mark() {
  local line; line="$(date -u +%H:%M:%SZ) sim=$(sim_clock) $*"
  echo "$line" >>"$OUT/walk-log.txt"
  say "MARK $*"
}
sim_clock() { curl -s -m 5 "$CORE/api/sim/status" | sed -n 's/.*"sim_now":"\([^"]*\)".*/\1/p'; }

# walk_sampler: walk.tsv, walk-orders.tsv and walk-cards.jsonl, every 3 wall-seconds.
walk_sampler() {
  local unload_id at sim
  unload_id="$(station_id "$UNLOAD_OPS")"
  printf 'at\tsim\tlabel\ttype\tnode\tgroup\tclaimed_order\n' >"$OUT/walk.tsv"
  printf 'at\tsim\tid\ttype\tpayload\tsource\tdelivery\tstatus\tqueue_cause\tage_s\n' >"$OUT/walk-orders.tsv"
  while :; do
    at="$(date -u +%H:%M:%SZ)"; sim="$(sim_clock)"
    # Every carrier but the weld's own 3. A cart in flight stands on its transit node.
    sql "SELECT '$at', '$sim', b.label, t.code, COALESCE(n.name,''), COALESCE(g.name,''), COALESCE(b.claimed_by::text,'')
           FROM bins b JOIN bin_types t ON t.id = b.bin_type_id
           LEFT JOIN nodes n ON n.id = b.node_id LEFT JOIN nodes g ON g.id = n.parent_id
          WHERE b.label NOT LIKE 'KB-K2-%' AND b.label <> 'KB-W-F' ORDER BY b.label" >>"$OUT/walk.tsv" 2>/dev/null
    # The order rows: live, or moved since the sample before. Age on the orders' own clock.
    sql "WITH clock AS (SELECT max(updated_at) AS now FROM orders)
         SELECT '$at', '$sim', o.id, o.order_type, COALESCE(NULLIF(o.payload_code,''),'-'), o.source_node, o.delivery_node,
                o.status, COALESCE(NULLIF(o.queue_cause,''),'-'),
                round(EXTRACT(EPOCH FROM (clock.now - o.created_at))::numeric, 0)
           FROM orders o, clock
          WHERE (o.status NOT IN ('confirmed','failed','cancelled','skipped') OR o.updated_at > clock.now - interval '30 seconds')
            AND (o.source_node IN $(in_group "$K") OR o.delivery_node IN $(in_group "$K")
              OR o.source_node IN ($POSITIONS) OR o.delivery_node IN ($POSITIONS)
              OR o.source_node IN $(in_group "$UNLOAD_GROUP") OR o.delivery_node IN $(in_group "$UNLOAD_GROUP"))
          ORDER BY o.id" >>"$OUT/walk-orders.tsv" 2>/dev/null
    printf '{"at":"%s","sim":"%s","cards":%s,"families":%s,"board":%s}\n' "$at" "$sim" \
      "$(curl -s -m 5 "$CORE$KANBAN_API")" \
      "$(curl -s -m 5 "$CORE$FAMILY_API?group_node_id=$K_ID")" \
      "$(curl -s -m 5 "$EDGE/api/operator-stations/$unload_id/view" || echo null)" >>"$OUT/walk-cards.jsonl"
    sleep 3
  done
}

# walk_gate_and_cutover: wait for the gate, 15 wall-minutes at most, and press CUTOVER.
walk_gate_and_cutover() {
  local deadline=$(( $(date +%s) + 900 )) code begin
  begin=$(date +%s)
  while ! gate_open; do
    if [ "$(date +%s)" -ge "$deadline" ]; then
      curl -s -m 10 "$EDGE/api/processes/$PROCESS_ID/changeover/gate-status" >"$OUT/gate-at-timeout-$1.json"
      mark "GATE NEVER OPENED $1 (15 wall-min): gate-at-timeout-$1.json"
      fail "the gate never opened for $1"
      return 1
    fi
    sleep 2
  done
  mark "GATE-OPEN $1 after $(( $(date +%s) - begin )) wall-s"
  pass "gate opened for $1 after $(( $(date +%s) - begin )) wall-s"
  code="$(edge_post "/api/processes/$PROCESS_ID/changeover/cutover" '{}')"
  mark "CUTOVER $1: $code $(cut -c1-200 "$OUT/.last")"
  http_ok "$code"
}

# walk_start <style> <marker>: START and its marker. Refused past start()'s 180 s is marked.
walk_start() {
  if start "$1"; then
    mark "$2 START $1"
  else
    mark "$2 START $1 REFUSED: $(cut -c1-200 "$OUT/.last")"
    fail "START $1 refused"
  fi
}

# windows_clear <what>: every cart off the windows, within the unloader's own handling.
windows_clear() {
  local n="$(sql "SELECT count(*) FROM bins b JOIN nodes n ON n.id = b.node_id JOIN nodes g ON g.id = n.parent_id
                  WHERE g.name = '$UNLOAD_GROUP' AND b.payload_code = ''")"
  check_zero "$1: empties standing on the windows" "$n"
}

run_W() {
  say "W: small settle, -> 32x30, steady, -> big"
  mark "BEGIN"
  sim_min 20
  mark "STEP1 settled on small"
  expect_mix "step 1, steady on small" 2 2 2 6
  expect_on_press "step 1: the line holds 4 small" "$SMALL" 4
  check "step 1: small reads short 0" "$(card "$K" "$SMALL" gap)" 0
  walk_start "$STYLE_32" STEP2-START
  walk_gate_and_cutover 32x30
  sim_min 20
  mark "STEP3 20 sim-min on 32x30"
  expect_mix "step 3, steady on 32x30: S2 B2 T2 held, the 4 extras small" 6 2 2 2
  expect_on_press "step 3: the line holds 4 32x30" "$C32" 4
  check_zero "step 3: the arm moves nothing with the mix whole" "$(orders_count "edge_uuid LIKE 'core-sp-%' AND status NOT IN ('confirmed','failed','cancelled','skipped')")"
  windows_clear "step 3"
  walk_start "$STYLE_BIG" STEP4-START
  walk_gate_and_cutover big
  sim_min 20
  mark "END"
  expect_mix "step 4 ends S2 B2 T2 C6, floaters 0" 2 2 2 6
  expect_on_press "step 4: the line holds 4 big" "$BIG" 4
  check_zero "pushes parked at a level" "$(orders_count "queue_cause = '$PARKED_AT_LEVEL'")"
  found_held
  sm_unchanged
  never_to_sm
}

# re_type <type>: an admin stamping every empty standing in K of the family, on the bin page's door.
re_type() {
  local bt label code
  bt="$(sql "SELECT id FROM bin_types WHERE code = '$1'")"
  for label in $(sql "SELECT b.label FROM bins b JOIN nodes n ON n.id = b.node_id JOIN nodes g ON g.id = n.parent_id
                       JOIN bin_types t ON t.id = b.bin_type_id
                      WHERE g.name = '$K' AND b.payload_code = '' AND b.claimed_by IS NULL AND t.code IN ('$SMALL','$BIG','$TOTES')"); do
    code="$(core_post /api/bins/action "{\"id\":$(bin_id "$label"),\"action\":\"update\",\"params\":{\"bin_type_id\":$bt}}")"
    http_ok "$code" || fail "re-type of $label: $code $(cut -c1-160 "$OUT/.last")"
  done
}

# W6: the owner's case: all ten of the family set big, then big -> small. 8 re-types: the
# line's 4 at the windows on their way back, K's 4 extras through the arm.
run_W6() {
  say "W6: -> big, every cart of the family set big, -> small"
  mark "BEGIN"
  sim_min 10
  walk_start "$STYLE_BIG" STEP-TO-BIG
  walk_gate_and_cutover big
  sim_min 10
  re_type "$BIG"
  local all_big; all_big="$(mix_said)"
  mark "ALL BIG: $all_big"
  check "all ten set big" "$all_big" "K S0 B6 T0 C6"
  walk_start "$STYLE_SMALL" STEP-TO-SMALL
  walk_gate_and_cutover small
  sim_min 20
  mark "END"
  expect_mix "back on small" 2 2 2 6
  expect_on_press "the line holds 4 small" "$SMALL" 4
  check_zero "pushes parked at a level" "$(orders_count "queue_cause = '$PARKED_AT_LEVEL'")"
  found_held
  sm_unchanged
  never_to_sm
}

run_W5() {
  say "W5: small settle, -> 32x30, CANCEL with two positions held, -> big"
  mark "BEGIN"
  sim_min 20
  mark "STEP1 settled on small"
  walk_start "$STYLE_32" STEP2-START
  local deadline=$(( $(date +%s) + 900 ))
  while [ "$(on_press "$C32")" -lt 2 ]; do
    if [ "$(date +%s)" -ge "$deadline" ]; then mark "TWO POSITIONS NEVER HELD 32x30 (15 wall-min)"; fail "two positions never held 32x30"; break; fi
    sleep 2
  done
  mark "$(on_press "$C32") positions hold 32x30"
  if cancel_changeover; then mark "CANCEL"; else mark "CANCEL REFUSED: $(cut -c1-200 "$OUT/.last")"; fail "CANCEL refused"; fi
  sim_min 10
  mark "10 sim-min after the CANCEL"
  check_zero "the CANCEL parked nothing" "$(parked_on_windows)"
  walk_start "$STYLE_BIG" STEP4-START
  walk_gate_and_cutover big
  sim_min 10
  mark "END"
  expect_on_press "the line holds 4 big" "$BIG" 4
  found_held
  sm_unchanged
  never_to_sm
}

# ── FIVE PRESSES ON ONE UNLOADER ───────────────────────
# expect_spares <what> <small+big> <totes> <32x30>: mix_with_spares, waited for as expect_mix is.
expect_spares() {
  local what=$1; shift
  local want="small+big $1 (each 2 or more) T$2 C$3"
  if wait_for 180 "$what: K $want" "mix_with_spares $1 $2 $3"; then
    pass "$what: K $want ($(mix_said))"
  else
    fail "$what: $(mix_said), want $want"
  fi
}
# press_n <n>: aim START, CANCEL and the gate at press n.
press_n() {
  PRESS_OPS="P5-PRESS-$1-OPS"
  local view; view="$(station_view "$PRESS_OPS")" || die "no operator station $PRESS_OPS on the Edge"
  PROCESS_ID="$(printf '%s' "$view" | grep -o '"process":{"id":[0-9]*' | grep -o '[0-9]*$' | head -1)"
  [ -n "$PROCESS_ID" ] || die "$PRESS_OPS names no process"
}
press_gate_cut() {
  press_n "$1"
  walk_gate_and_cutover "press $1 to $2"
}

run_P1() {
  say "P1: five presses steady on small, 20 wall-minutes"
  sleep $(( 20 * 60 ))
  check "the kanban wants small 22" "$(card "$K" "$SMALL" want)" 22
  expect_on_press "the positions hold 20 small" "$SMALL" 20
  check_zero "unloader carts lit anything but small" "$(lit_other_than "$SMALL")"
  check_zero "pushes parked at a level" "$(orders_count "queue_cause = '$PARKED_AT_LEVEL'")"
  found_held
  sm_unchanged
  never_to_sm
}

# P2: two presses leaving 45x48 in one cycle, while a third returns to it from 32x30.
run_P2() {
  say "P2: press 3 onto 32x30, then presses 1 and 2 onto 32x30 as press 3 comes back"
  sim_min 10
  press_n 3; walk_start P5-3-32 P3-OFF; walk_gate_and_cutover "press 3 to 32x30"
  sim_min 10
  press_n 1; start P5-1-32 || fail "START press 1"
  press_n 2; start P5-2-32 || fail "START press 2"
  press_n 3; start P5-3-SMALL || fail "START press 3 back"
  press_gate_cut 1 32x30
  press_gate_cut 2 32x30
  press_gate_cut 3 small
  sim_min 20
  expect_on_press "8 positions hold 32x30" "$C32" 8
  check_zero "pushes parked at a level" "$(orders_count "queue_cause = '$PARKED_AT_LEVEL'")"
  found_held
  sm_unchanged
  never_to_sm
}

# P3: the all-bigs case, on one press.
run_P3() {
  say "P3: press 1 onto big, every standing cart set big, back to small"
  sim_min 10
  press_n 1; walk_start P5-1-BIG P1-BIG; walk_gate_and_cutover "press 1 to big"
  sim_min 10
  re_type "$BIG"
  mark "ALL BIG: $(mix_said)"
  sim_min 2
  press_n 1; walk_start P5-1-SMALL P1-SMALL; walk_gate_and_cutover "press 1 to small"
  sim_min 20
  expect_spares "back on small" 14 2 22
  check_zero "pushes parked at a level" "$(orders_count "queue_cause = '$PARKED_AT_LEVEL'")"
  found_held
  sm_unchanged
  never_to_sm
}

# P4: a hand move out of the kanban's buffer into the plain supermarket: the family is one short, and
# one ask brings a cart home. Nothing is above any pool on this plant, so nothing else is reachable.
run_P4() {
  say "P4: a cart carried out by hand; one ask brings it home"
  sim_min 10
  local cart spot
  for _ in $(seq 1 30); do
    cart="$(oldest_empty "$K" "$BIG")"; spot="$(free_child_lane)"
    if [ -n "$cart" ] && [ -n "$spot" ] && move_bin "$cart" "$spot"; then break; fi
    cart=""
    sleep 2
  done
  [ -n "$cart" ] || die "could not carry a cart out"
  sim_min 10
  check "one ask brought the family home" "$(orders_count "edge_uuid LIKE 'core-mnt-%' AND status = 'confirmed'")" 1
  check_zero "pushes parked at a level" "$(orders_count "queue_cause = '$PARKED_AT_LEVEL'")"
  never_to_sm
}

# P5: CANCEL on one press while another changes over.
run_P5() {
  say "P5: presses 1 and 2 onto 32x30, press 2 cancels with two positions held"
  sim_min 10
  press_n 1; start P5-1-32 || fail "START press 1"
  press_n 2; start P5-2-32 || fail "START press 2"
  local deadline=$(( $(date +%s) + 600 ))
  while [ "$(on_press "$C32")" -lt 2 ]; do
    [ "$(date +%s)" -lt "$deadline" ] || { fail "no position took 32x30"; break; }
    sleep 2
  done
  press_n 2
  # KANBAN_RIG_P5_CANCEL_ON_ROBOT=1 holds the CANCEL for a 32x30 on a robot bound for press 2.
  if [ -n "${KANBAN_RIG_P5_CANCEL_ON_ROBOT:-}" ]; then
    deadline=$(( $(date +%s) + 300 ))
    until [ "$(sql "SELECT count(*) FROM bins b JOIN bin_types t ON t.id = b.bin_type_id JOIN nodes n ON n.id = b.node_id
                     JOIN order_bins ob ON ob.bin_id = b.id JOIN orders o ON o.id = ob.order_id
                    WHERE t.code = '$C32' AND (n.name = '_TRANSIT' OR n.name LIKE '\_ROBOT:%')
                      AND $(step_node o ob.drop_step) LIKE 'PLN_52%' AND o.status NOT IN ('confirmed','failed','cancelled','skipped')")" != 0 ]; do
      [ "$(date +%s)" -lt "$deadline" ] || { say "no 32x30 on a robot bound for press 2 in time"; break; }
    done
    say "CANCEL with a 32x30 on a robot"
  fi
  cancel_changeover || fail "CANCEL press 2"
  press_gate_cut 1 32x30
  sim_min 10
  check_zero "pushes parked at a level" "$(orders_count "queue_cause = '$PARKED_AT_LEVEL'")"
  found_held
  sm_unchanged
  never_to_sm
}

# P6: two presses STARTing onto BIG in one cycle.
run_P6() {
  say "P6: presses 1 and 2 onto big in one cycle"
  sim_min 10
  press_n 1; start P5-1-BIG || fail "START press 1"
  press_n 2; start P5-2-BIG || fail "START press 2"
  press_gate_cut 1 big
  press_gate_cut 2 big
  sim_min 20
  expect_on_press "8 positions hold big" "$BIG" 8
  expect_spares "after both" 14 2 22
  check_zero "pushes parked at a level" "$(orders_count "queue_cause = '$PARKED_AT_LEVEL'")"
  found_held
  sm_unchanged
  never_to_sm
}

# ── L1, L2: A KANBAN IN ONE LANE, PULLED TWO AT ONCE ([lane-kanban]) ─────────────────────
# The two-off line presses both REQUESTs at once, each a plain retrieve of an empty from the lane;
# the rig carries each delivered empty to the kanban's supermarket, and the keeper tops the lane
# back up from there. Every time is on Core's sim clock: the orders' own stamps, and the samples'
# and Core log lines' through the anchor. The fleet simulator lets two robots stand in one lane,
# so nothing here can show a robot leaving it: "one at a time" is judged on what Core admits.

ENDED="'confirmed','failed','cancelled','skipped'"

# sim_sql [wall]: a wall time (default now) on Core's sim clock, as SQL (scripts/sim-anchor.sh:
# sim = epoch + speed x (wall - anchor)).
sim_sql() {
  local wall="${1:+timestamptz '$1'}"
  echo "(timestamptz '$SIM_EPOCH' + $SIM_SPEED * (${wall:-clock_timestamp()} - timestamptz '$SIM_ANCHOR'))"
}

# lane_ids: the Edge's process-node ids of the line's two positions, and the sim clock's anchor.
lane_ids() {
  local view
  view="$(station_view "$PRESS_OPS")" || die "no operator station $PRESS_OPS on the Edge"
  PN_L="$(printf '%s' "$view" | grep -o "\"node\":{\"id\":[0-9]*,[^{}]*\"core_node_name\":\"$POS_L\"" | sed 's/"node":{"id":\([0-9]*\),.*/\1/' | head -1)"
  PN_R="$(printf '%s' "$view" | grep -o "\"node\":{\"id\":[0-9]*,[^{}]*\"core_node_name\":\"$POS_R\"" | sed 's/"node":{"id":\([0-9]*\),.*/\1/' | head -1)"
  [ -n "$PN_L" ] && [ -n "$PN_R" ] || die "the press's view names no process node for $POS_L or $POS_R"
  SIM_ANCHOR="$(sed -n 's/^SHINGO_SIM_ANCHOR=//p' .env | tail -1)"
  SIM_EPOCH="$(curl -s -m 10 "$CORE/api/sim/status" | sed -n 's/.*"epoch":"\([^"]*\)".*/\1/p')"
  [ -n "$SIM_ANCHOR" ] && [ -n "$SIM_EPOCH" ] || die "no sim anchor or epoch to read the sim clock by"
  say "$POS_L is Edge process node $PN_L, $POS_R is $PN_R; sim epoch $SIM_EPOCH, anchor $SIM_ANCHOR"
}

card_line() { curl -s -m 5 "$CORE$KANBAN_API" | tr '{' '\n' | grep "\"$CARD_GROUP\":\"$K\"" | head -1 | tr -d '\t\n'; }

# lane_watch: lane-watch.tsv, about every second (the header names the columns).
lane_watch() {
  printf 'sim\tslots\tpulls\treservations\ttopups\tcard\n' >"$OUT/lane-watch.tsv"
  while :; do
    { sql "SELECT to_char($(sim_sql),'HH24:MI:SS.MS'),
         (SELECT string_agg(n.depth||':'||COALESCE(b.label,'-')||COALESCE('*'||b.claimed_by,''), ' ' ORDER BY n.depth)
            FROM nodes n JOIN nodes l ON l.id = n.parent_id LEFT JOIN bins b ON b.node_id = n.id WHERE l.name = '$LANE'),
         COALESCE((SELECT string_agg(o.id||':'||o.status||':w'||o.wait_index||':'||COALESCE(NULLIF(o.queue_cause,''),'-'), ' ' ORDER BY o.id)
            FROM orders o WHERE o.delivery_node IN ($POSITIONS) AND o.status NOT IN ($ENDED)), ''),
         COALESCE((SELECT string_agg(r.order_id||':'||x.name||':'||r.resource_kind||':'||COALESCE(r.mode,''), ' ' ORDER BY r.order_id)
            FROM reservations r JOIN nodes x ON x.id = r.node_id LEFT JOIN nodes l ON l.id = x.parent_id
           WHERE x.name = '$LANE' OR l.name = '$LANE'), ''),
         COALESCE((SELECT string_agg(o.id||':'||o.status||':w'||o.wait_index||':'||o.delivery_node, ' ' ORDER BY o.id)
            FROM orders o WHERE o.edge_uuid LIKE 'core-mnt-%' AND o.delivery_node IN $(in_group "$K")
             AND o.status NOT IN ($ENDED)), '')" | tr -d '\n'
      printf '\t%s\n' "$(card_line)"; } >>"$OUT/lane-watch.tsv" 2>/dev/null
    sleep 1
  done
}

# request_empty <process node id> <tag>: the position's REQUEST, its reply kept in .req-<tag>;
# prints the HTTP code.
request_empty() {
  curl -s -m 30 -o "$OUT/.req-$2" -w '%{http_code}' -X POST -H 'Content-Type: application/json' -d '{"seen":[]}' \
    "$EDGE/api/process-nodes/$1/request-empty"
}
CALLS=0
# press <phase>: both REQUESTs fired at once, as a two-off line calls, in the background so the
# caller can watch Core while the Edge answers; settle collects them.
press() {
  CALLS=$((CALLS + 1)); CALL_PHASE="$1"
  CALL_MARK="$(sql "SELECT COALESCE(max(id),0) FROM orders")"
  CALL_AT="$(sql "SELECT to_char($(sim_sql),'YYYY-MM-DD HH24:MI:SS.MS')")"
  request_empty "$PN_L" L >"$OUT/.code-L" & REQ_L=$!
  request_empty "$PN_R" R >"$OUT/.code-R" & REQ_R=$!
}

# settle: the REQUESTs answered, and a pull at Core for each position. The Edge answers a REQUEST
# ok and makes no order while its copy of Core's bins is not actable (it reads the line
# occupied), so a position with no pull at Core after 20 wall-s is pressed again and the call is
# marked staggered: its pulls are not judged as sent at once. One line of calls.tsv.
settle() {
  local tag pos pn staggered=0
  wait "$REQ_L" "$REQ_R"
  say "CALL $CALLS ($CALL_PHASE): $POS_L $(cat "$OUT/.code-L") $(cut -c1-80 "$OUT/.req-L"); $POS_R $(cat "$OUT/.code-R") $(cut -c1-80 "$OUT/.req-R")"
  for _ in 1 2 3; do
    both_pulled "$CALL_MARK" 20 && break
    staggered=1
    for tag in L R; do
      if [ "$tag" = L ]; then pos="$POS_L"; pn="$PN_L"; else pos="$POS_R"; pn="$PN_R"; fi
      [ "$(pulls_to "$CALL_MARK" "$pos")" = 0 ] || continue
      say "call $CALLS: $pos made no pull; REQUEST again: $(request_empty "$pn" "$tag") $(cut -c1-80 "$OUT/.req-$tag")"
    done
  done
  printf '%s\t%s\t%s\t%s\t%s\n' "$CALLS" "$CALL_PHASE" "$CALL_MARK" "$CALL_AT" "$staggered" >>"$OUT/calls.tsv"
}

# call_pulls: this call's pulls as Core's order list has them, newest first, one per line:
# id, status, the first cart's bin id. The list is one read of about 0.2 s, where a psql round
# trip is about 1 s; sent to lift is a few wall-seconds at 10x.
call_pulls() {
  curl -s -m 5 "$CORE/api/orders?limit=40" | sed 's/{"id":/\n{"id":/g' \
    | grep -E "\"delivery_node\":\"($POS_L|$POS_R)\"" \
    | sed -nE 's/^\{"id":([0-9]+),.*"status":"([a-z_]+)".*"carts":\[\{"bin_id":([0-9]+).*/\1 \2 \3/p; t; s/^\{"id":([0-9]+),.*"status":"([a-z_]+)".*/\1 \2 -/p' \
    | awk -v m="$CALL_MARK" '$1 > m'
}

is_sent() { case "$1" in dispatched|acknowledged|in_transit|staged|delivered|confirmed) return 0 ;; *) return 1 ;; esac; }

# first_sent <wall seconds>: wait until one of this call's pulls is sent.
first_sent() {
  local deadline=$(( $(date +%s) + $1 )) id st bin
  while [ "$(date +%s)" -lt "$deadline" ]; do
    while read -r id st bin; do is_sent "$st" && return 0; done <<<"$(call_pulls)"
    sleep 0.1
  done
  return 1
}

pulls_to() { sql "SELECT count(*) FROM orders WHERE id > $1 AND delivery_node = '$2'"; }
# both_pulled <mark> <wall seconds>: a pull to each position at Core.
both_pulled() {
  local deadline=$(( $(date +%s) + $2 ))
  while [ "$(date +%s)" -lt "$deadline" ]; do
    [ "$(sql "SELECT count(DISTINCT delivery_node) FROM orders WHERE id > $1 AND delivery_node IN ($POSITIONS)")" = 2 ] && return 0
  done
  say "no pull to each position within $2 wall-s"
  return 1
}
# call_open <mark>: the call's pulls not yet ended.
call_open() { sql "SELECT count(*) FROM orders WHERE id > $1 AND delivery_node IN ($POSITIONS) AND status NOT IN ($ENDED)"; }

# carry_to <zone>: each empty standing on the line carried by hand to a free slot of the zone.
carry_to() {
  local pos label
  for pos in "$POS_L" "$POS_R"; do
    label="$(sql "SELECT b.label FROM bins b JOIN nodes n ON n.id = b.node_id WHERE n.name = '$pos'")"
    [ -n "$label" ] || continue
    move_bin "$label" "$(free_child "$1")" || fail "could not carry $label off $pos to $1"
  done
}
line_clear() { [ "$(station_view "$PRESS_OPS" | grep -o '"occupied":false' | wc -l)" -ge 2 ]; }
loop_at_rest() { [ "$(orders_count "status NOT IN ($ENDED)")" = 0 ] && [ "$(card "$K" "$CART" gap)" = 0 ]; }

# hold_moves: each cart standing in the hold paired with a free supermarket slot, as
# "bin id, label, node id, node name" lines, read before a call so the moves post at once.
hold_moves() {
  sql "WITH h AS (SELECT b.id, b.label, row_number() OVER (ORDER BY n.name) AS k
                    FROM bins b JOIN nodes n ON n.id = b.node_id JOIN nodes g ON g.id = n.parent_id WHERE g.name = '$HOLD'),
            f AS (SELECT n.id, n.name, row_number() OVER (ORDER BY n.name) AS k
                    FROM nodes n JOIN nodes g ON g.id = n.parent_id
                   WHERE g.name = '$SM' AND n.enabled AND NOT EXISTS (SELECT 1 FROM bins b WHERE b.node_id = n.id))
       SELECT h.id, h.label, f.id, f.name FROM h JOIN f USING (k) ORDER BY h.k" | tr '\t' ' '
}

# end_call <budget>: the call's pulls ended, or a failure naming them.
end_call() {
  wait_for "$1" "call $CALLS ended" "[ \"\$(call_open $CALL_MARK)\" = 0 ]" \
    || fail "call $CALLS: pull(s) $(sql "SELECT string_agg(id||' '||status, ', ') FROM orders WHERE id > $CALL_MARK
                                        AND delivery_node IN ($POSITIONS) AND status NOT IN ($ENDED)") still live after $1 wall-s"
}

# cycle <phase> <zone>: one call, its pulls ended, the line carried off to the zone.
cycle() {
  press "$1"; settle
  end_call 240
  carry_to "$2"
  wait_for 30 "the line reads empty" line_clear || say "the Edge still reads a position occupied"
}

# sustained_cycle: a cycle whose empties are carried to the hold, while the last call's empties
# leave the hold for the supermarket the moment this call's first pull is sent. The keeper then
# finds a source while this call's carts are claimed and unlifted: the case ruling 6 rules on.
# holds.tsv: the call, the cart, the slot, when the move was posted (sim).
sustained_cycle() {
  local moves bin label node name code
  moves="$(hold_moves)"
  press sustained
  if [ -n "$moves" ]; then
    first_sent 30 || say "call $CALLS: no pull sent in 30 wall-s; the hold is carried anyway"
    # Read on fd 3: sql's docker exec reads stdin, and would eat the lines still to come.
    while read -r -u 3 bin label node name; do
      code="$(core_post /api/bins/action "{\"id\":$bin,\"action\":\"move\",\"params\":{\"node_id\":$node}}")"
      printf '%s\t%s\t%s\t%s\n' "$CALLS" "$label" "$name" "$(sql "SELECT to_char($(sim_sql),'YYYY-MM-DD HH24:MI:SS.MS')")" >>"$OUT/holds.tsv"
      http_ok "$code" || fail "could not carry $label from $HOLD to $name: $code $(cut -c1-160 "$OUT/.last")"
    done 3<<<"$moves"
  fi
  settle
  end_call 240
  carry_to "$HOLD"
  wait_for 30 "the line reads empty" line_clear || say "the Edge still reads a position occupied"
}

# cancel_call: a call whose front order (the one holding the lane's front cart) is cancelled
# the moment it is sent, once the other is sent too or after one more wall-second if not, so the
# cancel lands well inside sent-to-lift. cancel.tsv: the front order, the other, the front cart
# and its slot, whether the other was sent at the cancel.
cancel_call() {
  local front_slot front_label front_bin id st bin front other other_sent seen="" code deadline
  IFS=$'\t' read -r front_slot front_label <<<"$(sql "SELECT n.name, b.label FROM nodes n JOIN nodes l ON l.id = n.parent_id
                      JOIN bins b ON b.node_id = n.id WHERE l.name = '$LANE' ORDER BY n.depth LIMIT 1")"
  front_bin="$(bin_id "$front_label")"
  say "CANCEL CALL: the lane's front cart is $front_label on $front_slot"
  press cancel
  deadline=$(( $(date +%s) + 60 ))
  while [ "$(date +%s)" -lt "$deadline" ]; do
    front=""; other=""; other_sent=no
    while read -r id st bin; do
      [ -n "$id" ] || continue
      if [ "$bin" = "$front_bin" ] && is_sent "$st"; then front="$id"
      else other="$id"; is_sent "$st" && other_sent=yes; fi
    done <<<"$(call_pulls)"
    if [ -n "$front" ]; then
      [ -n "$seen" ] || seen="$(date +%s%N)"
      [ "$other_sent" = yes ] && break
      [ $(( ($(date +%s%N) - seen) / 1000000 )) -ge 1000 ] && break
    fi
    sleep 0.1
  done
  if [ -z "$front" ]; then
    fail "cancel: no pull was sent for the front cart $front_label in 60 wall-s"
  else
    code="$(core_post /api/orders/cancel "{\"order_id\":$front}")"
    say "CANCEL the front order $front ($front_label): $code $(cut -c1-160 "$OUT/.last"); the other, ${other:-none yet}, sent: $other_sent"
    printf '%s\t%s\t%s\t%s\t%s\n' "$front" "$other" "$front_label" "$front_slot" "$other_sent" >"$OUT/cancel.tsv"
  fi
  settle
  # The other is read again after settle: it may not have existed at Core when the cancel landed.
  [ -s "$OUT/cancel.tsv" ] && [ -z "$other" ] && {
    other="$(sql "SELECT id FROM orders WHERE id > $CALL_MARK AND delivery_node IN ($POSITIONS) AND id <> $front ORDER BY id LIMIT 1")"
    printf '%s\t%s\t%s\t%s\t%s\n' "$front" "$other" "$front_label" "$front_slot" "$other_sent" >"$OUT/cancel.tsv"
  }
  end_call 240
  carry_to "$SM"
  wait_for 30 "the line reads empty" line_clear || say "the Edge still reads a position occupied"
}

run_lane_kanban() {
  local spots i calls="${KANBAN_RIG_L_CALLS:-20}"
  lane_ids
  lane_watch & WALKER=$!
  spots="$(sql "SELECT p.value FROM node_properties p JOIN nodes g ON g.id = p.node_id
               WHERE g.name = '$K' AND p.key = 'group_wait_points'")"
  say "$RUN: $K is one lane, $LANE, behind waiting spot(s) $spots; then $calls sustained calls"
  printf 'call\tphase\tmark\tpressed\tstaggered\n' >"$OUT/calls.tsv"
  printf 'call\tcart\tslot\tposted\n' >"$OUT/holds.tsv"
  wait_for 120 "$K at rest" loop_at_rest || fail "$K was not at rest before the first call"
  # 1. The opening call, on the lane at rest and full: is the second pull sent with the first?
  cycle open "$SM"
  wait_for 300 "$K topped up and at rest" loop_at_rest || fail "$K did not come to rest after the opening call"
  # 2. The cancel, on the lane at rest: does the waiting pull take the front cart?
  cancel_call
  wait_for 300 "$K topped up and at rest" loop_at_rest || fail "$K did not come to rest after the cancel"
  # 3. Sustained: each call pressed the moment the last one's empties are carried off.
  for i in $(seq 1 "$calls"); do sustained_cycle; done
  while read -r -u 3 bin label node name; do
    [ -n "$bin" ] && move_bin "$label" "$name"
  done 3<<<"$(hold_moves)"
  wait_for 300 "the loop at rest" loop_at_rest || fail "the loop did not come to rest in 300 wall-s after the last call"
  lane_verdicts
}
run_L1() { run_lane_kanban; }
run_L2() { run_lane_kanban; }

# rel <sql timestamp>: sim-seconds from the first call, blank when null.
rel() { echo "COALESCE(round((EXTRACT(EPOCH FROM $1) - EXTRACT(EPOCH FROM timestamptz '$T0'))::numeric, 1)::text, '')"; }

# log_values <pattern> <sed program>: Core's log lines naming the lane or the kanban, as SQL VALUES
# rows the sed program makes of them (empty when none).
log_values() { grep -E "$1" "$OUT/core-lane.log" | sed "s/'/''/g" | sed -nE "$2" | paste -sd, -; }

lane_verdicts() {
  local values releases ticks windows
  say "lane verdicts"
  docker logs --since "$(date -u -d "@$START_S" +%Y-%m-%dT%H:%M:%SZ)" "$(dc ps -q core)" 2>&1 \
    | grep -E "$LANE|group=$K |group $K\b" >"$OUT/core-lane.log"
  values="$(awk -F'\t' 'NR > 1 { printf "%s(%s,'\''%s'\'',%s,%s)", (n++ ? "," : ""), $1, $2, $3, $5 }' "$OUT/calls.tsv")"
  T0="$(awk -F'\t' 'NR == 2 { print $4 }' "$OUT/calls.tsv")"
  FIRST_MARK="$(awk -F'\t' 'NR == 2 { print $3 }' "$OUT/calls.tsv")"
  [ -n "$values" ] || { fail "no call was pressed"; return; }
  # A pull's entry is its release into the lane, Core's log line (a release while the robot is
  # already in transit writes no history row): "lane gate: retrieve N released into lane L from S".
  releases="$(log_values "released into lane $LANE" \
    "s/^([0-9T:.-]+Z) .*lane gate: (retrieve|order) ([0-9]+) released into lane .*/(\3,$(sim_sql '\1'))/p")"
  [ -n "$releases" ] || releases="(0,NULL::timestamptz)"
  # The keeper's ticks on this kanban that wanted a cart: its gap, what it created, what held it.
  ticks="$(log_values "keeper: group=$K " \
    "s/^([0-9T:.-]+Z) .*keeper: group=[^ ]+ type=[^ ]+ .* gap=([1-9][0-9]*) created=([0-9]+) held_by=(.*) surplus=.*/($(sim_sql '\1'),\2,\3,'\4')/p")"
  [ -n "$ticks" ] || ticks="(NULL::timestamptz,0,0,'')"

  printf 'call\tphase\tstaggered\tid\tposition\tstatus\tcreated\tsent\tentry\trobot\tlift\tstopped\tended\tlift_slot\tdepth\tcart\tspot\tkind\n' >"$OUT/pulls.tsv"
  sql_in "WITH calls(call, phase, mark, staggered) AS (VALUES $values),
            spans AS (SELECT c.*, COALESCE(lead(c.mark) OVER (ORDER BY c.call), 9223372036854775807) AS upto FROM calls c),
            released(order_id, at) AS (VALUES $releases),
            p AS (SELECT s.call, s.phase, s.staggered, o.id, o.delivery_node AS pos, o.status, o.created_at,
                    (SELECT min(h.created_at) FROM order_history h WHERE h.order_id = o.id AND h.status = 'dispatched') AS sent,
                    COALESCE((SELECT min(r.at) FROM released r WHERE r.order_id = o.id),
                             (SELECT min(h.created_at) FROM order_history h WHERE h.order_id = o.id
                                 AND h.status = 'in_transit' AND h.detail LIKE 'released from staging%')) AS entry,
                    (SELECT min(m.created_at) FROM mission_events m WHERE m.order_id = o.id AND m.new_state = 'RUNNING') AS robot,
                    (SELECT min(m.created_at) FROM mission_events m WHERE m.order_id = o.id AND m.new_state = 'BLOCK_FINISHED'
                        AND m.blocks_json->0->>'action' = 'pickup') AS lift,
                    (SELECT min(h.created_at) FROM order_history h WHERE h.order_id = o.id AND h.status IN ('cancelled','failed')) AS stopped,
                    COALESCE(o.completed_at, CASE WHEN o.status IN ($ENDED) THEN o.updated_at END) AS ended,
                    (SELECT m.blocks_json->0->>'location' FROM mission_events m WHERE m.order_id = o.id
                        AND m.new_state = 'BLOCK_FINISHED' AND m.blocks_json->0->>'action' = 'pickup' ORDER BY m.id LIMIT 1) AS lift_slot,
                    (SELECT b.label FROM order_bins ob JOIN bins b ON b.id = ob.bin_id WHERE ob.order_id = o.id ORDER BY ob.id LIMIT 1) AS cart,
                    CASE WHEN left(COALESCE(o.steps_json,''),1) = '[' AND o.steps_json::jsonb->0->>'action' = 'wait'
                         THEN o.steps_json::jsonb->0->>'node' ELSE '' END AS spot,
                    o.order_type AS kind
                   FROM spans s JOIN orders o ON o.id > s.mark AND o.id <= s.upto WHERE o.delivery_node IN ($POSITIONS))
       SELECT call, phase, staggered, id, pos, status, $(rel created_at), $(rel sent), $(rel entry), $(rel robot), $(rel lift),
              $(rel stopped), $(rel ended), COALESCE(lift_slot,''),
              COALESCE((SELECT n.depth::text FROM nodes n WHERE n.name = lift_slot),''), COALESCE(cart,''), spot, kind
         FROM p ORDER BY id" >>"$OUT/pulls.tsv"

  # Each pull's claim window: sent until it lifted, or stopped, or ended.
  windows="SELECT id, sent, COALESCE(lift, stopped, ended, 'infinity'::timestamptz) AS upto FROM pw"
  printf 'id\tstatus\tasked\tsent\tentry\tended\tslot\tdepth\tasked_while\tentered_while\n' >"$OUT/topups.tsv"
  sql_in "WITH released(order_id, at) AS (VALUES $releases),
            pw AS (SELECT o.id,
                     (SELECT min(h.created_at) FROM order_history h WHERE h.order_id = o.id AND h.status = 'dispatched') AS sent,
                     (SELECT min(m.created_at) FROM mission_events m WHERE m.order_id = o.id AND m.new_state = 'BLOCK_FINISHED'
                         AND m.blocks_json->0->>'action' = 'pickup') AS lift,
                     (SELECT min(h.created_at) FROM order_history h WHERE h.order_id = o.id AND h.status IN ('cancelled','failed')) AS stopped,
                     COALESCE(o.completed_at, CASE WHEN o.status IN ($ENDED) THEN o.updated_at END) AS ended
                    FROM orders o WHERE o.id > $FIRST_MARK AND o.delivery_node IN ($POSITIONS)),
            w AS ($windows),
            t AS (SELECT o.id, o.status, o.created_at,
                    (SELECT min(h.created_at) FROM order_history h WHERE h.order_id = o.id AND h.status = 'dispatched') AS sent,
                    (SELECT min(r.at) FROM released r WHERE r.order_id = o.id) AS entry,
                    COALESCE(o.completed_at, CASE WHEN o.status IN ($ENDED) THEN o.updated_at END) AS ended, o.delivery_node
                   FROM orders o WHERE o.id > $FIRST_MARK AND o.edge_uuid LIKE 'core-mnt-%' AND o.delivery_node IN $(in_group "$K"))
       SELECT t.id, t.status, $(rel t.created_at), $(rel t.sent), $(rel t.entry), $(rel t.ended), t.delivery_node,
              COALESCE((SELECT n.depth::text FROM nodes n WHERE n.name = t.delivery_node),''),
              COALESCE((SELECT string_agg(w.id::text, '+') FROM w WHERE w.sent IS NOT NULL AND w.sent <= t.created_at AND t.created_at < w.upto),''),
              COALESCE((SELECT string_agg(w.id::text, '+') FROM w WHERE w.sent IS NOT NULL AND t.entry IS NOT NULL
                                                                     AND w.sent <= t.entry AND t.entry < w.upto),'')
         FROM t ORDER BY t.id" >>"$OUT/topups.tsv"

  lane_judge_pulls
  keeper_ticks
  lane_judge_cancel
  lane_judge_dig
  # RULING 6: no keeper top-up while a sent pull's cart is unlifted; and the keeper must have
  # wanted one in such a window, or the run did not ask the question.
  local asked entered held
  asked="$(awk -F'\t' 'NR > 1 && $9 != "" { printf "%s%s (while %s)", (n++ ? ", " : ""), $1, $9 }' "$OUT/topups.tsv")"
  entered="$(awk -F'\t' 'NR > 1 && $10 != "" { printf "%s%s into %s (while %s)", (n++ ? ", " : ""), $1, $7, $10 }' "$OUT/topups.tsv")"
  if [ -z "$asked" ]; then pass "ruling 6: no top-up asked while a sent pull's cart was unlifted ($(( $(wc -l <"$OUT/topups.tsv") - 1 )) top-ups)"
  else fail "ruling 6: top-ups asked while a sent pull's cart was unlifted: $asked"; fi
  if [ -z "$entered" ]; then pass "ruling 6: no top-up entered the lane while a sent pull's cart was unlifted"
  else fail "ruling 6: top-ups entered the lane while a sent pull's cart was unlifted: $entered"; fi
  held="$(sql_in "WITH pw AS (SELECT o.id,
                     (SELECT min(h.created_at) FROM order_history h WHERE h.order_id = o.id AND h.status = 'dispatched') AS sent,
                     (SELECT min(m.created_at) FROM mission_events m WHERE m.order_id = o.id AND m.new_state = 'BLOCK_FINISHED'
                         AND m.blocks_json->0->>'action' = 'pickup') AS lift,
                     (SELECT min(h.created_at) FROM order_history h WHERE h.order_id = o.id AND h.status IN ('cancelled','failed')) AS stopped,
                     COALESCE(o.completed_at, CASE WHEN o.status IN ($ENDED) THEN o.updated_at END) AS ended
                    FROM orders o WHERE o.id > $FIRST_MARK AND o.delivery_node IN ($POSITIONS)),
                w AS ($windows),
                k(at, gap, created, held_by) AS (VALUES $ticks)
               SELECT count(*) FILTER (WHERE k.held_by LIKE 'no available slot%') || ' ticks held for no slot, '
                      || count(*) FILTER (WHERE k.held_by LIKE 'no empty%') || ' for no source, '
                      || count(*) FILTER (WHERE k.held_by NOT LIKE 'no available slot%' AND k.held_by NOT LIKE 'no empty%') || ' else'
                 FROM k WHERE k.gap > 0 AND EXISTS (SELECT 1 FROM w WHERE w.sent IS NOT NULL AND w.sent <= k.at AND k.at < w.upto)")"
  # Exercised means the keeper had a cart to send and a gap to send it to, and was held for the
  # slot: a tick held for want of a source never asked the question.
  case "$held" in
    "") fail "ruling 6: the keeper's ticks could not be read against the pulls' windows" ;;
    0\ *) fail "ruling 6 not exercised: no keeper tick with a gap and a source fell while a sent pull's cart was unlifted ($held)" ;;
    *) pass "ruling 6 exercised: keeper ticks with a gap while a sent pull's cart was unlifted: $held" ;;
  esac
  echo "NOTE  the fleet simulator lets two robots stand in one lane, so this run cannot show a robot leaving it and claims nothing about the exit" \
    | tee -a "$OUT/verdict.txt"
}

# lane_judge_pulls: sent at once; entry in cart order, one at a time; the longest waits.
lane_judge_pulls() {
  local judged
  # Per call with two pulls and no second REQUEST: sorted by sent, the second is sent before the
  # first has lifted (or stopped).
  awk -F'\t' 'NR > 1 && $3 == 0 { n[$1]++; id[$1, n[$1]] = $4; s[$1, n[$1]] = $8; e[$1, n[$1]] = ($11 != "" ? $11 : $12) }
    END { for (c in n) { if (n[c] != 2) { print c "\tnot judged: " n[c] " pulls"; continue }
            a = 1; b = 2; if (s[c,2] != "" && (s[c,1] == "" || s[c,2] + 0 < s[c,1] + 0)) { a = 2; b = 1 }
            if (s[c,b] != "" && (e[c,a] == "" || s[c,b] + 0 < e[c,a] + 0)) r = "ok"; else r = "LATE"
            print c "\t" r "\t" id[c,a] " sent " s[c,a] " lifted " e[c,a] ", " id[c,b] " sent " (s[c,b] == "" ? "never" : s[c,b]) } }' \
    "$OUT/pulls.tsv" | sort -n >"$OUT/sent-at-once.tsv"
  judged="$(grep -c $'\t''ok\|'$'\t''LATE' "$OUT/sent-at-once.tsv")"
  if [ "$judged" = 0 ]; then fail "sent at once: no call to judge"
  elif ! grep -q $'\t''LATE' "$OUT/sent-at-once.tsv"; then pass "both pulls of a call sent at once, before the first lifted: $judged of $judged calls"
  else fail "both pulls of a call sent at once: $(grep -c $'\t''LATE' "$OUT/sent-at-once.tsv") of $judged calls sent the second after the first lifted: $(grep $'\t''LATE' "$OUT/sent-at-once.tsv" | head -3 | awk -F'\t' '{ printf "%scall %s: %s", (NR > 1 ? "; " : ""), $1, $3 }')"
  fi
  # Per call with both lifted: in entry order, the first lifts the shallower cart, and the second
  # enters only after the first has lifted. A back-first call names any top-up that landed in
  # front of the first pull's cart between the call and that pull's lift: the cart it claimed
  # was buried after the claim.
  awk -F'\t' 'FNR == 1 { f++; next }
    f == 1 { tn++; tid[tn] = $1; tend[tn] = $6; tdep[tn] = $8; tslot[tn] = $7; next }
    $11 != "" { n[$1]++; id[$1, n[$1]] = $4; cr[$1, n[$1]] = $7; en[$1, n[$1]] = $9; l[$1, n[$1]] = $11; d[$1, n[$1]] = $15 }
    END { for (c in n) { if (n[c] != 2) continue
            a = 1; b = 2; if (en[c,2] + 0 < en[c,1] + 0) { a = 2; b = 1 }
            ord = (d[c,a] + 0 < d[c,b] + 0) ? "front-first" : "BACK-FIRST"
            one = (en[c,b] + 0 >= l[c,a] + 0) ? "one-at-a-time" : "OVERLAP"
            why = ""
            if (ord == "BACK-FIRST") for (t = 1; t <= tn; t++)
              if (tend[t] != "" && tdep[t] + 0 < d[c,a] + 0 && tend[t] + 0 >= cr[c,a] + 0 && tend[t] + 0 <= l[c,a] + 0)
                why = why " top-up " tid[t] " landed on " tslot[t] " at " tend[t] ";"
            print c "\t" ord "\t" one "\t" id[c,a] " entered " en[c,a] " lifted depth " d[c,a] " at " l[c,a] "; " id[c,b] " entered " en[c,b] " lifted depth " d[c,b] (why == "" ? "" : ";" why) } }' \
    "$OUT/topups.tsv" "$OUT/pulls.tsv" | sort -n >"$OUT/entry-order.tsv"
  judged="$(wc -l <"$OUT/entry-order.tsv" | tr -d ' ')"
  if [ "$judged" = 0 ]; then fail "entry in cart order: no call with both pulls lifted"
  else
    check "calls whose pulls entered back cart first, of $judged" "$(grep -c 'BACK-FIRST' "$OUT/entry-order.tsv")" 0
    grep 'BACK-FIRST' "$OUT/entry-order.tsv" | head -5 | sed 's/^/      call /' | tee -a "$OUT/verdict.txt"
    check "calls whose second pull entered before the first lifted, of $judged" "$(grep -c 'OVERLAP' "$OUT/entry-order.tsv")" 0
  fi
  # The lane's occupancy rows: never two pulls' at once, in any sample.
  check_zero "samples with two pulls holding the lane's occupancy" "$(awk -F'\t' '
      NR == FNR { if (FNR > 1) pull[$4] = 1; next }
      FNR > 1 { k = 0; split($4, rows, " "); for (i in rows) { split(rows[i], f, ":"); if (f[2] == lane && f[3] == "occupancy" && (f[1] in pull)) k++ } if (k >= 2) bad++ }
      END { print bad + 0 }' lane="$LANE" "$OUT/pulls.tsv" "$OUT/lane-watch.tsv")"
  # The waits, by id: created to sent, and created to lifted.
  awk -F'\t' 'NR > 1 && $8 != "" { w = $8 - $7; if (w > ms) { ms = w; mi = $4 } }
              NR > 1 && $11 != "" { w = $11 - $7; if (w > ml) { ml = w; li = $4 } }
              END { printf "INFO  longest pull wait to be sent: order %s, %.1f sim-s; to lift: order %s, %.1f sim-s\n", mi, ms, li, ml }' \
    "$OUT/pulls.tsv" | tee -a "$OUT/verdict.txt"
}

# keeper_ticks: keeper-ticks.tsv from Core's one line per keeper tick (KanbanKeeper.Run): the
# wall time it logged, when the ticker fired (sim), how long the fire waited to be taken (sim) and
# how long the tick ran (wall). Fires come every KEEPER_TICK_SIM, so fired stamps further apart
# count the ticks the ticker dropped behind a slow one. An INFO line; NO INPUT when Core logged no
# tick (an image from before the line).
KEEPER_TICK_SIM=30      # shingo-core/engine/kanban_keeper.go keeperTickInterval, in sim-seconds
keeper_ticks() {
  printf 'logged\tfired\twaited_sim\ttook_wall\n' >"$OUT/keeper-ticks.tsv"
  docker logs --since "$(date -u -d "@$START_S" +%Y-%m-%dT%H:%M:%SZ)" "$(dc ps -q core)" 2>&1 \
    | sed -nE 's/^([0-9T:.-]+Z) .*keeper: tick fired=([0-9T:.-]+Z) waited_sim=([0-9.-]+)s took=([0-9.]+)s.*/\1\t\2\t\3\t\4/p' \
    >>"$OUT/keeper-ticks.tsv"
  if [ "$(wc -l <"$OUT/keeper-ticks.tsv")" -le 1 ]; then
    no_input "keeper ticks: Core logged no tick timing, so the ticks were not timed"
    return
  fi
  TZ=UTC awk -F'\t' -v every="$KEEPER_TICK_SIM" '
    function at(s,   d, f) { f = s; sub(/^[^.]*/, "", f); sub(/Z$/, "", f); d = s; sub(/\..*$/, "", d); sub(/Z$/, "", d)
                            gsub(/[-T:]/, " ", d); return mktime(d) + (f == "" ? 0 : f + 0) }
    NR == 1 { next }
    { n++; took[n] = $4 + 0; if ($4 + 0 > max) { max = $4 + 0; maxat = $1 } if ($3 + 0 > wmax) wmax = $3 + 0
      t = at($2); if (n > 1) { k = int((t - last) / every + 0.5); if (k > 1) { drops += k - 1; gaps++ } } last = t }
    END { asort(took); p95 = int(n * 0.95); if (p95 < 1) p95 = 1
          printf "INFO  keeper ticks: %d timed; wall time median %.3f s, p95 %.3f s, max %.3f s (logged %s); a fire waited at most %.1f sim-s; the ticker dropped %d fire(s) in %d gap(s)\n",
            n, took[int((n + 1) / 2)], took[p95], max, maxat, wmax, drops, gaps }' \
    "$OUT/keeper-ticks.tsv" | tee -a "$OUT/verdict.txt"
}

# row <order id> <column>: one column of pulls.tsv's row for that pull.
row() { awk -F'\t' -v id="$1" -v col="$2" '$4 == id { print $col }' "$OUT/pulls.tsv"; }

# lane_judge_cancel: the waiting pull, sent before the cancel, takes the front cart: it lifts from
# the slot the front cart stood on.
lane_judge_cancel() {
  local front other label slot other_sent
  [ -s "$OUT/cancel.tsv" ] || { fail "cancel: no cancel was injected"; return; }
  IFS=$'\t' read -r front other label slot other_sent <"$OUT/cancel.tsv"
  if [ -n "$(row "$front" 11)" ]; then
    fail "cancel: the front order $front lifted $label before the cancel landed (the injection missed)"
  elif [ -z "$(row "$other" 8)" ] || [ "$(awk -v s="$(row "$other" 8)" -v c="$(row "$front" 12)" 'BEGIN { print (c == "" || s + 0 >= c + 0) ? "after" : "before" }')" = after ]; then
    fail "cancel re-aims the waiting pull: order $other was not sent before the front order $front was cancelled (sent $(row "$other" 8), cancel $(row "$front" 12)): no pull waited to re-aim"
  elif [ "$(row "$other" 14)" = "$slot" ]; then
    pass "cancel re-aims the waiting pull: order $other, sent before the front order $front was cancelled, lifted from the front slot $slot ($label; its cart row reads $(row "$other" 16))"
  else
    fail "cancel re-aims the waiting pull: order $other lifted from $(row "$other" 14) (its cart row reads $(row "$other" 16)), not the front slot $slot ($label)"
  fi
}

# lane_judge_dig: no dig proposed for the lane, by any of the four places one would show.
lane_judge_dig() {
  local orders history causes logged
  orders="$(orders_count "id > $FIRST_MARK AND (parent_order_id IS NOT NULL OR status = 'reshuffling'
                          OR queue_cause LIKE '%dig%' OR queue_cause LIKE '%shuffle%' OR queue_cause = 'intake-buried')")"
  history="$(sql "SELECT count(*) FROM order_history h JOIN orders o ON o.id = h.order_id
                 WHERE o.id > $FIRST_MARK AND h.code = 'storage_rearranging'
                   AND (o.source_node IN $(loop_nodes) OR o.delivery_node IN $(loop_nodes))")"
  causes="$(awk -F'\t' 'NR > 1 && $3 ~ /dig|shuffle|intake-buried/ { n++ } END { print n + 0 }' "$OUT/lane-watch.tsv")"
  logged="$(grep -cE 'no-shuffle-slot|reshuffle|dig-leg|dig-holds|dig-blocker|staged-own-dig|intake-buried|dug-lane' "$OUT/core-lane.log")"
  check "no dig proposed (dig orders, rearranging history, dig causes sampled, dig lines logged)" \
    "$orders/$history/$causes/$logged" "0/0/0/0"
}

# ── THE RUN ─────────────────────────────────────────────────────────────────────────────
. scripts/gate-lock.sh
gate_lock_acquire "kanban-rig $RUN" || { echo "no gate lock" >&2; exit 3; }
SAMPLER=""
WALKER=""
WATCHER=""
cleanup() {
  [ -n "$WATCHER" ] && kill "$WATCHER" 2>/dev/null
  [ -n "$SAMPLER" ] && kill "$SAMPLER" 2>/dev/null
  [ -n "$WALKER" ] && kill "$WALKER" 2>/dev/null
  rm -f "$COOKIES" "$OUT/.last" "$OUT"/.code-[LR] "$OUT"/.req-[LR]
  gate_lock_release
}
trap cleanup EXIT

{
  echo "run:     $RUN"
  echo "plant:   $PLANT"
  echo "head:    $(git rev-parse --short HEAD)"
  echo "started: $STAMP"
} >"$OUT/run-meta.txt"

bring_up
K_ID="$(node_id "$K")"
resolve_edge_ids
START_S=$(date +%s)
sample_loop & SAMPLER=$!
loop_watcher & WATCHER=$!
case "$RUN" in W|W5|W6|P2|P3|P5|P6) walk_sampler & WALKER=$! ;; esac
say "run $RUN: Core $CORE, Edge $EDGE, out $OUT"

"run_$RUN"

collect
say "done; the stack stays up"
echo
cat "$OUT/verdict.txt"
exit "$FAILED"
