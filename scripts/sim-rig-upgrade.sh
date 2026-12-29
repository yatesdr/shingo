# scripts/sim-rig-upgrade.sh — sourced by scripts/sim-rig.sh, whose helpers and settings it uses
# (run, dc, read_cmd, http, wait_up, say, die, PROJECT, PORTS_YML, CORE, EDGE, DIR, DRY, IMG_REPO).
# Not run on its own. It holds three verbs:
#
#   upgrade TAG idle|running   the stopped-Edge deploy rehearsed: the ten steps of STOPS-counting.md
#                              CS9 part 3 (0 to 9), in order, on a TAG pair seeded from copies of one
#                              plant's databases, to this tree's pair. Each step is timed; steps 5 and
#                              6 are recorded; the checks after the start are run and named HELD, RED,
#                              NO INPUT or NOT EXERCISED. Exits 1 when any check is RED or NO INPUT.
#                              The last checks are the flip's (up_flip_judge): Core's line on the
#                              station's cutover row, the carts it listed, each carry added once, no
#                              old-stream row after it, the corrections due, the holds the Edge's
#                              migration dropped. Each says NO INPUT while there is no cutover row.
#     idle       the line strokes, then idles for SIM_RIG_UPGRADE_IDLE s before step 3 (step 2).
#     running    the line strokes until the Edge stops, so the final flush lands unsent and ticks sit
#                above the persisted cursor; and Core is stopped SIM_RIG_UPGRADE_LAG s before step 1,
#                so the broker holds deltas and ticks Core has not applied (STOPS CS9 F2). Run as
#                written, the old Edge's drainer sends the final flush before it stops (its deferred
#                stops: the mutator's flush rings the drainer), so the file holds nothing unsent and
#                step 5's check says NO INPUT. SIM_RIG_UPGRADE_CUT=N cuts the Edge off the broker N s
#                before step 4 (after step 3, whose /status needs the link), so the flushes from then
#                on land in the file unsent. An old Edge cut off the broker does not stop within
#                systemd's 90 s (it is killed, exit 137): step 4's check is RED, and the run goes on
#                through the upgrade, so the checks after the start show what the killed stop lost.
#                SIM_RIG_UPGRADE_CUT=100 is a cut longer than the 90 s stop timeout (the heartbeat's
#                TTL is 5 min, protocol.DataTTLFor; a screen's "as of", FeedAsOfAfter, 150 s).
#   rollback [WORK]            the pair put back after an upgrade (WORK, default the last one): the
#                              TAG builds, Core from step 0's dump, the Edge from the installer's
#                              backup taken at step 8; checked that Core is as dumped and the old
#                              pair counts again. Each step timed.
#   judge-flip [WORK]          the flip's checks judged again from an upgrade's run folder (WORK,
#                              default the last one), with no stack.
#
# Inputs (paths only; never commit them, nor anything read from them: the repo is public):
#   SIM_RIG_PLANT_EDGE_DB    a copy of a plant Edge's database (shingoedge.db)
#   SIM_RIG_PLANT_CORE_DUMP  a copy of the same plant Core's database dump (pg_dump -Fc)
# The verb copies both into its run folder and reads only its copies. Each input's sha256 is taken
# before the copy and again as the verb ends; a moved input is a RED check.
# Waits (wall seconds): SIM_RIG_UPGRADE_WARM (default 90) the TAG line counts before step 0;
#   SIM_RIG_UPGRADE_LAG (default 20) Core held behind before the stop (running);
#   SIM_RIG_UPGRADE_IDLE (default 15) the line idle before step 3 (idle; the flush window is 5 s);
#   SIM_RIG_UPGRADE_CUT (default 0) the Edge off the broker before step 4 (running; 0: no cut);
#   SIM_RIG_UPGRADE_TICK (default 2s) each sim process's stroke interval;
#   SIM_RIG_HISTORY_WAIT (default 900) for the readings history to reach Core after the start;
#   SIM_RIG_UPGRADE_SETTLE (default 120) for Core's corrections sender while one is due (the flip).
#
# What the rig cannot run literally, what it does instead, and why it is the same test:
#   step 0   "the day before" is the minute before step 1. Both installers on one release is this
#            tree's images, built before step 0. Core is paused for its dump so the row counts the
#            rollback compares with are the dump's (a plant dump runs with Core up: pg_dump reads one
#            snapshot either way).
#   step 1   the marker is touched in the Edge's container. No ExecStopPost runs there, so nothing
#            reads it; the marker only says whether Teams is told of the stop, nothing on the
#            counting path, so its absence changes no number the rehearsal checks.
#   step 4   `systemctl stop` is `docker compose stop -t 90` (SIGTERM, then a kill at systemd's
#            default 90 s stop timeout); `is-active` is the container's state and exit code. The Edge
#            runs the same shutdown on SIGTERM, so its deferred stops run as on the Pi.
#   step 5   the sqlite3 CLI runs in a tools container on the Edge's volume, with the procedure's SQL.
#   step 7   install-core.sh is this tree's Core image started on the same database: its migrations
#            run at the start, as the installer's start runs them. The installer's config backup and
#            unit file are not rehearsed.
#   step 8   install-edge.sh is the Edge's /data tarred after the stop (the installer's backup),
#            then this tree's Edge started on the same volume: its migrations run at open.
#   the PLC  a TAG pair from before the kept fake PLC (simwarlink.NewKeptFakeClient) holds its
#            counters in the Edge's process, so they restart at 0 with each of its Edges. This tree's
#            Edge keeps them in /data/sim-plc.json, which such a pair never wrote, so it too starts
#            at 0 at step 8: the first poll after the start reads a counter reset, not the strokes
#            made during the outage (CS9 R3 is not rehearsed here), and the plant's last counts read
#            as a reset at the seed.
#   the sim  Core and the Edge run sim builds at speed 1 with no sim operator; the fake PLC's
#            processes are the seed's enabled reporting points, written into the run folder only.

UP_TAB="$(printf '\t')"
UP_WORK=""
UP_TOOLS=""
UP_STEP=""
UP_STEP_T0=0
UP_HELD=0 UP_RED=0 UP_NOINPUT=0 UP_NOTEX=0
UP_CHECKS=checks.tsv

