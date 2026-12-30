# scripts/sim-rig-upgrade.sh — sourced by scripts/sim-rig.sh, whose helpers and settings it uses
# (run, dc, read_cmd, http, wait_up, say, die, sql, pause, PROJECT, PORTS_YML, CORE, DIR, DRY, IMG_REPO).
# Not run on its own. It holds three verbs, one push rehearsed with the installers' own order:
#
#   upgrade TAG       a TAG pair, seeded, to this tree's: Core first, with the old stations running
#                     against it, then each station, each database converted by `migrate up` before
#                     its service starts. On the way an order cancelled while Core was down, and a
#                     swap cancelled while its robot waits, both from an old station; strokes made
#                     while a station was down; a press made with Core stopped, and one that waits
#                     over each side's restart.
#   rollback [WORK]   the last upgrade's pair (or WORK's) back to TAG: the stations, then Core, by
#                     the down steps the installers print, one station with a press still open.
#   lost-core         this tree's pair on a Core database put back from a copy older than the
#                     oldest row each station holds, then on an empty one.
#
# Each step is timed (steps.tsv), and each migration step by the line it logs (migrations.tsv). Each
# check is named HELD, RED, NO INPUT or NOT EXERCISED (checks.tsv); a verb exits 1 on a RED or a NO
# INPUT.
#
# Inputs, both or neither (paths only; never commit them, nor anything read from them: the repo is
# public). Without them the TAG pair is seeded from TAG's own plants/master.yaml, both stations, and
# whatever needs a plant's size reads NOT EXERCISED:
#   SIM_RIG_PLANT_EDGE_DB    a copy of a plant station's database (shingoedge.db)
#   SIM_RIG_PLANT_CORE_DUMP  a copy of the same plant's Core dump (pg_dump -Fc)
# Waits (wall seconds; the sim runs at ten times that, a plant's copies at its own pace):
#   SIM_RIG_UPGRADE_WARM (default 120) the TAG pair works before Core stops, and again after it;
#   SIM_RIG_UPGRADE_DOWN (default 20) Core stopped, and each station stopped, beyond their steps.
#
# The PLC is the fake one, kept in each station's volume (sim-plc.json), so a station that starts
# meets the strokes its lines made while it was down.

UP_TAB="$(printf '\t')"
UP_WORK=""
UP_TOOLS=""
UP_STEP=""
UP_STEP_T0=0
UP_HELD=0 UP_RED=0 UP_NOINPUT=0 UP_NOTEX=0
UP_SVCS="edge edge2"
UP_PLANT=0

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
held() { UP_HELD=$((UP_HELD + 1)); say "HELD $1: $2"; rec checks.tsv "HELD$UP_TAB$1$UP_TAB$2"; }
red() { UP_RED=$((UP_RED + 1)); say "RED $1: $2"; rec checks.tsv "RED$UP_TAB$1$UP_TAB$2"; }
noinput() { UP_NOINPUT=$((UP_NOINPUT + 1)); say "NO INPUT $1: $2"; rec checks.tsv "NO INPUT$UP_TAB$1$UP_TAB$2"; }
notex() { UP_NOTEX=$((UP_NOTEX + 1)); say "NOT EXERCISED $1: $2"; rec checks.tsv "NOT EXERCISED$UP_TAB$1$UP_TAB$2"; }
# dry NAME: true on a dry run, which prints the check and evaluates none.
dry() { if [ "$DRY" = 1 ]; then echo "+ check $1" >&2; return 0; fi; return 1; }
summary() {
  step_end
  [ "$DRY" = 1 ] || dc logs --no-color core edge edge2 >"$UP_WORK/logs-$(date -u +%H%M%S).txt" 2>&1
  say "$1: $UP_HELD held, $UP_RED red, $UP_NOINPUT no input, $UP_NOTEX not exercised; the run's folder is $UP_WORK"
  [ "$UP_RED" = 0 ] && [ "$UP_NOINPUT" = 0 ] || exit 1
}

compose() { docker compose -p "$PROJECT" -f docker-compose.dev.yml ${PORTS_YML:+-f "$PORTS_YML"} "$@"; }
old() { dc -f "$UP_WORK/old.yml" "$@"; }
new() { dc -f "$UP_WORK/new.yml" "$@"; }
# pg SQL: Core's database, tab-separated rows, no header; stops on an error.
pg() { read_cmd "<pg>" compose exec -T postgres psql -U shingocore -d shingocore -At -q -F "$UP_TAB" -v ON_ERROR_STOP=1 -c "$1"; }
# edge_db SVC SQL: a station's database file in its volume, by the sqlite3 CLI, read-only.
edge_db() { read_cmd "<sqlite>" docker run --rm -v "${PROJECT}_$1-data:/data" "$UP_TOOLS" sqlite3 -readonly -cmd ".timeout 15000" -separator "$UP_TAB" /data/shingoedge.db "$2"; }
# edge_write SVC SQL: a write to it, the station stopped.
edge_write() { read_cmd "<sqlite>" docker run --rm -v "${PROJECT}_$1-data:/data" "$UP_TOOLS" sqlite3 /data/shingoedge.db "$2"; }

# tools: an image with the sqlite3 CLI, jq and tar, built once.
tools() {
  UP_TOOLS="$IMG_REPO:tools"
  if [ "$DRY" = 1 ]; then echo "+ docker build -t $UP_TOOLS - (alpine:3.19, sqlite jq tar)" >&2; return 0; fi
  docker image inspect "$UP_TOOLS" >/dev/null 2>&1 && return 0
  printf 'FROM alpine:3.19\nRUN apk add --no-cache sqlite jq tar\n' | docker build -q -t "$UP_TOOLS" - >/dev/null \
    || die "the tools image ($UP_TOOLS) did not build"
}

# url SVC: a station's own page. station SVC: its uid, from the run's configs.
url() { case "$1" in edge2) echo "http://127.0.0.1:$EDGE2_PORT" ;; *) echo "http://127.0.0.1:$EDGE1_PORT" ;; esac; }
station() { if [ "$DRY" = 1 ]; then echo "<$1-station>"; else sed -n "s/^$1$UP_TAB//p" "$UP_WORK/stations.tsv"; fi; }
# until_true SECONDS CMD...: CMD every 2 s until it is true, at most SECONDS.
until_true() {
  local deadline=$((EPOCHSECONDS + $1))
  shift
  until "$@"; do
    [ "$EPOCHSECONDS" -lt "$deadline" ] || return 1
    sleep 2
  done
}

# ── What is read of a pair ───────────────────────────────────────────────────────────────────────

# head SVC: the newest row of the station's live log, "era id". applied SVC: Core's last row of it.
head_of() { edge_db "$1" "SELECT era, id FROM station_log WHERE era > 0 ORDER BY era DESC, id DESC LIMIT 1"; }
applied_of() { pg "SELECT era, applied_id FROM station_log_applied WHERE station_uid = '$(station "$1")'"; }
# ships SVC: Core holds the station's log to the row that was its newest when this was asked.
SHIP_ERA=0 SHIP_ID=0
ships() {
  local e i
  IFS="$UP_TAB" read -r e i <<<"$(applied_of "$1")"
  [ -n "${i:-}" ] || return 1
  [ "$e" -gt "$SHIP_ERA" ] || { [ "$e" = "$SHIP_ERA" ] && [ "$i" -ge "$SHIP_ID" ]; }
}
# aside SVC: the station's rows Core set aside, "records rows" (v0.24.2's table counts no rows).
aside() {
  local rows=1
  [ "$(pg "SELECT count(*) FROM information_schema.columns WHERE table_name = 'station_log_exceptions' AND column_name = 'rows'")" = 0 ] || rows=rows
  pg "SELECT count(*), COALESCE(sum($rows), 0) FROM station_log_exceptions WHERE station_uid = '$(station "$1")'"
}
status_of() { curl -s -m 10 "$(url "$1")/status" 2>/dev/null | grep -oE "\"$2\":(\"[^\"]*\"|-?[0-9]+)" | head -1 | sed 's/^[^:]*://; s/"//g'; }
# beats SVC: Core's count of the station's heartbeats, as its last one's stamp.
beats() { pg "SELECT COALESCE(last_heartbeat::text, '') FROM edge_registry WHERE station_uid = '$(station "$1")'"; }

