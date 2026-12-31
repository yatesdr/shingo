#!/usr/bin/env bash
# bash scripts/sim-rig.sh <verb> [args] — the sim's fault rigs, on the visible dev stack: compose
# project shingo-dev (docker-compose.dev.yml), Core :8083, EDGE 1 :8081, EDGE 2 :8082; or on a
# project of its own (SIM_RIG_PROJECT) on ports of its own (SIM_RIG_PORT_BASE).
# docs/dev-env/rigs.md names the case each forces, its switch and the line it leaves.
#
#   up                           the stack from nothing, as docs/dev-env/sim.md's clean run: down -v,
#                                a fresh sim anchor, build, both Edges, seeded with Core stopped.
#                                Refuses a running shingo-dev unless SIM_RIG_REPLACE=1.
#                                SHINGO_SEED_NO_CLAIMS=<process> seeds a line with no claims
#   drop KIND [FILTER...]        the Edge drops the next word of KIND it reads, unhandled
#   delay KIND DUR [FILTER...]   the Edge hands the next word of KIND on DUR late (sim clock; Go
#                                duration), every word behind it waiting
#   kill-before-handle KIND [FILTER...]
#                                the Edge exits (3) after reading the next word of KIND, before
#                                handling it, once
#                                FILTER: node=NAME bin=ID order=UUID ask=KIND count=N
#   kill-mid-poll N              the Edge exits (3) between statement N and N+1 (its COMMIT included)
#                                of the next counted poll that reaches it, the poll uncommitted, once
#   rigs                         the Edge's rigs, each with the words it has acted on
#   disarm                       disarms them; exits 1 when one had not acted on all its words
#   link-cut DUR                 the Edge off the stack's network for DUR (Ns or Nm), then back;
#                                restored on ^C too
#   edge-backup NAME             a backup by the Edge's own backup run, kept in its volume as NAME
#   edge-restore NAME            NAME staged by the Edge's own restore, then the Edge restarted to
#                                apply it
#   core-backup NAME             pg_dump of Core's database to $SIM_RIG_DIR/core/NAME.dump
#   core-restore NAME            Core stopped, its database recreated from that dump, Core started
#   hand-move LABEL NODE [LABEL NODE...]
#                                the Edge stopped, each bin moved by Core's bin move, the Edge started
#   move-in-cut DUR LABEL NODE   the link cut for DUR (20s or more); a third of the way in, bin LABEL
#                                moved to NODE by Core's bin move while the Edge, cut off, counts on
#                                it; then the link back
#   bad-rows DUR                 the link cut for DUR (20s or more); midway, in the Edge's file, the
#                                first reading written in the cut made a JSON array and the first
#                                draw written in it that counted a part given a "\u0000" string, for
#                                Core to set aside; then the link back
#   wrong-style [CATID]          the [4x2] cell's PLC forced onto CATID (default ALT's 1002) while
#                                RUN stays the active style: no changeover. First, when the line
#                                has counted no load under RUN's 1001, forced onto 1001 until it
#                                counts one, so RUN is proven
#   unreadable PLC TAG on|off    the fake PLC's tag fails every read while its line counts on, or
#                                reads again
#   release-at STATION SEAT N PLC TAG [DISPOSITION]
#                                a person's RELEASE at N: the line counting on PLC TAG paused as the
#                                seat's cart reaches N, held until its swap is staged, RELEASE
#                                pressed (with DISPOSITION), loading resumed once the cart has left
#   upgrade TAG                  a TAG pair, seeded (or on copies of one plant's databases,
#                                SIM_RIG_PLANT_*), taken to this tree's as the installers do: Core
#                                first, then each station, each database converted by `migrate up`;
#                                every step timed and checked (scripts/sim-rig-upgrade.sh). Exits 1
#                                when a check is red or had no input
#   rollback [WORK]              the last upgrade's pair (or WORK's) back to TAG by the down steps:
#                                the stations, then Core
#   lost-core                    this tree's pair (`up` first) on a Core database older than the
#                                oldest row its stations hold, then on an empty one
#   page-fault STATION [nth=N|first=ID] [count=N]
#                                Core fails the station's Nth log page from now (default the next)
#                                or its page at row ID, in the page's transaction, which rolls back
#   page-rigs                    Core's page rigs, each with the pages it has seen and failed
#   page-disarm                  disarms them; exits 1 when one had not failed all its pages
#   leaks                        the end of a run: the goroutines of Core and of each running Edge that
#                                nothing can ever wake, since that process started, with their
#                                stacks. Exits 1 above LEAKS_STEADY, 3 when a service has no answer.
#                                Each read is a garbage collection there: once a run, never a loop
#
# Env: SIM_RIG_EDGE=edge2 aims the Edge verbs at EDGE 2. SIM_RIG_DIR (default ../sim-rig-runs) holds
#      Core's dumps and the upgrade's files. SIM_RIG_NO_BUILD=1 reuses the images. SIM_RIG_DRY_RUN=1
#      prints, on stderr, each command that would act on the stack and runs none
#      (scripts/check-sim-rig.sh). SIM_RIG_PROJECT (default shingo-dev) names the compose project;
#      any other needs SIM_RIG_PORT_BASE=N: Core on N+3, EDGE 1 on N+1, EDGE 2 on N+2, and Postgres
#      and Kafka on no host port. SIM_RIG_IMAGE (default shingo-rig) names the old pairs' and the
#      tools' image repository. The upgrade's inputs and waits are in scripts/sim-rig-upgrade.sh.
# Every line a verb prints for the record starts "sim rig:" and the UTC time.
set -uo pipefail

