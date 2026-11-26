# rollback-slot.sh — sourced by install-core.sh and install-edge.sh; not run on
# its own. The rollback slot and the way back it prints: one way for both sides.
#
# THE WAY BACK: stop the service, `migrate down N` with the new build for every
# version this install's migrations added, newest first, then the saved binary
# back, then start. Both sides refuse to start on a database newer than their
# build, so the down steps come first, and they run with the new build because
# only it carries the down steps for its own migrations.
#
# THE ROLLBACK SLOT: $SLOT_DIR/<bin>.previous and its record,
# $SLOT_DIR/<bin>.previous.info. The way back is a fact about the binary in that
# slot (which release it is, and the database version it was serving), not about
# this run, so it is written once, when the slot is filled (slot_fill), and read
# by print_rollback on every run after.
#   - The live binary is this build (sha256 equal), a rerun: the slot and its
#     record are left as they are. Copying the live binary into the slot here on
#     every run is what lost the release a second run replaced: the slot became
#     the new build, the recipe went v185 -> v185 with no down step, and its mv
#     put the new build back (closing step 5f's log, 2026-11-21).
#   - Another build: the live binary goes into the slot (copied to a temp name,
#     then renamed, so a failed copy leaves the old slot and record as they
#     were), and its record is written beside it the same way: db_version (this
#     run's DB_FROM, which migrate check read before anything stopped), version
#     (its -version line), saved_at, sha256. A failed snapshot writes no record;
#     a failed record is a WARNING, like a failed snapshot, and print_rollback
#     then says the version is not recorded.
#   - A fresh install (no live binary) writes neither.
# The new binary is kept as <bin>.next (slot_keep_next): the down steps run with
# it, before the mv, because the mv overwrites $SLOT_DIR/<bin>.
#
# The caller sets, before the first call:
#   SLOT_BIN         the binary's name: shingocore, shingoedge
#   SLOT_UNIT        its systemd unit: shingo-core, shingo-edge
#   SLOT_WHO         its name in a sentence: Core, the Edge
#   DB_FROM, DB_TO   migrate check's versions (both empty when it did not run)
#   BUILD_SHA        the sha256 of the binary this run built
# and may set:
#   SLOT_DOWN_FLOOR  the newest migration with no down step (0, none, unless
#                    set): the down steps stop above it. The Edge's is v60,
#                    which deleted columns, and a delete has no undo; every one
#                    of Core's has its down step.
#   SLOT_FLOOR_NOTE  printed when the way back crosses the floor
# SLOT_DIR is /opt/shingo unless set (scripts/check-install-rollback.sh sets a
# scratch one). The config the down step reads is /etc/shingo/<bin>.yaml.

SLOT_DIR="${SLOT_DIR:-/opt/shingo}"
SLOT_DOWN_FLOOR="${SLOT_DOWN_FLOOR:-0}"
SLOT_FLOOR_NOTE="${SLOT_FLOOR_NOTE:-}"

# slot_fill fills the rollback slot from the live binary, before the new one
# replaces it (THE ROLLBACK SLOT, above).
slot_fill() {
    local live="$SLOT_DIR/$SLOT_BIN" prev="$SLOT_DIR/$SLOT_BIN.previous" live_sha live_version
    [ -f "$live" ] || return 0
    live_sha=$(sha256sum "$live" 2>/dev/null | cut -d' ' -f1 || true)
    if [ -n "$live_sha" ] && [ "$live_sha" = "$BUILD_SHA" ]; then
        echo "==> The live binary is this build (sha256 ${live_sha:0:16}): $prev and its record are kept as they are"
        return 0
    fi
    live_version=$("$live" -version 2>/dev/null | head -1 || true)
    if cp -p "$live" "$prev.tmp" && mv -f "$prev.tmp" "$prev"; then
        echo "==> Saved previous binary to $prev (${live_version:-its version unknown})"
        if { echo "db_version=$DB_FROM"
             echo "version=$live_version"
             echo "saved_at=$(date -u +%Y-%m-%dT%H:%M:%SZ)"
             echo "sha256=$live_sha"
           } > "$prev.info.tmp" \
            && mv -f "$prev.info.tmp" "$prev.info"; then
            echo "    and its record, $prev.info: it was serving the database at v${DB_FROM:-?}"
        else
            rm -f "$prev.info.tmp" "$prev.info"
            echo "    WARNING: failed to write $prev.info; the rollback will not know the database version it needs"
        fi
    else
        rm -f "$prev.tmp"
        echo "    WARNING: failed to snapshot previous binary; install will continue"
    fi
}

# slot_keep_next keeps the binary just installed as <bin>.next. A hard link, not
# a copy: it costs no space, so it cannot fail on a full disk between the stop
# and the start (the next install's mv replaces the name, and the link keeps
# this binary). The copy is only the fallback, and failing both is a warning,
# not an exit: the rollback then needs this release rebuilt.
slot_keep_next() {
    local bin="$SLOT_DIR/$SLOT_BIN"
    if ln -f "$bin" "$bin.next" 2>/dev/null || cp -p "$bin" "$bin.next"; then
        echo "==> Kept the new binary as $bin.next (its migrate down is the rollback)"
    else
        echo "    WARNING: could not keep $bin.next; a rollback's down step needs this release's"
        echo "             binary (install-${SLOT_UNIT#shingo-}.sh --tag of this release rebuilds it, but also starts it)"
    fi
}