now_ms() { local t=${EPOCHREALTIME/[.,]/}; echo $((10#$t / 1000)); }
fmt_ms() { printf '%d.%03ds' $(($1 / 1000)) $(($1 % 1000)); }

# rec FILE LINE...: LINE appended to the run folder's FILE (not on a dry run).
rec() { local f=$1; shift; [ "$DRY" = 1 ] || printf '%s\n' "$@" >>"$UP_WORK/$f"; }

# step N WORDS: the previous step's wall time recorded, and step N begun.
step() {
  step_end
  UP_STEP=$1 UP_STEP_T0=$(now_ms)
  say "step $1: $2"
}
step_end() {
  [ -n "$UP_STEP" ] || return 0
  local ms=$(($(now_ms) - UP_STEP_T0))
  say "step $UP_STEP took $(fmt_ms "$ms")"
  rec steps.tsv "$UP_STEP$UP_TAB$ms"
  UP_STEP=""
}

# The four outcomes of a check. A check that had no input never reads as held.
held() { UP_HELD=$((UP_HELD + 1)); say "HELD $1: $2"; rec "$UP_CHECKS" "HELD$UP_TAB$1$UP_TAB$2"; }
red() { UP_RED=$((UP_RED + 1)); say "RED $1: $2"; rec "$UP_CHECKS" "RED$UP_TAB$1$UP_TAB$2"; }
noinput() { UP_NOINPUT=$((UP_NOINPUT + 1)); say "NO INPUT $1: $2"; rec "$UP_CHECKS" "NO INPUT$UP_TAB$1$UP_TAB$2"; }
notex() { UP_NOTEX=$((UP_NOTEX + 1)); say "NOT EXERCISED $1: $2"; rec "$UP_CHECKS" "NOT EXERCISED$UP_TAB$1$UP_TAB$2"; }
# dry NAME: true on a dry run, which prints the check and evaluates none.
dry() { if [ "$DRY" = 1 ]; then echo "+ check $1" >&2; return 0; fi; return 1; }

compose() { docker compose -p "$PROJECT" -f docker-compose.dev.yml ${PORTS_YML:+-f "$PORTS_YML"} "$@"; }
# pg SQL: Core's database, tab-separated rows, no header; stops on an error.
pg() { read_cmd "<pg>" docker compose -p "$PROJECT" -f docker-compose.dev.yml ${PORTS_YML:+-f "$PORTS_YML"} exec -T postgres psql -U shingocore -d shingocore -At -q -F "$UP_TAB" -v ON_ERROR_STOP=1 -c "$1"; }
# pg_stdin: psql reading its statements on stdin (a temp table and a COPY need one session).
pg_stdin() { compose exec -T postgres psql -U shingocore -d shingocore -At -q -F "$UP_TAB" -v ON_ERROR_STOP=1; }
# edge_db SQL: the Edge's database file in its volume, by the sqlite3 CLI, read-only.
edge_db() { read_cmd "<sqlite>" docker run --rm -v "${PROJECT}_edge-data:/data" "$UP_TOOLS" sqlite3 -readonly -separator "$UP_TAB" /data/shingoedge.db "$1"; }
# seed_db SQL: the run folder's copy of the plant Edge's database, read-only.
seed_db() { read_cmd "<sqlite>" docker run --rm -v "$UP_WORK/seed:/seed" "$UP_TOOLS" sqlite3 -readonly -separator "$UP_TAB" /seed/edge.db "$1"; }

# tools: an image with the sqlite3 CLI, jq and tar, built once.
tools() {
  UP_TOOLS="$IMG_REPO:tools"
  if [ "$DRY" = 1 ]; then echo "+ docker build -t $UP_TOOLS - (alpine:3.19, sqlite jq tar)" >&2; return 0; fi
  docker image inspect "$UP_TOOLS" >/dev/null 2>&1 && return 0
  printf 'FROM alpine:3.19\nRUN apk add --no-cache sqlite jq tar\n' | docker build -q -t "$UP_TOOLS" - >/dev/null \
    || die "the tools image ($UP_TOOLS) did not build"
}

# status_field NAME: a number off the Edge's GET /status (empty when it does not answer).
STATUS_JSON=""
status_read() {
  if [ "$DRY" = 1 ]; then echo "+ curl $EDGE/status" >&2; STATUS_JSON=""; return 0; fi
  STATUS_JSON="$(curl -s -m 10 "$EDGE/status" 2>/dev/null)"
}
status_field() { printf '%s' "$STATUS_JSON" | sed -n "s/.*\"$1\":\([0-9]*\).*/\1/p"; }
status_state() { printf '%s' "$STATUS_JSON" | sed -n 's/.*"station_log":{"state":"\([a-z_]*\)".*/\1/p'; }
# log_unsent STATION: the rows of the Edge's live era (STATUS_JSON's station_log head) that Core's
# copy does not hold yet; empty when /status names no era or head. Read off Core's copy, not
# /status's behind (moved only by a heartbeat ack) nor production_ticks_pending (D24 may drop it).
log_unsent() {
  local lg era head core
  lg="$(printf '%s' "$STATUS_JSON" | grep -oE '"station_log":\{[^}]*\}')"
  era="$(printf '%s' "$lg" | sed -n 's/.*"era":\(-\{0,1\}[0-9]*\).*/\1/p')"
  head="$(printf '%s' "$lg" | sed -n 's/.*"head":\([0-9]*\).*/\1/p')"
  [ -n "$era" ] && [ -n "$head" ] || return 0
  core="$(pg "SELECT COALESCE(max(id), 0) FROM station_log WHERE station_uid = '$1' AND era = $era")"
  [ -n "$core" ] || return 0
  echo $((head - core))
}
status_line() {
  status_read
  if [ "$DRY" = 1 ]; then echo "outbox_depth=<n> dead_letters=<n> production_ticks_pending=<n> station_log=<state>"; return 0; fi
  printf 'outbox_depth=%s dead_letters=%s production_ticks_pending=%s station_log=%s\n' \
    "$(status_field outbox_depth)" "$(status_field dead_letters)" "$(status_field production_ticks_pending)" "$(status_state)"
}

# board_build: the build the Edge's board is served by (the SSE stream's connected word).
board_build() {
  if [ "$DRY" = 1 ]; then echo "+ curl $EDGE/events (the connected word's build)" >&2; echo "<build>"; return 0; fi
  curl -s -N -m 3 "$EDGE/events" 2>/dev/null | sed -n 's/^data: {"build":"\([^"]*\)".*/\1/p' | head -n 1
}

# sim_lines VERB: each seed process's line on the fake PLC (overrun on, or loading paused).
sim_lines() {
  local plc tag
  if [ "$DRY" = 1 ]; then echo "+ curl -X POST $EDGE/api/sim/$1 (each seed process)" >&2; return 0; fi
  while IFS="$UP_TAB" read -r plc tag; do
    [ -n "$plc" ] || continue
    case "$1" in
      overrun) http POST "$EDGE/api/sim/overrun" "{\"plc_name\":\"$plc\",\"on\":true}" >/dev/null || say "overrun on $plc refused" ;;
      pause) http POST "$EDGE/api/sim/pause-loading" "{\"plc_name\":\"$plc\",\"tag_name\":\"$tag\",\"paused\":true}" >/dev/null || say "pause of $plc refused" ;;
    esac
  done <"${UP_WORK}/processes.tsv"
}

# kafka_offsets: Core's committed offset and the log's end on shingo.orders (partition 0).
kafka_offsets() {
  if [ "$DRY" = 1 ]; then echo "+ kafka-consumer-groups.sh --describe --group shingocore" >&2; echo "0 0"; return 0; fi
  compose exec -T kafka /opt/kafka/bin/kafka-consumer-groups.sh --bootstrap-server localhost:9092 \
    --describe --group shingocore 2>/dev/null | awk '$2 == "shingo.orders" && $3 == 0 { print $4, $5 }'
}
kafka_end() {
  if [ "$DRY" = 1 ]; then echo "+ kafka-get-offsets.sh shingo.orders" >&2; echo 0; return 0; fi
  compose exec -T kafka /opt/kafka/bin/kafka-get-offsets.sh --bootstrap-server localhost:9092 \
    --topic shingo.orders --partitions 0 2>/dev/null | awk -F: '{ print $3 }'
}
# kafka_read FROM N: N messages of shingo.orders from offset FROM, one JSON envelope a line.
kafka_read() {
  if [ "$DRY" = 1 ]; then echo "+ kafka-console-consumer.sh --topic shingo.orders --offset $1 --max-messages $2" >&2; return 0; fi
  [ "$2" -gt 0 ] || return 0
  compose exec -T kafka /opt/kafka/bin/kafka-console-consumer.sh --bootstrap-server localhost:9092 \
    --topic shingo.orders --partition 0 --offset "$1" --max-messages "$2" --timeout-ms 60000 2>/dev/null
}
# jqf FILTER [ARGS]: jq in the tools image on stdin.
jqf() { docker run --rm -i "$UP_TOOLS" jq -r "$@"; }

# core_counts FILE: every table of Core's public schema with its exact row count.
core_counts() {
  if [ "$DRY" = 1 ]; then echo "+ count every Core table into $1" >&2; return 0; fi
  printf '%s\n' "SELECT format('SELECT %L, count(*) FROM %I.%I', c.relname, n.nspname, c.relname)
      FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
     WHERE n.nspname = 'public' AND c.relkind IN ('r', 'p') AND NOT c.relispartition ORDER BY 1 \\gexec" \
    | pg_stdin >"$1" || die "the table counts failed"
}

# ── upgrade ──────────────────────────────────────────────────────────────────────────────────────

verb_upgrade() {
  [ $# -eq 2 ] || usage
  local tag=$1 mode=$2
  case "$mode" in idle | running) ;; *) die "mode $mode: want idle or running" ;; esac
  [ "$EDGE_SVC" = edge ] || die "the upgrade runs EDGE 1's pair; unset SIM_RIG_EDGE"
  git rev-parse -q --verify "refs/tags/$tag" >/dev/null || die "no tag $tag"
  local edb="${SIM_RIG_PLANT_EDGE_DB:-}" cdump="${SIM_RIG_PLANT_CORE_DUMP:-}"
  if [ -z "$edb" ] || [ -z "$cdump" ]; then
    die "no input: the upgrade seeds from copies of one plant's databases; set SIM_RIG_PLANT_EDGE_DB and SIM_RIG_PLANT_CORE_DUMP (paths only, never committed)"
  fi
  if [ "$DRY" != 1 ]; then
    [ -s "$edb" ] || die "no input: SIM_RIG_PLANT_EDGE_DB=$edb is no file with data"
    [ -s "$cdump" ] || die "no input: SIM_RIG_PLANT_CORE_DUMP=$cdump is no file with data"
  fi
  export MSYS_NO_PATHCONV=1
  local warm="${SIM_RIG_UPGRADE_WARM:-90}" lag="${SIM_RIG_UPGRADE_LAG:-20}" idle="${SIM_RIG_UPGRADE_IDLE:-15}" cut="${SIM_RIG_UPGRADE_CUT:-0}"
  local tick="${SIM_RIG_UPGRADE_TICK:-2s}" hwait="${SIM_RIG_HISTORY_WAIT:-900}"
  local img="$IMG_REPO:$tag" old_yml new_yml st sha_before

  UP_WORK="$DIR/upgrade-$tag-$mode-$(date -u +%Y%m%dT%H%M%SZ)"
  run mkdir -p "$UP_WORK/seed" "$UP_WORK/etc/old" "$UP_WORK/etc/new"
  if [ "$DRY" != 1 ]; then
    UP_WORK="$(hostpath "$UP_WORK")"
    printf '%s\n' "$UP_WORK" >"$DIR/upgrade-latest"
    printf '%s\n' "$tag" >"$UP_WORK/tag"
    printf '%s\n' "$mode" >"$UP_WORK/mode"
  fi
  old_yml="$UP_WORK/old.yml" new_yml="$UP_WORK/new.yml"
  old() { dc -f "$old_yml" "$@"; }
  new() { dc -f "$new_yml" "$@"; }
  say "upgrade $tag $mode: the run's folder is $UP_WORK"

  # ── Setup (the rig's, not the procedure's) ──
  say "setup: the inputs' sha256, then copies; only the copies are read"
  if [ "$DRY" = 1 ]; then
    echo "+ sha256sum $edb $cdump" >&2
    echo "+ cp $edb $UP_WORK/seed/edge.db; cp $cdump $UP_WORK/seed/core.dump" >&2
  else
    sha_before="$(sha256sum "$edb" "$cdump" | awk '{ print $1 }')" || die "sha256sum of the inputs failed"
    printf '%s\n' "$sha_before" >"$UP_WORK/inputs.sha256"
    cp "$edb" "$UP_WORK/seed/edge.db" && cp "$cdump" "$UP_WORK/seed/core.dump" || die "the copy failed"
    [ "$(sha256sum "$UP_WORK/seed/edge.db" "$UP_WORK/seed/core.dump" | awk '{ print $1 }')" = "$sha_before" ] \
      || die "the copies' sha256 is not the inputs'"
    # shellcheck disable=SC2064 # the paths are fixed now
    trap "up_inputs_unchanged '$edb' '$cdump'" EXIT
  fi

  say "setup: images (the $tag pair's $img, this tree's, the tools')"
  tools
  if [ "${SIM_RIG_NO_BUILD:-0}" != 1 ] || { [ "$DRY" != 1 ] && ! docker image inspect "$img" >/dev/null 2>&1; }; then
    if [ "$DRY" = 1 ]; then
      echo "+ git archive --format=tar $tag | docker build -f Dockerfile.dev -t $img -" >&2
    else
      git archive --format=tar "$tag" | docker build -q -f Dockerfile.dev -t "$img" - >"$UP_WORK/build-$tag.log" 2>&1 \
        || die "the $tag image did not build: $UP_WORK/build-$tag.log"
    fi
  fi
  if [ "${SIM_RIG_NO_BUILD:-0}" != 1 ]; then
    dc build core edge || die "this tree's images did not build"
  fi

  say "setup: the station and its processes from the seed copy; the pairs' configs"
  st="$(seed_db "SELECT json_extract(CAST(payload AS TEXT), '\$.src.station') FROM outbox WHERE json_extract(CAST(payload AS TEXT), '\$.src.role') = 'edge' ORDER BY id DESC LIMIT 1")"
  [ -n "$st" ] || die "no input: the seed Edge's outbox names no station"
  if [ "$DRY" = 1 ]; then
    echo "+ write $UP_WORK/processes.tsv, $UP_WORK/etc/{old,new}/shingo{core,edge}.yaml, $old_yml, $new_yml" >&2
  else
    printf '%s\n' "$st" >"$UP_WORK/station"
    seed_db "SELECT DISTINCT plc_name, tag_name FROM reporting_points WHERE enabled = 1 AND plc_name <> '' AND tag_name <> '' ORDER BY 1, 2" \
      >"$UP_WORK/processes.tsv"
    [ -s "$UP_WORK/processes.tsv" ] || die "no input: the seed Edge has no enabled reporting point"
    up_configs "$tag" "$st" "$tick" "$img"
  fi

  say "setup: the $PROJECT stack from nothing, Core's copy restored, the Edge's copy in its volume"
  refuse_running
  dc --profile tools down -v --remove-orphans
  run bash scripts/sim-anchor.sh mint || die "anchor"
  dc up -d --wait postgres kafka || die "postgres and kafka did not come up"
  up_restore_core "$UP_WORK/seed/core.dump" restore-seed.log
  old run --rm --no-deps -v "$UP_WORK/seed:/seed" --entrypoint sh edge \
    -c 'rm -f /data/shingoedge.db /data/shingoedge.db-wal /data/shingoedge.db-shm /data/shingoedge.db-journal && cp /seed/edge.db /data/shingoedge.db' \
    || die "the Edge's copy did not go into its volume"
  up_seed_read "$st"

  say "setup: the $tag pair on the seed"
  old up -d --no-deps --no-build core || die "the $tag Core did not start"
  wait_up "$CORE/login" "the $tag Core" 600
  old up -d --no-deps --no-build edge || die "the $tag Edge did not start"
  wait_up "$EDGE/status" "the $tag Edge" 300
  sim_lines overrun
  local build_old warm_at
  build_old="$(board_build)"
  warm_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  say "setup: the $tag line counts for $warm s (board build $build_old)"
  pause "$warm"
  up_warm_check "$st" "$warm_at" "$mode"

  # ── The procedure ──
  step 0 "the day before: one release for both installers (this tree's images), and Core's dump"
  local t0
  old pause core || die "pause core failed"
  if [ "$DRY" = 1 ]; then
    echo "+ pg_dump -U shingocore -d shingocore -Fc > $UP_WORK/core-step0.dump" >&2
  else
    compose exec -T postgres pg_dump -U shingocore -d shingocore -Fc >"$UP_WORK/core-step0.dump" || die "pg_dump failed"
  fi
  core_counts "$UP_WORK/core-step0-counts.tsv"
  t0="$(pg "SELECT to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS\"Z\"')")"
  rec step0.tsv "at$UP_TAB$t0" "core_max_snapshot$UP_TAB$(pg "SELECT COALESCE(max(edge_snapshot_id), 0) FROM cell_part_events WHERE station_uid = '$st'")" \
    "schema$UP_TAB$(pg "SELECT max(version) FROM schema_migrations")"
  pg "SELECT scope_key, epoch, last_seq, COALESCE(applied_net::text, 'NULL') FROM inventory_delta_dedup WHERE station_uid = '$st' AND scope_kind = 'bin'" \
    | { if [ "$DRY" = 1 ]; then cat >/dev/null; else cat >"$UP_WORK/step0-dedup.tsv"; fi; }
  old unpause core || die "unpause core failed"
  say "step 0: dump $UP_WORK/core-step0.dump at $t0"

  if [ "$mode" = running ]; then
    step F2 "(the rig's, not the procedure's) Core stopped $lag s before the stop, the line running, so the broker holds deltas and ticks Core has not applied"
    old stop core || die "stop core failed"
    pause "$lag"
  fi

  step 1 "the deploy marker (sudo touch /run/shingo-deploy-in-progress)"
  old exec -T edge touch /run/shingo-deploy-in-progress || die "the marker"
  say "step 1: the rig runs no ExecStopPost, so nothing reads the marker here"

  if [ "$mode" = idle ]; then
    step 2 "the line idle for at least the flush window (5 s): loading paused, $idle s"
    sim_lines pause
    pause "$idle"
  else
    step 2 "skipped: the line runs through the stop"
  fi

  step 3 "/status: outbox_depth, dead_letters, production_ticks_pending"
  local s3 i
  s3="$(status_line)"
  if [ "$mode" = idle ] && [ "$DRY" != 1 ]; then
    for i in $(seq 1 15); do
      case "$s3" in "outbox_depth=0 dead_letters=0 production_ticks_pending=0 "*) break ;; esac
      pause 2; s3="$(status_line)"
    done
  fi
  say "step 3: $s3"
  rec step3.txt "$s3"
  case "$s3" in *" dead_letters=0 "* | *"<n>"*) ;; *) die "step 3: dead letters ($s3): stop and look" ;; esac

  if [ "$mode" = running ] && [ "$cut" != 0 ]; then
    step L "(the rig's, not the procedure's) the Edge off the broker $cut s before the stop, the line running, so the flushes from then on land in the file unsent"
    LINK_CID="$(container edge)"
    trap "link_restore; up_inputs_unchanged '$edb' '$cdump'" EXIT
    run docker network disconnect "$NET" "$LINK_CID" || die "could not cut the Edge off $NET"
    pause "$cut"
  fi

  step 4 "stop the Edge (sudo systemctl stop shingo-edge; systemctl is-active prints inactive)"
  local t4 cid state stop_ms
  t4=$(now_ms)
  old stop -t 90 edge || die "stop edge failed"
  stop_ms=$(($(now_ms) - t4))
  cid="$(container edge)"
  state="$(read_cmd "exited 0" docker inspect -f '{{.State.Status}} {{.State.ExitCode}}' "$cid")"
  say "step 4: is-active: the container is $state, $(fmt_ms "$stop_ms") after the stop began"
  rec step4.tsv "state$UP_TAB$state" "stop_ms$UP_TAB$stop_ms" "cut_s$UP_TAB$cut"
  # A stop that is not clean is what systemd's kill at 90 s leaves (is-active should print failed,
  # not inactive). The procedure has no step for it; the run goes on as a person who goes on would,
  # so the checks after the start show what the killed stop lost.
  if [ "$state" = "exited 0" ]; then
    dry "4 stop" || held "4 stop" "the Edge stopped cleanly in $(fmt_ms "$stop_ms")"
  else
    red "4 stop" "the Edge did not stop cleanly (the container is $state after $(fmt_ms "$stop_ms"); is-active would not print inactive): its deferred stops did not all run (the final flush, the tick cursor's write), and the run goes on to show what that loses"
  fi
  link_restore

  step 5 "read the file with no writer on it (sqlite3, the procedure's three queries)"
  up_step5 "$mode"

  step 6 "cross-check on Core: inventory_delta_dedup against step 5, cell_part_events' max snapshot against the cursor"
  up_step6 "$st"

  step 7 "upgrade Core (install-core.sh: the service stopped, this build started, its migrations at the start)"
  local t7 no_handler
  [ "$mode" = running ] || { old stop core || die "stop core failed"; }
  up_core_stopped_reads "$st" "$t0"
  t7="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  new up -d --no-deps --no-build core || die "this tree's Core did not start"
  wait_up "$CORE/login" "this tree's Core" 600
  no_handler="$(read_cmd 0 sh -c "docker compose -p '$PROJECT' -f docker-compose.dev.yml ${PORTS_YML:+-f '$PORTS_YML'} logs --since '$t7' core 2>&1 | grep -c 'no handler registered for subject'")"
  say "step 7: this tree's Core answers; 'no handler registered for subject' lines in its log: $no_handler"
  rec step7.tsv "no_handler$UP_TAB$no_handler"

  step 8 "upgrade the Edge (install-edge.sh: the database tarred after the stop, this build started, R1 and R2 on open)"
  local t8 o8
  run docker run --rm -v "${PROJECT}_edge-data:/data" -v "$UP_WORK:/out" "$UP_TOOLS" tar czf /out/edge-pre-install.tar.gz -C /data . \
    || die "the installer's backup (the tar of /data) failed"
  o8="$(kafka_end)"
  t8=$(now_ms)
  new up -d --no-deps --no-build edge || die "this tree's Edge did not start"
  wait_up "$EDGE/status" "this tree's Edge" 600
  say "step 8: this tree's Edge answers $(fmt_ms $(($(now_ms) - t8))) after its start: $(status_line)"
  rec step8.tsv "kafka_from$UP_TAB$o8" "first_answer_ms$UP_TAB$(($(now_ms) - t8))"

  step 9 "checks after the start"
  up_step9 "$st" "$t4" "$t8" "$o8" "$hwait" "$build_old" "$mode"
  step_end

  up_r1 "$st" "$mode"
  up_r2 "$st" "$mode"
  up_sim11 "$st" "$t0"
  up_flip_reads "$st" "$t7"
  [ "$DRY" = 1 ] || up_flip_judge "$st" "$mode"
  up_summary "$tag" "$mode"
}