PROJECT="${SIM_RIG_PROJECT:-shingo-dev}"
PORT_BASE="${SIM_RIG_PORT_BASE:-}"
case "$PORT_BASE" in
  '') [ "$PROJECT" = shingo-dev ] || { echo "SIM_RIG_PROJECT=$PROJECT: a project of its own needs ports of its own (SIM_RIG_PORT_BASE)" >&2; exit 2; }
      CORE_PORT=8083 EDGE1_PORT=8081 EDGE2_PORT=8082 ;;
  *[!0-9]* | 0*) echo "SIM_RIG_PORT_BASE=$PORT_BASE: want a port number" >&2; exit 2 ;;
  *) CORE_PORT=$((PORT_BASE + 3)) EDGE1_PORT=$((PORT_BASE + 1)) EDGE2_PORT=$((PORT_BASE + 2)) ;;
esac
IMG_REPO="${SIM_RIG_IMAGE:-shingo-rig}"
CORE=http://127.0.0.1:$CORE_PORT
NET="${PROJECT}_default"
# The [4x2] cell (plants/master.yaml, scripts/sim-4x2.sh): WELD-6's PLC, its counter, ALT's CATID.
PLC_4X2=WELD-6
COUNTER_4X2=MES_WELD_6.Prod_Counter_01
CATID_RUN=1001
CATID_ALT=1002

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT" || exit 1
DRY="${SIM_RIG_DRY_RUN:-0}"
DIR="${SIM_RIG_DIR:-$ROOT/../sim-rig-runs}"
EDGE_SVC="${SIM_RIG_EDGE:-edge}"
case "$EDGE_SVC" in
  edge) EDGE=http://127.0.0.1:$EDGE1_PORT ;;
  edge2) EDGE=http://127.0.0.1:$EDGE2_PORT ;;
  *) echo "SIM_RIG_EDGE=$EDGE_SVC: want edge or edge2" >&2; exit 2 ;;
esac

usage() { awk 'NR > 1 && /^# Env:/ { exit } NR > 1' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//' >&2; exit 2; }
# utc: the UTC time of day, from bash's clock (no fork: a fork costs a tenth of a second on Windows).
utc() { local s=$EPOCHSECONDS; printf '%02d:%02d:%02dZ' $((s / 3600 % 24)) $((s / 60 % 60)) $((s % 60)); }
say() { echo "sim rig: $(utc) $*"; }
die() { echo "sim rig: $(utc) STOP: $*" >&2; exit 3; }

# run CMD...: CMD, or on a dry run its line on stderr.
run() {
  if [ "$DRY" = 1 ]; then echo "+ $*" >&2; return 0; fi
  "$@"
}

# hostpath PATH: PATH as docker on this host takes it (C:/... under Git Bash, as is elsewhere).
hostpath() { if command -v cygpath >/dev/null 2>&1; then cygpath -m "$1"; else printf '%s\n' "$1"; fi; }

# A project of its own publishes on its own ports: compose's ports are lists it merges, so the
# override replaces them (!override) and takes Postgres and Kafka off the host (!reset).
PORTS_YML=""
if [ -n "$PORT_BASE" ]; then
  PORTS_YML="$DIR/ports-$PROJECT.yml"
  if [ "$DRY" = 1 ]; then
    echo "+ write $PORTS_YML" >&2
  else
    mkdir -p "$DIR" || exit 3
    PORTS_YML="$(hostpath "$PORTS_YML")"
    printf '%s\n' "services:" \
      "  postgres: {ports: !reset []}" "  kafka: {ports: !reset []}" \
      "  core: {ports: !override [\"127.0.0.1:$CORE_PORT:8083\"]}" \
      "  edge: {ports: !override [\"127.0.0.1:$EDGE1_PORT:8081\"]}" \
      "  edge2: {ports: !override [\"127.0.0.1:$EDGE2_PORT:8081\"]}" >"$PORTS_YML" || exit 3
  fi
fi
dc() { run docker compose -p "$PROJECT" -f docker-compose.dev.yml ${PORTS_YML:+-f "$PORTS_YML"} "$@"; }
# read_cmd PLACEHOLDER CMD...: a read the verb needs the answer of; a dry run prints it and answers
# PLACEHOLDER.
read_cmd() {
  local ph=$1; shift
  if [ "$DRY" = 1 ]; then echo "+ $*" >&2; echo "$ph"; return 0; fi
  "$@"
}
sql() { read_cmd "<sql>" docker compose -p "$PROJECT" -f docker-compose.dev.yml ${PORTS_YML:+-f "$PORTS_YML"} exec -T postgres psql -U shingocore -d shingocore -At -c "$1"; }
pause() { if [ "$DRY" = 1 ]; then echo "+ sleep $1" >&2; else sleep "$1"; fi; }

# http METHOD URL [BODY] [COOKIES]: the answer on stdout; false on anything but a 2xx. The answer
# and its code come back on curl's stdout, through no file: under Git Bash with MSYS_NO_PATHCONV=1 a
# mktemp path reaches the Windows curl as written, which wrote the answer under C:\tmp and left it
# there, while this read and removed its own empty file.
http() {
  local m=$1 url=$2 body=${3:-} jar=${4:-} res code
  if [ "$DRY" = 1 ]; then echo "+ curl -X $m $url${body:+ -d $body}" >&2; return 0; fi
  res="$(curl -s -m 30 -w '\n%{http_code}' -X "$m" ${jar:+-b "$jar"} \
    -H 'Content-Type: application/json' ${body:+-d "$body"} "$url")"
  code="${res##*$'\n'}"
  printf '%s\n' "${res%$'\n'*}"
  case "$code" in 2*) return 0 ;; *) echo "sim rig: $m $url answered $code" >&2; return 1 ;; esac
}

# jar_file: an empty cookie jar, named as the Windows curl and this shell both read it (cygpath
# where Git Bash has it), so the EXIT trap removes the file curl wrote.
jar_file() {
  local f
  f="$(mktemp)" || die "mktemp"
  if command -v cygpath >/dev/null 2>&1; then cygpath -m "$f"; else echo "$f"; fi
}

