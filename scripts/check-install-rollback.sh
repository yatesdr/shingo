#!/usr/bin/env bash
# tier: dev
# inputs: deploy/rollback-slot.sh install-core.sh install-edge.sh scripts/check-install-rollback.sh shingo-edge/store/versioned_migration_test.go
# check-install-rollback.sh — the installers fill one rollback slot and print
# one way back (deploy/rollback-slot.sh): stop, the down steps with the new
# build, the saved binary back, start.
#
# Runs the shared code with each installer's own settings (its SLOT_ lines)
# against a scratch slot directory, one case per state a box is left in: a new
# build over another (slot and record filled), a rerun of the same build (both
# kept), a fresh box (neither); the way back after an install that migrated,
# one that did not, one whose slot has no record of its own, one that created
# the database, and none to go back to; the Edge's way back stops above v60,
# which has no down step, and says what crosses it, and its installer names the
# floor its migration-shape test names. And each installer sources the file,
# calls it where the binary is swapped and at the end, and parses as bash.
set -u

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
T="$(mktemp -d)"
trap 'rm -rf "$T"' EXIT
fails=0
cases=0
fail() { echo "FAIL: $*"; fails=$((fails + 1)); }

# fakebin PATH VERSIONLINE — a binary that answers -version with VERSIONLINE.
fakebin() {
    printf '#!/bin/sh\n[ "$1" = "-version" ] && echo "%s"\nexit 0\n' "$2" > "$1"
    chmod 755 "$1"
}

# way INSTALLER STARTED DB_FROM DB_TO [RECORD_DB] — print_rollback for a slot
# holding an older build, with a record of its own serving RECORD_DB ("" = no
# record), as INSTALLER sets the shared code up.
way() {
    local installer="$1" started="$2" from="$3" to="$4" rec="${5-}" dir="$T/way"
    cases=$((cases + 1))
    rm -rf "$dir"
    mkdir -p "$dir"
    (
        eval "$(grep -E '^SLOT_[A-Z_]+=' "$ROOT/$installer")"
        SLOT_DIR="$dir"
        # shellcheck source=deploy/rollback-slot.sh
        . "$ROOT/deploy/rollback-slot.sh"
        bin="$SLOT_DIR/$SLOT_BIN"
        fakebin "$bin.previous" "$SLOT_BIN v0.1.0 (old)"
        if [ -n "$rec" ]; then
            printf 'db_version=%s\nversion=%s v0.1.0 (old)\nsaved_at=2026-11-26T00:00:00Z\nsha256=%s\n' \
                "$rec" "$SLOT_BIN" "$(sha256sum "$bin.previous" | cut -d' ' -f1)" > "$bin.previous.info"
        fi
        DB_FROM="$from" DB_TO="$to"
        print_rollback "$started"
    ) > "$T/out.txt" 2>&1 || fail "$installer: print_rollback exited non-zero: $(cat "$T/out.txt")"
    sed "s|$dir|/opt/shingo|g" "$T/out.txt" > "$T/way.txt"
}
says() { grep -qE -- "$1" "$T/way.txt"; }
# steps — the recipe's command lines, in order, as one line each.
steps() { sed -nE 's/^   (sudo .*)$/\1/p' "$T/way.txt"; }

# 1. Core, after an install that took the database from v189 to v190 and
#    started: stop, down 190 with the new build, the old binary back, start,
#    the record removed; down 189 is not Core's to run.
way install-core.sh yes 189 190 189
want='sudo systemctl stop shingo-core
sudo -u shingo /opt/shingo/shingocore.next migrate -config /etc/shingo/shingocore.yaml down 190
sudo mv /opt/shingo/shingocore.previous /opt/shingo/shingocore
sudo systemctl start shingo-core
sudo rm -f /opt/shingo/shingocore.previous.info'
[ "$(steps)" = "$want" ] || fail "core 189->190: the way back is not stop, down 190, mv, start, rm:
$(cat "$T/way.txt")"
says 'Rollback to shingocore v0\.1\.0 \(old\) .*serving the database at v189, which stands at v190' ||
    fail "core 189->190: the header does not name the release and the two versions"