# up_inputs_unchanged EDGE_DB CORE_DUMP: the inputs' sha256 as the verb ends, against the one taken
# before the copy (the EXIT trap: it runs on a STOP too).
up_inputs_unchanged() {
  local now
  now="$(sha256sum "$1" "$2" | awk '{ print $1 }')"
  if [ "$now" = "$(cat "$UP_WORK/inputs.sha256")" ]; then
    say "the inputs' sha256 is as before the copy: nothing wrote to them"
  else
    say "RED inputs: an input's sha256 moved during the run: $1 or $2 was written"
    exit 1
  fi
}

# up_configs TAG STATION TICK IMG: the configs both pairs run on and the compose overrides that
# mount them. Core's is each build's own dev config at speed 1; the Edge's names the plant's station
# and the seed's enabled reporting points as the fake PLC's processes, with no sim operator.
up_configs() {
  local tag=$1 st=$2 tick=$3 img=$4 plc tag_name d
  git show "$tag:shingo-core/shingocore.dev.yaml" | sed 's/^  speed: 10\.0$/  speed: 1.0/' >"$UP_WORK/etc/old/shingocore.yaml"
  sed 's/^  speed: 10\.0$/  speed: 1.0/' shingo-core/shingocore.dev.yaml >"$UP_WORK/etc/new/shingocore.yaml"
  for d in old new; do
    grep -q '^  speed: 1\.0$' "$UP_WORK/etc/$d/shingocore.yaml" || die "the $d Core config has no '  speed: 10.0' line to set to 1"
    {
      printf '%s\n' "station_uid: \"$st\"" "database_path: /data/shingoedge.db" "core_api: http://core:8083" \
        "warlink:" "  enabled: false" "  mode: poll" \
        "web:" "  host: 0.0.0.0" "  port: 8081" "  session_secret: dev-only-not-a-real-secret" \
        "messaging:" "  kafka:" "    brokers:" "      - kafka:9092" "  dispatch_topic: shingo.dispatch" \
        "  orders_topic: shingo.orders" "  ephemeral_topic: shingo.ephemeral" "  outbox_drain_interval: 5s" \
        "sim:" "  enabled: true" "  seed: 1" "  speed: 1.0" "  operators:" "    enabled: false" "  processes:"
      while IFS="$UP_TAB" read -r plc tag_name; do
        printf '%s\n' "    - plc_name: \"$plc\"" "      tag_name: \"$tag_name\"" "      tick_interval: $tick" "      uop_per_tick: 1"
      done <"$UP_WORK/processes.tsv"
    } >"$UP_WORK/etc/$d/shingoedge.yaml"
  done
  printf '%s\n' "services:" \
    "  core:" "    image: \"$img\"" "    pull_policy: never" \
    "    command: [\"shingocore\", \"--config\", \"/etc/shingo/rig/shingocore.yaml\"]" \
    "    volumes: [\"$UP_WORK/etc/old:/etc/shingo/rig:ro\"]" \
    "  edge:" "    image: \"$img\"" "    pull_policy: never" \
    "    command: [\"shingoedge\", \"--config\", \"/etc/shingo/rig/shingoedge.yaml\"]" \
    "    volumes: [\"$UP_WORK/etc/old:/etc/shingo/rig:ro\"]" >"$UP_WORK/old.yml"
  printf '%s\n' "services:" \
    "  core:" "    command: [\"shingocore\", \"--config\", \"/etc/shingo/rig/shingocore.yaml\"]" \
    "    volumes: [\"$UP_WORK/etc/new:/etc/shingo/rig:ro\"]" \
    "  edge:" "    command: [\"shingoedge\", \"--config\", \"/etc/shingo/rig/shingoedge.yaml\"]" \
    "    volumes: [\"$UP_WORK/etc/new:/etc/shingo/rig:ro\"]" >"$UP_WORK/new.yml"
}

# up_restore_core DUMP LOG: Core's database recreated from DUMP (Core stopped). pg_restore's errors
# are kept in LOG and counted; the tables the checks read must be there.
up_restore_core() {
  local n t
  run compose exec -T postgres psql -U shingocore -d postgres -q -c "DROP DATABASE IF EXISTS shingocore WITH (FORCE)" || die "drop failed"
  run compose exec -T postgres psql -U shingocore -d postgres -q -c "CREATE DATABASE shingocore OWNER shingocore" || die "create failed"
  if [ "$DRY" = 1 ]; then
    echo "+ pg_restore -U shingocore -d shingocore --no-owner --no-privileges < $1" >&2
    return 0
  fi
  compose exec -T postgres pg_restore -U shingocore -d shingocore --no-owner --no-privileges <"$1" >"$UP_WORK/$2" 2>&1
  n="$(grep -c '^pg_restore: error:' "$UP_WORK/$2")"
  say "restore of $(basename "$1"): $n pg_restore error(s) ($UP_WORK/$2)"
  for t in edge_registry inventory_delta_dedup cell_part_events bins schema_migrations; do
    [ "$(pg "SELECT to_regclass('public.$t') IS NOT NULL")" = t ] || die "no input: Core's restored database has no $t"
  done
}

# up_seed_read STATION: the seed's own step 5 and 6, before either pair runs: where the copies
# already disagree (the dumps were taken minutes or hours apart). A scope whose units the run cannot
# account for is excused only when the seed had it apart (up_r1).
up_seed_read() {
  local st=$1 reg scopes ticks
  seed_db "SELECT scope_key, epoch, next_seq, net FROM inventory_delta_seq WHERE scope_kind = 'bin'" \
    | { if [ "$DRY" = 1 ]; then cat >/dev/null; else cat >"$UP_WORK/seed-edge-scopes.tsv"; fi; }
  pg "SELECT scope_key, epoch, last_seq, COALESCE(applied_net::text, 'NULL') FROM inventory_delta_dedup WHERE station_uid = '$st' AND scope_kind = 'bin'" \
    | { if [ "$DRY" = 1 ]; then cat >/dev/null; else cat >"$UP_WORK/seed-core-dedup.tsv"; fi; }
  reg="$(pg "SELECT count(*) FROM edge_registry WHERE station_uid = '$st'")"
  ticks="$(seed_db "SELECT count(*) FROM counter_snapshots WHERE delta > 0 AND style_id <> 0 AND recorded_at >= datetime('now', '-14 days')")"
  [ "$DRY" = 1 ] && return 0
  scopes="$(wc -l <"$UP_WORK/seed-edge-scopes.tsv" | tr -d ' ')"
  [ "$reg" = 1 ] || die "no input: Core's copy has no edge_registry row for the seed's station"
  [ "$scopes" -gt 0 ] || die "no input: the seed Edge holds no bin scope (inventory_delta_seq): R1 would have nothing to carry"
  [ "$ticks" -gt 0 ] || die "no input: the seed Edge holds no shippable snapshot in 14 days: R2 would have nothing to ship"
  awk -F"$UP_TAB" -v OFS="$UP_TAB" 'NR == FNR { a[$1 FS $2] = $4; next }
    { k = $1 FS $2; core = (k in a) ? a[k] : 0; if (core == "NULL") next; print $1, $2, $4 - core }' \
    "$UP_WORK/seed-core-dedup.tsv" "$UP_WORK/seed-edge-scopes.tsv" >"$UP_WORK/seed-gap.tsv"
  say "seed: $scopes bin scope(s) at the Edge, $ticks shippable snapshot(s) in 14 days; $(awk -F"$UP_TAB" '
    $3 > 0 { a++; au += $3 } $3 < 0 { b++; bu -= $3 } $3 == 0 { s++ }
    END { printf "%d square, %d with the Edge ahead (%d units), %d with Core ahead (%d units)", s, a, au, b, bu }' "$UP_WORK/seed-gap.tsv"), $(awk -F"$UP_TAB" '$4 == "NULL"' "$UP_WORK/seed-core-dedup.tsv" | wc -l | tr -d ' ') with no applied_net at Core (unanchored: not compared)"
  say "seed: the Edge's tick cursor $(seed_db "SELECT COALESCE((SELECT last_id FROM production_tick_cursor WHERE id = 1), 0)"), newest snapshot $(seed_db "SELECT COALESCE(max(id), 0) FROM counter_snapshots"); Core's newest snapshot $(pg "SELECT COALESCE(max(edge_snapshot_id), 0) FROM cell_part_events WHERE station_uid = '$st'")"
}

# up_warm_check STATION SINCE MODE: the TAG line counted in the warm, or the run has no input.
up_warm_check() {
  local ticks deltas
  dry "warm: the line counted" && return 0
  ticks="$(pg "SELECT count(*) FROM cell_part_events WHERE station_uid = '$1' AND recorded_at >= '$2'")"
  deltas="$(pg "SELECT count(*) FROM inventory_delta_dedup WHERE station_uid = '$1' AND scope_kind = 'bin' AND updated_at >= '$2'")"
  say "warm: Core took $ticks tick(s) and moved $deltas bin scope(s) from the $1 line since $2"
  [ "$ticks" -gt 0 ] || die "no input: the line made no stroke Core holds in the warm (the fake PLC's readiness gate held every process?)"
  [ "$3" = idle ] || [ "$deltas" -gt 0 ] || die "no input: no cart was charged in the warm, so a stop mid-stroke leaves no delta to carry"
}

# up_step5 MODE: the procedure's three queries, recorded as they print, then the rig's own reads of
# the same file (the checks' inputs). The third reads every bin scope at its bin's latest epoch, what
# R1 carries: a window on updated_at would drop the scopes of a bin that drew nothing in it.
up_step5() {
  local q1 q2 q3 unsent head
  q1="SELECT msg_type, count(*) FROM outbox WHERE sent_at IS NULL GROUP BY msg_type;"
  q2="SELECT count(*) FROM counter_snapshots WHERE id > COALESCE((SELECT last_id FROM production_tick_cursor WHERE id = 1), 0) AND delta > 0 AND style_id <> 0;"
  q3="SELECT s.scope_key, s.epoch, s.next_seq, s.net FROM inventory_delta_seq s WHERE s.scope_kind = 'bin' AND s.epoch = (SELECT max(t.epoch) FROM inventory_delta_seq t WHERE t.scope_kind = 'bin' AND t.scope_key = s.scope_key);"
  edge_db "$q1" | { if [ "$DRY" = 1 ]; then cat >/dev/null; else cat >"$UP_WORK/step5-1.tsv"; fi; }
  edge_db "$q2" | { if [ "$DRY" = 1 ]; then cat >/dev/null; else cat >"$UP_WORK/step5-2.tsv"; fi; }
  edge_db "$q3" | { if [ "$DRY" = 1 ]; then cat >/dev/null; else cat >"$UP_WORK/step5-3.tsv"; fi; }
  # The rig's reads: unsent bin deltas by scope; the cursor; every shippable snapshot of 14 days;
  # every bin scope at every epoch; the seats and their carts.
  edge_db "SELECT json_extract(CAST(payload AS TEXT), '\$.p.data.bin_id'), json_extract(CAST(payload AS TEXT), '\$.p.data.epoch'),
      sum(json_extract(CAST(payload AS TEXT), '\$.p.data.delta')), count(*)
    FROM outbox WHERE sent_at IS NULL AND msg_type = 'inventory.bin_uop_delta' GROUP BY 1, 2" \
    | { if [ "$DRY" = 1 ]; then cat >/dev/null; else cat >"$UP_WORK/step5-unsent.tsv"; fi; }
  edge_db "SELECT id FROM counter_snapshots WHERE delta > 0 AND style_id <> 0 AND recorded_at >= datetime('now', '-14 days') ORDER BY id" \
    | { if [ "$DRY" = 1 ]; then cat >/dev/null; else cat >"$UP_WORK/step5-ticks.txt"; fi; }
  edge_db "SELECT scope_key, epoch, next_seq, net, updated_at FROM inventory_delta_seq WHERE scope_kind = 'bin'" \
    | { if [ "$DRY" = 1 ]; then cat >/dev/null; else cat >"$UP_WORK/step5-scopes.tsv"; fi; }
  edge_db "SELECT pn.id, pn.core_node_name, r.active_bin_id FROM process_nodes pn JOIN process_node_runtime_states r ON r.process_node_id = pn.id WHERE COALESCE(r.active_bin_id, 0) <> 0" \
    | { if [ "$DRY" = 1 ]; then cat >/dev/null; else cat >"$UP_WORK/step5-seats.tsv"; fi; }
  # The flip's inputs (up_flip_judge): the open catid holds by seat and part, which its migration
  # drops; and the head of the Edge's log, below which every row is the old build's ("0 0" on a
  # build with no log).
  edge_db "SELECT process_node_id, payload_code, sum(qty), count(*) FROM catid_holds WHERE resolved_at IS NULL GROUP BY 1, 2 ORDER BY 1, 2" \
    | { if [ "$DRY" = 1 ]; then cat >/dev/null; else cat >"$UP_WORK/step5-holds.tsv"; fi; }
  head="0${UP_TAB}0"
  if [ "$(edge_db "SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'station_log'")" = 1 ]; then
    head="$(edge_db "SELECT era, id FROM station_log WHERE era > 0 ORDER BY era DESC, id DESC LIMIT 1")"
  fi
  rec step5-loghead.tsv "${head:-0${UP_TAB}0}"
  rec step5.tsv "cursor$UP_TAB$(edge_db "SELECT COALESCE((SELECT last_id FROM production_tick_cursor WHERE id = 1), 0)")" \
    "schema$UP_TAB$(edge_db "SELECT max(version) FROM schema_migrations")"
  dry "step 5: what the stop left" && return 0
  say "step 5 (1) unsent outbox rows by type: $(awk -F"$UP_TAB" '{ printf "%s%s %s", sep, $1, $2; sep = ", " } END { if (!NR) printf "none" }' "$UP_WORK/step5-1.tsv")"
  say "step 5 (2) shippable snapshots above the tick cursor: $(cat "$UP_WORK/step5-2.tsv")"
  say "step 5 (3) bin scopes, each bin's latest epoch: $(wc -l <"$UP_WORK/step5-3.tsv" | tr -d ' '), net $(awk -F"$UP_TAB" '{ s += $4 } END { print s + 0 }' "$UP_WORK/step5-3.tsv"); of older epochs: $(($(wc -l <"$UP_WORK/step5-scopes.tsv") - $(wc -l <"$UP_WORK/step5-3.tsv")))"
  say "step 5 (the flip's): $(awk -F"$UP_TAB" '{ n += $4; q += $3; s[$1] = 1 } END { printf "%d open catid hold row(s) at %d seat(s), %d part(s)", n, length(s), q }' "$UP_WORK/step5-holds.tsv"); the log's head $(tr '\t' '/' <"$UP_WORK/step5-loghead.tsv")"
  unsent="$(awk -F"$UP_TAB" '{ n += $4 } END { print n + 0 }' "$UP_WORK/step5-unsent.tsv")"
  if [ "$1" = running ]; then
    if [ "$unsent" -gt 0 ] || [ "$(cat "$UP_WORK/step5-2.tsv")" -gt 0 ]; then
      held "step 5 mid-stroke" "the stop came mid-stroke: $unsent unsent bin delta(s), $(cat "$UP_WORK/step5-2.tsv") snapshot(s) above the cursor"
    else
      noinput "step 5 mid-stroke" "the Edge was not stopped mid-stroke: no unsent bin delta and no snapshot above the cursor"
    fi
  elif [ ! -s "$UP_WORK/step5-1.tsv" ] && [ "$(cat "$UP_WORK/step5-2.tsv")" = 0 ]; then
    held "step 5 idle" "the idle line left no unsent row and no snapshot above the cursor"
  else
    red "step 5 idle" "the idle line left unsent rows or snapshots above the cursor ($unsent unsent bin delta(s), $(cat "$UP_WORK/step5-2.tsv") above the cursor)"
  fi
}

