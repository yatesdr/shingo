#!/usr/bin/env bash
set -euo pipefail

# install-edge.sh — interactive installer for shingo-edge under systemd.
#
# Idempotent: safe to re-run after a partial install.
# Interactive: prompts before destructive steps (stop running process,
# DB migration, replace systemd unit).
#
# Discovers existing installs by inspecting the running process and
# scanning common install locations, then picks a branch:
#   FRESH     — no prior install detected; placeholder config written.
#   MIGRATION — legacy install found outside /etc/shingo; config + DB
#               migrated to the FHS layout (/etc/shingo, /var/lib/shingo-edge).
#   REINSTALL — already on FHS layout; rebuild + restart only.
#
# Flags:
#   --legacy-config <path>   Force MIGRATION using the given config file.
#                            Escape hatch when discovery can't find it.
#   --yes, -y                Non-interactive: assume "yes" to all confirm
#                            prompts. Intended for unattended fleet updates
#                            via Ansible / SSH fanout. Still refuses to
#                            overwrite an unknown setup (the safety check
#                            for "running process but no discoverable config"
#                            is an error exit, not a confirm).
#   (neither of the next)    Install the newest release: fetch origin, check
#                            its tag out (a detached HEAD), build it, and stamp
#                            the binary's version with the tag.
#   --tag <vX.Y.Z>, vX.Y.Z   Install that release instead: to pin a plant to
#                            one, or roll it back.
#   --main                   Build origin's main instead: a change merged and
#                            not yet released. Either way the checkout is set
#                            to it first, whatever it was on
#                            (deploy/sync-checkout.sh: local edits and commits
#                            are saved, then discarded), and the Deploy: line
#                            of every release it brings or takes off is shown
#                            before the "Proceed?".

# Remember the invocation before the arg loop consumes it and before the `cd`
# below, so the re-exec after `git pull` is faithful.
#
# ORIG_ARGS especially: the loop shifts, so "$@" is EMPTY by the time the pull
# runs. A re-exec using "$@" there would silently drop --yes and turn an
# unattended fleet update into a confirm prompt that hangs forever.
SELF="$(cd "$(dirname "$0")" && pwd)/$(basename "$0")"
ORIG_ARGS=("$@")

LEGACY_CONFIG_ARG=""
ASSUME_YES=no
FORCE_REINSTALL=no
# Seed timezone for a FRESH install's placeholder yaml. Default: the box's
# own OS zone, which is a suggestion a human confirms at a plant whose OS
# zone disagrees with the wall clock (plant B: OS Eastern, plant
# Central). --timezone overrides for unattended installs that know better.
EDGE_TIMEZONE=$(timedatectl show -p Timezone --value 2>/dev/null || echo "America/Chicago")
# Distinguishes a zone somebody TYPED from one that merely defaulted to the OS
# zone above. --yes must refuse to guess, but it must not refuse an explicit
# instruction: without this there is no way to set the zone in an unattended
# install, which is the plant-rollout case.
EDGE_TIMEZONE_EXPLICIT=no
# What to build: INSTALL_TAG, or main when INSTALL_MAIN; neither = the newest
# release, which the checkout step names into INSTALL_TAG.
INSTALL_TAG=""
INSTALL_MAIN=no
while [[ $# -gt 0 ]]; do
    case "$1" in
        --legacy-config)   LEGACY_CONFIG_ARG="$2"; shift 2 ;;
        --legacy-config=*) LEGACY_CONFIG_ARG="${1#*=}"; shift ;;
        --yes|-y)          ASSUME_YES=yes; shift ;;
        --reinstall)       FORCE_REINSTALL=yes; shift ;;
        --timezone)        EDGE_TIMEZONE="$2"; EDGE_TIMEZONE_EXPLICIT=yes; shift 2 ;;
        --timezone=*)      EDGE_TIMEZONE="${1#*=}"; EDGE_TIMEZONE_EXPLICIT=yes; shift ;;
        --tag)             INSTALL_TAG="$2"; shift 2 ;;
        --tag=*)           INSTALL_TAG="${1#*=}"; shift ;;
        v[0-9]*)           INSTALL_TAG="$1"; shift ;;
        --main)            INSTALL_MAIN=yes; shift ;;
        *)
            echo "Unknown argument: $1"
            echo "Usage: $0 [--legacy-config /path/to/shingoedge.yaml] [--reinstall] [--yes] [--timezone IANA_ZONE] [--tag vX.Y.Z | vX.Y.Z | --main]"
            echo "With no --tag or --main it installs the newest release (one is cut on each merge to main)."
            exit 1
            ;;
    esac
done
if [ -n "$INSTALL_TAG" ] && ! [[ "$INSTALL_TAG" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
    echo "ERROR: '$INSTALL_TAG' is not a release tag (vMAJOR.MINOR.PATCH, e.g. v0.1.0)."
    exit 1
fi
if [ -n "$INSTALL_TAG" ] && [ "$INSTALL_MAIN" = "yes" ]; then
    echo "ERROR: --tag and --main name different builds; give one."
    exit 1
fi

if [[ $EUID -ne 0 ]]; then
    echo "Must run as sudo/root"
    exit 1
fi

cd "$(dirname "$0")"
REPO_ROOT="$(pwd)"

# The checkout sync both installers share: the checkout is made to match origin,
# local edits and commits saved first (deploy/sync-checkout.sh).
# shellcheck source=deploy/sync-checkout.sh
. "$REPO_ROOT/deploy/sync-checkout.sh"
# The rollback slot and the way back both installers print
# (deploy/rollback-slot.sh: slot_fill, slot_keep_next, print_rollback). The
# Edge's v60 has no down step (it deleted columns), so the way back stops above
# it: SLOT_DOWN_FLOOR is TestEdgeMigrations_Shape's lastWithoutDown
# (scripts/check-install-rollback.sh holds the two to one number).
SLOT_BIN=shingoedge
SLOT_UNIT=shingo-edge
SLOT_WHO="the Edge"
SLOT_DOWN_FLOOR=60
SLOT_FLOOR_NOTE="v60 has no down step (it deleted columns, and a delete has no undo): the build in the slot runs on what v60 leaves, and what v60 dropped is in the backup the install that applied it made, under /var/backups/shingo-edge/."
# shellcheck source=deploy/rollback-slot.sh
. "$REPO_ROOT/deploy/rollback-slot.sh"

if ! id -u shingo >/dev/null 2>&1; then
    echo "==> Creating 'shingo' system user..."
    useradd --system --no-create-home --shell /usr/sbin/nologin shingo
fi

# Prerequisites:
#   curl     — alert-on-stop.sh posts crash alerts to Teams via curl. A
#              missing curl made the script silently log "WARN: webhook
#              post failed" instead of anything actionable on plant A
#              2026-05-21, so we install it loudly here.
#   sqlite3  — deploy/db-migration.sh shells out to the sqlite3 CLI for
#              the WAL checkpoint before moving the DB into /var/lib.
#              Without it the migration fails with "sqlite3: command not
#              found" partway through (hit on plant B 2026-05-27).
# apt-get is the only package manager we support; on anything else,
# warn-and-continue — the service still works, only Teams alerts and
# legacy-DB migration are degraded.
missing=()
command -v curl    >/dev/null 2>&1 || missing+=(curl)
command -v sqlite3 >/dev/null 2>&1 || missing+=(sqlite3)
if [ ${#missing[@]} -gt 0 ]; then
    if command -v apt-get >/dev/null 2>&1; then
        echo "==> Installing prerequisites: ${missing[*]}"
        apt-get update -qq && apt-get install -y "${missing[@]}"
    else
        echo "WARNING: missing prerequisites and apt-get not available: ${missing[*]}"
        echo "         Teams crash alerts and/or DB migration won't work until installed by hand."
    fi
fi

# Locate the Go toolchain. sudo's secure_path often hides /usr/local/go/bin,
# so we resolve the absolute path here and use it directly during the build.
GO_BIN=""
if command -v go >/dev/null 2>&1; then
    GO_BIN=$(command -v go)
else
    for cand in /usr/local/go/bin/go /opt/go/bin/go /usr/lib/go/bin/go /snap/bin/go; do
        if [ -x "$cand" ]; then GO_BIN="$cand"; break; fi
    done
fi
if [ -z "$GO_BIN" ]; then
    echo "ERROR: go toolchain not found on this box."
    echo "Hint: install Go from https://go.dev/dl/ - typically extracts to /usr/local/go."
    exit 1
fi
echo "==> Using go at: $GO_BIN"

confirm() {
    local prompt="$1"
    if [ "$ASSUME_YES" = "yes" ]; then
        echo "$prompt [auto-yes]"
        return 0
    fi
    read -r -p "$prompt [y/N] " ans
    case "$ans" in
        y|Y|yes|YES) return 0 ;;
        *) return 1 ;;
    esac
}

# Parse `--config <path>` or `--config=<path>` out of a cmdline string.
parse_config_flag() {
    local cmdline="$1"
    local prev="" val=""
    for tok in $cmdline; do
        case "$tok" in
            --config=*) val="${tok#--config=}"; break ;;
            --config)   prev="--config" ;;
            *)
                if [ "$prev" = "--config" ]; then val="$tok"; break; fi
                prev=""
                ;;
        esac
    done
    echo "$val"
}