# up_ships NAME SVC SECONDS: the check that a station's log ships to Core: its newest row now is at
# Core within SECONDS, and Core set no row of it aside that it had not before (ASIDE_<svc>).
up_ships() {
  local name=$1 svc=$2 secs=$3 now
  dry "$name: $svc ships its log, nothing set aside" && return 0
  IFS="$UP_TAB" read -r SHIP_ERA SHIP_ID <<<"$(head_of "$svc")"
  if ! until_true "$secs" ships "$svc"; then
    red "$name" "$svc: Core is at $(applied_of "$svc" | tr '\t' '/') of a log at $SHIP_ERA/$SHIP_ID after $secs s: $(curl -s -m 10 "$(url "$svc")/status" | grep -oE '"station_log":\{[^}]*\}')"
    return 1
  fi
  now="$(aside "$svc" | tr '\t' ' ')"
  if [ "$now" != "$(cat "$UP_WORK/aside-$svc" 2>/dev/null || echo "0 0")" ]; then
    red "$name" "$svc: Core set rows aside (records and rows): $(cat "$UP_WORK/aside-$svc" 2>/dev/null || echo "0 0") before, $now now"
    return 1
  fi
  held "$name" "$svc: Core holds its log to $SHIP_ERA/$SHIP_ID, nothing set aside, dead letters $(status_of "$svc" dead_letters)"
}
aside_keep() { [ "$DRY" = 1 ] || aside "$1" | tr '\t' ' ' >"$UP_WORK/aside-$1"; }

# counters SVC FILE: each counter of the station's file as one line, the same from v74's two tables
# and from v85's one: production, its number, process, PLC, tag, count, the log key of its last
# counted reading; station, its id, process, PLC, tag, count and the pair's.
counters() {
  local q
  if [ "$(edge_db "$1" "SELECT count(*) FROM pragma_table_info('line_counters') WHERE name = 'point'")" = 1 ]; then
    q="SELECT 'production', point, process_id, plc_name, tag_name, last_count, last_counted_era, last_counted_id FROM line_counters WHERE point IS NOT NULL
       UNION ALL SELECT 'station', id, process_id, plc_name, tag_name, last_count, tag_name_2, last_count_2 FROM line_counters WHERE point IS NULL ORDER BY 1, 2"
  else
    q="SELECT 'production', rp.id, p.id, rp.plc_name, rp.tag_name, rp.last_count, rp.last_counted_era, rp.last_counted_id
         FROM processes p JOIN reporting_points rp ON rp.plc_name = p.counter_plc_name AND rp.tag_name = p.counter_tag_name WHERE p.deleted_at IS NULL
       UNION ALL SELECT 'station', id, process_id, plc_name, tag_name, last_count, tag_name_2, last_count_2 FROM line_counters ORDER BY 1, 2"
  fi
  edge_db "$1" "$q" | { if [ "$DRY" = 1 ]; then cat >/dev/null; else cat >"$UP_WORK/$2"; fi; }
}

# ── The installers' steps ────────────────────────────────────────────────────────────────────────

# convert PAIR SVC WAY...: `migrate WAY...` by PAIR's build on SVC's database, with no service
# running on it, as the installer runs it; each step's time kept (migrations.tsv).
convert() {
  local pair=$1 svc=$2 bin=shingoedge cfg log t0
  shift 2
  [ "$svc" != core ] || bin=shingocore
  cfg="$(cfg_of "$svc")"
  if [ "$DRY" = 1 ]; then "$pair" run --rm --no-deps -T "$svc" "$bin" migrate -config "$cfg" "$@"; return 0; fi
  log="$UP_WORK/migrate-$svc-$1${2:+-$2}.log"
  t0=$(now_ms)
  "$pair" run --rm --no-deps -T "$svc" "$bin" migrate -config "$cfg" "$@" >"$log" 2>&1 \
    || { tail -n 5 "$log"; die "$bin migrate $* failed on $svc: $log"; }
  sed -nE "s/.*migrations: v([0-9]+) (up|down) in ([0-9.]+)s \(.*/$svc$UP_TAB\1$UP_TAB\2$UP_TAB\3/p" "$log" >"$log.steps"
  cat "$log.steps" >>"$UP_WORK/migrations.tsv"
  say "$svc migrate $*: $(fmt_ms $(($(now_ms) - t0))) with the program's own start; $(awk -F"$UP_TAB" '{ printf "%sv%s %s %ss", sep, $2, $3, $4; sep = ", " } END { if (!NR) printf "no step ran" }' "$log.steps")"
}
# cfg_of SVC: the settings file SVC starts with; UP_CORE_CFG where the pair is the plain stack's.
UP_CORE_CFG=/etc/shingo/rig/shingocore.yaml
cfg_of() {
  case "$1" in
    core) echo "$UP_CORE_CFG" ;;
    edge2) echo /etc/shingo/rig/edge2.yaml ;;
    *) echo /etc/shingo/rig/edge.yaml ;;
  esac
}
schema_of() { if [ "$1" = core ]; then pg "SELECT max(version) FROM schema_migrations"; else edge_db "$1" "SELECT max(version) FROM schema_migrations"; fi; }

# ── A person's hands ─────────────────────────────────────────────────────────────────────────────

JAR=""
login() {
  [ -n "$JAR" ] || { JAR="$(jar_file)"; trap 'rm -f "$JAR"' EXIT; }
  if [ "$DRY" = 1 ]; then echo "+ curl -X POST $1/login (admin)" >&2; return 0; fi
  case "$(curl -s -m 10 -w '\n%{http_code}' -c "$JAR" -d "username=admin&password=admin" "$1/login" | tail -n 1)" in
    30*) ;; *) die "$1 refused the login" ;; esac
}
# cancel_at SVC UUID: a person cancels the order at the station. False where the station refuses:
# the copies of a plant's two databases are not of one moment, and it may have ended there.
cancel_at() {
  local id
  id="$(edge_db "$1" "SELECT id FROM orders WHERE uuid = '$2'")"
  login "$(url "$1")"
  http POST "$(url "$1")/api/orders/$id/cancel" '{}' "$JAR" >/dev/null && return 0
  say "$1, which has it $(edge_db "$1" "SELECT status FROM orders WHERE uuid = '$2'"), refused the cancel of $2"
  return 1
}
# SEAT_SQL: the seat of a line whose cart has the most left, furthest from its swap.
SEAT_SQL="FROM process_node_runtime_states r JOIN style_node_claims c ON c.id = r.active_claim_id
    WHERE r.active_bin_id > 0 AND c.role = 'consume' AND c.swap_mode <> 'manual_swap' ORDER BY r.remaining_uop_cached DESC LIMIT 1"
