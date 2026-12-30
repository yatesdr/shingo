#!/usr/bin/env bash
# tier: dev
# inputs: deploy/rollback-slot.sh install-core.sh install-edge.sh scripts/check-install-rollback.sh shingo-edge/store/versioned_migration_test.go
# check-install-rollback.sh — the installers fill one rollback slot and print
# one way back (deploy/rollback-slot.sh): stop, the down steps with the new
# build, the saved binary back, start; one conversion of the database before the
# start (slot_migrate_up); and one rule for the backups they keep.
#
# Runs the shared code with each installer's own settings (its SLOT_ lines)
# against a scratch slot directory, one case per state a box is left in: a new
# build over another (slot and record filled), a rerun of the same build (both
# kept), a fresh box (neither); the way back after an install that migrated,
# one that did not, one whose slot has no record of its own, one that created
# the database, and none to go back to; the Edge's way back stops above v60,
# which has no down step, and says what crosses it, and its installer names the
# floor its migration-shape test names. A conversion that fails stops the
# install, and the way back starts from where the database stands. A retry of an
# update keeps the backup from before its first try, however many tries. And
# each installer sources the file, calls it where the binary is swapped, before
# the start and at the end, and parses as bash.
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

# way INSTALLER NOW DB_FROM DB_TO [RECORD_DB] — print_rollback with the database
# at NOW ("" = the install stopped before the conversion), for a slot holding an
# older build, with a record of its own serving RECORD_DB ("" = no record), as
# INSTALLER sets the shared code up.
way() {
    local installer="$1" now="$2" from="$3" to="$4" rec="${5-}" dir="$T/way"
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
        DB_FROM="$from" DB_TO="$to" DB_NOW="$now"
        print_rollback
    ) > "$T/out.txt" 2>&1 || fail "$installer: print_rollback exited non-zero: $(cat "$T/out.txt")"
    sed "s|$dir|/opt/shingo|g" "$T/out.txt" > "$T/way.txt"
}
says() { grep -qE -- "$1" "$T/way.txt"; }
# steps — the recipe's command lines, in order, as one line each.
steps() { sed -nE 's/^   (sudo .*)$/\1/p' "$T/way.txt"; }

# 1. Core, after an install that took the database from v189 to v190 and
#    started: stop, down 190 with the new build, the old binary back, start,
#    the record removed; down 189 is not Core's to run.
way install-core.sh 190 189 190 189
want='sudo systemctl stop shingo-core
sudo -u shingo /opt/shingo/shingocore.next migrate -config /etc/shingo/shingocore.yaml down 190
sudo mv /opt/shingo/shingocore.previous /opt/shingo/shingocore
sudo systemctl start shingo-core
sudo rm -f /opt/shingo/shingocore.previous.info'
[ "$(steps)" = "$want" ] || fail "core 189->190: the way back is not stop, down 190, mv, start, rm:
$(cat "$T/way.txt")"
says 'Rollback to shingocore v0\.1\.0 \(old\) .*serving the database at v189, which stands at v190' ||
    fail "core 189->190: the header does not name the release and the two versions"
says 'Run the down step\(s\) before the mv: they are in shingocore\.next only' ||
    fail "core 189->190: no note that the down steps come first"

# 2. Core, the install failed after the swap and before the conversion: the
#    database stands where migrate check found it, so no down step.
way install-core.sh "" 189 190 189
steps | grep -q 'down' && fail "core not converted: printed a down step for a migration that never ran"
#    And a conversion that stopped part way: down from where it stands.
way install-core.sh 188 186 190 186
[ "$(steps | sed -nE 's/.* down ([0-9]+)$/\1/p' | tr '\n' ' ')" = "188 187 " ] ||
    fail "core stopped at v188 of 186->190: the downs are not 188 187: $(steps | tr '\n' '|')"

# 3. Core, a rerun of the same build whose slot holds a release that served
#    v186: every version from v190 down to v187, newest first.
way install-core.sh 190 190 190 186
[ "$(steps | sed -nE 's/.* down ([0-9]+)$/\1/p' | tr '\n' ' ')" = "190 189 188 187 " ] ||
    fail "core rerun over a v186 slot: the downs are not 190 189 188 187: $(steps | tr '\n' '|')"