# wait_up URL WHAT [SECONDS]: until URL answers.
wait_up() {
  if [ "$DRY" = 1 ]; then echo "+ wait for $1" >&2; return 0; fi
  local deadline=$(( $(date +%s) + ${3:-120} ))
  until curl -s -m 3 "$1" >/dev/null; do
    [ "$(date +%s)" -lt "$deadline" ] || die "$2 did not answer at $1"
    sleep 2
  done
}

container() { read_cmd "<$1-container>" docker compose -p "$PROJECT" -f docker-compose.dev.yml ${PORTS_YML:+-f "$PORTS_YML"} ps -aq "$1"; }

# to_seconds DUR: Ns or Nm as seconds.
to_seconds() {
  case "$1" in
    *[!0-9sm]*|''|s|m) die "duration $1: want Ns or Nm" ;;
    *m) echo $(( ${1%m} * 60 )) ;;
    *s) echo "${1%s}" ;;
    *) die "duration $1: want Ns or Nm" ;;
  esac
}

# ── The Edge's receive-side rigs (simrig, POST /api/sim/rig) ─────────────────────────────────────

# spec ACTION KIND [DELAY] FILTER...: the rig's JSON.
spec() {
  local j="{\"action\":\"$1\",\"kind\":\"$2\"" f v
  shift 2
  for f in "$@"; do
    v="${f#*=}"
    case "$f" in
      delay=*) j="$j,\"delay\":\"$v\"" ;;
      node=*|order=*|ask=*) [ -n "$v" ] || die "$f: empty"; j="$j,\"${f%%=*}\":\"$v\"" ;;
      bin=*|count=*)
        case "$v" in ''|*[!0-9]*) die "$f: want a number" ;; esac
        j="$j,\"${f%%=*}\":$v" ;;
      *) die "filter $f: want node=, bin=, order=, ask= or count=" ;;
    esac
  done
  echo "$j}"
}

arm() {
  local body
  body="$(spec "$@")" || exit 3
  say "arming on $EDGE_SVC: $body"
  http POST "$EDGE/api/sim/rig" "$body" || die "the Edge refused the rig"
}