# count_at SVC: a person's COUNT there, one more than the tile shows, or 10 for a cart as good as
# empty: PRESS_ACT, its row's uuid in the station's log, PRESS_BIN and PRESS_UOP. False, with no
# PRESS_ACT, when the station wrote no press.
PRESS_ACT="" PRESS_BIN="" PRESS_UOP=""
count_at() {
  local svc=$1 seat epoch uop before
  PRESS_ACT="" PRESS_BIN="" PRESS_UOP=""
  before="$(edge_db "$svc" "SELECT COALESCE(max(id), 0) FROM station_log WHERE kind = 'act'")"
  IFS="$UP_TAB" read -r seat PRESS_BIN epoch uop <<<"$(edge_db "$svc" "SELECT r.process_node_id, r.active_bin_id, r.active_bin_epoch, r.remaining_uop_cached $SEAT_SQL")"
  [ -n "${uop:-}" ] || { [ "$DRY" = 1 ] || return 1; }
  PRESS_UOP=$(( ${uop:-0} > 4 ? uop + 1 : 10 ))
  # The page waits up to its own limit for Core's answer and then says the press waits.
  http POST "$(url "$svc")/api/process-nodes/$seat/record-count" "{\"bin_id\":$PRESS_BIN,\"epoch\":$epoch,\"actual_uop\":$PRESS_UOP,\"actor\":\"sim-rig\"}" \
    || say "$svc answered the COUNT with no 2xx"
  PRESS_ACT="$(edge_db "$svc" "SELECT json_extract(body, '\$.act') FROM station_log WHERE kind = 'act' AND id > $before ORDER BY era DESC, id DESC LIMIT 1")"
  [ -n "$PRESS_ACT" ]
}
act_row() { pg "SELECT COALESCE(status::text, 'open'), tries, closed_at IS NOT NULL FROM station_acts WHERE act = '$1'"; }
act_closed() { [ "$(pg "SELECT count(*) FROM station_acts WHERE act = '$1' AND closed_at IS NOT NULL")" = 1 ]; }
# up_press_taken NAME SVC [REFUSED]: PRESS_ACT was taken, once: closed at Core with 200, and answered
# once in the station's log. With REFUSED (words) a refusal is as good, for what they say.
up_press_taken() {
  local name=$1 svc=$2 may=${3:-} row answers why
  dry "$name: the press is taken once" && return 0
  [ -n "$PRESS_ACT" ] || { noinput "$name" "$svc wrote no press in its log"; return 0; }
  if ! until_true 180 act_closed "$PRESS_ACT"; then
    red "$name" "$svc: the COUNT on bin $PRESS_BIN is not done at Core after 180 s ($(act_row "$PRESS_ACT" | tr '\t' ' '))"
    return 0
  fi
  row="$(act_row "$PRESS_ACT" | tr '\t' ' ')"
  answered() { [ "$(edge_db "$svc" "SELECT count(*) FROM station_log WHERE kind = 'answer' AND json_extract(body, '\$.act') = '$PRESS_ACT'")" != 0 ]; }
  until_true 60 answered
  answers="$(edge_db "$svc" "SELECT count(*) FROM station_log WHERE kind = 'answer' AND json_extract(body, '\$.act') = '$PRESS_ACT'")"
  case "$row" in
    "200 "*) if [ "$answers" = 1 ]; then held "$name" "$svc: the COUNT of $PRESS_UOP on bin $PRESS_BIN was taken once (status, tries, closed: $row), and answered once"
             else red "$name" "$svc: the COUNT was taken ($row), and the station's log has $answers answers to it"; fi ;;
    *) why="$svc: the COUNT of $PRESS_UOP on bin $PRESS_BIN ended $row: $(pg "SELECT sentence FROM station_acts WHERE act = '$PRESS_ACT'")"
       if [ -n "$may" ] && [ "${row:0:3}" = 409 ] && [ "$answers" = 1 ]; then held "$name" "$why, and was answered once; $may"
       else red "$name" "$why"; fi ;;
  esac
}
# hold_bin SVC SECONDS: another session of Core's database holds the row of the cart the next press
# is on, so the press stays open at Core that long.
hold_bin() {
  run compose exec -d postgres psql -U shingocore -d shingocore -q \
    -c "BEGIN; SELECT id FROM bins WHERE id = $1 FOR UPDATE; SELECT pg_sleep($2); COMMIT" || die "the bin's row was not held"
}
# press_open SVC BIN: SVC's press on BIN is open at Core.
press_open() { [ "$(pg "SELECT count(*) FROM station_acts WHERE station_uid = '$(station "$1")' AND closed_at IS NULL AND bin_id = $2")" != 0 ]; }
seat_bin() { edge_db "$1" "SELECT r.active_bin_id $SEAT_SQL"; }

# ── upgrade ──────────────────────────────────────────────────────────────────────────────────────