# up_step6 STATION: the procedure's cross-check, scope by scope against step 5 (3).
up_step6() {
  local st=$1 c6 cursor
  pg "SELECT scope_key, epoch, last_seq, COALESCE(applied_net::text, 'NULL') FROM inventory_delta_dedup WHERE station_uid = '$st' AND scope_kind = 'bin'" \
    | { if [ "$DRY" = 1 ]; then cat >/dev/null; else cat >"$UP_WORK/step6-dedup.tsv"; fi; }
  c6="$(pg "SELECT COALESCE(max(edge_snapshot_id), 0) FROM cell_part_events WHERE station_uid = '$st'")"
  rec step6.tsv "core_max_snapshot$UP_TAB$c6"
  [ "$DRY" = 1 ] && return 0
  cursor="$(awk -F"$UP_TAB" '$1 == "cursor" { print $2 }' "$UP_WORK/step5.tsv")"
  say "step 6: scopes of step 5 (3) against Core's applied_net: $(awk -F"$UP_TAB" 'NR == FNR { a[$1 FS $2] = $4; next }
    { k = $1 FS $2; if (!(k in a)) m++; else if (a[k] == "NULL") u++; else if (a[k] == $4) e++; else if (a[k] < $4) b++; else h++ }
    END { printf "%d equal, %d Core behind, %d Core ahead, %d not at Core, %d unanchored", e, b, h, m, u }' \
    "$UP_WORK/step6-dedup.tsv" "$UP_WORK/step5-3.tsv")"
  say "step 6: Core's newest snapshot $c6 against the Edge's cursor $cursor ($(if [ "$c6" -ge "$cursor" ]; then echo "at or above"; else echo "below: Core lacks $((cursor - c6)) id(s) the Edge counts as shipped"; fi))"
}

# up_core_stopped_reads STATION T0: with no Core running, the inputs of the checks after the start:
# what Core applied, what the broker holds that it did not, its production before step 0, the
# retired carts, the era -1 count before, R2's gap below Core's last snapshot, and for the flip's
# checks each cart's count and generation and the ledger's last row.
up_core_stopped_reads() {
  local st=$1 t0=$2 cur end
  pg "SELECT scope_key, epoch, last_seq, COALESCE(applied_net::text, 'NULL') FROM inventory_delta_dedup WHERE station_uid = '$st' AND scope_kind = 'bin'" \
    | { if [ "$DRY" = 1 ]; then cat >/dev/null; else cat >"$UP_WORK/step7-dedup.tsv"; fi; }
  pg "SELECT id, uop_remaining, delta_epoch FROM bins ORDER BY id" \
    | { if [ "$DRY" = 1 ]; then cat >/dev/null; else cat >"$UP_WORK/step7-bins.tsv"; fi; }
  rec step7.tsv "ledger_max$UP_TAB$(pg "SELECT COALESCE(max(id), 0) FROM bin_uop_ledger")"
  pg "SELECT process_id, to_char(recorded_at AT TIME ZONE 'UTC', 'YYYY-MM-DD'), count(*), sum(delta) FROM cell_part_events
       WHERE station_uid = '$st' AND recorded_at < '$t0' AND recorded_at >= timestamptz '$t0' - interval '14 days' GROUP BY 1, 2 ORDER BY 1, 2" \
    | { if [ "$DRY" = 1 ]; then cat >/dev/null; else cat >"$UP_WORK/prod-before.tsv"; fi; }
  pg "SELECT id FROM bins WHERE status = 'retired' ORDER BY id" | { if [ "$DRY" = 1 ]; then cat >/dev/null; else cat >"$UP_WORK/retired-bins.txt"; fi; }
  local c7
  c7="$(pg "SELECT COALESCE(max(edge_snapshot_id), 0) FROM cell_part_events WHERE station_uid = '$st'")"
  rec step7.tsv "core_max_snapshot$UP_TAB$c7" \
    "era_minus1_before$UP_TAB$(pg "SELECT count(*) FROM station_log WHERE station_uid = '$st' AND era = -1" 2>/dev/null || echo 0)"
  # The shippable ticks at or below that snapshot Core has no row for (up_r2_below reports them),
  # read here: Core from v211 on drops cell_part_events as it starts.
  if [ "$DRY" = 1 ]; then
    echo "+ step 7: the shippable ticks at or below Core's last snapshot it has no cell_part_events row for" >&2
  else
    { printf '%s\n' "CREATE TEMP TABLE r2b(id bigint);" "COPY r2b FROM STDIN;"; awk -v c="${c7:-0}" '$1 <= c' "$UP_WORK/step5-ticks.txt"; printf '%s\n' '\.' \
      "SELECT count(*), COALESCE(min(id), 0), COALESCE(max(id), 0) FROM r2b WHERE NOT EXISTS (SELECT 1 FROM cell_part_events e WHERE e.station_uid = '$st' AND e.edge_snapshot_id = r2b.id);"; } \
      | pg_stdin >"$UP_WORK/step7-r2-below.tsv"
  fi
  read -r cur end <<<"$(kafka_offsets)"
  [ -n "${cur:-}" ] && [ -n "${end:-}" ] || die "Core's committed offset on shingo.orders could not be read"
  rec step7.tsv "kafka_committed$UP_TAB$cur" "kafka_end$UP_TAB$end"
  say "step 7: Core stopped; the broker holds $((end - cur)) message(s) on shingo.orders Core has not committed"
  [ "$DRY" = 1 ] && { kafka_read "$cur" "$((end - cur))"; return 0; }
  kafka_read "$cur" "$((end - cur))" >"$UP_WORK/broker.jsonl"
  jqf --arg st "$st" 'select(.src.station == $st and .p.subject == "inventory.bin_uop_delta") | .p.data
      | [.bin_id, .epoch, .sequence_id, .delta, (.net // "NULL")] | @tsv' <"$UP_WORK/broker.jsonl" >"$UP_WORK/broker-deltas.tsv"
  jqf --arg st "$st" 'select(.src.station == $st and .p.subject == "production.ticks") | .p.data.ticks[] | .edge_snapshot_id' \
    <"$UP_WORK/broker.jsonl" >"$UP_WORK/broker-ticks.txt"
  say "step 7: on the broker unapplied: $(wc -l <"$UP_WORK/broker-deltas.tsv" | tr -d ' ') bin delta(s), $(wc -l <"$UP_WORK/broker-ticks.txt" | tr -d ' ') tick(s)"
}

# up_step9 STATION T4 T8 KAFKA_FROM HISTORY_WAIT OLD_BUILD MODE: the procedure's checks after the start,
# with the floor's time without an Edge and R2's re-ship measured.
up_step9() {
  local st=$1 t4=$2 t8=$3 o8=$4 hwait=$5 build_old mode first="" state reg first_era="" t9="" i s9 want got before after rows pages tdone=""
  if dry "9 Edge /status starting to shipping; 9 registry schema_version and log_era; 9 one cutover row; 9 era -1 grows by step 5 (2); 9 the board's build"; then
    pg "SELECT schema_version, COALESCE(log_era::text, 'NULL') FROM edge_registry WHERE station_uid = '$st'" >/dev/null
    pg "SELECT count(*) FROM station_log WHERE station_uid = '$st' AND kind = 'cutover'" >/dev/null
    return 0
  fi
  build_old=$6 mode=$7
  for i in $(seq 1 300); do
    status_read
    state="$(status_state)"
    [ -n "$first" ] || first="${state:-none}"
    reg="$(pg "SELECT COALESCE(log_era::text, 'NULL') FROM edge_registry WHERE station_uid = '$st'")"
    [ -n "$first_era" ] || first_era="$reg"
    if [ "$state" = shipping ]; then t9=$(now_ms); break; fi
    sleep 1
  done
  if [ -n "$t9" ]; then
    held "9 Edge /status" "station_log.state shipping $(fmt_ms $((t9 - t8))) after the start (the first read: $first)"
    say "the floor was without an Edge from step 4 to the first shipping: $(fmt_ms $((t9 - t4)))"
    rec measure.tsv "floor_without_edge_ms$UP_TAB$((t9 - t4))" "start_to_shipping_ms$UP_TAB$((t9 - t8))"
  else
    red "9 Edge /status" "station_log.state never reached shipping in 300 s (first $first, last ${state:-none})"
  fi
  say "9: the registry's log_era on the first read after the start: $first_era (NULL there is F1, not a fault)"
  # The readings history (R2's re-ship). The shipper sends one page of it (500 rows) a ring, after
  # the live rows, and a ring is a row written or a Core answer: an idle Edge rings about once a
  # minute (the heartbeat's answer), a running line many times a second.
  #   idle     the line stays idle (loading paused again on the new Edge), and the wait is for R2's
  #            ticks only (those above Core's last snapshot at the stop in era -1), not the history;
  #   running  the line runs from the first shipping, as a plant's does, and the wait is for the
  #            whole history: the live rows Core's copy lacks under a page (log_unsent), Core's
  #            reader under 50 messages behind, and Core's era -1 still for 15 s.
  # Core's reader lag on shingo.orders is sampled every pass (history.tsv: ms after the start, era
  # -1 at Core, the live rows Core lacks, the lag).
  local c7 tfile miss lag lagmax=0 still=0 prev=-1 pend cur end
  before="$(awk -F"$UP_TAB" '$1 == "era_minus1_before" { print $2 }' "$UP_WORK/step7.tsv")"
  c7="$(awk -F"$UP_TAB" '$1 == "core_max_snapshot" { print $2 }' "$UP_WORK/step7.tsv")"
  tfile="$UP_WORK/r2-ticks.txt"
  awk -v c="$c7" '$1 > c' "$UP_WORK/step5-ticks.txt" >"$tfile"
  if [ "$mode" = running ]; then sim_lines overrun; else sim_lines pause; fi
  local passes=$((hwait / 5))
  # Idle, R2's ticks go on the history's first rings: three heartbeat answers bound the wait.
  [ "$mode" = running ] || [ "$passes" -le 36 ] || passes=36
  for i in $(seq 1 "$passes"); do
    status_read
    pend="$(log_unsent "$st")"
    after="$(pg "SELECT count(*) FROM station_log WHERE station_uid = '$st' AND era = -1")"
    read -r cur end <<<"$(kafka_offsets)"
    lag=$(( ${end:-0} - ${cur:-0} ))
    [ "$lag" -le "$lagmax" ] || lagmax=$lag
    rec history.tsv "$(($(now_ms) - t8))$UP_TAB$after$UP_TAB${pend:-?}$UP_TAB$lag"
    if [ "$mode" = idle ]; then
      miss="$({ printf '%s\n' "CREATE TEMP TABLE r2w(id bigint);" "COPY r2w FROM STDIN;"; cat "$tfile"; printf '%s\n' '\.' \
        "SELECT count(*) FROM r2w LEFT JOIN station_log s ON s.station_uid = '$st' AND s.era = -1 AND s.id = r2w.id WHERE s.id IS NULL;"; } | pg_stdin)"
      if [ "$miss" = 0 ]; then tdone=$(now_ms); break; fi
    else
      if [ "$after" = "$prev" ]; then still=$((still + 1)); else still=0; fi
      prev=$after
      if [ "$still" -ge 3 ] && [ "${pend:-1000}" -lt 500 ] && [ "$lag" -lt 50 ]; then tdone=$(now_ms); break; fi
    fi
    sleep 5
  done
  s9="$(status_line)"
  after="$(pg "SELECT count(*) FROM station_log WHERE station_uid = '$st' AND era = -1")"
  rows=$((after - before))
  pages="$(kafka_read "$o8" "$(($(kafka_end) - o8))" | jqf --arg st "$st" 'select(.src.station == $st and .p.subject == "log.page" and .p.data.era == -1) | .p.data.rows | length' | awk '{ n++; r += $1 } END { printf "%d page(s), %d row(s)", n, r }')"
  rec measure.tsv "history_rows$UP_TAB$rows" "history_pages$UP_TAB$pages" "core_reader_lag_max$UP_TAB$lagmax"
  if [ "$mode" = idle ]; then
    if [ -n "$tdone" ]; then
      say "9: R2's $(wc -l <"$tfile" | tr -d ' ') tick(s) above Core's last snapshot $c7 in era -1 $(fmt_ms $((tdone - t8))) after the start, the line idle; the history not waited for: $rows row(s) into era -1 by then ($pages on the wire); Core's reader at most $lagmax message(s) behind"
      rec measure.tsv "r2_ticks_done_ms$UP_TAB$((tdone - t8))"
    else
      say "9: R2's ticks above Core's last snapshot $c7 not all in era -1 in $((passes * 5)) s, the line idle ($miss missing; $rows row(s) into era -1, $pages); R2 below says which"
    fi
  elif [ -n "$tdone" ]; then
    say "R2's re-ship, the line running: $rows row(s) into era -1, $pages on the wire, the whole history done $(fmt_ms $((tdone - t8))) after the start (the last 15 s of it the wait for a still era -1); Core's reader at most $lagmax message(s) behind ($UP_WORK/history.tsv)"
    rec measure.tsv "history_done_ms$UP_TAB$((tdone - t8))"
  else
    red "9 history" "the readings history not done in $hwait s with the line running: $s9; era -1 took $rows row(s) ($pages); Core's reader at most $lagmax behind"
  fi
  if [ "$(status_field outbox_depth)" = 0 ] && [ "$(status_field dead_letters)" = 0 ]; then
    held "9 outbox" "outbox_depth 0 and dead_letters 0 ($s9)"
  else
    red "9 outbox" "outbox_depth and dead_letters not both 0: $s9"
  fi
  want="$(ls shingo-edge/store/migration_v*.go | sed -n 's/.*migration_v\([0-9]*\)\.go$/\1/p' | sort -n | tail -n 1)"
  got="$(pg "SELECT COALESCE(schema_version::text, 'NULL') || ' ' || COALESCE(log_era::text, 'NULL') FROM edge_registry WHERE station_uid = '$st'")"
  case "$got" in
    "$want NULL") red "9 registry" "schema_version $want but log_era still NULL after the start" ;;
    "$want "*) held "9 registry" "schema_version $want and log_era ${got#* }" ;;
    *) red "9 registry" "schema_version and log_era are $got; want $want and a non-NULL era" ;;
  esac
  got="$(pg "SELECT count(*) FROM station_log WHERE station_uid = '$st' AND kind = 'cutover'")"
  case "$got" in
    1) held "9 cutover" "one cutover row" ;;
    0) red "9 cutover" "no cutover row at Core (SELECT ... FROM station_log WHERE station_uid = <station> AND kind = 'cutover' gave 0): the K12 Edge migration that writes it, with R1's carry, is not on this tree" ;;
    *) red "9 cutover" "$got cutover rows; want one" ;;
  esac
  want="$(cat "$UP_WORK/step5-2.tsv")"
  if [ "$want" = 0 ]; then
    notex "9 era -1" "step 5 (2) found no snapshot above the cursor, so era -1 had nothing it must take (it took $rows)"
  elif [ "$rows" -ge "$want" ]; then
    held "9 era -1" "era -1 grew by $rows, at least step 5 (2)'s $want"
  else
    red "9 era -1" "era -1 grew by $rows, less than step 5 (2)'s $want"
  fi
  got="$(board_build)"
  if [ -n "$got" ] && [ "$got" != "$build_old" ]; then
    held "9 board" "the board's stream names a new build ($build_old to $got), so a board left open reloads onto it"
  else
    red "9 board" "the board's stream names build '${got:-none}' (before: $build_old)"
  fi
}