says 'Run the down step\(s\) before the mv: they are in shingocore\.next only\. If Core stopped' ||
    fail "core 189->190: no note that the down steps come first"

# 2. Core, the install failed after the swap and before the start: the
#    database stands where migrate check found it, so no down step.
way install-core.sh no 189 190 189
steps | grep -q 'down' && fail "core not started: printed a down step for a migration that never ran"

# 3. Core, a rerun of the same build whose slot holds a release that served
#    v186: every version from v190 down to v187, newest first.
way install-core.sh yes 190 190 186
[ "$(steps | sed -nE 's/.* down ([0-9]+)$/\1/p' | tr '\n' ' ')" = "190 189 188 187 " ] ||
    fail "core rerun over a v186 slot: the downs are not 190 189 188 187: $(steps | tr '\n' '|')"

# 4. Core, a slot with no record (an older installer's): this run's downs
#    only, and it says the version is not recorded.
way install-core.sh yes 188 190 ""
says 'is not recorded' || fail "core, no record: does not say the version is not recorded"
[ "$(steps | sed -nE 's/.* down ([0-9]+)$/\1/p' | tr '\n' ' ')" = "190 189 " ] ||
    fail "core, no record: the downs are not this run's 190 189: $(steps | tr '\n' '|')"

# 5. Core, the database was born by this run, and a box with no slot.
way install-core.sh yes 0 190 ""
says 'this run created the database \(born at v190\)' || fail "core, born: does not say the run created the database"
cases=$((cases + 1))
(
    eval "$(grep -E '^SLOT_[A-Z_]+=' "$ROOT/install-core.sh")"
    SLOT_DIR="$T/empty"
    mkdir -p "$SLOT_DIR"
    . "$ROOT/deploy/rollback-slot.sh"
    DB_FROM=189 DB_TO=190
    print_rollback yes
) | grep -q 'there is no .*shingocore.previous to go back to' || fail "core, no slot: does not say there is none"

# 6. The slot is filled from the live binary by another build, with its
#    record; a rerun of the same build keeps both; a fresh box writes neither;
#    the new binary is kept as .next.
cases=$((cases + 1))
(
    eval "$(grep -E '^SLOT_[A-Z_]+=' "$ROOT/install-core.sh")"
    SLOT_DIR="$T/fill"
    mkdir -p "$SLOT_DIR"
    . "$ROOT/deploy/rollback-slot.sh"
    bin="$SLOT_DIR/$SLOT_BIN"
    printf 'new build\n' > "$T/new"
    BUILD_SHA=$(sha256sum "$T/new" | cut -d' ' -f1)
    DB_FROM=189
    slot_fill > /dev/null
    [ -f "$bin.previous" ] && [ -f "$bin.previous.info" ] && echo "fresh: wrote a slot" && exit 0
    fakebin "$bin" "$SLOT_BIN v0.1.0 (old)"
    live_sha=$(sha256sum "$bin" | cut -d' ' -f1)
    slot_fill > /dev/null
    cmp -s "$bin" "$bin.previous" || echo "another build: the slot is not the live binary"
    grep -qx 'db_version=189' "$bin.previous.info" || echo "another build: the record has no db_version=189"
    grep -qx "sha256=$live_sha" "$bin.previous.info" || echo "another build: the record has not the slot's sha256"
    grep -qx "version=$SLOT_BIN v0.1.0 (old)" "$bin.previous.info" || echo "another build: the record has not the -version line"
    cp "$T/new" "$bin"
    BUILD_SHA=$(sha256sum "$bin" | cut -d' ' -f1)
    DB_FROM=190
    slot_fill > /dev/null
    grep -qx 'db_version=189' "$bin.previous.info" || echo "a rerun: the record was rewritten"
    cmp -s "$bin" "$bin.previous" && echo "a rerun: the slot became the new build"
    slot_keep_next > /dev/null
    cmp -s "$bin" "$bin.next" || echo "the new binary is not kept as .next"
) > "$T/fill.txt" 2>&1
[ -s "$T/fill.txt" ] && fail "the slot: $(tr '\n' ';' < "$T/fill.txt")"