verb_drop() { [ $# -ge 1 ] || usage; arm drop "$@"; }
verb_delay() { [ $# -ge 2 ] || usage; local kind=$1 d=$2; shift 2; arm delay "$kind" "delay=$d" "$@"; }
verb_kill() { [ $# -ge 1 ] || usage; arm kill "$@"; }
verb_kill_mid_poll() {
  [ $# -eq 1 ] || usage
  case "$1" in '' | *[!0-9]* | 0*) die "statement $1: want a number, 1 or more" ;; esac
  local body="{\"action\":\"kill-mid-poll\",\"statement\":$1}"
  say "arming on $EDGE_SVC: $body"
  http POST "$EDGE/api/sim/rig" "$body" || die "the Edge refused the rig"
}
verb_rigs() { http GET "$EDGE/api/sim/rig"; }
verb_disarm() {
  local out
  out="$(http DELETE "$EDGE/api/sim/rig")" || die "the Edge refused the disarm"
  echo "$out"
  case "$out" in
    *'"done":false'*) say "a rig on $EDGE_SVC had not acted on all its words: the run did not have its input"; exit 1 ;;
  esac
  say "every rig on $EDGE_SVC acted on all its words"
}

# ── Core's page rig (shingocore/simrig, POST /api/sim/rig/log-page) ────────────────────────────
verb_page_fault() {
  [ $# -ge 1 ] || usage
  case "$1" in '' | *[!A-Za-z0-9._-]*) die "station $1: want a station id" ;; esac
  local j="{\"station\":\"$1\"" f v
  shift
  for f in "$@"; do
    v="${f#*=}"
    case "$f" in
      nth=* | first=* | count=*)
        case "$v" in '' | *[!0-9]*) die "$f: want a number" ;; esac
        j="$j,\"${f%%=*}\":$v" ;;
      *) die "filter $f: want nth=, first= or count=" ;;
    esac
  done
  j="$j}"
  say "arming on core: $j"
  http POST "$CORE/api/sim/rig/log-page" "$j" || die "Core refused the page rig"
}
verb_page_rigs() { http GET "$CORE/api/sim/rig/log-page"; }
verb_page_disarm() {
  local out
  out="$(http DELETE "$CORE/api/sim/rig/log-page")" || die "Core refused the disarm"
  echo "$out"
  case "$out" in
    *'"done":false'*) say "a page rig on core had not failed all its pages: the run did not have its input"; exit 1 ;;
  esac
  say "every page rig on core failed all its pages"
}

# ── The link ─────────────────────────────────────────────────────────────────────────────────────
LINK_CID=""
link_restore() {
  [ -n "$LINK_CID" ] || return 0
  run docker network connect --alias "$EDGE_SVC" "$NET" "$LINK_CID" || say "reconnect of $EDGE_SVC failed: run docker network connect $NET $LINK_CID"
  say "link restored: $EDGE_SVC back on $NET"
  LINK_CID=""
}
verb_link_cut() {
  [ $# -eq 1 ] || usage
  local secs cid
  secs="$(to_seconds "$1")" || exit 3
  cid="$(container "$EDGE_SVC")"
  [ -n "$cid" ] || die "no $EDGE_SVC container"
  trap 'link_restore' EXIT
  trap 'link_restore; exit 130' INT TERM
  run docker network disconnect "$NET" "$cid" || die "could not cut $EDGE_SVC off $NET"
  LINK_CID="$cid"
  say "link cut: $EDGE_SVC off $NET for $1 (no Kafka, no Core; its page is unreachable too)"
  pause "$secs"
  link_restore
}

# ── Bad rows in the Edge's log ───────────────────────────────────────────────────────────────────
# edge_file SQL: the Edge's database file in its volume, by the sqlite3 CLI in the tools image
# (tools, scripts/sim-rig-upgrade.sh), waiting out the Edge's own writes.
edge_file() {
  read_cmd "<sqlite>" docker run --rm -v "${PROJECT}_${EDGE_SVC}-data:/data" "$UP_TOOLS" \
    sqlite3 -cmd ".timeout 15000" /data/shingoedge.db "$1"
}
# bad-rows DUR: two rows the Edge wrote while cut off, spoiled in its file before they ship. The
# Edge's own append refuses a body that is not a JSON object (stationlog.Append), so the array
# stands for a file damaged on disk; a "\u0000" in a string is valid JSON that Postgres's jsonb
# refuses. Core should set both aside into station_log_exceptions (stationlog.DecodePage, and the
# row-by-row insert), and the draw's part is then counted nowhere at Core.
verb_bad_rows() {
  [ $# -eq 1 ] || usage
  local secs cid era lo r1 r2
  secs="$(to_seconds "$1")" || exit 3
  [ "$secs" -ge 20 ] || die "duration $1: want 20s or more, for the line to write rows in the cut"
  export MSYS_NO_PATHCONV=1
  tools
  cid="$(container "$EDGE_SVC")"
  [ -n "$cid" ] || die "no $EDGE_SVC container"
  trap 'link_restore' EXIT
  trap 'link_restore; exit 130' INT TERM
  run docker network disconnect "$NET" "$cid" || die "could not cut $EDGE_SVC off $NET"
  LINK_CID="$cid"
  # The head is read once the link is down: a row written before the cut may have shipped already
  # (one did, read just before the cut), and Core would hold it unspoiled.
  era="$(edge_file "SELECT COALESCE(MAX(era), 1) FROM station_log WHERE era > 0")" || die "the Edge's file did not answer"
  lo="$(edge_file "SELECT COALESCE(MAX(id), 0) FROM station_log WHERE era = $era")" || die "the Edge's file did not answer"
  say "link cut: $EDGE_SVC off $NET for $1, its log at era $era row $lo"
  # A plant can go a quarter minute with no stroke anywhere (one run did), so the rows are waited
  # for, every 2 s, up to 5 s before the cut ends.
  local start=$EPOCHSECONDS left
  while :; do
    pause 2
    r1="$(edge_file "SELECT MIN(id) FROM station_log WHERE era = $era AND id > $lo AND kind = 'reading'")"
    r2="$(edge_file "SELECT MIN(id) FROM station_log WHERE era = $era AND id > $lo AND kind = 'draw' AND json_extract(body, '\$.in.parts') > 0")"
    [ -n "$r1" ] && [ -n "$r2" ] && break
    [ $((EPOCHSECONDS - start)) -lt $((secs - 5)) ] \
      || die "no reading, or no draw counting a part, written in the cut's $1: is the line counting?"
  done
  edge_file "UPDATE station_log SET body = '[1]' WHERE era = $era AND id = $r1" >/dev/null || die "the reading's write failed"
  edge_file "UPDATE station_log SET body = substr(body, 1, length(body) - 1) || ',\"rig_note\":\"\\u0000\"}' WHERE era = $era AND id = $r2" \
    >/dev/null || die "the draw's write failed"
  say "bad rows: era $era row $r1 (reading) is now a JSON array; row $r2 (draw) carries a \\u0000 string"
  left=$((secs - (EPOCHSECONDS - start)))
  [ "$DRY" != 1 ] || left=$((secs - 2))
  [ "$left" -gt 0 ] && pause "$left"
  link_restore
}

# ── Backups and restores ─────────────────────────────────────────────────────────────────────────
verb_edge_backup() {
  [ $# -eq 1 ] || usage
  http POST "$EDGE/api/sim/rig/edge-backup" "{\"name\":\"$1\"}" || die "the Edge's backup failed"
  say "edge backup $1 taken on $EDGE_SVC"
}
verb_edge_restore() {
  [ $# -eq 1 ] || usage
  http POST "$EDGE/api/sim/rig/edge-restore" "{\"name\":\"$1\"}" || die "the Edge did not stage $1"
  local since; since="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  dc restart "$EDGE_SVC" || die "restart of $EDGE_SVC failed"
  wait_up "$EDGE/status" "$EDGE_SVC"
  if [ "$DRY" != 1 ] && ! docker compose -p "$PROJECT" -f docker-compose.dev.yml ${PORTS_YML:+-f "$PORTS_YML"} logs --since "$since" "$EDGE_SVC" 2>&1 | grep -q "staged restore applied successfully"; then
    die "$EDGE_SVC came back without the line 'backup: staged restore applied successfully'"
  fi
  say "edge restore $1 applied on $EDGE_SVC at its boot"
}
verb_core_backup() {
  [ $# -eq 1 ] || usage
  local f="$DIR/core/$1.dump"
  run mkdir -p "$DIR/core"
  if [ "$DRY" = 1 ]; then
    echo "+ docker compose -p $PROJECT -f docker-compose.dev.yml${PORTS_YML:+ -f $PORTS_YML} exec -T postgres pg_dump -U shingocore -d shingocore -Fc > $f" >&2
  else
    docker compose -p "$PROJECT" -f docker-compose.dev.yml ${PORTS_YML:+-f "$PORTS_YML"} exec -T postgres pg_dump -U shingocore -d shingocore -Fc >"$f" \
      || die "pg_dump failed"
  fi
  say "core backup $1 taken: $f"
}
verb_core_restore() {
  [ $# -eq 1 ] || usage
  local f="$DIR/core/$1.dump"
  [ "$DRY" = 1 ] || [ -s "$f" ] || die "no dump $f (core-backup $1 first)"
  dc stop core || die "stop core failed"
  run docker compose -p "$PROJECT" -f docker-compose.dev.yml ${PORTS_YML:+-f "$PORTS_YML"} exec -T postgres psql -U shingocore -d postgres -c "DROP DATABASE shingocore WITH (FORCE)" \
    || die "drop failed"
  run docker compose -p "$PROJECT" -f docker-compose.dev.yml ${PORTS_YML:+-f "$PORTS_YML"} exec -T postgres psql -U shingocore -d postgres -c "CREATE DATABASE shingocore OWNER shingocore" \
    || die "create failed"
  if [ "$DRY" = 1 ]; then
    echo "+ docker compose -p $PROJECT -f docker-compose.dev.yml${PORTS_YML:+ -f $PORTS_YML} exec -T postgres pg_restore -U shingocore -d shingocore --no-owner < $f" >&2
  else
    docker compose -p "$PROJECT" -f docker-compose.dev.yml ${PORTS_YML:+-f "$PORTS_YML"} exec -T postgres pg_restore -U shingocore -d shingocore --no-owner <"$f" \
      || die "pg_restore failed"
  fi
  dc start core || die "start core failed"
  wait_up "$CORE/login" Core
  say "core restore $1 applied: Core runs on the database as it was dumped"
}

# ── A cart moved by hand at Core while the Edge is down ──────────────────────────────────────────
JAR=""
verb_hand_move() {
  [ $# -ge 2 ] && [ $(( $# % 2 )) -eq 0 ] || usage
  local ids=() label node bin nid code
  while [ $# -gt 0 ]; do
    label=$1 node=$2; shift 2
    bin="$(sql "SELECT id FROM bins WHERE label = '$label'")"
    nid="$(sql "SELECT id FROM nodes WHERE name = '$node'")"
    [ -n "$bin" ] && [ -n "$nid" ] || die "no bin $label or no node $node at Core"
    ids+=("$label" "$node" "$bin" "$nid")
  done
  JAR="$(jar_file)"
  trap 'rm -f "$JAR"' EXIT
  if [ "$DRY" = 1 ]; then
    echo "+ curl -X POST $CORE/login (admin)" >&2
  else
    code="$(curl -s -m 10 -w '\n%{http_code}' -c "$JAR" -d "username=admin&password=admin" "$CORE/login" | tail -n 1)"
    case "$code" in 30*) ;; *) die "Core login refused ($code)" ;; esac
  fi
  dc stop "$EDGE_SVC" || die "stop $EDGE_SVC failed"
  say "$EDGE_SVC stopped"
  set -- "${ids[@]}"
  while [ $# -gt 0 ]; do
    if http POST "$CORE/api/bins/action" "{\"id\":$3,\"action\":\"move\",\"params\":{\"node_id\":$4}}" "$JAR"; then
      say "hand move at Core: bin $1 ($3) to $2 with $EDGE_SVC down"
    else
      say "Core refused the move of $1 to $2"
    fi
    shift 4
  done
  dc start "$EDGE_SVC" || die "start $EDGE_SVC failed"
  wait_up "$EDGE/status" "$EDGE_SVC"
  say "$EDGE_SVC started"
}

# ── A cart moved at Core while the Edge is cut off ───────────────────────────────────────────────
# move-in-cut DUR LABEL NODE: a seat's cart ends its stay at Core (a lift) while the Edge, cut off
# the network, keeps counting strokes on it, so Core judges those draws at M6 row 7 once the link
# is back. LABEL is the cart at a seat whose line is counting, with no order holding it (Core
# refuses to move a cart an order counts on); NODE a free node off the line. The Edge keeps running,
# so the PLC's strokes are counted live, not as a catch-up; nothing waits on a RELEASE, which a cut
# would hold. DUR is 20s or more, so strokes land on both sides of the move.
verb_move_in_cut() {
  [ $# -eq 3 ] || usage
  local secs lead label=$2 node=$3 bin nid at cid code
  secs="$(to_seconds "$1")" || exit 3
  [ "$secs" -ge 20 ] || die "move-in-cut $1: want 20s or more, so strokes land on both sides of the move"
  bin="$(sql "SELECT id FROM bins WHERE label = '$label'")"
  nid="$(sql "SELECT id FROM nodes WHERE name = '$node'")"
  [ -n "$bin" ] && [ -n "$nid" ] || die "no bin $label or no node $node at Core"
  JAR="$(jar_file)"
  trap 'rm -f "$JAR"' EXIT
  if [ "$DRY" = 1 ]; then
    echo "+ curl -X POST $CORE/login (admin)" >&2
  else
    code="$(curl -s -m 10 -w '\n%{http_code}' -c "$JAR" -d "username=admin&password=admin" "$CORE/login" | tail -n 1)"
    case "$code" in 30*) ;; *) die "Core login refused ($code)" ;; esac
  fi
  cid="$(container "$EDGE_SVC")"
  [ -n "$cid" ] || die "no $EDGE_SVC container"
  trap 'link_restore; rm -f "$JAR"' EXIT
  trap 'link_restore; rm -f "$JAR"; exit 130' INT TERM
  run docker network disconnect "$NET" "$cid" || die "could not cut $EDGE_SVC off $NET"
  LINK_CID="$cid"
  say "link cut: $EDGE_SVC off $NET for $1"
  lead=$((secs / 3))
  pause "$lead"
  at="$(sql "SELECT COALESCE(n.name, 'no node') || ', count ' || COALESCE(b.uop_remaining::text, '?') FROM bins b LEFT JOIN nodes n ON n.id = b.node_id WHERE b.id = $bin")"
  if http POST "$CORE/api/bins/action" "{\"id\":$bin,\"action\":\"move\",\"params\":{\"node_id\":$nid}}" "$JAR"; then
    say "moved at Core: bin $label ($bin) from ${at:-?} to $node with $EDGE_SVC cut off"
  else
    say "Core refused the move of $label to $node"
  fi
  pause "$((secs - lead))"
  link_restore
}

# ── The wrong style ──────────────────────────────────────────────────────────────────────────────
# counted_under CATID: the fake PLC's ledger of the [4x2] line (GET /api/sim/line) has a load
# counted under CATID. A dry run's read names none.
counted_under() {
  read_cmd '{"lines":[]}' curl -s -m 10 "$EDGE/api/sim/line" \
    | grep -qE "\"plc_name\":\"$PLC_4X2\",\"tag_name\":\"${COUNTER_4X2//./[.]}\",\"loads\":[0-9]+,\"loads_by_identity\":\{[^}]*\"$1\":[1-9]"
}
# The Edge reads a CATID off the active style's set as another style's part only once that set is
# proven, a value of it counted on this line (attributeCATID); before then every stroke counts as
# the active style's part and no wrong part is logged. A fresh stack's fake PLC boots at CATID 0
# (it is kept across an Edge restart, not across a down -v), and this stack never sets it
# (sim-4x2.sh does, at its start), so RUN is proven first: the line forced onto RUN's CATID until
# it counts a load under it.
verb_wrong_style() {
  local catid="${1:-$CATID_ALT}" deadline
  case "$catid" in ''|*[!0-9]*) die "CATID $catid: want a number" ;; esac
  if ! counted_under "$CATID_RUN"; then
    http POST "$EDGE/api/sim/program-change" \
      "{\"plc_name\":\"$PLC_4X2\",\"tag_name\":\"$COUNTER_4X2\",\"value\":$CATID_RUN,\"mode\":\"forced\"}" \
      || die "the fake PLC refused the program change to RUN's $CATID_RUN"
    if [ "$DRY" = 1 ]; then
      echo "+ wait for $PLC_4X2 to count a load under CATID $CATID_RUN" >&2
    else
      say "proving RUN: $PLC_4X2 on CATID $CATID_RUN until the line counts a load under it"
      deadline=$(( $(date +%s) + 180 ))
      until counted_under "$CATID_RUN"; do
        [ "$(date +%s)" -lt "$deadline" ] || die "$PLC_4X2 counted no load under CATID $CATID_RUN in 180 s (a stopped line: a seat at 0 waiting on its swap, or loading paused); RUN is not proven, so CATID $catid would count as RUN's part"
        sleep 3
      done
    fi
  fi
  http POST "$EDGE/api/sim/program-change" \
    "{\"plc_name\":\"$PLC_4X2\",\"tag_name\":\"$COUNTER_4X2\",\"value\":$catid,\"mode\":\"forced\"}" \
    || die "the fake PLC refused the program change"
  say "wrong style: $PLC_4X2 counts CATID $catid under the active style, no changeover started"
}

# ── The fake PLC's counters ──────────────────────────────────────────────────────────────────────
# A tag made unreadable fails every read (the poll's and a direct one) while its line counts on;
# the Edge stays connected to the PLC, and its first good read after is a read_failed catch-up.
verb_unreadable() {
  [ $# -eq 3 ] || usage
  local on
  case "$3" in on) on=true ;; off) on=false ;; *) die "unreadable $3: want on or off" ;; esac
  http POST "$EDGE/api/sim/unreadable" "{\"plc_name\":\"$1\",\"tag_name\":\"$2\",\"on\":$on}" \
    || die "the fake PLC refused $1 $2"
  say "$1 $2 unreadable: $3"
}

# seat_of STATION SEAT: the seat's block of the station's view, from its runtime to the next seat;
# empty when the view holds no such seat.
seat_of() {
  curl -s -m 10 "$EDGE/api/operator-stations/$1/view" | sed 's/{"node":/\n{"node":/g' \
    | grep -E "\"runtime\":\{\"id\":[0-9]+,\"process_node_id\":$2," | head -1 | sed 's/.*"runtime"://'
}
# num NAME BLOCK: the first number under NAME in BLOCK.
num() { printf '%s' "$2" | grep -oE "\"$1\":-?[0-9]+" | head -1 | sed 's/.*://'; }
# line_num PLC TAG NAME: NAME (in_flight, loads) of the fake PLC's line counting on PLC TAG; empty
# when there is no such line.
line_num() {
  curl -s -m 10 "$EDGE/api/sim/line" | sed 's/{"plc_name":/\n{"plc_name":/g' \
    | grep -F "{\"plc_name\":\"$1\",\"tag_name\":\"$2\"," | grep -oE "\"$3\":[0-9]+" | head -1 | sed 's/.*://'
}
HOLD_PB=""
hold_set() { http POST "$EDGE/api/sim/pause-loading" "${HOLD_PB}$1}" >/dev/null; }
hold_resume() {
  [ -n "$HOLD_PB" ] || return 0
  hold_set false || say "resume failed: POST /api/sim/pause-loading ${HOLD_PB}false}"
  HOLD_PB=""
}
# hold_settle STATION SEAT PLC TAG: until the paused line has nothing in flight and the seat's
# count has stood still 3 s, so the Edge has read every stroke; HOLD_C is that count, HOLD_V the
# seat's block.
HOLD_C="" HOLD_V=""
hold_settle() {
  local last="" since deadline f
  since=$(date +%s) deadline=$(( $(date +%s) + 120 ))
  while :; do
    HOLD_V="$(seat_of "$1" "$2")" f="$(line_num "$3" "$4" in_flight)"
    HOLD_C="$(num remaining_uop_cached "$HOLD_V")"
    [ "$f:$HOLD_C" = "$last" ] || { last="$f:$HOLD_C"; since=$(date +%s); }
    [ "$f" = 0 ] && [ -n "$HOLD_C" ] && [ $(( $(date +%s) - since )) -ge 3 ] && return 0
    [ "$(date +%s)" -lt "$deadline" ] || die "seat $2: the paused line did not settle in 120 s (${f:-?} in flight, count ${HOLD_C:-none})"
    sleep 0.5
  done
}

# release-at: a person's RELEASE at a count the press stops at, so the cart stands at N however
# late the act comes (a RELEASE lags the press by seconds, and at 10x the cart fills meanwhile).
# The seat's count lags the PLC by the Edge's read, so the loading is paused short of N (as the
# count and the loads in flight reach N-2), the line drained and the count settled, then let go
# one load at a time until the cart counts N. Held until the seat's swap is staged; RELEASE
# pressed, and again while the Edge holds it (Core's release points not in yet); the loading
# resumed once the cart has left, and on ^C. A cart already at or past N is let go: the hold
# waits for the next.
verb_release_at() {
  [ $# -ge 5 ] && [ $# -le 6 ] || usage
  local st=$1 seat=$2 n=$3 plc=$4 tag=$5 disp=${6:-} a body v c f l0 short bin=none armed=0 deadline try
  for a in "$st" "$seat" "$n"; do case "$a" in '' | *[!0-9]*) die "$a: want a number" ;; esac; done
  [ "$n" -ge 1 ] || die "count $n: want 1 or more"
  case "$disp" in *[!a-z_]*) die "disposition $disp: want a word such as send_partial_back" ;; esac
  body="{\"called_by\":\"sim-rig\"${disp:+,\"disposition\":\"$disp\"}}"
  short=$(( n > 2 ? n - 2 : n - 1 ))
  if [ "$DRY" = 1 ]; then
    echo "+ curl -s -m 10 $EDGE/api/operator-stations/$st/view" >&2
    echo "+ curl -s -m 10 $EDGE/api/sim/line" >&2
    echo "+ wait for seat $seat's cart to count $short, the loads in flight on $plc $tag included" >&2
  else
    say "seat $seat: holding its cart at $n ($plc $tag paused at $short, then a load at a time)"
    deadline=$(( $(date +%s) + 900 ))
    while :; do
      v="$(seat_of "$st" "$seat")"
      [ -n "$v" ] || die "station $st's view holds no seat $seat"
      c="$(num remaining_uop_cached "$v")" f="$(line_num "$plc" "$tag" in_flight)"
      [ -n "$f" ] || die "the fake PLC has no line counting on $plc $tag"
      if [ -n "$c" ]; then
        [ $((c + f)) -lt "$n" ] && armed=1
        [ "$armed" = 1 ] && [ $((c + f)) -ge "$short" ] && break
      fi
      [ "$(date +%s)" -lt "$deadline" ] || die "seat $seat's cart did not reach $short in 900 s (count ${c:-none}, $f in flight)"
      sleep 0.3
    done
    bin="$(num active_bin_id "$v")"
  fi
  HOLD_PB="{\"plc_name\":\"$plc\",\"tag_name\":\"$tag\",\"paused\":"
  trap 'hold_resume' EXIT
  trap 'hold_resume; exit 130' INT TERM
  hold_set true || { HOLD_PB=""; die "the fake PLC refused the pause of $plc $tag"; }
  if [ "$DRY" = 1 ]; then
    echo "+ step $plc $tag a load at a time until seat $seat's cart counts $n" >&2
    echo "+ wait for seat $seat's swap to stage" >&2
  else
    hold_settle "$st" "$seat" "$plc" "$tag"
    while [ "$HOLD_C" -lt "$n" ]; do
      l0="$(line_num "$plc" "$tag" loads)"
      hold_set false || die "the fake PLC refused the resume of $plc $tag"
      deadline=$(( $(date +%s) + 120 ))
      until [ "$(line_num "$plc" "$tag" loads)" != "$l0" ]; do
        [ "$(date +%s)" -lt "$deadline" ] || die "seat $seat: $plc $tag loaded nothing in 120 s (a stopped machine: a seat waiting on its cart)"
        sleep 0.1
      done
      hold_set true || die "the fake PLC refused the pause of $plc $tag"
      hold_settle "$st" "$seat" "$plc" "$tag"
    done
    deadline=$(( $(date +%s) + 900 ))
    v="$HOLD_V"
    until case "$v" in *'"swap_ready":true'* | *'"status":"staged"'*) true ;; *) false ;; esac; do
      [ "$(date +%s)" -lt "$deadline" ] || die "seat $seat: no swap staged in 900 s"
      sleep 1
      v="$(seat_of "$st" "$seat")"
    done
    c="$(num remaining_uop_cached "$v")"
    case "$v" in *'"release_short":true'*) a="RELEASE SHORT" ;; *) a="RELEASE" ;; esac
    say "seat $seat: cart $bin held at ${c:-?} (asked $n), its swap staged; the tile reads $a"
  fi
  for try in $(seq 1 30); do
    if http POST "$EDGE/api/process-nodes/$seat/release-staged" "$body"; then break; fi
    [ "$try" -lt 30 ] || die "seat $seat: RELEASE refused 30 times"
    pause 0.5
  done
  if [ "$DRY" = 1 ]; then
    echo "+ wait for seat $seat's cart to leave" >&2
  else
    say "seat $seat: RELEASE taken (press $try)"
    deadline=$(( $(date +%s) + 300 ))
    until [ "$(num active_bin_id "$(seat_of "$st" "$seat")")" != "$bin" ]; do
      [ "$(date +%s)" -lt "$deadline" ] || { say "seat $seat: cart $bin still there after 300 s; loading resumed anyway"; break; }
      sleep 1
    done
  fi
  hold_resume
  say "seat $seat: cart $bin released; $plc $tag loading again"
}