# up_r1 STATION MODE: R1, the carry. Per bin scope, the Edge's net at the stop less Core's applied
# net at the stop is the carry; it is the unsent deltas (step 5) plus the broker's unapplied ones
# plus what the seed already had apart. Then the cutover row must carry it and Core must hold it.
up_r1() {
  local st=$1 mode=$2 sums carried n
  dry "R1 the carry" && return 0
  # scope, epoch, N (Edge), A7 (Core; NULL unanchored), U (unsent), B (broker unapplied), R, seed gap
  awk -F"$UP_TAB" -v OFS="$UP_TAB" '
    FILENAME ~ /step7-dedup/ { a[$1 FS $2] = $4; ls[$1 FS $2] = $3; next }
    FILENAME ~ /step5-unsent/ { u[$1 FS $2] += $3; next }
    FILENAME ~ /broker-deltas/ { k = $1 FS $2; if (!(k in ls) || $3 > ls[k]) b[k] += $4; next }
    FILENAME ~ /seed-gap/ { g[$1 FS $2] = $3; next }
    FILENAME ~ /step5-scopes/ { k = $1 FS $2; A = (k in a) ? a[k] : 0
      if (A == "NULL") { print $1, $2, $4, "NULL", u[k] + 0, b[k] + 0, "?", (k in g) ? g[k] : "new"; next }
      c = $4 - A; r = c - u[k] - b[k]; print $1, $2, $4, A, u[k] + 0, b[k] + 0, r, (k in g) ? g[k] : "new" }' \
    "$UP_WORK/step7-dedup.tsv" "$UP_WORK/step5-unsent.tsv" "$UP_WORK/broker-deltas.tsv" "$UP_WORK/seed-gap.tsv" \
    "$UP_WORK/step5-scopes.tsv" >"$UP_WORK/r1-scopes.tsv"
  sums="$(awk -F"$UP_TAB" '$4 == "NULL" { nul++; next }
    { c = $3 - $4; if (c != 0) { n++; ct += c } ut += $5; bt += $6
      if ($7 != 0) { if ($8 != "new" && $8 != 0) { sn++; st += $7 } else { xn++; xt += $7 } } }
    END { printf "%d %d %d %d %d %d %d %d %d", n, ct, ut, bt, sn, st, xn, xt, nul }' "$UP_WORK/r1-scopes.tsv")"
  # shellcheck disable=SC2086 # nine numbers
  set -- $sums
  say "R1: $1 bin scope(s) to carry, $2 unit(s): $3 unsent in the outbox, $4 on the broker unapplied, $6 the seed's own ($5 scope(s)); $9 scope(s) Core holds unanchored"
  rec measure.tsv "r1_scopes$UP_TAB$1" "r1_units$UP_TAB$2" "r1_unsent$UP_TAB$3" "r1_broker$UP_TAB$4" "r1_seed$UP_TAB$6"
  if [ "$7" -gt 0 ]; then
    red "R1 accounted" "$7 scope(s) lost $8 unit(s) that are neither unsent, on the broker, nor the seed's: the run lost deltas ($UP_WORK/r1-scopes.tsv)"
  else
    held "R1 accounted" "every unit to carry is unsent ($3), on the broker unapplied ($4) or the seed's ($6)"
  fi
  if [ "$mode" = running ] && [ "$3" -eq 0 ] && [ "$4" -eq 0 ]; then
    noinput "R1 carry" "nothing unsent and nothing on the broker: the running stop gave R1 nothing of its own to carry"
  fi
  if [ "$1" -eq 0 ]; then
    notex "R1 carry" "no scope to carry: the Edge's net equals Core's applied net on every scope"
    return 0
  fi
  n="$(pg "SELECT count(*) FROM station_log WHERE station_uid = '$st' AND kind = 'cutover'")"
  if [ "$n" != 1 ]; then
    red "R1 carry" "no single cutover row at Core ($n): the carry of $1 scope(s), $2 unit(s) ($3 unsent + $4 on the broker + $6 the seed's), has nowhere to land; R1's Edge migration and Core's cutover apply are K12's"
    return 0
  fi
  carried="$(pg "SELECT body FROM station_log WHERE station_uid = '$st' AND kind = 'cutover'" \
    | jqf '.carried[]? | [.bin, .epoch, .seq, .net] | @tsv')"
  printf '%s\n' "$carried" >"$UP_WORK/r1-carried.tsv"
  pg "SELECT scope_key, epoch, last_seq, COALESCE(applied_net::text, 'NULL') FROM inventory_delta_dedup WHERE station_uid = '$st' AND scope_kind = 'bin'" >"$UP_WORK/r1-after.tsv"
  n="$(awk -F"$UP_TAB" 'FILENAME ~ /r1-carried/ { c[$1 FS $2] = $4; next }
    FILENAME ~ /r1-after/ { a[$1 FS $2] = $4; next }
    { k = $1 FS $2; if (!(k in c)) miss++; else if (c[k] != $4) bad++; else if (a[k] != $4) unheld++ }
    END { printf "%d %d %d", miss, bad, unheld }' "$UP_WORK/r1-carried.tsv" "$UP_WORK/r1-after.tsv" "$UP_WORK/step5-3.tsv")"
  if [ "$n" = "0 0 0" ]; then
    held "R1 carry" "the cutover row carries every scope of step 5 (3) at its net, and Core's applied_net is that net on each"
  else
    red "R1 carry" "of step 5 (3)'s scopes: missing from the cutover row, carried at another net, Core's applied_net not the carried net: $n"
  fi
}

# up_r2 STATION MODE: R2. Every shippable tick above Core's last applied snapshot at the stop is in
# era -1, once.
up_r2() {
  local st=$1 mode=$2 c7 cursor t out missing lowest dup
  dry "R2 every tick above Core's last snapshot in era -1 once" && return 0
  c7="$(awk -F"$UP_TAB" '$1 == "core_max_snapshot" { print $2 }' "$UP_WORK/step7.tsv")"
  cursor="$(awk -F"$UP_TAB" '$1 == "cursor" { print $2 }' "$UP_WORK/step5.tsv")"
  awk -v c="$c7" '$1 > c' "$UP_WORK/step5-ticks.txt" >"$UP_WORK/r2-ticks.txt"
  t="$(wc -l <"$UP_WORK/r2-ticks.txt" | tr -d ' ')"
  up_r2_below "$c7"
  if [ "$t" -eq 0 ]; then
    if [ "$mode" = running ]; then
      noinput "R2" "no shippable tick above Core's last snapshot ($c7) at the stop: the run gave R2 nothing to ship"
    else
      notex "R2" "no shippable tick above Core's last snapshot ($c7): the idle line and the seed left Core square"
    fi
    return 0
  fi
  out="$({ printf '%s\n' "CREATE TEMP TABLE r2(id bigint);" "COPY r2 FROM STDIN;"; cat "$UP_WORK/r2-ticks.txt"; printf '%s\n' '\.' \
    "SELECT count(*), COALESCE(min(r2.id), 0) FROM r2 LEFT JOIN station_log s ON s.station_uid = '$st' AND s.era = -1 AND s.id = r2.id WHERE s.id IS NULL;"; } | pg_stdin)"
  missing="${out%%"$UP_TAB"*}" lowest="${out#*"$UP_TAB"}"
  dup="$(pg "SELECT count(*) - count(DISTINCT id) FROM station_log WHERE station_uid = '$st' AND era = -1")"
  say "R2: $t shippable tick(s) above Core's last snapshot $c7 (the Edge's cursor was $cursor; $(awk -v c="$cursor" '$1 <= c' "$UP_WORK/r2-ticks.txt" | wc -l | tr -d ' ') at or below it)"
  if [ "$missing" = 0 ] && [ "$dup" = 0 ]; then
    held "R2" "all $t tick(s) above Core's last snapshot $c7 are in era -1, once"
  else
    red "R2" "$missing of $t tick(s) above Core's last snapshot $c7 are not in era -1 (the lowest $lowest; the history starts at the tick cursor $cursor, not 0); $dup id(s) twice"
  fi
}

# up_r2_below C7: the shippable ticks at or below Core's last snapshot that Core has no
# cell_part_events row for (the seed's own gap: the plant's Core dump is older than its Edge's
# file), as step 7 read them with the old Core's table still there. R2 is asserted above C7 only;
# these are counted for the hand-back, since a history streamed from 0 would offer them again and
# one streamed from the tick cursor does not.
up_r2_below() {
  local c7=$1 out
  out="$(cat "$UP_WORK/step7-r2-below.tsv" 2>/dev/null)"
  [ -n "$out" ] || { say "R2 (for the record): step 7 did not read the gap below Core's last snapshot $c7"; return 0; }
  rec measure.tsv "core_lacks_at_or_below_c7$UP_TAB${out//$UP_TAB/ }"
  say "R2 (for the record): Core has no cell_part_events row for $(echo "$out" | awk -F"$UP_TAB" -v c="$c7" '{ printf "%d shippable tick(s) at or below its last snapshot %s (ids %d to %d)", $1, c, $2, $3 }')"
}