# Parse `--config <path>` out of a systemd unit's ExecStart.
#
# THE DURABLE SIGNAL, AND THE ONE DISCOVERY WAS MISSING. The running process's
# cmdline is the best evidence of which config is live -- but it exists only
# while the service is UP, and stopping the service is the most natural thing an
# operator does before reinstalling. That is precisely when discovery fell
# through to scanning the filesystem.
#
# Measured at plant B 2026-08-07: with the service stopped, the scan found
# three stray shingoedge.yaml files -- a copy inside the checkout, a `shingo-test`
# tree pointing at localhost, and a pre-FHS relic under /opt -- so `--yes`
# correctly refused to guess and the install aborted with the service already
# down. Plant A had survived the same code path only because it happened to
# carry exactly one stray file.
#
# The unit says what the operator DECLARED. It is present whether the process is
# or not, it survives a stop, and it is what the service will actually run with.
# `systemctl show` is preferred over reading the file so drop-in overrides are
# honoured; the file is the fallback for a box where systemctl cannot answer.
#
# This yields the FHS path on an already-migrated box, which is not "legacy" at
# all -- and that is fine: LEGACY_IS_FHS below turns it into REINSTALL, so the
# config is left in place and nothing is copied over itself. It is the same
# value the running-process branch already produces on a live migrated box. A
# unit still pointing at a pre-FHS path correctly selects MIGRATION instead.
config_from_unit() {
    local unit="$1" line=""
    line=$(systemctl show "$unit" -p ExecStart --value 2>/dev/null || true)
    if [ -z "$line" ]; then
        line=$(grep -h '^ExecStart=' "/etc/systemd/system/$unit" 2>/dev/null | tail -1 || true)
    fi
    [ -z "$line" ] && return 0
    parse_config_flag "$line"
}

# Read the top-level `database_path:` scalar from a yaml. Quoted or unquoted.
read_db_path() {
    local yaml="$1"
    [ -f "$yaml" ] || { echo ""; return; }
    local raw
    raw=$(grep -E '^[[:space:]]*database_path[[:space:]]*:' "$yaml" | head -1 || true)
    [ -z "$raw" ] && { echo ""; return; }
    raw="${raw#*:}"
    raw="${raw%%#*}"
    echo "$raw" | sed -E "s/^[[:space:]]*//; s/[[:space:]]*\$//; s/^\"//; s/\"\$//; s/^'//; s/'\$//"
}

# Set the checkout, then re-exec if this script itself changed.
#
# Without this the installer pulls a new version of ITSELF and then finishes
# the run as the OLD one. git replaces a tracked file by writing a temp and
# renaming over it -- measured, a fresh inode every pull -- so the running bash
# keeps reading the original content through its open fd. That is safe (there
# is no torn read or byte-offset hazard here; renaming is what makes it safe),
# but it means every fix to this script lands one run late. The config
# discovery fix above is exactly that case: pull it at a plant, and the run
# that pulled it still discovers the old way.
#
# So: hash this file before and after. Unchanged, carry on in-process.
# Changed, exec a fresh bash on the new file so the run uses the logic it just
# fetched. The sentinel keeps the second run from pulling again, so it cannot
# loop. Verified at 72 KB with a mid-run pull: args preserved, one pass, the
# post-pull logic is what executes.
#
# A RELEASE IS CHECKED OUT, NOT PULLED, and the same rule holds: the tag's own
# installer finishes the run, so it is the one that matches the tag's unit,
# deploy files and build. That installer is re-executed with these arguments
# and the tag named by --tag (the newest-release default is resolved once,
# here), so it must take --tag: a tag whose installer does not (any tag before
# the installers took one) is refused before anything has changed, rather than
# half-run. The re-executed run is told where the checkout was, for the deploy
# notes.
if [ -z "${SHINGO_INSTALL_REEXEC:-}" ]; then
    self_before=$(sha256sum "$SELF" | cut -d' ' -f1)
    sync_checkout_pick install-edge.sh "$INSTALL_TAG" "$INSTALL_MAIN"
    sync_checkout "$SYNC_TARGET"
    if [ "$SYNC_TARGET" != "main" ]; then
        INSTALL_TAG="$SYNC_TARGET"
    fi
    self_after=$(sha256sum "$SELF" | cut -d' ' -f1)
    if [ "$self_before" != "$self_after" ]; then
        echo "==> That checkout changed the installer -- restarting with its version."
        export SHINGO_INSTALL_REEXEC=1 SHINGO_INSTALL_FROM="$SYNC_FROM"
        if [ -n "$INSTALL_TAG" ]; then
            exec bash "$SELF" ${ORIG_ARGS[@]+"${ORIG_ARGS[@]}"} --tag "$INSTALL_TAG"
        fi
        exec bash "$SELF" ${ORIG_ARGS[@]+"${ORIG_ARGS[@]}"}
    fi
fi
# Where the checkout was before this run: SYNC_FROM in the run that set it,
# SHINGO_INSTALL_FROM in the one it re-executed, neither when an older
# installer set the checkout and re-executed this one.
SYNC_FROM="${SYNC_FROM:-${SHINGO_INSTALL_FROM:-}}"
# Whichever run gets here builds what HEAD is, so a tag install proves HEAD is
# the tag before it stamps the binary with the tag's name.
if [ -n "$INSTALL_TAG" ] && \
   [ "$(git rev-parse HEAD)" != "$(git rev-parse -q --verify "refs/tags/${INSTALL_TAG}^{commit}" || true)" ]; then
    echo "ERROR: HEAD is not $INSTALL_TAG; refusing to build it under that name."
    exit 1
fi

# ----------------------------------------------------------------------
# Discovery
# ----------------------------------------------------------------------
echo "==> Detecting current state..."

# 1. Running edge process.
EDGE_PID=""
EDGE_CWD=""
EDGE_CMDLINE=""
for pid in $(pgrep -f 'shingoedge|go run.*shingoedge' 2>/dev/null || true); do
    [ -r "/proc/$pid/cmdline" ] || continue
    EDGE_PID="$pid"
    EDGE_CWD=$(readlink "/proc/$pid/cwd" 2>/dev/null || echo "")
    EDGE_CMDLINE=$(tr '\0' ' ' < "/proc/$pid/cmdline" 2>/dev/null || echo "")
    break
done

if [ -n "$EDGE_PID" ]; then
    echo "    edge process running (pid=$EDGE_PID)"
    [ -n "$EDGE_CWD" ]     && echo "      cwd:     $EDGE_CWD"
    [ -n "$EDGE_CMDLINE" ] && echo "      cmdline: $EDGE_CMDLINE"
else
    echo "    no edge process running"
fi

# 2. Locate the legacy config. Priority:
#    a. --legacy-config flag.
#    b. --config arg of the running process.
#    c. <cwd>/shingoedge.yaml (the binary's default search path).
#    d. --config on the systemd unit's ExecStart. Works with the service
#       STOPPED, which is when the scan below used to have to guess.
#    e. Bounded scan of /home/*/, /opt/*/, /srv/*/ for shingoedge.yaml.
LEGACY_CONFIG=""