# print_rollback prints the way back to the build in the rollback slot. It reads
# the slot's record and where the database stands, not what this run did: a
# rerun of the same build leaves the slot holding the release it replaced, and
# the way back is still that release's. The database stands at this run's DB_TO
# once the service has started on the new build (its argument: yes), else where
# migrate check found it (DB_FROM). The down steps go from there to the version
# the record says the slot's build was serving, newest first and never down to
# SLOT_DOWN_FLOOR (a way back across it prints SLOT_FLOOR_NOTE), then the mv,
# the start, and last the record's removal, so a record never outlives its
# binary. A slot with no record, or with a record whose sha256 is not the
# slot's (saved by an older installer, or a write that failed), gets the recipe
# from this run's versions and a line saying the version it needs is not
# recorded. It runs at the end of a good install, and
# from the EXIT trap when the install fails after the binary swap, which is when
# the operator needs it most.
rollback_down_note() {
    echo "   Run the down step(s) before the mv: they are in $SLOT_BIN.next only. If $SLOT_WHO stopped before it"
    echo "   finished migrating, \`$SLOT_BIN.next migrate -config /etc/shingo/$SLOT_BIN.yaml check\` says where the"
    echo "   database stands; a down step for a version it has not reached refuses and changes nothing."
}
rollback_downs() { # rollback_downs FROM TO: the down steps from FROM down to TO+1, above the floor
    local v=$1
    if [ "$2" -lt "$SLOT_DOWN_FLOOR" ] && [ "$v" -gt "$2" ] && [ -n "$SLOT_FLOOR_NOTE" ]; then
        echo "   $SLOT_FLOOR_NOTE"
    fi
    while [ "$v" -gt "$2" ] && [ "$v" -gt "$SLOT_DOWN_FLOOR" ]; do
        echo "   sudo -u shingo $SLOT_DIR/$SLOT_BIN.next migrate -config /etc/shingo/$SLOT_BIN.yaml down $v"
        v=$((v - 1))
    done
}
print_rollback() {
    local started="$1" cur="$DB_FROM" info="$SLOT_DIR/$SLOT_BIN.previous.info" prev="$SLOT_DIR/$SLOT_BIN.previous"
    local rec_db="" rec_ver="" rec_at="" rec_sha="" prev_sha=""
    if [ ! -f "$prev" ]; then
        echo " Rollback: there is no $prev to go back to."
        return
    fi
    if [ "$DB_FROM" = "0" ]; then
        echo " Rollback: this run created the database (born at v${DB_TO}); the previous build has none to return to."
        return
    fi
    [ "$started" = yes ] && cur="$DB_TO"
    if [ -f "$info" ]; then
        rec_db=$(sed -n 's/^db_version=//p' "$info" | head -1)
        rec_ver=$(sed -n 's/^version=//p' "$info" | head -1)
        rec_at=$(sed -n 's/^saved_at=//p' "$info" | head -1)
        rec_sha=$(sed -n 's/^sha256=//p' "$info" | head -1)
        prev_sha=$(sha256sum "$prev" 2>/dev/null | cut -d' ' -f1 || true)
    fi
    if [[ "$rec_db" =~ ^[0-9]+$ ]] && [[ "$cur" =~ ^[0-9]+$ ]] && [ -n "$rec_sha" ] && [ "$rec_sha" = "$prev_sha" ]; then
        echo " Rollback to ${rec_ver:-the build in $prev} (saved ${rec_at:-at an unknown time}; it was serving the database at v${rec_db}, which stands at v${cur}):"
        if [ "$cur" -gt "$rec_db" ] && [ "$cur" -gt "$SLOT_DOWN_FLOOR" ]; then rollback_down_note; fi
        echo "   sudo systemctl stop $SLOT_UNIT"
        rollback_downs "$cur" "$rec_db"
    else
        if [ "$started" = yes ] && [ -n "$DB_FROM" ] && [ "$DB_TO" -gt "$DB_FROM" ]; then
            echo " Rollback (this run takes the database from v${DB_FROM} to v${DB_TO}):"
        else
            echo " Rollback (the database was not migrated by this run):"
        fi
        echo "   The database version $prev needs is not recorded (no record beside it, or one"
        echo "   that is not its own): the down steps below are this run's only. Check that release's schema first."
        if [ "$started" = yes ] && [ -n "$DB_FROM" ] && [ "$DB_TO" -gt "$DB_FROM" ]; then
            rollback_down_note
        fi
        echo "   sudo systemctl stop $SLOT_UNIT"
        if [ "$started" = yes ] && [ -n "$DB_FROM" ]; then
            rollback_downs "$DB_TO" "$DB_FROM"
        fi
    fi
    echo "   sudo mv $prev $SLOT_DIR/$SLOT_BIN"
    echo "   sudo systemctl start $SLOT_UNIT"
    echo "   sudo rm -f $info"
}