# up_sim11_repair STATION N: sim 11's retired-cart seats (the N of sim11-retired-seats.tsv: the seat,
# its node, the cart Core retired), each cleared by the upgraded Edge's seat repair. A floor pass
# (the boot's, then every 60 s) opens a watch on a seat Core's copy shows no cart at, two heartbeat
# acks confirm Core's copy, and the floor pass after them asks Core (Engine.compareSeats); Core's
# answer of no cart there leaves the seat empty with a repair leave row (applySeatRepair).
# The wait is the Edge's heartbeat, not the wall: until Core has read five of the station's
# heartbeats since the start (the boot's and four of the 60 s loop's; a beat under 50 s after the
# last one counted is a reconnect's burst and is not counted), then one look more. By the fifth the
# first floor pass after the boot's ack has opened the watch, the next two acks have confirmed it,
# and the floor pass after them has asked, ahead of the fifth beat on the wire while Core answers
# inside a minute. The wait ends early once every seat is cleared.
# Then, per seat: it holds no cart; the Edge's log has the repair leave row for its cart; no draw
# there was flagged row 4 at Core, and each draw the Edge logged there was judged.
# PIN: TestScenario_SeatRepair_ASeatOnACartCoreRetiredOrHoldsElsewhereClearsAfterTheUpgrade (the path)
up_sim11_repair() {
  local st=$1 n=$2 from end cur ids vals beats=0 fifth=0 passes=0 t chance=0 asks reds pend unj
  from="$(awk -F"$UP_TAB" '$1 == "kafka_from" { print $2 }' "$UP_WORK/step8.tsv")"
  ids="$(awk -F"$UP_TAB" '{ printf "%s%s", sep, $1; sep = ", " }' "$UP_WORK/sim11-retired-seats.tsv")"
  vals="$(awk -F"$UP_TAB" '{ printf "%s(%s, %s)", sep, $1, $3; sep = ", " }' "$UP_WORK/sim11-retired-seats.tsv")"
  : >"$UP_WORK/sim11-beats.tsv"
  t=$(now_ms)
  while :; do
    end="$(kafka_end)"
    if [ "${end:-0}" -gt "$from" ]; then
      kafka_read "$from" "$((end - from))" | jqf -n --arg st "$st" --argjson o "$from" '[inputs] | to_entries[]
          | select(.value.src.station == $st and .value.p.subject == "edge.heartbeat")
          | [.key + $o, (.value.ts | sub("\\.[0-9]+"; "") | fromdateiso8601)] | @tsv' >>"$UP_WORK/sim11-beats.tsv"
      from=$end
    fi
    read -r cur end <<<"$(kafka_offsets)"
    beats="$(awk -F"$UP_TAB" -v c="${cur:-0}" '$1 < c && (!k || $2 - last >= 50) { k++; last = $2 } END { print k + 0 }' "$UP_WORK/sim11-beats.tsv")"
    edge_db "WITH s(id, cart) AS (VALUES $vals)
      SELECT s.id, s.cart, COALESCE(r.active_bin_id, 0),
        (SELECT count(*) FROM station_log l WHERE l.era > 0 AND l.kind = 'leave' AND json_extract(l.body, '\$.by') = 'repair'
           AND json_extract(l.body, '\$.seat') = s.id AND json_extract(l.body, '\$.cart') = s.cart),
        (SELECT count(*) FROM station_log l WHERE l.era > 0 AND l.kind = 'draw' AND json_extract(l.body, '\$.seat') = s.id)
      FROM s LEFT JOIN process_node_runtime_states r ON r.process_node_id = s.id ORDER BY s.id" >"$UP_WORK/sim11-repair.tsv"
    if [ "$(awk -F"$UP_TAB" '$3 == 0 && $4 > 0' "$UP_WORK/sim11-repair.tsv" | wc -l | tr -d ' ')" = "$n" ]; then chance=1; break; fi
    [ "$fifth" = 0 ] || { chance=1; break; }
    [ "$beats" -lt 5 ] || fifth=1
    passes=$((passes + 1))
    [ "$passes" -lt 120 ] || break
    sleep 5
  done
  asks="$(compose logs --no-log-prefix edge 2>&1 | grep -c 'seat repair: .* asking Core')"
  say "sim 11: the repair's wait $(fmt_ms $(($(now_ms) - t))): Core read $beats of the station's heartbeats since the start (of the 5 waited for; $UP_WORK/sim11-beats.tsv); the Edge logged $asks seat repair ask(s)"
  if [ "$(wc -l <"$UP_WORK/sim11-repair.tsv" | tr -d ' ')" != "$n" ]; then
    noinput "sim 11 retired seat" "the Edge's database gave $(wc -l <"$UP_WORK/sim11-repair.tsv" | tr -d ' ') of the $n retired-cart seat(s)' rows: none judged"
    return 0
  fi
  pg "SELECT seat, count(*) FILTER (WHERE kind = 'draw'), count(*) FILTER (WHERE m6_row = 4) FROM station_log_verdicts
       WHERE station_uid = '$st' AND era > 0 AND seat IN ($ids) GROUP BY seat" >"$UP_WORK/sim11-repair-verdicts.tsv"
  # Per seat, one line: red (and why), pending (still holding, the chance not had) or unjudged
  # (draws Core has not judged), else held.
  awk -F"$UP_TAB" -v OFS="$UP_TAB" -v chance="$chance" '
    FILENAME == ARGV[1] { node[$1] = $2; next }
    FILENAME == ARGV[2] { judged[$1] = $2; r4[$1] = $3; next }
    { s = node[$1] " (seat " $1 ")"; p = ""
      if (r4[$1] + 0 > 0) p = p "; " r4[$1] " draw(s) flagged row 4"
      if ($3 != 0 && chance) p = p "; holds cart " $3 " (Core retired cart " $2 ")"
      if ($3 == 0 && $4 == 0) p = p "; holds no cart, with no repair leave row for cart " $2
      if (p != "") print "red", s substr(p, 2)
      else if ($3 != 0) print "pending", s " holds cart " $3
      else if ($5 > judged[$1] + 0) print "unjudged", s ": " $5 " draw(s) logged, " (judged[$1] + 0) " judged at Core"
      else print "held", s ": no cart, the repair leave row for cart " $2 ", " $5 " draw(s), none row 4" }' \
    "$UP_WORK/sim11-retired-seats.tsv" "$UP_WORK/sim11-repair-verdicts.tsv" "$UP_WORK/sim11-repair.tsv" >"$UP_WORK/sim11-repair-judged.tsv"
  reds="$(awk -F"$UP_TAB" '$1 == "red" { printf "%s%s", sep, $2; sep = "; " }' "$UP_WORK/sim11-repair-judged.tsv")"
  pend="$(awk -F"$UP_TAB" '$1 == "pending" { printf "%s%s", sep, $2; sep = "; " }' "$UP_WORK/sim11-repair-judged.tsv")"
  unj="$(awk -F"$UP_TAB" '$1 == "unjudged" { printf "%s%s", sep, $2; sep = "; " }' "$UP_WORK/sim11-repair-judged.tsv")"
  if [ -n "$reds" ]; then
    red "sim 11 retired seat" "$reds"
  elif [ -n "$pend" ]; then
    noinput "sim 11 retired seat" "the repair's chance not had in 120 looks: Core read $beats of the 5 heartbeats waited for, and $pend"
  elif [ -n "$unj" ]; then
    noinput "sim 11 retired seat" "row 4 not judged: $unj"
  else
    held "sim 11 retired seat" "each of the $n retired-cart seat(s) cleared by the seat repair, no draw flagged row 4: $(awk -F"$UP_TAB" '{ printf "%s%s", sep, $2; sep = "; " }' "$UP_WORK/sim11-repair-judged.tsv")"
  fi
}

# up_sim11 STATION T0: the brief's sim 11 assertions.
up_sim11() {
  local st=$1 t0=$2 seats
  dry "sim 11 retired seat: no cart, a repair leave row, no draw flagged row 4; no other seat flagged; production for the 14 days before" && return 0
  seats="$(awk -F"$UP_TAB" 'NR == FNR { r[$1] = 1; next } ($3 in r)' "$UP_WORK/retired-bins.txt" "$UP_WORK/step5-seats.tsv" | tee "$UP_WORK/sim11-retired-seats.tsv" | wc -l | tr -d ' ')"
  say "sim 11: $seats seat(s) bound to a cart Core retired, of $(wc -l <"$UP_WORK/step5-seats.tsv" | tr -d ' ') bound seat(s)"
  if [ "$(pg "SELECT to_regclass('public.station_log_verdicts') IS NOT NULL")" != t ]; then
    noinput "sim 11 retired seat" "Core has no station_log_verdicts (K7) on this tree: no draw at the $seats retired-cart seat(s) can be judged row 4"
    noinput "sim 11 first reading" "Core has no station_log_verdicts (K7) on this tree: no seat's first reading is judged, so none can be shown unflagged"
  else
    # The first reading is judged whether or not a seat holds a retired cart (none on some plants'
    # copies): every seat is then an other seat. The retired nodes are keyed by file name, not
    # NR == FNR, which an empty first file would turn into every seat retired.
    awk -F"$UP_TAB" '{ print $2 }' "$UP_WORK/sim11-retired-seats.tsv" >"$UP_WORK/sim11-retired-nodes.txt"
    pg "SELECT DISTINCT ON (node) node, m6_row, verdict FROM station_log_verdicts WHERE station_uid = '$st' AND era > 0 AND node IS NOT NULL ORDER BY node, era, id" >"$UP_WORK/sim11-first.tsv"
    # Each check first counts the seats it judged: a seat that drew nothing after the start has no
    # first verdict, and a check over none is NO INPUT, never HELD.
    local others other
    others="$(awk -F"$UP_TAB" 'FILENAME == ARGV[1] { n[$1] = 1; next } !($1 in n)' "$UP_WORK/sim11-retired-nodes.txt" "$UP_WORK/sim11-first.tsv" | wc -l | tr -d ' ')"
    other="$(awk -F"$UP_TAB" 'FILENAME == ARGV[1] { n[$1] = 1; next } !($1 in n) && $3 == "flagged"' "$UP_WORK/sim11-retired-nodes.txt" "$UP_WORK/sim11-first.tsv" | wc -l | tr -d ' ')"
    if [ "$others" = 0 ]; then noinput "sim 11 first reading" "no other seat drew after the start: no first reading to judge"
    elif [ "$other" = 0 ]; then held "sim 11 first reading" "no other seat flagged on its first reading ($others judged)"
    else red "sim 11 first reading" "$other of $others other seat(s) flagged on their first reading ($UP_WORK/sim11-first.tsv)"; fi
    if [ "$seats" -eq 0 ]; then
      noinput "sim 11 retired seat" "no seat of the seed is bound to a cart Core retired"
    else
      up_sim11_repair "$st" "$seats"
    fi
  fi
  # What Core held at the stop (each row of a snapshot at or below C7; prod-before.tsv, read off the
  # old Core's cell_part_events at step 7) is what must not move; a tick recorded before step 0 that
  # reached Core after the stop (one the broker held, one R2 shipped) is an arrival, listed. After
  # the start Core's production is its copy of the log (heartbeat.ListEvents): the readings history,
  # era -1, holds each cell_part_events row by its snapshot id (v202) and R2's re-ship, and Core
  # from v211 on drops cell_part_events as it starts, so the after side is read there. A
  # snapshot of no id was never copied, so its rows read as moved. The key is the snapshot id, so
  # the second-row count can only be 0.
  local c7 arr hist
  c7="$(awk -F"$UP_TAB" '$1 == "core_max_snapshot" { print $2 }' "$UP_WORK/step7.tsv")"
  hist="FROM station_log WHERE station_uid = '$st' AND era = -1 AND kind = 'reading'
         AND (body->>'at')::timestamptz < '$t0' AND (body->>'at')::timestamptz >= timestamptz '$t0' - interval '14 days'"
  pg "SELECT (body->>'process')::bigint, to_char((body->>'at')::timestamptz AT TIME ZONE 'UTC', 'YYYY-MM-DD'), count(*),
         sum((body->>'delta')::bigint) $hist AND id <= $c7 GROUP BY 1, 2 ORDER BY 1, 2" >"$UP_WORK/prod-after.tsv"
  arr="$(pg "SELECT count(*), COALESCE(sum((body->>'delta')::bigint), 0), count(*) - count(DISTINCT id) $hist AND id > $c7")"
  say "sim 11: $(echo "$arr" | awk -F"$UP_TAB" -v c="$c7" '{ printf "%d tick(s), %d part(s) recorded before step 0 reached Core after the stop (above its last snapshot %s); %d of them a second row of one snapshot", $1, $2, c, $3 }')"
  rec measure.tsv "arrivals_before_t0$UP_TAB${arr//$UP_TAB/ }"
  if [ ! -s "$UP_WORK/prod-before.tsv" ]; then
    noinput "sim 11 production" "Core held no production for the 14 days before step 0"
  elif [ "$(echo "$arr" | awk -F"$UP_TAB" '{ print $3 }')" != 0 ]; then
    red "sim 11 production" "a snapshot recorded before step 0 reached Core after the stop twice: $(echo "$arr" | awk -F"$UP_TAB" '{ print $3 }') second row(s) above snapshot $c7"
  elif cmp -s "$UP_WORK/prod-before.tsv" "$UP_WORK/prod-after.tsv"; then
    held "sim 11 production" "production Core held at the stop for the 14 days before step 0 is unchanged ($(awk -F"$UP_TAB" '{ n += $3; s += $4 } END { printf "%d tick(s), %d part(s)", n, s }' "$UP_WORK/prod-before.tsv"), by process and day)"
  else
    red "sim 11 production" "production for the 14 days before step 0 moved at Core: diff $UP_WORK/prod-before.tsv $UP_WORK/prod-after.tsv"
  fi
}

# ── The flip's checks ────────────────────────────────────────────────────────────────────────────
# The upgrade that moves a station's count onto its log (the Edge's migration writes its cutover
# row, Core takes it) is checked from files: up_flip_reads reads the stack once the run has
# settled, up_flip_judge judges what it read with step 5's and step 7's reads, so a kept run is
# judged again by `sim-rig.sh judge-flip WORK` with no stack. With no cutover row at Core every
# check of it says NO INPUT; the hold-dropped check reads the Edge's migration rows.

