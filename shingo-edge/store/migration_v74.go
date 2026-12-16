package store

import (
	"database/sql"
	"errors"
	"strings"

	"shingo/protocol/migrate"
)

// Migration 74: the record-count fence's seat columns go. A count Core
// states at a log station names its row, and the Edge applies it there
// (CS41); one naming none is written as stated, so nothing reads or writes
// adj_bin_id, adj_bin_epoch or adj_as_of_seq, the carrier, generation and
// AsOfSeq of the last fenced count a seat took. It rebuilds
// process_node_runtime_states without them as v73 does (rebuildRuntime):
// every row and the AUTOINCREMENT sequence kept, the stored text this file's.
// Its down step (v74Down) puts the three back at their defaults: what they
// held is gone, as the drop intends.
// PIN: TestV74_TheFencesColumnsGoAndEverySeatKeepsItsRow
// PIN: TestV74_TheDownStepPutsTheColumnsBack, TestV74_ARunAfterAColumnCameBackDropsItAgain

// v74Columns are the seat columns v74 drops.
var v74Columns = []runtimeColumn{
	{"adj_bin_id", "adj_bin_id INTEGER"},
	{"adj_bin_epoch", "adj_bin_epoch INTEGER NOT NULL DEFAULT 0"},
	{"adj_as_of_seq", "adj_as_of_seq INTEGER NOT NULL DEFAULT 0"},
}

// v74RuntimeColumns is every column of process_node_runtime_states v74
// leaves, in v74RuntimeDDL's order: the rows are copied by these names.
var v74RuntimeColumns = []string{
	"id", "process_node_id", "active_claim_id", "active_bin_id", "active_bin_epoch",
	"last_bin_id", "last_bin_epoch",
	"lineside_payload_code", "lineside_payload_known", "lineside_source", "lineside_at",
	"remaining_uop_cached", "pending_uop_delta", "active_order_id", "staged_order_id",
	"active_pull", "updated_at", "keep_staged_resumed_at", "pending_uop_payload",
	"placed_seq", "hold_stopped", "reorder_hold", "reorder_hold_at", "reorder_hold_note",
	"reorder_go_at", "told_seq",
}

// v74FenceDDL is the text v73RuntimeDDL declares the three columns by, their
// comment with them; v74RuntimeDDL is v73's without it.
const v74FenceDDL = `    -- adj_bin_id / adj_bin_epoch / adj_as_of_seq are the carrier, generation
    -- and AsOfSeq of the last fenced count this slot took (the record-count
    -- fence). A count for the same carrier and generation taken earlier in
    -- the station's stream, delivered later, is refused.
    adj_bin_id         INTEGER,
    adj_bin_epoch      INTEGER NOT NULL DEFAULT 0,
    adj_as_of_seq      INTEGER NOT NULL DEFAULT 0,
`

// v74RuntimeDDL is process_node_runtime_states as v74 leaves it.
var v74RuntimeDDL = strings.Replace(v73RuntimeDDL, v74FenceDDL, "", 1)

func v74Up(tx *sql.Tx) error {
	if v74RuntimeDDL == v73RuntimeDDL {
		return errors.New("v74: v73's text of process_node_runtime_states no longer declares the fence's columns " +
			"as v74FenceDDL has them; nothing was changed")
	}
	has, err := runtimeHasAny(tx, v74Columns)
	if err != nil || !has {
		return err
	}
	return rebuildRuntime(tx, v74RuntimeDDL, v74RuntimeColumns, v74Columns)
}

// v74Verify is false while any of the three columns is there: a release
// before this one that opens the file may make them again
// (TestRetiredChainReleaseRunsOnThisSchema), and v74 then runs again.
func v74Verify(q migrate.Querier) bool {
	has, err := runtimeHasAny(q, v74Columns)
	return err == nil && !has
}

// v74Down puts the three columns back at their defaults.
func v74Down(tx *sql.Tx) error {
	return addRuntimeColumns(tx, v74Columns)
}