# ── The stack ────────────────────────────────────────────────────────────────────────────────────
refuse_running() {
  if [ "$DRY" != 1 ] && [ -n "$(docker compose -p "$PROJECT" -f docker-compose.dev.yml ${PORTS_YML:+-f "$PORTS_YML"} ps -q 2>/dev/null)" ] \
    && [ "${SIM_RIG_REPLACE:-0}" != 1 ]; then
    die "$PROJECT has containers running, and this starts with down -v; SIM_RIG_REPLACE=1 if that stack is yours to drop"
  fi
}

# seed SERVICE...: each seed run with Core stopped (docs/dev-env/sim.md, "Seed with Core STOPPED").
# Core is stopped only once it answers: it serves after its baseline commits, and a Core stopped
# while its baseline runs leaves the orphaned backend to commit it while the seeder applies its own
# to the same empty database, and the seeder fails ("apply the baseline to an empty database").
seed() {
  wait_up "$EDGE/status" Edge
  wait_up "$CORE/login" Core
  dc stop core || die "stop core failed"
  local s
  for s in "$@"; do dc run --no-deps --rm "$s" || die "$s failed"; done
  dc start core || die "start core failed"
}

verb_up() {
  refuse_running
  dc --profile tools down -v --remove-orphans
  run bash scripts/sim-anchor.sh mint || die "anchor"
  if [ "${SIM_RIG_NO_BUILD:-0}" != 1 ]; then
    dc --profile tools build core edge edge2 seed seed-edge2 || die "build failed"
  fi
  dc up -d postgres kafka core edge edge2 || die "up failed"
  seed seed seed-edge2
  dc restart edge edge2
  wait_up "$CORE/login" Core
  wait_up http://127.0.0.1:$EDGE1_PORT/status "EDGE 1"
  wait_up http://127.0.0.1:$EDGE2_PORT/status "EDGE 2"
  say "stack up and seeded${SHINGO_SEED_NO_CLAIMS:+; no claims for $SHINGO_SEED_NO_CLAIMS}"
}