# up_flip_reads STATION T7: into the run folder, once the run has settled (after sim 11's waits):
#   flip-cutover.tsv    Core's cutover rows of the station (era, id, applied_at UTC)
#   flip-carried.tsv    the first one's carry (bin, epoch, seq, net)
#   flip-core-log.txt   Core's lines on it since step 7 (the counts line, each listed line)
#   flip-anomaly.tsv    the carts flagged since it, and each carried cart (id, anomaly_at or NULL, node)
#   flip-declared.tsv   per carried cart, the count declared at it and how many cutover declarations
#   flip-moved.tsv      the carried carts Core moved after step 7 and before it (bin, how: the ledger's
#                       ops, "own delta" for the station's applied deltas, a log draw at another station)
#   flip-after.tsv      the station's era -2 rows applied after it, and its draws Core judged above it
#   flip-migration.tsv  the upgraded Edge's migration rows: its log's cutover and hold-dropped rows
#                       above step 5's head and below the boot's first start row (era, id, kind,
#                       seat, part, parts, reason); flip-core-mig.tsv, Core's copy's keys of those kinds
#   flip-due.tsv        the corrections still due, after up to SIM_RIG_UPGRADE_SETTLE s (default 120)
#                       for Core's sender while any is due (none waited with no cutover row)
up_flip_reads() {
  local st=$1 t7=$2 era="" id="" at="" carts="" lmax he hi se si i settle="${SIM_RIG_UPGRADE_SETTLE:-120}" t
  dry "flip reads: Core's cutover rows, its lines, the carts flagged, the counts declared, era -2 after it, the migration's rows, the corrections due" && return 0
  for t in flip-carried.tsv flip-anomaly.tsv flip-declared.tsv flip-moved.tsv flip-due.tsv; do : >"$UP_WORK/$t"; done
  printf '0\t0\n' >"$UP_WORK/flip-after.tsv"
  pg "SELECT era, id, to_char(applied_at AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI:SS.US') FROM station_log
       WHERE station_uid = '$st' AND kind = 'cutover' AND era > 0 ORDER BY era, id" >"$UP_WORK/flip-cutover.tsv"
  compose logs --no-log-prefix --since "$t7" core 2>&1 \
    | grep -aF -e "core_handler: station $st counts from its log above row " -e "core_handler: station $st's cutover row " \
      >"$UP_WORK/flip-core-log.txt"
  if [ -s "$UP_WORK/flip-cutover.tsv" ]; then
    IFS="$UP_TAB" read -r era id at <"$UP_WORK/flip-cutover.tsv"
    pg "SELECT c->>'bin', c->>'epoch', c->>'seq', c->>'net' FROM station_log s
          CROSS JOIN LATERAL jsonb_array_elements(CASE WHEN jsonb_typeof(s.body->'carried') = 'array' THEN s.body->'carried' ELSE '[]'::jsonb END) c
         WHERE s.station_uid = '$st' AND s.era = $era AND s.id = $id" >"$UP_WORK/flip-carried.tsv"
    carts="$(awk -F"$UP_TAB" '{ printf "%s%s", sep, $1; sep = "," }' "$UP_WORK/flip-carried.tsv")"
    lmax="$(awk -F"$UP_TAB" '$1 == "ledger_max" { print $2 }' "$UP_WORK/step7.tsv")"
    pg "SELECT b.id, COALESCE(to_char(b.anomaly_at AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI:SS.US'), 'NULL'), COALESCE(n.name, '')
          FROM bins b LEFT JOIN nodes n ON n.id = b.node_id
         WHERE b.anomaly_at >= timestamptz '$at+00' OR b.id = ANY('{$carts}'::bigint[]) ORDER BY b.id" >"$UP_WORK/flip-anomaly.tsv"
    pg "SELECT bin_id, (array_agg(count ORDER BY id))[1], count(*) FROM bin_declarations
         WHERE op = 'cutover' AND declared_at >= timestamptz '$at+00' AND bin_id = ANY('{$carts}'::bigint[])
         GROUP BY bin_id ORDER BY bin_id" >"$UP_WORK/flip-declared.tsv"
    pg "SELECT m.bin_id, string_agg(DISTINCT m.how, ',') FROM (
          SELECT l.bin_id, CASE WHEN l.op = 'bin_uop_delta' AND l.station_uid = '$st' THEN 'own delta' ELSE l.op END AS how
            FROM bin_uop_ledger l
           WHERE l.id > ${lmax:-0} AND l.applied_at < timestamptz '$at+00' AND l.bin_id = ANY('{$carts}'::bigint[])
          UNION ALL
          SELECT v.cart, 'log draw at ' || v.station_uid FROM station_log_verdicts v
           WHERE v.cart = ANY('{$carts}'::bigint[]) AND v.core_count IS NOT NULL AND v.station_uid <> '$st'
             AND v.decided_at >= timestamptz '${t7}' AND v.decided_at < timestamptz '$at+00') m
         GROUP BY m.bin_id ORDER BY 1" >"$UP_WORK/flip-moved.tsv"
    pg "SELECT (SELECT count(*) FROM station_log WHERE station_uid = '$st' AND era = -2 AND applied_at > timestamptz '$at+00'),
               (SELECT count(*) FROM station_log_verdicts WHERE station_uid = '$st' AND kind = 'draw' AND (era, id) > ($era, $id))" \
      >"$UP_WORK/flip-after.tsv"
    for ((i = 0; i <= settle; i += 5)); do
      pg "SELECT c.id, COALESCE(c.seat, 0), c.node, c.kind, c.as_of_era, c.as_of FROM station_log_corrections c
           WHERE c.station_uid = '$st' AND c.state = 'held' AND c.sent_at IS NULL
             AND NOT EXISTS (SELECT 1 FROM station_log_eras e WHERE e.station_uid = c.station_uid AND e.era = c.as_of_era
                               AND c.as_of >= e.closed_before) ORDER BY c.id" >"$UP_WORK/flip-due.tsv"
      [ -s "$UP_WORK/flip-due.tsv" ] || break
      sleep 5
    done
    rec flip.tsv "due_wait_s$UP_TAB$i"
  fi
  IFS="$UP_TAB" read -r he hi <"$UP_WORK/step5-loghead.tsv"
  read -r se si <<<"$(edge_db "SELECT era, id FROM station_log WHERE kind = 'start' AND era > 0 AND (era, id) > (${he:-0}, ${hi:-0}) ORDER BY era, id LIMIT 1" | tr '\t' ' ')"
  rec flip.tsv "edge_boot_start$UP_TAB${se:-none} ${si:-}"
  edge_db "SELECT era, id, kind, COALESCE(json_extract(body, '\$.seat'), 0), COALESCE(json_extract(body, '\$.part'), ''),
      COALESCE(json_extract(body, '\$.parts'), 0), COALESCE(json_extract(body, '\$.reason'), '')
    FROM station_log WHERE kind IN ('cutover', 'hold_dropped') AND era > 0 AND (era, id) > (${he:-0}, ${hi:-0})
      AND (era, id) < (${se:-9223372036854775807}, ${si:-0}) ORDER BY era, id" >"$UP_WORK/flip-migration.tsv"
  pg "SELECT era, id FROM station_log WHERE station_uid = '$st' AND kind IN ('cutover', 'hold_dropped') AND era > 0 ORDER BY era, id" \
    >"$UP_WORK/flip-core-mig.tsv"
}

# up_flip_judge STATION MODE: the flip's checks, from the run folder's files alone (up_flip_reads;
# step 5's and step 7's reads). First the carry's forecast, what Core's cutover apply should do with
# each scope carried (the cutover row's, else step 5 (3)'s) from what Core held at step 7: list it
# (no such cart; Core's scope with no net applied; parts to add at a generation not the carry's),
# or add its net less Core's applied net (flip-forecast.tsv: bin, epoch, net, applied, add, why
# listed, the cart's count at step 7).
up_flip_judge() {
  local st=$1 mode=$2 w=$UP_WORK era="" id="" at="" src why f miss="" c
  for f in step5-3.tsv step5-holds.tsv step5-loghead.tsv step7.tsv step7-bins.tsv step7-dedup.tsv flip-cutover.tsv \
    flip-carried.tsv flip-core-log.txt flip-anomaly.tsv flip-declared.tsv flip-moved.tsv flip-after.tsv \
    flip-migration.tsv flip-core-mig.tsv flip-due.tsv; do
    [ -e "$w/$f" ] || miss="$miss $f"
  done
  if [ -n "$miss" ]; then
    for c in "flip counts line" "flip listed" "flip carry once" "flip era -2" "flip corrections" "flip hold-dropped"; do
      noinput "$c" "the run folder $w has no$miss (a run before these reads, or one stopped short of them)"
    done
    return 0
  fi
  src="$w/step5-3.tsv"
  [ -s "$w/flip-carried.tsv" ] && src="$w/flip-carried.tsv"
  awk -F"$UP_TAB" -v OFS="$UP_TAB" 'FILENAME ~ /step7-bins/ { c[$1] = $2; g[$1] = $3; next }
    FILENAME ~ /step7-dedup/ { a[$1 FS $2] = $4; next }
    { k = $1 FS $2; if (!(k in seq) || $3 + 0 > seq[k] + 0) { seq[k] = $3; net[k] = $4 } }
    END { for (k in seq) { split(k, b, FS); A = (k in a) ? a[k] : 0; why = ""; add = 0
            if (!(b[1] in c)) why = "no such cart"
            else if (A == "NULL") why = "no net applied"
            else { add = net[k] - A; if (add != 0 && g[b[1]] != b[2]) why = "generation" }
            if (why != "") add = 0
            print b[1], b[2], net[k], A, add, why, (b[1] in c) ? c[b[1]] : "" } }' \
    "$w/step7-bins.tsv" "$w/step7-dedup.tsv" "$src" | sort -n >"$w/flip-forecast.tsv"
  say "flip forecast ($(basename "$src")): $(awk -F"$UP_TAB" '{ n++ } $6 == "" && $5 != 0 { a++; p += $5 } $6 != "" { l[$6]++; ln++ }
    END { printf "%d scope(s) carried: %d to add %+d part(s), %d to list", n, a, p, ln
          for (r in l) printf "; %s %d", r, l[r] }' "$w/flip-forecast.tsv")"
  if [ -s "$w/flip-cutover.tsv" ]; then IFS="$UP_TAB" read -r era id at <"$w/flip-cutover.tsv"; fi
  if [ "$(grep -c . "$w/flip-cutover.tsv")" -gt 1 ]; then
    say "flip: Core holds $(grep -c . "$w/flip-cutover.tsv") cutover rows of $st (9 cutover judges it); these judge the first, $era/$id"
  fi
  if [ -z "$era" ]; then
    why="no cutover row at Core for $st: the Edge's migration that writes it is the flip's"
    noinput "flip counts line" "$why"
    noinput "flip listed" "$why"
    noinput "flip carry once" "$why"
    noinput "flip era -2" "$why"
    noinput "flip corrections" "$why"
  else
    flip_counts_line "$st" "$era/$id"
    flip_listed "$at"
    flip_carry_once "$mode"
    flip_era2 "$era/$id"
    flip_corrections
  fi
  flip_holds
}

# flip_counts_line STATION ROW: Core logged one counts line for the station's cutover row ROW
# (era/id), naming as many carries as the row carries scopes, as many listed as it logged listed
# lines, and no body it could not read; each listed line is printed (the deploy's check).
flip_counts_line() {
  local st=$1 cut=$2 w=$UP_WORK n listed unread want got
  n="$(grep -ac 'counts from its log above row ' "$w/flip-core-log.txt")"
  listed="$(grep -ac ' listed for a look: ' "$w/flip-core-log.txt")"
  unread="$(grep -ac 'its body could not be read' "$w/flip-core-log.txt")"
  want="$(awk -F"$UP_TAB" '{ s[$1 FS $2] = 1 } END { print length(s) }' "$w/flip-carried.tsv")"
  if [ "$n" != 1 ]; then
    red "flip counts line" "Core holds station $st's cutover row $cut and logged $n 'counts from its log above row' line(s) for it since step 7; want one (none: it stored the row and did not take it)"
    return 0
  fi
  got="$(sed -n 's/.* counts from its log above row \([0-9-]*\/[0-9]*\): \([0-9]*\) carries, [0-9]* applied ([+-][0-9]* parts), \([0-9]*\) listed; .*/\1 \2 \3/p' "$w/flip-core-log.txt")"
  grep -a ' listed for a look: ' "$w/flip-core-log.txt" | head -n 10 | while IFS= read -r l; do say "  Core: ${l#*core_handler: }"; done
  [ "$listed" -le 10 ] || say "  ($((listed - 10)) more listed line(s) in $w/flip-core-log.txt)"
  if [ "$got" = "$cut $want $listed" ] && [ "$unread" = 0 ]; then
    held "flip counts line" "$(grep -a 'counts from its log above row ' "$w/flip-core-log.txt" | sed 's/.*core_handler: //')"
  else
    red "flip counts line" "the line reads row, carries, listed as '$got'; want '$cut $want $listed' (the row Core holds, its scopes, the listed lines), and $unread body Core could not read: $(grep -a 'counts from its log above row ' "$w/flip-core-log.txt" | sed 's/.*core_handler: //')"
  fi
}

# flip_listed CUT_AT: the carts Core's cutover apply listed are the forecast's, each flagged
# (anomaly_at; a cart Core does not hold has none to flag). A cart Core moved after step 7 (its
# deltas, its ledger, a log draw elsewhere) may part from the forecast either way. The carts flagged
# since the cutover that it did not list are named, not judged.
flip_listed() {
  local at=$1 w=$UP_WORK out
  sed -n "s/.*: cart \([0-9]*\)'s carry (epoch \([0-9-]*\), net \([0-9-]*\)) listed for a look: \(.*\)$/\1${UP_TAB}\2${UP_TAB}\3${UP_TAB}\4/p" \
    "$w/flip-core-log.txt" >"$w/flip-listed.tsv"
  out="$(awk -F"$UP_TAB" -v at="$at" 'FILENAME ~ /flip-forecast/ { if ($6 != "") f[$1] = $6; next }
    FILENAME ~ /flip-moved/ { m[$1] = $2; next }
    FILENAME ~ /flip-anomaly/ { an[$1] = $2; if ($2 != "NULL" && $2 >= at) since[$1] = $3; next }
    { l[$1] = $4; n++ }
    END { for (b in f) if (!(b in l) && !(b in m)) miss = miss " " b " (" f[b] ")"
          for (b in l) { if (!(b in f) && !(b in m)) extra = extra " " b
                         if (l[b] != "no such cart" && (!(b in an) || an[b] == "NULL")) unfl = unfl " " b }
          for (b in since) if (!(b in l)) { o++; if (o <= 10) others = others " " b }
          printf "%d|%s|%s|%s|%d|%s\n", n, miss, extra, unfl, o, others }' \
    "$w/flip-forecast.tsv" "$w/flip-moved.tsv" "$w/flip-anomaly.tsv" "$w/flip-listed.tsv")"
  local n miss extra unfl o others
  IFS='|' read -r n miss extra unfl o others <<<"$out"
  if [ -n "$miss$extra$unfl" ]; then
    red "flip listed" "of the forecast's listings, not listed:${miss:- none}; listed past the forecast, the cart not moved since step 7:${extra:- none}; listed and not flagged:${unfl:- none}"
  elif [ "$n" = 0 ]; then
    notex "flip listed" "nothing to list: no carried cart gone, at a scope with no net applied or at another generation; $o other cart(s) flagged since the cutover:${others:- none}"
  else
    held "flip listed" "Core listed $n carried cart(s) ($(awk -F"$UP_TAB" '{ r[$4]++ } END { for (k in r) printf "%s%s %d", sep, k, r[k]; sep = "; " }' "$w/flip-listed.tsv")), the forecast's, each it holds flagged; $o other cart(s) flagged since the cutover:${others:- none}"
  fi
}