verb_upgrade() {
  [ $# -eq 1 ] || usage
  local tag=$1 svc warm="${SIM_RIG_UPGRADE_WARM:-120}" down="${SIM_RIG_UPGRADE_DOWN:-20}"
  git rev-parse -q --verify "refs/tags/$tag" >/dev/null || die "no tag $tag"
  local edb="${SIM_RIG_PLANT_EDGE_DB:-}" cdump="${SIM_RIG_PLANT_CORE_DUMP:-}"
  if [ -n "$edb$cdump" ]; then
    [ -n "$edb" ] && [ -n "$cdump" ] || die "a plant's copies are a pair: set SIM_RIG_PLANT_EDGE_DB and SIM_RIG_PLANT_CORE_DUMP, or neither"
    [ "$DRY" = 1 ] || { [ -s "$edb" ] && [ -s "$cdump" ]; } || die "no input: $edb or $cdump is no file with data"
    UP_PLANT=1 UP_SVCS=edge
  fi
  export MSYS_NO_PATHCONV=1
  refuse_running
  UP_WORK="$DIR/upgrade-$tag-$(date -u +%Y%m%dT%H%M%SZ)"
  run mkdir -p "$UP_WORK/old" "$UP_WORK/new" "$UP_WORK/seed" || die "no run folder"
  if [ "$DRY" != 1 ]; then
    UP_WORK="$(hostpath "$UP_WORK")"
    printf '%s\n' "$UP_WORK" >"$DIR/upgrade-latest"
    printf '%s\n' "$tag" >"$UP_WORK/tag"
    printf '%s\n' "$UP_SVCS" >"$UP_WORK/stations"
    printf '%s\n' "$UP_PLANT" >"$UP_WORK/plant"
  fi
  say "upgrade from $tag: the run's folder is $UP_WORK"
  up_images "$tag"
  up_pair "$tag" "$edb" "$cdump"

  say "setup: the $tag pair works for $warm s"
  pause "$warm"
  for svc in $UP_SVCS; do
    aside_keep "$svc"
    up_ships "0 the $tag pair ships" "$svc" 60 || die "the $tag pair does not ship its log: there is nothing to rehearse on"
  done

  step 1 "a dump of Core's database"
  up_dump core-before.dump

  step 2 "Core: stopped, converted, started; the $tag stations run on"
  local gone=""
  old stop core || die "stop core failed"
  up_cancel_core_down
  pause "$down"
  convert new core up
  new up -d --no-deps --no-build core || die "this tree's Core did not start"
  wait_up "$CORE/login" "this tree's Core" 300

  step 3 "each $tag station heard, its log at Core, nothing set aside"
  dry "3 what Core has heard" || for svc in $UP_SVCS; do beats "$svc" >"$UP_WORK/beats-$svc"; done
  for svc in $UP_SVCS; do up_heard "$svc"; done
  up_cancelled_while_down

  step 4 "the $tag stations and this tree's Core together"
  up_cancel_staged
  pause "$warm"
  for svc in $UP_SVCS; do up_ships "4 an old station on the new Core" "$svc" 120; done

  for svc in $UP_SVCS; do
    step "5 $svc" "the station: stopped, converted, started"
    up_station "$svc" "$down"
  done

  step 6 "a person's presses, on this tree's pair"
  for svc in $UP_SVCS; do up_presses "$svc"; done
  up_plant_size
  summary "upgrade from $tag"
}

# up_images TAG: the TAG pair's image and this tree's.
up_images() {
  tools
  if [ "$DRY" = 1 ]; then
    echo "+ git archive --format=tar $1 | docker build -f Dockerfile.dev -t $IMG_REPO:$1 -" >&2
    echo "+ docker build -f Dockerfile.dev -t $IMG_REPO:this ." >&2
    return 0
  fi
  docker image inspect "$IMG_REPO:$1" >/dev/null 2>&1 \
    || git archive --format=tar "$1" | docker build -q -f Dockerfile.dev -t "$IMG_REPO:$1" - >"$UP_WORK/build-old.log" 2>&1 \
    || die "the $1 image did not build: $UP_WORK/build-old.log"
  [ "${SIM_RIG_NO_BUILD:-0}" = 1 ] || docker build -q -f Dockerfile.dev -t "$IMG_REPO:this" . >"$UP_WORK/build-new.log" 2>&1 \
    || die "this tree's image did not build: $UP_WORK/build-new.log"
}

# up_yml PAIR IMAGE PLANTS: the compose override a pair runs on: its image, its configs, its plant.
up_yml() {
  local s
  {
    printf '%s\n' "services:"
    for s in core edge edge2; do
      printf '%s\n' "  $s:" "    image: \"$2\"" "    pull_policy: never" \
        "    command: [\"$([ "$s" = core ] && echo shingocore || echo shingoedge)\", \"--config\", \"$(cfg_of "$s")\"]" \
        "    volumes: [\"$UP_WORK/$1:/etc/shingo/rig:ro\"]"
    done
    for s in seed seed-edge2; do
      printf '%s\n' "  $s:" "    image: \"$2\"" "    pull_policy: never" "    volumes: [\"$3:/plants:ro\"]"
    done
  } >"$UP_WORK/$1.yml"
}

# up_pair TAG EDGE_DB CORE_DUMP: the TAG pair up, from its own plants/ or from the plant's copies.
up_pair() {
  local tag=$1 st
  if [ "$DRY" = 1 ]; then
    echo "+ write $UP_WORK/{old,new}.yml and each pair's configs, its own release's" >&2
  else
    git archive --format=tar "$tag" plants | tar -xf - -C "$(cygpath -u "$UP_WORK" 2>/dev/null || echo "$UP_WORK")/seed" || die "the $tag plants did not unpack"
    git show "$tag:shingo-core/shingocore.dev.yaml" >"$UP_WORK/old/shingocore.yaml"
    cp shingo-core/shingocore.dev.yaml "$UP_WORK/new/shingocore.yaml"
    # The old station's operator takes 10 minutes (sim) to press RELEASE, so a robot is found waiting.
    git show "$tag:shingo-edge/shingoedge.dev.yaml" | sed 's/^    loader_auto_load: .*/&\n    swap_release: 600s/' >"$UP_WORK/old/edge.yaml"
    git show "$tag:shingo-edge/shingoedge.edge2.yaml" >"$UP_WORK/old/edge2.yaml"
    grep -q 'swap_release: 600s' "$UP_WORK/old/edge.yaml" || die "the $tag station's config has no operator to slow"
    cp shingo-edge/shingoedge.dev.yaml "$UP_WORK/new/edge.yaml"
    cp shingo-edge/shingoedge.edge2.yaml "$UP_WORK/new/edge2.yaml"
    sed -n "s/^station_uid: *\"\{0,1\}\([^\" ]*\).*/edge$UP_TAB\1/p" "$UP_WORK/old/edge.yaml" >"$UP_WORK/stations.tsv"
    sed -n "s/^station_uid: *\"\{0,1\}\([^\" ]*\).*/edge2$UP_TAB\1/p" "$UP_WORK/old/edge2.yaml" >>"$UP_WORK/stations.tsv"
    up_yml old "$IMG_REPO:$tag" "$UP_WORK/seed/plants"
    up_yml new "$IMG_REPO:this" "$(hostpath "$ROOT")/plants"
  fi
  say "setup: the $PROJECT stack from nothing"
  dc --profile tools down -v --remove-orphans
  if [ "$DRY" = 1 ]; then echo "+ bash scripts/sim-anchor.sh mint" >&2; else run bash scripts/sim-anchor.sh mint || die "anchor"; fi
  if [ "$UP_PLANT" = 1 ]; then up_plant_pair "$tag" "$2" "$3"; return 0; fi
  old up -d postgres kafka core edge edge2 || die "the $tag pair did not start"
  wait_up "$CORE/login" "the $tag Core"
  for st in edge edge2; do wait_up "$(url $st)/status" "the $tag $st"; done
  old stop core || die "stop core failed"
  old --profile tools run --no-deps --rm seed || die "the $tag seed failed"
  old --profile tools run --no-deps --rm seed-edge2 || die "the $tag seed-edge2 failed"
  old start core || die "start core failed"
  old restart edge edge2
  wait_up "$CORE/login" "the $tag Core"
  for st in edge edge2; do wait_up "$(url $st)/status" "the $tag $st"; done
}

# up_plant_pair TAG EDGE_DB CORE_DUMP: the TAG pair on copies of one plant's databases, one station:
# its uid the one Core heard last, its fake PLC the counters it reads, no sim operator, a plant's
# pace. The plant's users are emptied out of both copies before a program starts on them, so each
# makes its default one, which login uses: no login of a plant is read or tried.
up_plant_pair() {
  local st pair
  run cp "$2" "$UP_WORK/seed/edge.db" && run cp "$3" "$UP_WORK/seed/core.dump" || die "the copies failed"
  old up -d --wait postgres kafka || die "postgres and kafka did not come up"
  up_core_database "$UP_WORK/seed/core.dump"
  seed_db() { read_cmd "<sqlite>" docker run --rm -v "$UP_WORK/seed:/seed" "$UP_TOOLS" sqlite3 -separator "$UP_TAB" /seed/edge.db "$1"; }
  { pg "DELETE FROM admin_users" && seed_db "DELETE FROM admin_users"; } >/dev/null || die "the copies' users were not emptied"
  st="$(pg "SELECT station_uid FROM edge_registry WHERE station_uid <> '' ORDER BY last_heartbeat DESC NULLS LAST LIMIT 1")"
  [ -n "$st" ] || die "no input: Core's copy has no station registered"
  if [ "$DRY" != 1 ]; then
    printf 'edge\t%s\n' "$st" >"$UP_WORK/stations.tsv"
    seed_db "SELECT DISTINCT plc_name, tag_name FROM reporting_points WHERE enabled = 1 AND plc_name <> '' AND tag_name <> '' ORDER BY 1, 2" >"$UP_WORK/counters.tsv"
    [ -s "$UP_WORK/counters.tsv" ] || die "no input: the copy has no counter switched on"
    for pair in old new; do
      sed -i 's/^  speed: 10\.0$/  speed: 1.0/' "$UP_WORK/$pair/shingocore.yaml"
      sed -n '1,/^sim:/p' "$UP_WORK/$pair/edge.yaml" | sed "s/^station_uid:.*/station_uid: \"$st\"/" >"$UP_WORK/$pair/edge.plant"
      printf '%s\n' "  enabled: true" "  seed: 1" "  speed: 1.0" "  operators:" "    enabled: false" "  processes:" >>"$UP_WORK/$pair/edge.plant"
      awk -F"$UP_TAB" '{ printf "    - plc_name: \"%s\"\n      tag_name: \"%s\"\n      tick_interval: 5s\n      uop_per_tick: 1\n", $1, $2 }' \
        "$UP_WORK/counters.tsv" >>"$UP_WORK/$pair/edge.plant"
      mv "$UP_WORK/$pair/edge.plant" "$UP_WORK/$pair/edge.yaml"
    done
  fi
  old run --rm --no-deps -T -v "$UP_WORK/seed:/seed" --entrypoint sh edge \
    -c 'rm -f /data/shingoedge.db*; cp /seed/edge.db /data/shingoedge.db' || die "the copy did not go into the station's volume"
  old up -d --no-deps --no-build core edge || die "the $1 pair did not start on the copies"
  wait_up "$CORE/login" "the $1 Core" 600
  wait_up "$(url edge)/status" "the $1 station" 300
}

# up_dump FILE: Core's database into the run's folder. up_core_database [DUMP]: it made anew, Core
# stopped, from DUMP or empty.
up_dump() {
  if [ "$DRY" = 1 ]; then echo "+ pg_dump -U shingocore -d shingocore -Fc > $UP_WORK/$1" >&2; return 0; fi
  compose exec -T postgres pg_dump -U shingocore -d shingocore -Fc >"$UP_WORK/$1" || die "pg_dump failed"
  say "$UP_WORK/$1: $(wc -c <"$UP_WORK/$1" | tr -d ' ') bytes"
}
up_core_database() {
  run compose exec -T postgres psql -U shingocore -d postgres -q -c "DROP DATABASE IF EXISTS shingocore WITH (FORCE)" || die "drop failed"
  run compose exec -T postgres psql -U shingocore -d postgres -q -c "CREATE DATABASE shingocore OWNER shingocore" || die "create failed"
  [ -n "${1:-}" ] || return 0
  if [ "$DRY" = 1 ]; then echo "+ pg_restore -U shingocore -d shingocore --no-owner --no-privileges < $1" >&2; return 0; fi
  compose exec -T postgres pg_restore -U shingocore -d shingocore --no-owner --no-privileges <"$1" >"$UP_WORK/restore.log" 2>&1
  say "restore of $(basename "$1"): $(grep -c '^pg_restore: error:' "$UP_WORK/restore.log") error(s) ($UP_WORK/restore.log)"
  [ "$(pg "SELECT to_regclass('public.station_log_applied') IS NOT NULL")" = t ] || die "no input: the restored database is no Core's with a station log"
}

# up_heard SVC: Core hears the station after its start (beats-SVC is its last heartbeat before), and its log ships.
up_heard() {
  local svc=$1 was
  dry "3 $svc is heard" && return 0
  was="$(cat "$UP_WORK/beats-$svc")"
  heard() { [ "$(beats "$svc")" != "$was" ]; }
  if until_true 120 heard; then held "3 heard" "$svc: Core has its heartbeat ($(status_of "$svc" outbox_depth) rows in its outbox)"; else red "3 heard" "$svc: no heartbeat of it at Core in 120 s"; fi
  up_ships "3 the log ships" "$svc" 180
}

# ── The two cancels of the mixed stretch ─────────────────────────────────────────────────────────

# up_cancel_core_down: with Core stopped, a person at the old station cancels an order whose robot
# is on its way. up_cancelled_while_down: Core, back, has it cancelled, its cart held by no order.
CANCELLED=""
up_cancel_core_down() {
  CANCELLED="$(pg "SELECT edge_uuid FROM orders WHERE station_uid = '$(station edge)' AND status IN ('dispatched', 'in_transit') AND order_type = 'complex' ORDER BY id DESC LIMIT 1")"
  [ -n "$CANCELLED" ] || return 0
  cancel_at edge "$CANCELLED" || CANCELLED=refused
}
# up_refused NAME: the station refused the cancel NAME is about, so there is nothing to judge.
up_refused() {
  if [ "$UP_PLANT" = 1 ]; then notex "$1" "the copies are not of one moment: the station had that order ended"
  else noinput "$1" "the station refused the cancel"; fi
}
up_cancelled_while_down() {
  local row
  dry "3 an order cancelled while Core was down" && return 0
  [ -n "$CANCELLED" ] || { noinput "3 a cancel with Core down" "no order of the station's was on its way as Core stopped"; return 0; }
  [ "$CANCELLED" != refused ] || { up_refused "3 a cancel with Core down"; return 0; }
  ended() { [ "$(pg "SELECT status IN ('cancelled', 'confirmed', 'failed') FROM orders WHERE edge_uuid = '$CANCELLED'")" = t ]; }
  until_true 120 ended
  row="$(pg "SELECT o.status, (SELECT count(*) FROM bins b WHERE b.claimed_by = o.id) FROM orders o WHERE edge_uuid = '$CANCELLED'" | tr '\t' ' ')"
  case "$row" in
    "cancelled 0") held "3 a cancel with Core down" "the order is cancelled at Core, and holds no cart" ;;
    *) red "3 a cancel with Core down" "order $CANCELLED is $row (status, carts it holds) at Core" ;;
  esac
}

