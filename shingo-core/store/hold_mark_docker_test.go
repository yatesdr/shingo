//go:build docker

package store_test

import (
	"database/sql"
	"errors"
	"testing"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/reservations"
)

// TestQualityHold_TheMarkIsWrittenWhereTheBinStands: an order's birth marks its
// bin held or released only while the bin stands on the node the mark names, by
// its own name or as PARENT.CHILD. Anywhere else, and for a bin that stands
// nowhere, it writes nothing and says so, and a hold with no one to attribute it
// to is refused. A release leaves who held the bin and since when on its row.
func TestQualityHold_TheMarkIsWrittenWhereTheBinStands(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)
	group, slot := &nodes.Node{Name: "QM-GROUP", Enabled: true}, &nodes.Node{Name: "QM-SLOT", Enabled: true}
	for _, n := range []*nodes.Node{group, slot} {
		testutil.MustNoErr(t, db.CreateNode(n), "node "+n.Name)
	}
	testutil.MustNoErr(t, db.SetNodeParent(slot.ID, group.ID), "slot under group")
	bin := testdb.CreateBinAtNode(t, db, sd.Payload.Code, slot.ID, "QM-BIN")

	for _, step := range []struct {
		name    string
		m       store.HoldMark
		nowhere bool // the bin is on a robot: no node
		refused error
		held    bool
		by      string
	}{
		{"held at a node it is not on", store.HoldMark{At: "QM-GROUP", By: "op-1"}, false, reservations.ErrNotTheNamedBin, false, ""},
		{"held on a robot", store.HoldMark{At: "QM-SLOT", By: "op-1"}, true, reservations.ErrNotTheNamedBin, false, ""},
		{"held where it stands", store.HoldMark{At: "QM-SLOT", By: "op-1"}, false, nil, true, "op-1"},
		{"released at a node it is not on", store.HoldMark{At: "QM-OTHER", Release: true}, false, reservations.ErrNotTheNamedBin, true, "op-1"},
		{"released where it stands", store.HoldMark{At: "QM-GROUP.QM-SLOT", Release: true}, false, nil, false, "op-1"},
	} {
		var at any = slot.ID
		if step.nowhere {
			at = nil
		}
		_, err := db.Exec(`UPDATE bins SET node_id = $2 WHERE id = $1`, bin.ID, at)
		testutil.MustNoErr(t, err, step.name)
		step.m.Bin = bin.ID
		tx, err := db.Begin()
		testutil.MustNoErr(t, err, step.name)
		if err := store.MarkHoldTx(tx, step.m); !errors.Is(err, step.refused) {
			t.Errorf("%s: %v, want %v", step.name, err, step.refused)
		}
		testutil.MustNoErr(t, tx.Commit(), step.name)
		var held bool
		var by string
		var when sql.NullTime
		testutil.MustNoErr(t, db.QueryRow(`SELECT quality_hold, hold_by, hold_at FROM bins WHERE id=$1`, bin.ID).
			Scan(&held, &by, &when), step.name)
		if held != step.held || by != step.by || when.Valid != (step.by != "") {
			t.Errorf("%s: hold {%t %q, stamped %t}, want {%t %q, %t}", step.name, held, by, when.Valid, step.held, step.by, step.by != "")
		}
	}

	tx, err := db.Begin()
	testutil.MustNoErr(t, err, "tx")
	defer func() { _ = tx.Rollback() }()
	if err := store.MarkHoldTx(tx, store.HoldMark{Bin: bin.ID, At: "QM-SLOT"}); err == nil {
		t.Error("a hold by nobody was written")
	}
}