if [ -n "$LEGACY_CONFIG_ARG" ]; then
    if [ ! -f "$LEGACY_CONFIG_ARG" ]; then
        echo "ERROR: --legacy-config '$LEGACY_CONFIG_ARG' not found"
        exit 1
    fi
    LEGACY_CONFIG="$LEGACY_CONFIG_ARG"
    echo "    legacy config (--legacy-config): $LEGACY_CONFIG"
elif [ -n "$EDGE_PID" ]; then
    flag_cfg=$(parse_config_flag "$EDGE_CMDLINE")
    if [ -n "$flag_cfg" ] && [ -f "$flag_cfg" ]; then
        LEGACY_CONFIG="$flag_cfg"
        echo "    legacy config (--config flag):   $LEGACY_CONFIG"
    elif [ -n "$EDGE_CWD" ] && [ -f "$EDGE_CWD/shingoedge.yaml" ]; then
        LEGACY_CONFIG="$EDGE_CWD/shingoedge.yaml"
        echo "    legacy config (cwd default):     $LEGACY_CONFIG"
    fi
fi

if [ -z "$LEGACY_CONFIG" ]; then
    unit_cfg=$(config_from_unit "shingo-edge.service")
    if [ -n "$unit_cfg" ] && [ -f "$unit_cfg" ]; then
        LEGACY_CONFIG="$unit_cfg"
        echo "    legacy config (systemd unit):    $LEGACY_CONFIG"
    fi
fi