# up_cancel_staged: a swap cancelled at the old station while its robot waits and its cart stands at
# the seat's staging: who sends the cart back, and how each return ends. v0.24.2's station sends one
# itself, and this Core sends one of its own.
up_cancel_staged() {
  local found uuid id bin at returns
  dry "4 a swap cancelled while its robot waits" && return 0
  waiting() {
    found="$(pg "SELECT o.edge_uuid, o.id, b.id, n.name FROM orders o JOIN bins b ON b.claimed_by = o.id JOIN nodes n ON n.id = b.node_id
      WHERE o.station_uid = '$(station edge)' AND o.status = 'staged' AND o.order_type = 'complex' AND n.name LIKE 'SLN%' ORDER BY o.id DESC LIMIT 1")"
    [ -n "$found" ]
  }
  if ! until_true 240 waiting; then
    if [ "$UP_PLANT" = 1 ]; then notex "4 a swap cancelled while its robot waits" "nobody works the copies' lines"
    else noinput "4 a swap cancelled while its robot waits" "no robot waited with its cart at a staging node in 240 s"; fi
    return 0
  fi
  IFS="$UP_TAB" read -r uuid id bin at <<<"$found"
  cancel_at edge "$uuid" || { up_refused "4 a swap cancelled while its robot waits"; return 0; }
  say "step 4: order $id cancelled at the old station with cart $bin at $at"
  # Core's own return is told by recovers_order_id, the old station's by being a move out of the same node.
  local ours="recovers_order_id = $id" theirs="recovers_order_id IS DISTINCT FROM $id AND order_type = 'move' AND source_node = '$at'"
  local open="status NOT IN ('cancelled', 'confirmed', 'failed')" n stray
  home() { [ "$(pg "SELECT count(*) FROM orders WHERE id > $id AND ($ours OR ($theirs)) AND status = 'confirmed'")" = 1 ]; }
  until_true 180 home
  returns="$(pg "SELECT string_agg(id || ' by ' || CASE WHEN $ours THEN 'Core' ELSE 'the station' END || ' ' || status, ', ' ORDER BY id) FROM orders
    WHERE id > $id AND ($ours OR ($theirs))")"
  printf '%s\n' "$returns" >"$UP_WORK/returns.txt"
  n="$(printf '%s' "$returns" | awk -F, '{ print NF }')"
  at="$(pg "SELECT COALESCE(n.name, 'no node') FROM bins b LEFT JOIN nodes n ON n.id = b.node_id WHERE b.id = $bin")"
  if home; then held "4 a swap cancelled while its robot waits" "${n:-0} return order(s): $returns; the cart went to $at, once"
  else red "4 a swap cancelled while its robot waits" "no return, or more than one, took the cart: ${returns:-none}; the cart is at $at"; fi
  # The station's own has nothing left to lift and waits until a person cancels it, as the deploy text says to.
  stray="$(pg "SELECT edge_uuid FROM orders WHERE id > $id AND $theirs AND $open ORDER BY id LIMIT 1")"
  [ -n "$stray" ] || return 0
  cancel_at edge "$stray"
  gone() { [ "$(pg "SELECT status FROM orders WHERE edge_uuid = '$stray'")" = cancelled ]; }
  if until_true 60 gone; then held "4 the old station's own return" "it waited at a bare node, and a CANCEL at the station ends it"
  else red "4 the old station's own return" "a CANCEL at the station does not end it: $(pg "SELECT id || ' ' || status FROM orders WHERE edge_uuid = '$stray'")"; fi
}