# flip_carry_once MODE: each carried cart the forecast adds to, that nothing but the station's own
# deltas moved between step 7 and the cutover, was declared at the cutover once, at its count at
# step 7 plus its carry (the scope's net less Core's applied net at step 7): the amount added once.
# A delta the broker held and the new Core applied first moves the count and the applied net alike,
# so the sum stands.
flip_carry_once() {
  local mode=$1 w=$UP_WORK out k p bad moved
  out="$(awk -F"$UP_TAB" 'FILENAME ~ /flip-moved/ { n = split($2, h, ","); for (i = 1; i <= n; i++) if (h[i] != "own delta") m[$1] = 1; next }
    FILENAME ~ /flip-declared/ { d[$1] = $2; dn[$1] = $3; next }
    $6 == "" && $5 != 0 { if ($1 in m) { mv++; next } add[$1] += $5; c7[$1] = $7 }
    END { for (b in add) { k++; p += add[b]; want = c7[b] + add[b]
            if (!(b in d)) bad = bad " " b " (not declared; want " want ")"
            else if (dn[b] != 1) bad = bad " " b " (declared " dn[b] " times)"
            else if (d[b] != want) bad = bad " " b " (declared " d[b] ", want " c7[b] " + " add[b] " = " want ")" }
          printf "%d|%d|%d|%s\n", k, p, mv, bad }' "$w/flip-moved.tsv" "$w/flip-declared.tsv" "$w/flip-forecast.tsv")"
  IFS='|' read -r k p moved bad <<<"$out"
  if [ "$k" = 0 ]; then
    if [ "$mode" = running ]; then
      noinput "flip carry once" "no carried cart to add to that Core's ledger left alone ($moved moved since step 7): the running stop gave the carry nothing to add"
    else
      notex "flip carry once" "no carried cart to add to that Core's ledger left alone ($moved moved since step 7)"
    fi
  elif [ -n "$bad" ]; then
    red "flip carry once" "of $k carried cart(s) ($p part(s) to add):$bad"
  else
    held "flip carry once" "each of $k carried cart(s) was declared at the cutover once, at its count at step 7 plus its carry ($p part(s)); $moved moved by Core's ledger since step 7, not judged"
  fi
}

# flip_era2 ROW: no draws-history row (era -2, a copy of an applied delta) of the station was applied
# after its cutover row, while Core judged its draws above it.
flip_era2() {
  local cut=$1 n draws
  IFS="$UP_TAB" read -r n draws <"$UP_WORK/flip-after.tsv"
  if [ "${draws:-0}" = 0 ]; then
    noinput "flip era -2" "Core judged no draw of the station above its cutover row $cut: nothing ran that the old stream could have copied"
  elif [ "$n" = 0 ]; then
    held "flip era -2" "no era -2 row after the cutover row $cut, over $draws draw(s) Core judged above it"
  else
    red "flip era -2" "$n era -2 row(s) applied after the cutover row $cut ($draws draw(s) judged above it): Core applied the old stream's deltas after the flip"
  fi
}

# flip_corrections: once the run settled and Core's sender had its wait, none is due.
flip_corrections() {
  local w=$UP_WORK draws n waited
  IFS="$UP_TAB" read -r _ draws <"$w/flip-after.tsv"
  waited="$(awk -F"$UP_TAB" '$1 == "due_wait_s" { print $2 }' "$w/flip.tsv" 2>/dev/null)"
  n="$(grep -c . "$w/flip-due.tsv")"
  if [ "${draws:-0}" = 0 ]; then
    noinput "flip corrections" "Core judged no draw of the station above its cutover row: nothing that could want a correction"
  elif [ "$n" = 0 ]; then
    held "flip corrections" "none due once the run settled (${waited:-0} s waited), over $draws draw(s) judged above the cutover"
  else
    red "flip corrections" "$n correction(s) still due after ${waited:-0} s (id seat node kind era as_of): $(head -n 5 "$w/flip-due.tsv" | tr '\t\n' ' ;')"
  fi
}

# flip_holds: the upgraded Edge's migration dropped the open catid holds of step 5, a hold-dropped
# row per seat with its parts (as many parts per seat as the holds held), each with a reason of its
# own (not "cutover", which names a style flip's drop), and Core's copy holds each row.
flip_holds() {
  local w=$UP_WORK cuts out rows seats parts reasons bad unshipped
  cuts="$(awk -F"$UP_TAB" '$3 == "cutover"' "$w/flip-migration.tsv" | grep -c .)"
  if [ "$cuts" = 0 ]; then
    noinput "flip hold-dropped" "the upgraded Edge's migration wrote no cutover row (none in its log between step 5's head $(tr '\t' '/' <"$w/step5-loghead.tsv") and the boot's first start row): no flip to drop the holds at"
    return 0
  fi
  if [ ! -s "$w/step5-holds.tsv" ]; then
    noinput "flip hold-dropped" "the Edge held no open catid hold at the stop: nothing for the flip to drop"
    return 0
  fi
  out="$(awk -F"$UP_TAB" 'FILENAME ~ /step5-holds/ { want[$1] += $3; next }
    FILENAME ~ /flip-core-mig/ { core[$1 FS $2] = 1; next }
    $3 == "hold_dropped" { n++; got[$4] += $6; p += $6; r[$7]++; if (!(($1 FS $2) in core)) un++
      if ($7 == "" || $7 == "cutover") bad = bad " row " $2 " (reason \"" $7 "\")" }
    END { for (s in want) if (want[s] != got[s]) bad = bad " seat " s " (" got[s] + 0 " part(s) dropped, " want[s] " held)"
          for (s in got) { k++; if (!(s in want)) bad = bad " seat " s " (dropped " got[s] ", held none)" }
          for (x in r) rs = rs (rs == "" ? "" : ", ") "\"" x "\" " r[x]
          printf "%d|%d|%d|%s|%s|%d\n", n, k, p, rs, bad, un }' \
    "$w/step5-holds.tsv" "$w/flip-core-mig.tsv" "$w/flip-migration.tsv")"
  IFS='|' read -r rows seats parts reasons bad unshipped <<<"$out"
  if [ -n "$bad" ] || [ "$unshipped" != 0 ]; then
    red "flip hold-dropped" "$rows row(s) at $seats seat(s), $parts part(s), reasons ${reasons:-none};${bad:- }; $unshipped not in Core's copy"
  else
    held "flip hold-dropped" "$rows row(s) at $seats seat(s), $parts part(s), the open holds of step 5; reasons $reasons; Core's copy holds each"
  fi
}

up_summary() {
  [ "$DRY" != 1 ] || { say "upgrade $1 $2: dry run done"; return 0; }
  say "upgrade $1 $2: step wall times: $(awk -F"$UP_TAB" '{ printf "%s%s %.1fs", sep, $1, $2 / 1000; sep = ", " }' "$UP_WORK/steps.tsv")"
  say "upgrade $1 $2: $UP_HELD held, $UP_RED red, $UP_NOINPUT no input, $UP_NOTEX not exercised ($UP_WORK/checks.tsv); the stack stays up on this tree's pair for rollback"
  [ $((UP_RED + UP_NOINPUT)) -eq 0 ] || exit 1
}

# verb_judge_flip [WORK]: the flip's checks judged again from a kept upgrade run's files
# (up_flip_judge), with no stack: the last upgrade's folder by default. Its checks go to the
# folder's checks-judge-flip.tsv. Exits 1 when a check is red or had no input.
verb_judge_flip() {
  [ $# -le 1 ] || usage
  local work="${1:-}" st mode
  [ -n "$work" ] || work="$(cat "$DIR/upgrade-latest" 2>/dev/null)"
  [ -n "$work" ] && [ -d "$work" ] || die "no upgrade run at '$work'"
  st="$(cat "$work/station" 2>/dev/null)"
  [ -n "$st" ] || die "no station in $work (no upgrade run there)"
  mode="$(cat "$work/mode" 2>/dev/null)"
  if [ -z "$mode" ]; then case "${work##*/}" in *-running-*) mode=running ;; *) mode=idle ;; esac; fi
  UP_WORK="$work" UP_CHECKS=checks-judge-flip.tsv
  [ "$DRY" = 1 ] || : >"$work/$UP_CHECKS"
  say "judge-flip: $work, station $st, $mode"
  up_flip_judge "$st" "$mode"
  say "judge-flip: $UP_HELD held, $UP_RED red, $UP_NOINPUT no input, $UP_NOTEX not exercised ($work/$UP_CHECKS)"
  [ $((UP_RED + UP_NOINPUT)) -eq 0 ] || exit 1
}

# ── rollback ─────────────────────────────────────────────────────────────────────────────────────

verb_rollback() {
  [ $# -le 1 ] || usage
  local work="${1:-}" tag st img t0 c0 cursor lost n before_t before_d i ok=""
  if [ -z "$work" ]; then
    if [ "$DRY" = 1 ]; then work="$DIR/<last upgrade>"; else work="$(cat "$DIR/upgrade-latest" 2>/dev/null)"; fi
  fi
  [ "$DRY" = 1 ] || [ -s "$work/core-step0.dump" ] || die "no upgrade run at '$work' (no core-step0.dump)"
  [ "$DRY" = 1 ] || [ -s "$work/edge-pre-install.tar.gz" ] || die "no installer's backup at $work"
  export MSYS_NO_PATHCONV=1
  UP_WORK="$work"
  tag="$(cat "$work/tag" 2>/dev/null || echo "<tag>")" st="$(cat "$work/station" 2>/dev/null || echo "<station>")"
  img="$IMG_REPO:$tag"
  old() { dc -f "$UP_WORK/old.yml" "$@"; }
  tools
  say "rollback to $tag from $work"

  step R1 "stop this tree's Edge (systemctl stop shingo-edge)"
  dc stop -t 90 edge || die "stop edge failed"
  run docker run --rm -v "${PROJECT}_edge-data:/data" -v "$work:/out" "$UP_TOOLS" tar czf /out/edge-after-upgrade.tar.gz -C /data . \
    || die "the new build's database was not kept"
  say "step R1: the new build's database kept as $work/edge-after-upgrade.tar.gz"

  step R2 "stop this tree's Core (systemctl stop shingo-core)"
  dc stop core || die "stop core failed"

  step R3 "Core's database from step 0's dump (drop, create, pg_restore)"
  up_restore_core "$work/core-step0.dump" restore-rollback.log
  core_counts "$work/core-rollback-counts.tsv"
  if ! dry "rollback: Core is as it was at the dump"; then
    if cmp -s "$work/core-step0-counts.tsv" "$work/core-rollback-counts.tsv"; then
      held "rollback Core" "every Core table holds the row count it held at step 0's dump ($(wc -l <"$work/core-step0-counts.tsv" | tr -d ' ') tables)"
    else
      red "rollback Core" "Core's tables differ from step 0's counts: diff $work/core-step0-counts.tsv $work/core-rollback-counts.tsv"
    fi
  fi

  step R4 "the Edge's database from the installer's backup (step 8's tar)"
  run docker run --rm -v "${PROJECT}_edge-data:/data" -v "$work:/in" "$UP_TOOLS" sh -c \
    'rm -f /data/shingoedge.db /data/shingoedge.db-wal /data/shingoedge.db-shm /data/shingoedge.db-journal && tar xzf /in/edge-pre-install.tar.gz -C /data' \
    || die "the installer's backup did not go back"
  if ! dry "rollback: the Edge's schema is the old build's"; then
    n="$(edge_db "SELECT max(version) FROM schema_migrations")"
    if [ "$n" = "$(awk -F"$UP_TAB" '$1 == "schema" { print $2 }' "$work/step5.tsv")" ]; then
      held "rollback Edge" "the Edge's database is back at schema $n, as at step 5"
    else
      red "rollback Edge" "the Edge's database is at schema $n after the restore"
    fi
  fi

  step R5 "start the $tag Core"
  old up -d --no-deps --no-build core || die "the $tag Core did not start"
  wait_up "$CORE/login" "the $tag Core" 600

  step R6 "start the $tag Edge"
  old up -d --no-deps --no-build edge || die "the $tag Edge did not start"
  wait_up "$EDGE/status" "the $tag Edge" 300
  sim_lines overrun

  step R7 "the $tag pair counts again"
  if ! dry "rollback: the old pair counts again"; then
    before_t="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
    for i in $(seq 1 24); do
      sleep 5
      status_read
      if [ "$(pg "SELECT count(*) FROM cell_part_events WHERE station_uid = '$st' AND recorded_at >= '$before_t'")" -gt 0 ] \
        && [ "$(pg "SELECT count(*) FROM inventory_delta_dedup WHERE station_uid = '$st' AND scope_kind = 'bin' AND updated_at >= '$before_t'")" -gt 0 ] \
        && [ "$(status_field dead_letters)" = 0 ]; then ok=yes; break; fi
    done
    if [ -n "$ok" ]; then
      held "rollback counts" "the $tag Edge's ticks and bin deltas reach the restored Core again ($(status_line))"
    else
      red "rollback counts" "in 120 s the $tag pair did not move both a tick and a bin delta into Core ($(status_line))"
    fi
    t0="$(awk -F"$UP_TAB" '$1 == "at" { print $2 }' "$work/step0.tsv")"
    c0="$(awk -F"$UP_TAB" '$1 == "core_max_snapshot" { print $2 }' "$work/step0.tsv")"
    cursor="$(awk -F"$UP_TAB" '$1 == "cursor" { print $2 }' "$work/step5.tsv")"
    lost="$(awk -v a="$c0" -v b="$cursor" '$1 > a && $1 <= b' "$work/step5-ticks.txt" | wc -l | tr -d ' ')"
    say "rollback: Core lost the $lost tick(s) it applied between step 0's dump ($t0, snapshot $c0) and the stop (the Edge's cursor $cursor is past them); bin deltas heal on each scope's next delta (net less applied_net)"
    rec measure.tsv "rollback_lost_ticks$UP_TAB$lost"
  fi
  step_end
  [ "$DRY" = 1 ] && { say "rollback: dry run done"; return 0; }
  say "rollback to $tag: step wall times: $(awk -F"$UP_TAB" '$1 ~ /^R/ { printf "%s%s %.1fs", sep, $1, $2 / 1000; sep = ", " }' "$work/steps.tsv")"
  say "rollback to $tag: $UP_HELD held, $UP_RED red; the stack stays up on the $tag pair"
  [ "$UP_RED" -eq 0 ] || exit 1
}