if [ -z "$LEGACY_CONFIG" ]; then
    mapfile -t scan_hits < <(find /home /opt /srv -maxdepth 4 -name 'shingoedge.yaml' 2>/dev/null | grep -v '^/etc/shingo/' || true)
    if [ ${#scan_hits[@]} -eq 1 ]; then
        LEGACY_CONFIG="${scan_hits[0]}"
        echo "    legacy config (scan):            $LEGACY_CONFIG"
    elif [ ${#scan_hits[@]} -gt 1 ]; then
        echo "    multiple legacy configs found:"
        for i in "${!scan_hits[@]}"; do
            echo "      [$((i+1))] ${scan_hits[$i]}"
        done
        if [ "$ASSUME_YES" = "yes" ]; then
            echo "ERROR: multiple candidate legacy configs and --yes was passed."
            echo "       Refusing to guess. Re-run with --legacy-config <path>."
            exit 1
        fi
        echo "      [0]  none of these"
        read -r -p "    pick one [0]: " pick
        pick="${pick:-0}"
        if [[ "$pick" =~ ^[0-9]+$ ]] && [ "$pick" -ge 1 ] && [ "$pick" -le "${#scan_hits[@]}" ]; then
            LEGACY_CONFIG="${scan_hits[$((pick-1))]}"
            echo "    legacy config (picked):          $LEGACY_CONFIG"
        fi
    fi
fi

# 3. Resolve the legacy DB path from the config (database_path field,
#    falling back to the binary's default of <config_dir>/shingoedge.db).
LEGACY_DB=""
if [ -n "$LEGACY_CONFIG" ]; then
    db_field=$(read_db_path "$LEGACY_CONFIG")
    config_dir=$(dirname "$LEGACY_CONFIG")
    if [ -n "$db_field" ]; then
        case "$db_field" in
            /*) LEGACY_DB="$db_field" ;;
            *)  LEGACY_DB="$config_dir/$db_field" ;;
        esac
    else
        LEGACY_DB="$config_dir/shingoedge.db"
    fi
    if [ -f "$LEGACY_DB" ]; then
        echo "    legacy DB:                       $LEGACY_DB"
    else
        echo "    legacy DB (not on disk):         $LEGACY_DB"
        LEGACY_DB=""
    fi
fi

# 4. FHS layout state.
FHS_BINARY_EXISTS=no
[ -f /opt/shingo/shingoedge ] && FHS_BINARY_EXISTS=yes && echo "    FHS binary installed:            /opt/shingo/shingoedge"

FHS_CONFIG_EXISTS=no
[ -f /etc/shingo/shingoedge.yaml ] && FHS_CONFIG_EXISTS=yes && echo "    FHS config installed:            /etc/shingo/shingoedge.yaml"

FHS_DB_EXISTS=no
[ -f /var/lib/shingo-edge/shingoedge.db ] && FHS_DB_EXISTS=yes && echo "    FHS DB installed:                /var/lib/shingo-edge/shingoedge.db"

UNIT_EXISTS=no
[ -f /etc/systemd/system/shingo-edge.service ] && UNIT_EXISTS=yes && echo "    systemd unit installed:          /etc/systemd/system/shingo-edge.service"

# ----------------------------------------------------------------------
# Decide branch — and refuse to silently overwrite an unknown setup.
# ----------------------------------------------------------------------
if [ -n "$EDGE_PID" ] && [ -z "$LEGACY_CONFIG" ] && [ "$FHS_CONFIG_EXISTS" = "no" ]; then
    cat >&2 <<EOF

ERROR: shingo-edge is running (pid=$EDGE_PID) but the installer could not
       locate its config. Refusing to overwrite an unknown setup with a
       placeholder.

       Find the config the running process is using:
         sudo readlink /proc/$EDGE_PID/cwd
         sudo tr '\\0' ' ' < /proc/$EDGE_PID/cmdline; echo

       Then re-run with:
         sudo bash $0 --legacy-config /path/to/shingoedge.yaml
EOF
    exit 1
fi

LEGACY_IS_FHS=no
[ -n "$LEGACY_CONFIG" ] && [ "$LEGACY_CONFIG" = "/etc/shingo/shingoedge.yaml" ] && LEGACY_IS_FHS=yes

# THE DESTINATION IS NEVER OVERWRITTEN. On 2026-07-29 this installer replaced
# Plant A's live 37.7 MB Edge database with a stale 5.9 MB copy from
# 2026-05-20 and reported "Migration verified" while doing it. The mechanism was
# here: discovery keys on the YAML, and a legacy yaml left on disk routed to
# MIGRATION even though FHS_DB_EXISTS was yes — computed just above, then never
# consulted by the branch. Plant A only survived because someone had renamed
# the db file; the config was what the installer found.
#
# A populated /var/lib/shingo-edge/shingoedge.db means this box already lives on
# the FHS layout, and nothing found by scanning the filesystem outranks it.
# Refuse rather than guess: guessing has one safe answer and one that destroys
# production data, and the installer cannot tell which config the running
# process actually loaded.
if [ "$FHS_DB_EXISTS" = "yes" ] && [ -n "$LEGACY_CONFIG" ] && [ "$LEGACY_IS_FHS" = "no" ] \
   && [ "$FORCE_REINSTALL" = "no" ]; then
    fhs_db_size=$(du -h /var/lib/shingo-edge/shingoedge.db 2>/dev/null | cut -f1)
    legacy_db_size="(none on disk)"
    [ -n "$LEGACY_DB" ] && legacy_db_size=$(du -h "$LEGACY_DB" 2>/dev/null | cut -f1)
    cat >&2 <<EOF

ERROR: this box already has an Edge database on the FHS layout, and a legacy
config was also found. Refusing to migrate over the live database.

  live (FHS):     /var/lib/shingo-edge/shingoedge.db   $fhs_db_size
  legacy config:  $LEGACY_CONFIG
  legacy DB:      ${LEGACY_DB:-(not on disk)}   $legacy_db_size

Migrating here would copy the legacy DB OVER the live one. That happened at
a plant on 2026-07-29 and cost a 37.7 MB production database.

Decide which is real, then:

  # The FHS database is live and the legacy files are debris (usual case):
  sudo bash $0 --reinstall${ASSUME_YES:+ --yes}

  # ...or move the debris out of the way first, which is preferable because it
  # stops the next run asking:
  sudo mv $LEGACY_CONFIG ${LEGACY_CONFIG}.retired

  # The legacy DB is genuinely the live one and FHS is a stale stub:
  #   back BOTH up off-box first, then remove the FHS db and re-run.
EOF
    exit 1
fi

if [ "$FORCE_REINSTALL" = "yes" ]; then
    MODE=REINSTALL
elif { [ "$FHS_DB_EXISTS" = "yes" ] || [ "$UNIT_EXISTS" = "yes" ] || [ "$FHS_CONFIG_EXISTS" = "yes" ]; } \
   && { [ -z "$LEGACY_CONFIG" ] || [ "$LEGACY_IS_FHS" = "yes" ]; }; then
    MODE=REINSTALL
elif [ -n "$LEGACY_CONFIG" ] && [ "$LEGACY_IS_FHS" = "no" ]; then
    MODE=MIGRATION
else
    MODE=FRESH
fi

echo ""
echo "==> Install mode: $MODE"
case "$MODE" in
    FRESH)
        echo "    No prior shingo-edge install detected. A placeholder config"
        echo "    will be written; configure connections via the web UI after boot."
        ;;
    MIGRATION)
        echo "    Legacy install detected at:"
        echo "      config: $LEGACY_CONFIG"
        [ -n "$LEGACY_DB" ] && echo "      DB:     $LEGACY_DB"
        echo "    The DB will be copied to /var/lib/shingo-edge/ and the"
        echo "    config copied to /etc/shingo/ with the DB path rewritten."
        ;;
    REINSTALL)
        echo "    Edge already on FHS layout. Binary will be rebuilt and"
        echo "    service restarted. DB and config left in place."
        ;;
esac
echo ""

sync_checkout_notes "$SYNC_FROM"
confirm "Proceed?" || { echo "Aborted."; exit 0; }

# NOTE: the backup is taken further down, AFTER the service is stopped.
# See the "Backup" section below the stop block for why.

# ----------------------------------------------------------------------
# Build
# ----------------------------------------------------------------------
echo "==> Building binary..."
# Stamp the build. Edge's version is not merely a log line: it is what the
# heartbeat reports and what Core persists in edge_registry.version, and until
# 2026-07-25 the value was a hardcoded "dev" in main.go — so that column said
# "dev" for every edge in every plant.
#
# WHY THIS MATTERS MORE ON THIS SIDE: the value is what the heartbeat reports
# and what Core persists in edge_registry.version, so a silent fallthrough
# writes "dev" into a database column rather than into a log line.
#
# The dubious-ownership explanation for the observed dev/unknown is REFUTED —
# see the same block in install-core.sh for the measurement. Plant A's git
# does not refuse root, every link in the -X chain works, and the next install
# through this path stamped correctly. safe.directory is kept as hardening for
# a box configured differently; it is a no-op where git already works and it
# is NOT the fix for anything observed. Scoped to THIS repo for THIS
# invocation rather than mutating root's global git config on a plant box as
# an install side effect.
GIT_STAMP=(git -c "safe.directory=$REPO_ROOT" -C "$REPO_ROOT")
BUILD_VERSION=$("${GIT_STAMP[@]}" describe --tags --always --dirty 2>/dev/null || echo dev)
BUILD_COMMIT=$("${GIT_STAMP[@]}" rev-parse --short HEAD 2>/dev/null || echo unknown)
# A tag install is stamped with the tag itself (HEAD was proved to be it
# above), not with describe's pick among the tags on that commit; -dirty, as
# describe would add, when the checkout carries local edits.
if [ -n "$INSTALL_TAG" ]; then
    BUILD_VERSION="$INSTALL_TAG"
    "${GIT_STAMP[@]}" diff --quiet HEAD -- 2>/dev/null || BUILD_VERSION="${INSTALL_TAG}-dirty"
fi
echo "    stamping version=${BUILD_VERSION} commit=${BUILD_COMMIT}"
(cd "$REPO_ROOT/shingo-edge" && "$GO_BIN" build \
    -ldflags "-s -w -X main.Version=${BUILD_VERSION} -X main.Commit=${BUILD_COMMIT}" \
    -o /tmp/shingoedge ./cmd/shingoedge)
chmod 755 /tmp/shingoedge
# What this run built, by content: the rollback slot compares the live binary
# with it (slot_fill).
BUILD_SHA=$(sha256sum /tmp/shingoedge | cut -d' ' -f1)
echo "==> Build succeeded (sha256 ${BUILD_SHA:0:16})"

# ----------------------------------------------------------------------
# Can the new build start on this database? Asked before anything stops.
# ----------------------------------------------------------------------
# The new binary's own `migrate check` reads the database (and a staged
# restore, which the next start would put in its place) and answers with the
# decision its start would make, writing nothing. A database this build will
# not start on (one from before the release its baseline retires, one a newer
# release wrote) is refused here, by name, while the old Edge still runs,
# instead of by a crash loop after the stop. Exit 1 is that refusal; exit 2 is
# a file the check could not read, which the new Edge could not start on
# either (pinned by the TestMigrateCheck tests in cmd/shingoedge). On exit 0 it
# prints `database v<cur> -> v<target>`, which the rollback recipe at the end is
# built from, as Core's is.
#
# It runs as the user that owns what it reads, from the directory the Edge
# reads a relative database_path against.
DB_FROM=""
DB_TO=""
CHECK_CONFIG=""
CHECK_CWD=/tmp
CHECK_AS=shingo
CHECK_TMP=""
if [ "$MODE" = "MIGRATION" ]; then
    CHECK_CONFIG="$LEGACY_CONFIG"
    CHECK_CWD=$(dirname "$LEGACY_CONFIG")
    CHECK_AS=$(stat -c %U "${LEGACY_DB:-$LEGACY_CONFIG}")
elif [ "$FHS_CONFIG_EXISTS" = "yes" ]; then
    CHECK_CONFIG=/etc/shingo/shingoedge.yaml
    if [ -d /opt/shingo ]; then CHECK_CWD=/opt/shingo; fi
elif [ "$FHS_DB_EXISTS" = "yes" ]; then
    # The database stands and its config is gone: the placeholder this run
    # writes will name this path.
    CHECK_TMP=$(mktemp -d)
    chmod 755 "$CHECK_TMP"
    CHECK_CONFIG="$CHECK_TMP/shingoedge.yaml"
    echo "database_path: /var/lib/shingo-edge/shingoedge.db" > "$CHECK_CONFIG"
    chmod 644 "$CHECK_CONFIG"
fi
if [ -z "$CHECK_CONFIG" ]; then
    echo "==> No Edge config or database yet: nothing to check (the Edge is born on the schema when it starts)"
else
    echo "==> Checking the database with the new build ($CHECK_CONFIG; writes nothing)..."
    check_rc=0
    check_out=$(cd "$CHECK_CWD" && runuser -u "$CHECK_AS" -- /tmp/shingoedge migrate -config "$CHECK_CONFIG" check 2>&1) || check_rc=$?
    printf '%s\n' "$check_out" | sed 's/^/    /'
    if [ -n "$CHECK_TMP" ]; then rm -rf "$CHECK_TMP"; fi
    if [ "$check_rc" -ne 0 ]; then
        case "$check_rc" in
            1) echo "ERROR: the new build will not be installed on this database (migrate check refused it)."
               echo "       Do what the sentence above says, then rerun." ;;
            2) echo "ERROR: migrate check could not read the database, its config or a staged restore (exit 2; the reason is above)."
               echo "       Fix that, then rerun." ;;
            *) echo "ERROR: migrate check did not run (exit $check_rc): the reason is above, not the database."
               echo "       (126: /tmp/shingoedge could not be executed, e.g. a noexec /tmp; 127: runuser missing.)" ;;
        esac
        echo "       Nothing was stopped or changed: the service is as it was, on the previous build."
        rm -f /tmp/shingoedge
        exit 1
    fi
    DB_FROM=$(printf '%s\n' "$check_out" | sed -nE 's/^database v([0-9]+) -> v([0-9]+)$/\1/p' | tail -1)
    DB_TO=$(printf '%s\n' "$check_out" | sed -nE 's/^database v([0-9]+) -> v([0-9]+)$/\2/p' | tail -1)
    if [ -z "$DB_FROM" ] || [ -z "$DB_TO" ]; then
        echo "ERROR: migrate check passed but did not say which versions it would take the database from and to."
        echo "       Nothing was stopped or changed. Without them this run cannot print its rollback."
        rm -f /tmp/shingoedge
        exit 1
    fi
fi

# print_rollback (deploy/rollback-slot.sh) prints the way back to the build in
# the rollback slot. It runs at the end of a good install, and from the EXIT
# trap when the install fails after the binary swap (SWAPPED), with STARTED
# saying whether the Edge has started on the new build.
SWAPPED=no
STARTED=no

# ----------------------------------------------------------------------
# FHS directories
# ----------------------------------------------------------------------
echo "==> Ensuring FHS directories exist..."
mkdir -p /opt/shingo /etc/shingo /var/lib/shingo-edge
chown shingo:shingo /opt/shingo /var/lib/shingo-edge
chmod 755 /opt/shingo /etc/shingo /var/lib/shingo-edge

# Crash-alert support: state dir + log file owned by the shingo user
# (alert-on-stop.sh runs as that user via ExecStopPost). The
# systemd-journal group membership lets the alert script include a
# `journalctl -u <unit>` tail in the message body.
mkdir -p /var/lib/shingo
chown shingo:shingo /var/lib/shingo
chmod 755 /var/lib/shingo

touch /var/log/shingo-alert.log
chown shingo:shingo /var/log/shingo-alert.log
chmod 644 /var/log/shingo-alert.log

if getent group systemd-journal >/dev/null 2>&1; then
    if ! id -nG shingo | grep -qw systemd-journal; then
        echo "==> Adding 'shingo' user to systemd-journal group (for alert journal tail)..."
        usermod -aG systemd-journal shingo
    fi
fi

# Deploy marker — alert-on-stop.sh checks this file and suppresses
# crash alerts while the install is restarting the service.
DEPLOY_MARKER=/run/shingo-deploy-in-progress
touch "$DEPLOY_MARKER"
# The trap also prints the way back when the install fails after the binary
# swap (print_rollback, deploy/rollback-slot.sh). A rerun of the same build keeps the rollback slot,
# but a run of another build would fill it with this one, so the recipe printed
# here is the one to keep.
trap 'rc=$?; rm -f "$DEPLOY_MARKER"; if [ "$rc" -ne 0 ] && [ "$SWAPPED" = yes ]; then echo ""; echo "The install stopped after the new binary went in (exit $rc). To go back to the previous build:"; print_rollback "$STARTED"; fi' EXIT

# ----------------------------------------------------------------------
# Stop existing edge
# ----------------------------------------------------------------------
# Stop through systemd FIRST when the unit owns the process.
#
# The unit is Restart=always/RestartSec=5s. A raw `kill` is an UNEXPECTED exit
# as far as systemd is concerned, so the restart policy fires ~5s later and
# relaunches /opt/shingo/shingoedge — which at that point is still the OLD
# binary, because the swap happens further down this script. The relaunched
# old process then satisfies the `systemctl start` and `is-active` checks at
# the end, and the install reports success while the previous build runs.
# That is exactly what happened at plant A on 2026-07-20 (the auto-restart
# beat the binary swap by ~1s); see the 2026-07-20 stale-binary deploy
# incident (library/plant-ops).
#
# `systemctl stop` is an INTENTIONAL exit, so the restart policy does not fire.
# Order matters: stop the unit before touching the binary, and only raw-kill a
# process systemd does not own.
if [ "$UNIT_EXISTS" = "yes" ]; then
    if systemctl is-active --quiet shingo-edge || [ -n "$EDGE_PID" ]; then
        if confirm "Stop shingo-edge.service?"; then
            echo "==> Stopping shingo-edge.service..."
            systemctl stop shingo-edge || true
            # Edge can be slow to shut down (the HTTP server has hit
            # "shutdown: context deadline exceeded"). systemctl stop returns
            # only once systemd has stopped the unit or killed it, and the unit
            # sets no TimeoutStopSec (shingo-edge/deploy/shingo-edge.service),
            # so the kill comes at systemd's default stop timeout
            # (DefaultTimeoutStopSec, 90 s unless the host sets another); the
            # wait below should find it stopped.
            for i in $(seq 1 45); do
                systemctl is-active --quiet shingo-edge || break
                sleep 1
            done
            if systemctl is-active --quiet shingo-edge; then
                echo "ERROR: shingo-edge.service still active after 45s; aborting"
                echo "       before swapping the binary (a swap now would race the"
                echo "       restart policy and leave the old build running)."
                exit 1
            fi
            echo "    service stopped"
        else
            echo "Aborted; edge still running."
            exit 0
        fi
    fi
fi

# Re-detect after the unit stop: anything still alive is NOT managed by the
# unit (a stray or legacy foreground launch), so systemd will not restart it
# and a raw kill is safe.
EDGE_PID=""
for pid in $(pgrep -f 'shingoedge|go run.*shingoedge' 2>/dev/null || true); do
    [ -r "/proc/$pid/cmdline" ] || continue
    EDGE_PID="$pid"
    break
done

if [ -n "$EDGE_PID" ]; then
    if confirm "Stop stray (non-unit) edge process pid=$EDGE_PID?"; then
        echo "==> Sending SIGTERM to pid=$EDGE_PID..."
        kill "$EDGE_PID" || true
        for i in $(seq 1 10); do
            kill -0 "$EDGE_PID" 2>/dev/null || break
            sleep 1
        done
        if kill -0 "$EDGE_PID" 2>/dev/null; then
            echo "==> Process still alive after 10s - sending SIGKILL"
            kill -9 "$EDGE_PID" || true
            sleep 1
        fi
        echo "    edge stopped"
    else
        echo "Aborted; edge still running."
        exit 0
    fi
fi

# ----------------------------------------------------------------------
# Backup
# ----------------------------------------------------------------------
# This runs AFTER the stop, not before it, and the ordering is the whole
# point of the section.
#
# Taken while edge is running, `tar czf` reads shingoedge.db, then -wal,
# then -shm as three separate files with writes landing between them. That
# is not a backup of any state the database was ever in:
#
#   * WAL mode (plant A, and any edge on f34d5cad or later): the main
#     .db is stable only BETWEEN checkpoints. A checkpoint concurrent with
#     the copy rewrites .db pages in place while tar is reading them and
#     resets the -wal underneath it. Edge runs an hourly
#     wal_checkpoint(TRUNCATE), so this is a scheduled collision, not a
#     freak one.
#   * Rollback-journal mode (plant B, and any edge predating f34d5cad
#     where the mattn-style DSN meant WAL never actually engaged): the main
#     .db is modified IN PLACE during every transaction and the original
#     pages live in shingoedge.db-journal — which this list never collected.
#
# MEASURED on a restored copy of plant A's dump (20 MB,
# modernc.org/sqlite, writer running), not asserted from the docs:
#
#   WAL, ~750ms three-file copy under load
#       hot  -> integrity_check: "database disk image is malformed",
#               hundreds of btreeInitPage errors. Unreadable.
#       cold -> ok, all rows present
#   rollback journal, same shape
#       hot  -> "database disk image is malformed"
#       cold -> ok
#   rollback journal, copied DURING an uncommitted transaction, no -journal
#       hot  -> integrity_check "ok", and sum(n) = 29937 where the true
#               value is 20000. Half of a rolled-back UPDATE, presented as
#               committed. That is the dangerous one: it passes every check
#               you would think to run and is still wrong.
#
# What decides corruption is how long the copy window is, not which sidecars
# are in the list — a back-to-back read survived, the same read with a
# quarter-second between files did not. So the fix is to stop first, not to
# tune the list. And the window is far worse on a Pi, where 30 MB off an SD
# card takes seconds rather than milliseconds.
#
# After `systemctl stop` there is no writer, so the copy is consistent by
# construction. A clean SQLite close also checkpoints and removes -wal/-shm,
# so on a graceful stop the tarball is usually just the .db; the sidecars are
# still listed because a stop that escalated to SIGKILL leaves them behind.
# -journal is listed for the same reason.
#
# This is the artifact you fall back to when a repair or migration goes
# wrong, so it has to be restorable, not merely present.
# ROOT'S ALONE, AND NOT IN /tmp. The tarball holds the config (the signing
# key, the backup store's keys) and the whole database, and after a migration
# that drops columns it is the only copy of what they held. It sits under
# root-owned /var/backups and not in /var/lib/shingo-edge, which the service
# user owns and could swap a directory of. The directory is 0700 and the file
# is 0600 from its creation (the umask below), never by a later chmod.
BACKUP_DIR=/var/backups/shingo-edge
mkdir -p /var/backups
if [ -L "$BACKUP_DIR" ]; then
    echo "ERROR: $BACKUP_DIR is a symlink; refusing to write the backup through it."
    exit 1
fi
install -d -m 0700 -o root -g root "$BACKUP_DIR"
BACKUP_TS=$(date +%Y%m%d-%H%M%S)
BACKUP_PATH="${BACKUP_DIR}/shingo-pre-install-${BACKUP_TS}.tar.gz"
echo "==> Creating backup at ${BACKUP_PATH}"

# Prune older backups before creating the new one — keep the most
# recent 3. On Pi SD cards the SQLite DB makes each tarball meaningful
# (tens to hundreds of MB) and nothing else cleans this directory. ls -t
# orders by mtime newest-first; tail -n +4 skips the first 3 and
# emits everything older. xargs -r is a no-op when input is empty
# (fresh install, no prior backups).
ls -1t "$BACKUP_DIR"/shingo-pre-install-*.tar.gz 2>/dev/null | tail -n +4 | xargs -r rm -f || true

BACKUP_FILES=()
for f in "$LEGACY_DB" "${LEGACY_DB}-wal" "${LEGACY_DB}-shm" "${LEGACY_DB}-journal" \
         "$LEGACY_CONFIG" \
         /var/lib/shingo-edge/shingoedge.db /var/lib/shingo-edge/shingoedge.db-wal \
         /var/lib/shingo-edge/shingoedge.db-shm /var/lib/shingo-edge/shingoedge.db-journal \
         /etc/shingo/shingoedge.yaml; do
    [ -n "$f" ] && [ -f "$f" ] && BACKUP_FILES+=("$f")
done

if [ ${#BACKUP_FILES[@]} -gt 0 ]; then
    # No `|| true`. A backup that failed silently is indistinguishable from
    # one that succeeded right up until you need it, and everything below
    # this line mutates the DB or the binary. tar's stderr is shown only then,
    # as Core's is (on success it is the notice that it stored the paths
    # without their leading slash).
    if ! tar_err=$( (umask 077; tar czf "$BACKUP_PATH" "${BACKUP_FILES[@]}") 2>&1); then
        rm -f "$BACKUP_PATH"
        echo "ERROR: could not back up ${BACKUP_FILES[*]} to ${BACKUP_PATH}:"
        printf '%s\n' "$tar_err" | sed 's/^/       /'
        echo "       Nothing was installed: the Edge was stopped for this backup and is still stopped, on the previous build."
        exit 1
    fi
    echo "    backup contains: ${BACKUP_FILES[*]}"
else
    echo "    nothing to back up (fresh install)"
fi

# ----------------------------------------------------------------------
# DB migration
# ----------------------------------------------------------------------
if [ "$MODE" = "MIGRATION" ] && [ -n "$LEGACY_DB" ]; then
    if confirm "Migrate DB from $LEGACY_DB to /var/lib/shingo-edge/?"; then
        echo "==> Running DB migration..."
        bash "$REPO_ROOT/shingo-edge/deploy/db-migration.sh" "$LEGACY_DB"
        echo "==> DB migration complete"
    else
        echo "Aborted; install not completed."
        exit 0
    fi
elif [ "$MODE" = "MIGRATION" ] && [ -z "$LEGACY_DB" ]; then
    echo "==> No legacy DB file on disk; skipping DB migration (config-only migration)"
fi

# Heal ownership on any existing DB files. Earlier versions of
# db-migration.sh left these root-owned after migration, which made the
# service unable to write the DB (SQLITE_READONLY). Re-running install on an
# affected plant now repairs it.
for f in /var/lib/shingo-edge/shingoedge.db \
         /var/lib/shingo-edge/shingoedge.db-wal \
         /var/lib/shingo-edge/shingoedge.db-shm; do
    [ -e "$f" ] && chown shingo:shingo "$f"
done

# ----------------------------------------------------------------------
# Install binary
# ----------------------------------------------------------------------

# THE ROLLBACK SLOT: /opt/shingo/shingoedge.previous and its record
# (deploy/rollback-slot.sh, slot_fill), as Core's. A start refuses a database
# newer than its build (shingo-edge/store/boot_check.go, checkFile), so the way
# back runs `migrate down` with shingoedge.next before the mv, and the recipe
# printed at the end says so. v60 has no down step (a delete has no undo): the
# release before it, v0.19.0, runs on what v60 leaves
# (TestRetiredChainReleaseRunsOnThisSchema), and what v60 dropped is in the
# backup in /var/backups/shingo-edge/shingo-pre-install-*.tar.gz (config + DB,
# root's alone). For a release older than the slot's: that backup plus a
# checkout of that release's tag and a reinstall.
slot_fill

echo "==> Installing binary to /opt/shingo/shingoedge..."
mv /tmp/shingoedge /opt/shingo/shingoedge
SWAPPED=yes
chown shingo:shingo /opt/shingo/shingoedge
chmod 755 /opt/shingo/shingoedge
slot_keep_next

echo "==> Installing alert-on-stop.sh to /opt/shingo/..."
cp "$REPO_ROOT/scripts/alert-on-stop.sh" /opt/shingo/alert-on-stop.sh
chown shingo:shingo /opt/shingo/alert-on-stop.sh
chmod 755 /opt/shingo/alert-on-stop.sh

# Rotation for the per-run debug file (--log-debug writes it; truncated on
# open, so only a months-long run needs the rotation). Idempotent: skipped
# when the installed copy already matches the repo copy.
if ! command -v logrotate >/dev/null 2>&1; then
    echo "WARNING: logrotate not found on PATH; /etc/logrotate.d/shingo-debug will be inert until it is installed"
fi
if [ -f /etc/logrotate.d/shingo-debug ] && cmp -s "$REPO_ROOT/deploy/shingo-debug.logrotate" /etc/logrotate.d/shingo-debug; then
    echo "==> /etc/logrotate.d/shingo-debug already current; leaving in place"
else
    echo "==> Installing /etc/logrotate.d/shingo-debug..."
    cp "$REPO_ROOT/deploy/shingo-debug.logrotate" /etc/logrotate.d/shingo-debug
fi

# ----------------------------------------------------------------------
# Config
# ----------------------------------------------------------------------
if [ ! -f /etc/shingo/shingoedge.yaml ]; then
    if [ "$MODE" = "MIGRATION" ] && [ -n "$LEGACY_CONFIG" ]; then
        echo "==> Copying config from $LEGACY_CONFIG to /etc/shingo/shingoedge.yaml..."
        cp "$LEGACY_CONFIG" /etc/shingo/shingoedge.yaml
        if grep -qE '^[[:space:]]*database_path[[:space:]]*:' /etc/shingo/shingoedge.yaml; then
            sed -i -E 's|^[[:space:]]*database_path[[:space:]]*:.*|database_path: /var/lib/shingo-edge/shingoedge.db|' /etc/shingo/shingoedge.yaml
        else
            echo "database_path: /var/lib/shingo-edge/shingoedge.db" >> /etc/shingo/shingoedge.yaml
        fi
    else
        # THE PLACEHOLDER IS WHY EVERY EDGE HAD THE SAME IDENTITY. It carried
        # only database_path, so a fresh install fell through to the config
        # defaults and came up as `plant-a.line-1` — a value nobody typed and
        # nobody could have typed differently. station_uid is now empty and
        # commented, and an empty one is minted at first start
        # (main.ensureIdentity in shingo-edge) and written back into this file.
        #
        # The timezone knob follows the same principle as station_uid: NEVER
        # INVENT ONE. Seeding the box's OS zone produces a plausible wrong
        # number rather than a visible blank — at plant B the Pi reports
        # America/Indiana/Indianapolis while the plant runs Central. Empty is
        # honest: display falls back to UTC (visibly wrong, diagnosable) and
        # Core tells the edge the plant zone once it registers.
        SEED_TZ=""
        if [ "$EDGE_TIMEZONE_EXPLICIT" = "yes" ]; then
            SEED_TZ="$EDGE_TIMEZONE"
        elif [ "$ASSUME_YES" != "yes" ]; then
            echo "    Plant timezone is UNSET. The OS zone is $EDGE_TIMEZONE,"
            echo "    which is a suggestion, not the plant clock — confirm it."
            if confirm "Record timezone: $EDGE_TIMEZONE in the config?"; then
                SEED_TZ="$EDGE_TIMEZONE"
            fi
        else
            echo "    --yes: leaving timezone unset; pass --timezone IANA_ZONE to set it"
        fi
        echo "==> Writing placeholder /etc/shingo/shingoedge.yaml..."
        cat > /etc/shingo/shingoedge.yaml <<YAML
# shingo-edge configuration. Configure other settings via the web UI
# after first boot (http://<host>:<port>/config).

# This edge's identity. Leave it empty on a new station: the edge mints a
# random uid at first start and saves it here, and Core lists the station
# unclaimed until someone names it.
# REPLACING THE BOX FOR A STATION THAT ALREADY EXISTS? Read the EXISTING uid
# off Core (GET /api/edges) and paste it here before the first start, or
# restore a backup; the station's history follows the uid, not the hardware.
station_uid: ""

# IANA zone for plant-local DISPLAY. Empty means UNCONFIGURED and is left that
# way on purpose — the installer never guesses, because the box's OS zone is not
# the plant's clock (this Pi family reports Eastern zones at a Central plant).
# Unset renders UTC: visibly wrong beats plausibly wrong. Core also supplies the
# plant zone once this edge registers, so leaving it blank is the normal path.
timezone: "${SEED_TZ}"

database_path: /var/lib/shingo-edge/shingoedge.db
YAML
    fi
    chown shingo:shingo /etc/shingo/shingoedge.yaml
    chmod 644 /etc/shingo/shingoedge.yaml
else
    echo "==> /etc/shingo/shingoedge.yaml already exists"
    # Narrow exception to "leave in place": a config whose timezone: is absent
    # or empty is an UNCONFIGURED clock — display falls back to UTC and
    # hourly counts bucket in the box's OS zone (which at plant B is an
    # hour off the plant). Both live plants shipped with the key present but
    # empty, so "absent" alone would have matched neither.
    #
    # READ THE VALUE, do not pattern-match "looks set". The previous test was
    # `grep -qE 'timezone:[[:space:]]*[^[:space:]#]'`, and the quote character
    # in `timezone: ""` satisfies [^[:space:]#] — so the exact state named two
    # lines up read as CONFIGURED and this block never ran. The replace branch
    # below existed solely to overwrite an empty value and was therefore
    # unreachable. Verified on the live boxes 2026-09-08: core (key absent)
    # prompted, edge (key present, empty) printed nothing about timezone.
    current_tz=$(sed -nE 's/^[[:space:]]*timezone[[:space:]]*:[[:space:]]*(.*)$/\1/p' \
                 /etc/shingo/shingoedge.yaml | head -1 | tr -d "\"' ")
    if [ -z "$current_tz" ]; then
        suggested_tz="$EDGE_TIMEZONE"
        [ -z "$suggested_tz" ] && suggested_tz="America/Chicago"
        echo "    timezone: is unset in the existing config"
        echo "    OS zone suggests: $suggested_tz"
        echo "    CAUTION: the OS zone is a default, not the plant clock: a box can report"
        echo "    an Eastern zone at a Central plant."
        write_tz=""
        if [ "$EDGE_TIMEZONE_EXPLICIT" = "yes" ]; then
            # Typed, not guessed. Honour it with or without --yes.
            write_tz="$EDGE_TIMEZONE"
        elif [ "$ASSUME_YES" = "yes" ]; then
            echo "    --yes: leaving timezone unset (set it in the web UI or yaml)"
            echo "    pass --timezone IANA_ZONE to set it unattended"
        elif confirm "Record timezone: $suggested_tz in the config?"; then
            write_tz="$suggested_tz"
        fi
        if [ -n "$write_tz" ]; then
            if grep -qE '^[[:space:]]*timezone[[:space:]]*:' /etc/shingo/shingoedge.yaml; then
                sed -i -E "s|^[[:space:]]*timezone[[:space:]]*:.*|timezone: $write_tz|" /etc/shingo/shingoedge.yaml
            else
                echo "timezone: $write_tz" >> /etc/shingo/shingoedge.yaml
            fi
            echo "    timezone recorded: $write_tz"
        fi
    fi
fi

# ----------------------------------------------------------------------
# Crash-alert config (/etc/shingo/alert.env)
# Prompt the operator for the Teams webhook URL the first time alerts
# are configured on this box. Re-runs leave the file alone. --yes drops
# the template (alerts stay disabled until the operator edits the file).
# ----------------------------------------------------------------------
if [ ! -f /etc/shingo/alert.env ]; then
    cp "$REPO_ROOT/scripts/alert.env.template" /etc/shingo/alert.env
    if [ "$ASSUME_YES" = "yes" ]; then
        echo "==> Installing alert config template at /etc/shingo/alert.env"
        echo "    (TEAMS_WEBHOOK_URL empty; alerts disabled until you fill it in)"
    else
        echo "==> Configure crash alerts (Teams webhook)"
        echo "    Paste the Teams webhook URL, or press Enter to skip"
        echo "    (alerts disabled; configure later via /etc/shingo/alert.env)."
        read -r -p "    URL: " webhook_url
        plant_default=$(hostname -s)
        read -r -p "    Plant name [default: $plant_default]: " plant_id
        [ -z "$plant_id" ] && plant_id="$plant_default"
        # Delete-and-append avoids sed escape issues with URL special chars
        # (& is bash background-op when unquoted, \ trips sed's replacement
        # parser). The script writes the final values at the end; bash
        # sources top-to-bottom so the template's empty placeholders never
        # win even if not deleted, but we strip them for tidiness.
        sed -i '/^TEAMS_WEBHOOK_URL=/d; /^PLANT_ID=/d' /etc/shingo/alert.env
        if [ -n "$webhook_url" ]; then
            printf 'TEAMS_WEBHOOK_URL="%s"\n' "$webhook_url" >> /etc/shingo/alert.env
            echo "    alerts enabled"
        else
            printf 'TEAMS_WEBHOOK_URL=""\n' >> /etc/shingo/alert.env
            echo "    alerts left disabled"
        fi
        printf 'PLANT_ID="%s"\n' "$plant_id" >> /etc/shingo/alert.env
        echo "    plant identified as: $plant_id"
    fi
    chown root:shingo /etc/shingo/alert.env
    chmod 640 /etc/shingo/alert.env
else
    echo "==> /etc/shingo/alert.env already exists; leaving in place"
fi

# ----------------------------------------------------------------------
# Install systemd unit
# ----------------------------------------------------------------------
NEED_UNIT_INSTALL=yes
if [ "$UNIT_EXISTS" = "yes" ]; then
    if cmp -s "$REPO_ROOT/shingo-edge/deploy/shingo-edge.service" /etc/systemd/system/shingo-edge.service; then
        echo "==> Existing shingo-edge.service is identical to repo copy; not replacing"
        NEED_UNIT_INSTALL=no
    else
        if confirm "Replace existing shingo-edge.service unit?"; then
            NEED_UNIT_INSTALL=yes
        else
            echo "Aborted; existing unit kept."
            NEED_UNIT_INSTALL=no
        fi
    fi
fi

if [ "$NEED_UNIT_INSTALL" = "yes" ]; then
    echo "==> Installing systemd unit..."
    cp "$REPO_ROOT/shingo-edge/deploy/shingo-edge.service" /etc/systemd/system/shingo-edge.service
    systemctl daemon-reload
fi

# The wiki folder: the operator board's Instructions reader reads
# WIKI_DIR/Instructions, and the unit points WIKI_DIR at /opt/shingo/wiki —
# a link to THIS checkout's wiki/, which sync-checkout keeps current. A link,
# not a copy: the pages change in one place only (GitHub), and an upgrade
# cannot clobber them.
echo "==> Linking the wiki folder into /opt/shingo..."
ln -sfn "$REPO_ROOT/wiki" /opt/shingo/wiki

# ----------------------------------------------------------------------
# Start service
# ----------------------------------------------------------------------
echo "==> Starting shingo-edge..."
STARTED=yes
systemctl start shingo-edge
# The restart counter is read AFTER the start: a manual start resets NRestarts
# to 0. Only a rise from here is a crash loop.
RESTARTS_BEFORE=$(systemctl show shingo-edge -p NRestarts --value 2>/dev/null || echo 0)

# install_failed says why the install did not take; the EXIT trap then prints
# the way back (print_rollback).
install_failed() {
    echo "ERROR: $1"
    echo "The install FAILED. Recent journal:"
    journalctl -u shingo-edge -n 50 --no-pager || true
    echo "Backup: $BACKUP_PATH"
    exit 1
}

# WAIT FOR THE EDGE TO ANSWER /status, NOT FOR is-active. The unit is
# Type=simple with Restart=always, so it reads active the moment the process
# exists: while it is still migrating, and while it crash-loops on a database
# it refuses (every 5 s, active each time). The web server starts after the
# database is open (cmd/shingoedge main), so /status answering 200 means the
# schema is settled. A fresh box answers too: the Edge serves with nothing
# configured. A restart counter that rises while waiting is a crash loop: stop
# there and show why.
WEB_PORT=8081
WEB_HOST=127.0.0.1
if [ -f /etc/shingo/shingoedge.yaml ]; then
    # The web block's port and host, CRLF-tolerant. A host bound to every
    # address (or none named) is reached on loopback; a named one, on itself.
    cfg_port=$(tr -d '\r' < /etc/shingo/shingoedge.yaml \
               | awk '/^web:/{w=1; next} /^[^[:space:]#]/{w=0} w && $1=="port:" {print $2; exit}' | tr -d "\"' ")
    case "$cfg_port" in ''|*[!0-9]*) ;; *) WEB_PORT="$cfg_port" ;; esac
    cfg_host=$(tr -d '\r' < /etc/shingo/shingoedge.yaml \
               | awk '/^web:/{w=1; next} /^[^[:space:]#]/{w=0} w && $1=="host:" {print $2; exit}' | tr -d "\"' ")
    case "$cfg_host" in ''|0.0.0.0|::|'[::]'|localhost) ;; *) WEB_HOST="$cfg_host" ;; esac
fi
STATUS_URL="http://${WEB_HOST}:${WEB_PORT}/status"
STATUS_WAIT_S=300
echo "==> Waiting up to ${STATUS_WAIT_S}s for the Edge to answer ${STATUS_URL}"
echo "    (a release that migrates the database answers only when the migration is done)"
ANSWERED=no
wait_start=$SECONDS
next_note=$((SECONDS + 30))
while [ $((SECONDS - wait_start)) -lt "$STATUS_WAIT_S" ]; do
    status_code=$(curl -s -o /dev/null -w '%{http_code}' -m 5 "$STATUS_URL" 2>/dev/null || true)
    if [ "$status_code" = "200" ]; then
        ANSWERED=yes
        break
    fi
    restarts_now=$(systemctl show shingo-edge -p NRestarts --value 2>/dev/null || echo 0)
    if [ "${restarts_now:-0}" -gt "${RESTARTS_BEFORE:-0}" ]; then
        install_failed "shingo-edge restarted while starting (NRestarts ${RESTARTS_BEFORE} -> ${restarts_now}): it is crash-looping."
    fi
    if [ "$SECONDS" -ge "$next_note" ]; then
        echo "    still starting after $((SECONDS - wait_start))s: $(journalctl -u shingo-edge -n 1 --no-pager -o cat 2>/dev/null || true)"
        next_note=$((SECONDS + 30))
    fi
    sleep 1
done
if [ "$ANSWERED" != "yes" ]; then
    install_failed "shingo-edge did not answer ${STATUS_URL} within ${STATUS_WAIT_S}s."
fi

# "active" is not the same as "running the binary we just installed". A process
# relaunched from the pre-swap inode is still active, and reports healthy on
# every other signal (HMI 200, Kafka connected, PLCs up) while executing the
# previous build. Verify what is ACTUALLY executing via /proc/<pid>/exe: after
# the binary is replaced, a stale process's exe link resolves to the unlinked
# inode and Linux marks it "(deleted)".
#
# ON systemd 255 AND LATER, MainPID IS systemd-executor FOR A MOMENT. systemd
# starts a service through systemd-executor, which then execs the binary, and a
# Type=simple unit reads active before that exec. The wait above is past it, but
# a restart just after that answer can show the executor, and a single read
# would stop with "running an unexpected binary". Measured 2026-11-21 for install-core.sh,
# which had the same read on a fresh box (systemd 259, Ubuntu 26.04 under WSL;
# fixed there in 19a9c740); this one shares the code. So the check looks again,
# for up to 15 s, while MainPID is missing or is the executor; a deleted or
# foreign binary still fails at once below. Expiry: when no box this installs on
# runs a systemd that starts services through an executor.
echo "==> Verifying the running process is the binary we installed..."
verify_until=$((SECONDS + 15))
while :; do
    RUN_PID=$(systemctl show shingo-edge -p MainPID --value 2>/dev/null || echo "")
    RUN_EXE=""
    if [ -n "$RUN_PID" ] && [ "$RUN_PID" != "0" ]; then
        RUN_EXE=$(readlink "/proc/$RUN_PID/exe" 2>/dev/null || echo "")
    fi
    case "$RUN_EXE" in
        ""|*/systemd-executor) ;;
        *) break ;;
    esac
    [ "$SECONDS" -ge "$verify_until" ] && break
    sleep 0.5
done
if [ -z "$RUN_PID" ] || [ "$RUN_PID" = "0" ]; then
    echo "ERROR: could not determine shingo-edge MainPID; cannot verify the build."
    exit 1
fi
case "$RUN_EXE" in
    *"(deleted)"*)
        echo "ERROR: shingo-edge (pid=$RUN_PID) is running a DELETED binary:"
        echo "       $RUN_EXE"
        echo "       The service was relaunched before the binary swap — this is the"
        echo "       stale-binary deploy failure. Run: systemctl restart shingo-edge"
        exit 1
        ;;
    /opt/shingo/shingoedge) : ;;
    "")
        echo "ERROR: could not read /proc/$RUN_PID/exe; cannot verify the build."
        exit 1
        ;;
    *)
        echo "ERROR: shingo-edge (pid=$RUN_PID) is running an unexpected binary:"
        echo "       $RUN_EXE (expected /opt/shingo/shingoedge)"
        exit 1
        ;;