# ── A station's update ───────────────────────────────────────────────────────────────────────────

# up_station SVC DOWN: the installer's order on one station: stopped, its database copied, converted
# by `migrate up`, started. Its counters are the same before and after the conversion; the strokes
# its lines made meanwhile are counted once.
up_station() {
  local svc=$1 t0 left
  t0=$(now_ms)
  old stop -t 90 "$svc" || die "stop $svc failed"
  counters "$svc" "counters-$svc-before.tsv"
  local head; head="$(head_of "$svc")"
  run docker run --rm -v "${PROJECT}_$svc-data:/data" -v "$UP_WORK:/out" "$UP_TOOLS" tar czf "/out/$svc-before.tar.gz" -C /data . || die "the copy of $svc's database failed"
  pause "$2"
  convert new "$svc" up
  counters "$svc" "counters-$svc-after.tsv"
  if ! dry "5 $svc's counters are the same across v85"; then
    # v85 gives a process that names a PLC and has no reading yet a row at 0, which v74 has nowhere.
    awk -F"$UP_TAB" 'NR == FNR { had[$1, $2]; next } ($1, $2) in had || $6 != 0' \
      "$UP_WORK/counters-$svc-before.tsv" "$UP_WORK/counters-$svc-after.tsv" >"$UP_WORK/counters-$svc-kept.tsv"
    if diff "$UP_WORK/counters-$svc-before.tsv" "$UP_WORK/counters-$svc-kept.tsv" >"$UP_WORK/counters-$svc.diff"; then
      held "5 counters over v85" "$svc: $(wc -l <"$UP_WORK/counters-$svc-kept.tsv" | tr -d ' ') counter(s), each with its number, its count and its place in the log; $(($(wc -l <"$UP_WORK/counters-$svc-after.tsv") - $(wc -l <"$UP_WORK/counters-$svc-kept.tsv"))) with no reading yet, at 0"
    else
      red "5 counters over v85" "$svc: not the same: $UP_WORK/counters-$svc.diff"
    fi
    left="$(grep -c 'v85 leaves process' "$UP_WORK/migrate-$svc-up.log")"
    if [ "$left" = 0 ]; then held "5 no process left without its counter" "$svc: no 'v85 leaves process' line"
    else red "5 no process left without its counter" "$svc: $left: $(grep 'v85 leaves process' "$UP_WORK/migrate-$svc-up.log" | head -3)"; fi
  fi
  new up -d --no-deps --no-build "$svc" || die "this tree's $svc did not start"
  wait_up "$(url "$svc")/status" "this tree's $svc" 300
  say "step 5: $svc was out for $(fmt_ms $(($(now_ms) - t0))), ${2} s of it the rig's own"
  rec out.tsv "$svc$UP_TAB$(($(now_ms) - t0))$UP_TAB$2"
  up_ships "5 the new station ships" "$svc" 180
  up_strokes "$svc" "$head"
}

# up_strokes SVC HEAD: for each production counter, the parts of its readings after HEAD (the log's
# "era id" at the stop) are what its count moved by since, and one of them is the catch-up of the
# strokes made while the station was down. A counter that went back to 0 meanwhile is left out.
up_strokes() {
  local svc=$1 era id out
  dry "5 $svc's strokes while it was down are counted once" && return 0
  IFS="$UP_TAB" read -r era id <<<"$2"
  out="$UP_WORK/strokes-$svc.tsv"
  awk -F"$UP_TAB" '$1 == "production" { printf "%s(%s,%s)", sep, $2, $6; sep = "," }' "$UP_WORK/counters-$svc-before.tsv" >"$UP_WORK/before.sql"
  edge_db "$svc" "WITH b(point, was) AS (VALUES $(cat "$UP_WORK/before.sql")),
      r AS (SELECT json_extract(body, '\$.point') AS point, sum(json_extract(body, '\$.delta')) AS parts,
                   sum(COALESCE(json_extract(body, '\$.catch_up'), '') = 'start') AS starts, sum(CASE WHEN json_extract(body, '\$.catch_up') = 'start' THEN json_extract(body, '\$.delta') ELSE 0 END) AS missed
              FROM station_log WHERE kind = 'reading' AND (era, id) > ($era, $id) GROUP BY 1)
    SELECT b.point, b.was, c.last_count, COALESCE(r.parts, 0), COALESCE(r.starts, 0), COALESCE(r.missed, 0)
      FROM b JOIN line_counters c ON c.point = b.point LEFT JOIN r ON r.point = b.point" >"$out"
  read -r all off twice missed <<<"$(awk -F"$UP_TAB" '$3 >= $2 { all++; if ($3 - $2 != $4) off++; if ($5 > 1) twice++; missed += $6 } END { print all + 0, off + 0, twice + 0, missed + 0 }' "$out")"
  # The seeded pair's second station has one press, which fills its bin and stands: the first has to have counted.
  if [ "$missed" = 0 ] && [ "$svc" != "${UP_SVCS%% *}" ]; then notex "5 strokes while down" "$svc: its line stood ($out)"
  elif [ "$missed" = 0 ] && [ "$UP_PLANT" = 1 ]; then notex "5 strokes while down" "nobody works the copies' lines"
  elif [ "$missed" = 0 ]; then noinput "5 strokes while down" "$svc: no counter moved while the station was down ($out)"
  elif [ "$off" = 0 ] && [ "$twice" = 0 ]; then held "5 strokes while down" "$svc: $missed stroke(s) made while it was down, each counted once; the readings of all $all counter(s) add up to what they moved by"
  else red "5 strokes while down" "$svc: of $all counter(s), $off whose readings are not what it moved by, $twice caught up twice: $out"; fi
}