# ── Leaked goroutines ─────────────────────────────────────────────────────────────────────────────
# LEAKS_STEADY: how many a sound service holds. Measured 2026-12-31 on Go 1.27.5: 0 at Core and at
# both Edges, read every 3 minutes over 20 at 10x, and 0 after 108 event streams and 288 pages opened and
# dropped and a 25 s link cut. Their goroutines stood still too, 68, 94 and 61.
LEAKS_STEADY=0

# leaks_of SERVICE: its goroutineleak profile, off the profiler on its container's loopback
# (docker-compose.dev.yml's --pprof-port).
leaks_of() {
  read_cmd "goroutineleak profile: total 0" docker compose -p "$PROJECT" -f docker-compose.dev.yml ${PORTS_YML:+-f "$PORTS_YML"} \
    exec -T "$1" wget -q -T 30 -O - 'http://127.0.0.1:6060/debug/pprof/goroutineleak?debug=1'
}
verb_leaks() {
  [ $# -eq 0 ] || usage
  local running svc out n rc=0
  running="$(read_cmd "core edge edge2" docker compose -p "$PROJECT" -f docker-compose.dev.yml ${PORTS_YML:+-f "$PORTS_YML"} ps --services --status running)"
  running=" $(echo $running) "
  case "$running" in *" core "*) ;; *) die "leaks: Core is not running" ;; esac
  case "$running" in *" edge "* | *" edge2 "*) ;; *) die "leaks: no Edge is running" ;; esac
  for svc in core edge edge2; do
    case "$running" in *" $svc "*) ;; *) continue ;; esac
    out="$(leaks_of "$svc")"
    n="$(printf '%s\n' "$out" | sed -n '1s/^goroutineleak profile: total \([0-9][0-9]*\).*/\1/p')"
    [ -n "$n" ] || die "leaks: $svc gave no goroutineleak profile"
    if [ "$n" -gt "$LEAKS_STEADY" ]; then
      say "leaks: FAIL $svc holds $n goroutines nothing can wake, want at most $LEAKS_STEADY. Each stack below is a bug to fix:"
      printf '%s\n' "$out"
      rc=1
    else
      say "leaks: $svc holds $n goroutines nothing can wake (at most $LEAKS_STEADY)"
    fi
  done
  return "$rc"
}