esac
# Same inode, not just the same path — catches a swap that happened between the
# start and this check.
if ! [ "/proc/$RUN_PID/exe" -ef /opt/shingo/shingoedge ]; then
    echo "ERROR: shingo-edge (pid=$RUN_PID) exe is not the installed binary"
    echo "       (path matches but inode differs — stale process)."
    echo "       Run: systemctl restart shingo-edge"
    exit 1
fi
echo "    verified: pid=$RUN_PID running /opt/shingo/shingoedge"

# Service is back up — clear the deploy marker so crash alerts resume.
rm -f "$DEPLOY_MARKER"
trap - EXIT

echo "==> Enabling shingo-edge on boot..."
systemctl enable shingo-edge

# Journal retention is host-wide (journald has no per-unit retention), but it
# ships with the product: unbounded growth on the Pi's SD card is the failure
# mode it prevents. Idempotent: skipped when the installed copy already
# matches. Matches the same block in install-core.sh.
if [ -f /etc/systemd/journald.conf.d/10-shingo.conf ] && \
   cmp -s "$REPO_ROOT/deploy/journald-shingo.conf" /etc/systemd/journald.conf.d/10-shingo.conf; then
    echo "==> /etc/systemd/journald.conf.d/10-shingo.conf already current; leaving in place"
else
    echo "==> Installing /etc/systemd/journald.conf.d/10-shingo.conf..."
    mkdir -p /etc/systemd/journald.conf.d
    cp "$REPO_ROOT/deploy/journald-shingo.conf" /etc/systemd/journald.conf.d/10-shingo.conf
    systemctl restart systemd-journald
    echo "==> journald restarted: $(systemctl is-active systemd-journald)"
fi

echo ""
echo "============================================================"
echo " shingo-edge install complete"
echo "============================================================"
echo " Service status: answering ${STATUS_URL}"
echo " Binary:  /opt/shingo/shingoedge (also kept as shingoedge.next)"
echo " Config:  /etc/shingo/shingoedge.yaml"
echo " DB:      /var/lib/shingo-edge/shingoedge.db"
echo " Backup:  $BACKUP_PATH"
echo " Version: ${BUILD_VERSION} (${BUILD_COMMIT})"
sync_checkout_source_line
echo " Logs:    sudo journalctl -u shingo-edge -f"
if [ -n "$DB_FROM" ]; then
    print_rollback yes
fi
if [ "$MODE" = "FRESH" ]; then
    echo ""
    echo " Open http://<host-ip>:8081 to configure connections via the web UI."
fi
echo "============================================================"