# ── Presses on the new pair ──────────────────────────────────────────────────────────────────────

# up_presses SVC: a COUNT with Core stopped; one that waits over the station's restart; one Core has
# begun as Core restarts.
up_presses() {
  local svc=$1 bin
  new stop core || die "stop core failed"
  count_at "$svc"
  new start core || die "start core failed"
  wait_up "$CORE/login" Core
  up_press_taken "6 a press made with Core stopped" "$svc"

  new stop core || die "stop core failed"
  count_at "$svc"
  new restart "$svc" || die "restart $svc failed"
  wait_up "$(url "$svc")/status" "$svc"
  new start core || die "start core failed"
  wait_up "$CORE/login" Core
  up_press_taken "6 a press waiting over the station's restart" "$svc"

  bin="$(seat_bin "$svc")"
  if [ -z "$bin" ]; then noinput "6 a press waiting over Core's restart" "$svc has no seat to count"; return 0; fi
  hold_bin "$bin" 25
  count_at "$svc" &
  local pressing=$! open=1
  [ "$DRY" = 1 ] || until_true 15 press_open "$svc" "$bin" || open=0
  new restart -t 5 core || die "restart core failed"
  wait_up "$CORE/login" Core
  wait "$pressing"
  PRESS_ACT="$(edge_db "$svc" "SELECT json_extract(body, '\$.act') FROM station_log WHERE kind = 'act' ORDER BY era DESC, id DESC LIMIT 1")" PRESS_BIN=$bin PRESS_UOP="its count and one"
  if [ "$open" = 0 ]; then noinput "6 a press waiting over Core's restart" "$svc: the press was not open at Core as Core stopped"; return 0; fi
  up_press_taken "6 a press waiting over Core's restart" "$svc"
}

up_plant_size() {
  dry "plant size" && return 0
  local t
  t="$(awk -F"$UP_TAB" '{ s[$1] += $4 } END { for (k in s) printf "%s %.3f s  ", k, s[k] }' "$UP_WORK/migrations.tsv")"
  if [ "$UP_PLANT" = 1 ]; then held "plant size" "the conversions of the plant's copies: $t"
  else notex "plant size" "no copies of a plant's databases were named; the seeded pair's conversions: $t"; fi
}

# ── rollback ─────────────────────────────────────────────────────────────────────────────────────

# up_work [WORK]: the run folder a verb goes on from, read back.
up_work() {
  UP_WORK="${1:-}"
  if [ -z "$UP_WORK" ]; then
    if [ "$DRY" = 1 ]; then UP_WORK="$DIR/<last upgrade>"; else UP_WORK="$(cat "$DIR/upgrade-latest" 2>/dev/null)"; fi
  fi
  [ "$DRY" = 1 ] && return 0
  [ -f "$UP_WORK/tag" ] || die "no upgrade's run folder: $UP_WORK"
  UP_SVCS="$(cat "$UP_WORK/stations")" UP_PLANT="$(cat "$UP_WORK/plant")"
}

verb_rollback() {
  [ $# -le 1 ] || usage
  export MSYS_NO_PATHCONV=1
  up_work "$@"
  tools
  local tag="<tag>" svc bin open
  [ "$DRY" = 1 ] || tag="$(cat "$UP_WORK/tag")"
  say "rollback to $tag: $UP_WORK"

  step R1 "is a press open? (SELECT count(*) FROM station_acts WHERE closed_at IS NULL)"
  local first="${UP_SVCS%% *}"
  for svc in $UP_SVCS; do aside_keep "$svc"; done
  bin="$(seat_bin "$first")"
  hold_bin "${bin:-0}" 40
  count_at "$first" &
  [ "$DRY" = 1 ] || until_true 15 press_open "$first" "${bin:-0}"
  open="$(pg "SELECT count(*) FROM station_acts WHERE closed_at IS NULL")"
  if ! dry "R1 an open press shows at Core"; then
    if [ "$open" != 0 ]; then held "R1 an open press shows" "Core shows $open open"; else noinput "R1 an open press shows" "the press was not open at Core"; fi
  fi

  for svc in $UP_SVCS; do
    if [ "$svc" != "$first" ] && ! dry "R2 no press is open"; then
      none_open() { [ "$(pg "SELECT count(*) FROM station_acts WHERE closed_at IS NULL AND station_uid <> '$(station "$first")'")" = 0 ]; }
      until_true 120 none_open || red "R2 the presses end" "$svc: a press is still open after 120 s"
    fi
    step "R2 $svc" "the station back to $tag$([ "$svc" != "$first" ] || echo ", with a press open against the advice")"
    new stop -t 90 "$svc" || die "stop $svc failed"
    up_downs "$svc"
    old up -d --no-deps --no-build "$svc" || die "the $tag $svc did not start"
    wait_up "$(url "$svc")/status" "the $tag $svc" 300
    up_ships "R2 the $tag station ships to this tree's Core" "$svc" 180
  done
  wait
  dry "R2 the open press" || say "the press the station went back with is $(pg "SELECT COALESCE(string_agg(kind || ' on bin ' || bin_id || ': ' || COALESCE(status::text, 'open'), ', '), 'closed') FROM station_acts WHERE station_uid = '$(station "$first")' AND bin_id = ${bin:-0} AND (closed_at IS NULL OR closed_at > now() - interval '5 minutes')") at Core"

  step R3 "Core back to $tag"
  new stop core || die "stop core failed"
  up_downs core
  old up -d --no-deps --no-build core || die "the $tag Core did not start"
  wait_up "$CORE/login" "the $tag Core" 300
  for svc in $UP_SVCS; do up_ships "R3 the $tag pair ships" "$svc" 180; done
  up_works_on "R3 the $tag pair works on"
  summary "rollback to $tag"
}

# up_downs SVC: the down steps from this tree's version to the TAG's, one at a time, by this tree's
# build, as the installer prints them.
up_downs() {
  local svc=$1 v to
  if [ "$DRY" = 1 ]; then convert new "$svc" down "<version>"; return 0; fi
  case "$svc" in
    core) to="$(git show "$(cat "$UP_WORK/tag"):shingo-core/store/schema/baseline.sql" | sed -n 's/^-- Core.s schema at v\([0-9]*\).*/\1/p' | head -1)" ;;
    *) to="$(git show "$(cat "$UP_WORK/tag"):shingo-edge/store/schema/baseline.sql" | sed -n 's/^-- The Edge.s schema at v\([0-9]*\).*/\1/p' | head -1)" ;;
  esac
  [ -n "$to" ] || die "the $svc version of $(cat "$UP_WORK/tag") was not read"
  v="$(schema_of "$svc")"
  while [ "$v" -gt "$to" ]; do
    convert new "$svc" down "$v"
    v="$(schema_of "$svc")"
  done
  say "$svc's database is at v$v, as $(cat "$UP_WORK/tag") keeps it"
}