# ── The in-place upgrade and its rollback ─────────────────────────────────────────────────────────
# One push rehearsed, in its own file for its length.
# shellcheck source=scripts/sim-rig-upgrade.sh
. "$ROOT/scripts/sim-rig-upgrade.sh"

VERB="${1:-}"
[ -n "$VERB" ] || usage
shift
case "$VERB" in
  up) verb_up "$@" ;;
  drop) verb_drop "$@" ;;
  delay) verb_delay "$@" ;;
  kill-before-handle) verb_kill "$@" ;;
  kill-mid-poll) verb_kill_mid_poll "$@" ;;
  rigs) verb_rigs "$@" ;;
  disarm) verb_disarm "$@" ;;
  link-cut) verb_link_cut "$@" ;;
  bad-rows) verb_bad_rows "$@" ;;
  edge-backup) verb_edge_backup "$@" ;;
  edge-restore) verb_edge_restore "$@" ;;
  core-backup) verb_core_backup "$@" ;;
  core-restore) verb_core_restore "$@" ;;
  hand-move) verb_hand_move "$@" ;;
  move-in-cut) verb_move_in_cut "$@" ;;
  wrong-style) verb_wrong_style "$@" ;;
  unreadable) verb_unreadable "$@" ;;
  release-at) verb_release_at "$@" ;;
  upgrade) verb_upgrade "$@" ;;
  rollback) verb_rollback "$@" ;;
  lost-core) verb_lost_core "$@" ;;
  page-fault) verb_page_fault "$@" ;;
  page-rigs) verb_page_rigs "$@" ;;
  page-disarm) verb_page_disarm "$@" ;;
  leaks) verb_leaks "$@" ;;
  *) usage ;;
esac