# 7. The Edge, after an install that took the database from v60 to v61: the
#    same way back as Core's, with its own binary, unit and config.
way install-edge.sh yes 60 61 60
want='sudo systemctl stop shingo-edge
sudo -u shingo /opt/shingo/shingoedge.next migrate -config /etc/shingo/shingoedge.yaml down 61
sudo mv /opt/shingo/shingoedge.previous /opt/shingo/shingoedge
sudo systemctl start shingo-edge
sudo rm -f /opt/shingo/shingoedge.previous.info'
[ "$(steps)" = "$want" ] || fail "edge 60->61: the way back is not stop, down 61, mv, start, rm:
$(cat "$T/way.txt")"
says 'If the Edge stopped before it' || fail "edge 60->61: the note does not name the Edge"
says 'v60 has no down step' && fail "edge 60->61: printed the v60 note on a way back that does not cross it"

# 8. The Edge, after an install from v0.19.0's v59 to v61 (the plants' first):
#    down 61 only, since v60 has none and the release that served v59 runs on
#    what v60 leaves, and the note says what v60 dropped is in the backup.
#    With no record, from this run's versions, the same.
for rec in 59 ""; do
    way install-edge.sh yes 59 61 "$rec"
    [ "$(steps | sed -nE 's/.* down ([0-9]+)$/\1/p' | tr '\n' ' ')" = "61 " ] ||
        fail "edge 59->61 (record '$rec'): the downs are not 61 alone: $(steps | tr '\n' '|')"
    says 'v60 has no down step.*backup' || fail "edge 59->61 (record '$rec'): no note that v60 has none and the backup holds it"
done

# 9. The Edge's floor is the one its migration-shape test holds every later
#    migration to (TestEdgeMigrations_Shape's lastWithoutDown).
cases=$((cases + 1))
floor=$(sed -nE 's/^SLOT_DOWN_FLOOR=([0-9]+)$/\1/p' "$ROOT/install-edge.sh")
shape=$(sed -nE 's/^const lastWithoutDown = ([0-9]+)$/\1/p' "$ROOT/shingo-edge/store/versioned_migration_test.go")
[ -n "$floor" ] && [ "$floor" = "$shape" ] ||
    fail "install-edge.sh's SLOT_DOWN_FLOOR (${floor:-unset}) is not lastWithoutDown (${shape:-unread}) in shingo-edge/store/versioned_migration_test.go: set it to that"

# 10. Each installer sources the shared code, fills the slot where it swaps the
#    binary, keeps .next, prints the way back at the end and from its EXIT
#    trap, and parses as bash.
for f in install-core.sh install-edge.sh; do
    cases=$((cases + 1))
    grep -q '^\. "\$REPO_ROOT/deploy/rollback-slot.sh"$' "$ROOT/$f" || fail "$f does not source deploy/rollback-slot.sh"
    grep -q '^slot_fill$' "$ROOT/$f" || fail "$f does not call slot_fill"
    grep -q '^slot_keep_next$' "$ROOT/$f" || fail "$f does not call slot_keep_next"
    grep -qE '^[[:space:]]+print_rollback yes$' "$ROOT/$f" || fail "$f does not print the way back at the end"
    grep -q 'print_rollback "\$STARTED"' "$ROOT/$f" || fail "$f's EXIT trap does not print the way back"
done
for f in install-core.sh install-edge.sh; do
    cases=$((cases + 1))
    bash -n "$ROOT/$f" || fail "$f does not parse (bash -n)"
done

if [ "$fails" -gt 0 ]; then
    echo "FAIL install rollback: $fails failure(s) in $cases cases (deploy/rollback-slot.sh, install-*.sh)"
    exit 1
fi
echo "ok   install rollback ($cases cases: the slot, its record and the way back, both installers)"
