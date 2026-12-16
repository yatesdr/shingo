// ledger_items_one_colour_test.go — the strip: red is the wrong-part item's,
// the PLC on a part the active style does not run with parts counted on it.
package engine

import (
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
)

func TestPinStrip_TheWrongPartItemIsRed(t *testing.T) {
	t.Parallel()
	eng, pid, a, _, _ := holdRig(t, "1007")
	strokeAt(eng, pid, a, 3)
	if got := ledgerLines(t, eng.db); len(got) != 1 || got[0].plc != protocol.PLCPartUnplaced || got[0].qty != 3 {
		t.Fatalf("draws no cart took = %+v, want the cell's held draw of the strokes on 1007", got)
	}
	// The three strokes in the record, as the poll writes them.
	rp, err := eng.db.CreateReportingPoint("plc", "MES_Cell.Prod_Counter_01", a)
	testutil.MustNoErr(t, err, "the cell's counting point")
	recordRead(t, eng.db, rp, 3, 3, readStamp{RecordedAt: time.Now().UTC(), ProcessID: pid, StyleID: a, CATID: "1007"})
	kinds := healthKinds(t, eng, pid)
	if it, ok := kinds[catidKindWrongPart]; !ok || it.Severity != CatidHealthRed {
		t.Errorf("the wrong-part item %+v (present %t), want red: the PLC is on a part the active style does not run, with parts counted", it, ok)
	}
}