# 4. Core, a slot with no record (an older installer's): this run's downs
#    only, and it says the version is not recorded.
way install-core.sh 190 188 190 ""
says 'is not recorded' || fail "core, no record: does not say the version is not recorded"
[ "$(steps | sed -nE 's/.* down ([0-9]+)$/\1/p' | tr '\n' ' ')" = "190 189 " ] ||
    fail "core, no record: the downs are not this run's 190 189: $(steps | tr '\n' '|')"

# 5. Core, the database was born by this run, and a box with no slot.
way install-core.sh 190 0 190 ""
says 'this run created the database \(born at v190\)' || fail "core, born: does not say the run created the database"
cases=$((cases + 1))
(
    eval "$(grep -E '^SLOT_[A-Z_]+=' "$ROOT/install-core.sh")"
    SLOT_DIR="$T/empty"
    mkdir -p "$SLOT_DIR"
    . "$ROOT/deploy/rollback-slot.sh"
    DB_FROM=189 DB_TO=190 DB_NOW=190
    print_rollback
) | grep -q 'there is no .*shingocore.previous to go back to' || fail "core, no slot: does not say there is none"

# 6. The slot is filled from the live binary by another build, with its
#    record; a rerun of the same build keeps both; a fresh box writes neither;
#    the new binary is kept as .next.
cases=$((cases + 1))
(
    eval "$(grep -E '^SLOT_[A-Z_]+=' "$ROOT/install-core.sh")"
    SLOT_DIR="$T/fill" BACKUP_DIR="$T/fill"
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
way install-edge.sh 61 60 61 60
want='sudo systemctl stop shingo-edge
sudo -u shingo /opt/shingo/shingoedge.next migrate -config /etc/shingo/shingoedge.yaml down 61
sudo mv /opt/shingo/shingoedge.previous /opt/shingo/shingoedge
sudo systemctl start shingo-edge
sudo rm -f /opt/shingo/shingoedge.previous.info'
[ "$(steps)" = "$want" ] || fail "edge 60->61: the way back is not stop, down 61, mv, start, rm:
$(cat "$T/way.txt")"
says 'shingoedge\.next migrate .* check. says where the database stands' || fail "edge 60->61: the note does not say how to ask where the database stands"
says 'v60 has no down step' && fail "edge 60->61: printed the v60 note on a way back that does not cross it"

# 8. The Edge, after an install from v0.19.0's v59 to v61 (the plants' first):
#    down 61 only, since v60 has none and the release that served v59 runs on
#    what v60 leaves, and the note says what v60 dropped is in the backup.
#    With no record, from this run's versions, the same.
for rec in 59 ""; do
    way install-edge.sh 61 59 61 "$rec"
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

# 10. The conversion, by a binary that answers `migrate up` and `migrate check`:
#    done, DB_NOW is this build's version; failed part way, it returns false and
#    DB_NOW is where check says the database stands; failed and check with it,
#    DB_NOW is this build's, since a down step for a version the database has
#    not reached refuses; no database checked, nothing runs.
# conv UP_EXIT CHECK_LINE DB_FROM — prints "<return> <DB_NOW> <config it named>".
conv() {
    local dir="$T/conv"
    cases=$((cases + 1))
    rm -rf "$dir"
    mkdir -p "$dir"
    (
        eval "$(grep -E '^SLOT_[A-Z_]+=' "$ROOT/install-edge.sh")"
        SLOT_DIR="$dir"
        . "$ROOT/deploy/rollback-slot.sh"
        runuser() { shift 3; "$@"; } # runuser -u shingo -- CMD
        printf '#!/bin/sh\necho "$3" >"%s/config"\ncase "$4" in up) echo step; exit %s ;; check) echo "%s"; [ -n "%s" ] ;; esac\n' \
            "$dir" "$1" "$2" "$2" >"$dir/$SLOT_BIN"
        chmod 755 "$dir/$SLOT_BIN"
        DB_FROM="$3" DB_TO=86 rc=0
        slot_migrate_up >"$T/conv.txt" 2>&1 || rc=$?
        echo "$rc $DB_NOW $(cat "$dir/config" 2>/dev/null)"
    )
}
yaml=/etc/shingo/shingoedge.yaml
[ "$(conv 0 '' 74)" = "0 86 $yaml" ] || fail "a conversion that ran: want DB_NOW 86; $(cat "$T/conv.txt")"
[ "$(conv 1 'database v80 -> v86' 74)" = "1 80 $yaml" ] || fail "a conversion stopped at v80: want false and DB_NOW 80; $(cat "$T/conv.txt")"
grep -q 'was not started' "$T/conv.txt" || fail "a conversion that failed does not say the Edge was not started: $(cat "$T/conv.txt")"
[ "$(conv 1 '' 74)" = "1 86 $yaml" ] || fail "a conversion that failed and a check that did: want DB_NOW 86; $(cat "$T/conv.txt")"
[ "$(conv 0 '' '')" = "0  " ] || fail "no database checked: something ran; $(cat "$T/conv.txt")"

# 11. The backups. An update that fails five times and is then mended by another
#    build: the backup from before its first try is there after every try, with
#    the newest three. The next update lets it go, and keeps its own first.
# try N LIVE BUILD GOOD — one run of an installer: prune, back up, fill the slot, and end.
try() {
    (
        eval "$(grep -E '^SLOT_[A-Z_]+=' "$ROOT/install-edge.sh")"
        SLOT_DIR="$T/tries" BACKUP_DIR="$T/tries/backups" DB_FROM=74 BUILD_SHA=""
        . "$ROOT/deploy/rollback-slot.sh"
        mkdir -p "$BACKUP_DIR"
        printf '%s\n' "$3" >"$T/built"
        BUILD_SHA=$(sha256sum "$T/built" | cut -d' ' -f1)
        printf '%s\n' "$2" >"$SLOT_DIR/$SLOT_BIN"
        backup_prune
        BACKUP_PATH="$BACKUP_DIR/shingo-pre-install-$1.tar.gz"
        : >"$BACKUP_PATH"
        touch -d "2026-01-01 00:$1:00" "$BACKUP_PATH"
        slot_fill >/dev/null
        [ "$4" = good ] && backup_update_done
        ls "$BACKUP_DIR" | sed -nE 's/^shingo-pre-install-(.*)\.tar\.gz$/\1/p' | sort | tr '\n' ' '
    )
}
kept() { # kept GOT WANT WHAT
    cases=$((cases + 1))
    [ "$1" = "$2" ] || fail "backups, $3: kept [$1], want [$2]"
}
kept "$(try 01 release-1 release-1 good)" "01 " "a rerun of the build that is live, the first with this installer"
kept "$(try 11 release-1 build-a no)" "01 11 " "an update's first try"
kept "$(try 12 build-a build-a no)" "01 11 12 " "its second"
kept "$(try 13 build-a build-a no)" "01 11 12 13 " "its third"
kept "$(try 14 build-a build-a no)" "11 12 13 14 " "its fourth"
kept "$(try 15 build-a build-b no)" "11 12 13 14 15 " "its fifth, with another build"
kept "$(try 16 build-b build-b good)" "11 13 14 15 16 " "its sixth, which took"
kept "$(try 17 build-b build-b good)" "11 14 15 16 17 " "a rerun after it took"
kept "$(try 21 build-b build-c no)" "11 15 16 17 21 " "the next update's first try"
kept "$(try 22 build-c build-c no)" "16 17 21 22 " "the next update's second"

# 12. Each installer sources the shared code, fills the slot where it swaps the
#    binary, keeps .next, converts the database before it starts the service,
#    prints the way back at the end and from its EXIT trap, prunes and closes
#    the update's backups by the shared rule, and parses as bash.
for f in install-core.sh install-edge.sh; do
    cases=$((cases + 1))
    grep -q '^\. "\$REPO_ROOT/deploy/rollback-slot.sh"$' "$ROOT/$f" || fail "$f does not source deploy/rollback-slot.sh"
    grep -q '^slot_fill$' "$ROOT/$f" || fail "$f does not call slot_fill"
    grep -q '^slot_keep_next$' "$ROOT/$f" || fail "$f does not call slot_keep_next"
    grep -qE '^[[:space:]]+print_rollback$' "$ROOT/$f" || fail "$f does not print the way back at the end"
    grep -qE '^trap .*; print_rollback; fi. EXIT$' "$ROOT/$f" || fail "$f's EXIT trap does not print the way back"
    [ "$(grep -nE '^(slot_migrate_up( .*)?|systemctl start shingo-(core|edge))$' "$ROOT/$f" | cut -d: -f2 | cut -d' ' -f1 | tr '\n' ' ')" = "slot_migrate_up systemctl " ] ||
        fail "$f does not convert the database once, before it starts the service"
    [ "$(grep -cE '^(backup_prune|backup_update_done)$' "$ROOT/$f")" = 2 ] || fail "$f does not keep its backups by the shared rule"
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