# up_works_on NAME: a hand order at Core's door goes out on a robot and is delivered: a free cart to an
# empty spot of its own group. The lines' own orders cannot show it. The simulated fleet keeps its jobs
# in memory, so the orders that were out when Core stopped wait on robots it has lost; a plant's fleet
# manager keeps them.
up_works_on() {
  dry "$1" && return 0
  local from to spot at cart id
  if [ "$UP_PLANT" = 1 ]; then notex "$1" "nobody works the copies' lines"; return 0; fi
  IFS="$UP_TAB" read -r from spot to at cart <<<"$(pg "WITH flat AS (
      SELECT n.id, n.name, n.parent_id FROM nodes n JOIN nodes p ON p.id = n.parent_id JOIN node_types t ON t.id = p.node_type_id AND t.code = 'NGRP'
      WHERE n.enabled AND NOT n.is_synthetic AND n.claimed_by IS NULL
        AND NOT EXISTS (SELECT 1 FROM orders o WHERE o.status NOT IN ('confirmed', 'cancelled', 'failed', 'skipped') AND n.name IN (o.source_node, o.delivery_node)))
    SELECT f.id, f.name, e.id, e.name, b.label FROM flat f JOIN bins b ON b.node_id = f.id JOIN flat e ON e.parent_id = f.parent_id
    WHERE b.claimed_by IS NULL AND NOT b.locked AND NOT b.quality_hold AND b.status = 'available'
      AND NOT EXISTS (SELECT 1 FROM bins x WHERE x.node_id = e.id) ORDER BY b.id, e.id LIMIT 1")"
  [ -n "$to" ] || { noinput "$1" "no free cart with an empty spot in its group"; return 0; }
  login "$CORE"
  id="$(http POST "$CORE/api/test-orders/direct" "{\"from_node_id\":$from,\"to_node_id\":$to}" "$JAR" | grep -oE '"order_id":[0-9]+' | cut -d: -f2)"
  [ -n "$id" ] || { red "$1" "Core took no order for cart $cart from $spot to $at"; return 0; }
  arrived() { [ "$(pg "SELECT count(*) FROM orders o JOIN bins b ON b.label = '$cart' AND b.node_id = $to WHERE o.id = $id AND o.status IN ('delivered', 'confirmed')")" = 1 ]; }
  if until_true 180 arrived; then held "$1" "order $id took cart $cart from $spot to $at"
  else red "$1" "order $id did not take cart $cart from $spot to $at in 180 s: $(pg "SELECT status, queue_reason, error_detail FROM orders WHERE id = $id" | tr '\t' ' ')"; fi
}

# ── lost-core ────────────────────────────────────────────────────────────────────────────────────

# verb_lost_core: this tree's pair, up and seeded. Core's database is put back from a dump the
# stations' logs have left behind: each station's rows up to 50 past the dump's are deleted, as its
# purge does 14 days on. Then Core's database is made anew, empty. Each time every station's log
# ships to its newest row, and the rows no copy has are counted, not waited for. A person's press is
# answered on the older copy, whose bins may stand elsewhere.
verb_lost_core() {
  [ $# -eq 0 ] || usage
  export MSYS_NO_PATHCONV=1
  tools
  UP_CORE_CFG=/etc/shingo/shingocore.dev.yaml
  UP_WORK="$DIR/lost-core-$(date -u +%Y%m%dT%H%M%SZ)"
  run mkdir -p "$UP_WORK" || die "no run folder"
  [ "$DRY" = 1 ] || UP_WORK="$(hostpath "$UP_WORK")"
  local svc
  up_this_yml
  if [ "$DRY" != 1 ]; then
    for svc in $UP_SVCS; do printf '%s\t%s\n' "$svc" "$(status_of "$svc" station_id)" >>"$UP_WORK/stations.tsv"; done
  fi

  step L1 "a dump of Core's database, then 90 s of work"
  for svc in $UP_SVCS; do aside_keep "$svc"; done
  up_dump core-old.dump
  [ "$DRY" = 1 ] || for svc in $UP_SVCS; do applied_of "$svc" >"$UP_WORK/dumped-$svc"; done
  pause 90

  step L2 "Core put back from the dump, under stations whose oldest row is newer"
  new stop -t 90 $UP_SVCS core || die "stop failed"
  for svc in $UP_SVCS; do up_forget "$svc" "$(cut -f1 "$UP_WORK/dumped-$svc" 2>/dev/null || echo 1)" "$(cut -f2 "$UP_WORK/dumped-$svc" 2>/dev/null || echo 1)" 50; done
  up_core_database "$UP_WORK/core-old.dump"
  new up -d --no-deps --no-build core $UP_SVCS || die "start failed"
  wait_up "$CORE/login" Core 300
  for svc in $UP_SVCS; do up_goes_on "L2 a Core older than the station's oldest row" "$svc" 50; done
  count_at edge
  up_press_taken "L2 a press on the Core put back" edge "the older copy has that bin elsewhere"

  step L3 "Core on an empty database"
  new stop -t 90 $UP_SVCS core || die "stop failed"
  up_core_database
  convert new core up
  new up -d --no-deps --no-build core $UP_SVCS || die "start failed"
  wait_up "$CORE/login" Core 300
  for svc in $UP_SVCS; do up_goes_on "L3 an empty Core" "$svc" ""; done
  summary lost-core
}
up_this_yml() { if [ "$DRY" = 1 ]; then echo "+ write $UP_WORK/new.yml: this stack as it is" >&2; else printf 'services: {}\n' >"$UP_WORK/new.yml"; fi; }

# up_forget SVC ERA ID N: the station's rows up to N past ERA/ID deleted, as its purge would: not a
# press that waits (shingo-edge/store/stationlog, deleteThrough).
up_forget() {
  edge_write "$1" "DELETE FROM station_log WHERE (era, id) <= ($2, $3 + $4) AND era > 0
    AND NOT (kind = 'act' AND NOT EXISTS (SELECT 1 FROM station_log a WHERE a.kind = 'answer' AND json_extract(a.body, '\$.act') = json_extract(station_log.body, '\$.act')))" >/dev/null \
    || die "$1's oldest rows were not deleted"
  dry "the rows $1 kept" || say "$1 holds, below its deleted rows, $(edge_db "$1" "SELECT count(*) FROM station_log WHERE (era, id) <= ($2, $3 + $4) AND era > 0") row(s); its oldest is $(edge_db "$1" "SELECT era, id FROM station_log WHERE era > 0 ORDER BY era, id LIMIT 1" | tr '\t' '/')"
}

# up_goes_on NAME SVC ROWS: the station's log ships to its newest row and the station says so; the
# rows Core counts as gone are ROWS (any number where none is given).
up_goes_on() {
  local name=$1 svc=$2 want=$3 state gone
  wait_up "$(url "$svc")/status" "$svc" 300
  dry "$name: $svc's log goes on" && return 0
  IFS="$UP_TAB" read -r SHIP_ERA SHIP_ID <<<"$(head_of "$svc")"
  if ! until_true 240 ships "$svc"; then
    red "$name" "$svc: the log stands: Core is at $(applied_of "$svc" | tr '\t' '/') of $SHIP_ERA/$SHIP_ID after 240 s: $(curl -s -m 10 "$(url "$svc")/status" | grep -oE '"station_log":\{[^}]*\}')"
    return 0
  fi
  state="$(curl -s -m 10 "$(url "$svc")/status" | sed -n 's/.*"station_log":{"state":"\([a-z_]*\)".*/\1/p')"
  gone="$(aside "$svc" | tr '\t' ' ')"
  if [ "$state" != shipping ]; then red "$name" "$svc: the log is at Core, and the station says $state"
  elif [ -n "$want" ] && [ "${gone#* }" -lt "$want" ]; then red "$name" "$svc: the log is at Core, and of $want rows no copy has Core counts ${gone#* } (records and rows: $gone)"
  else held "$name" "$svc: Core holds the log to $SHIP_ERA/$SHIP_ID; the rows no copy has: $gone (records and rows)"; fi
}
