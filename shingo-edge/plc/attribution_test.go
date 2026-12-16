package plc

import (
	"testing"

	"shingo/protocol/testutil"
)

// The poll stamps a counted tick with the identity the engine decides
// (EventEmitter.AttributeTick) before the write, so the counted read, and the
// reading row the count writes from it, carry it.

// attributingEmitter answers every AttributeTick with id.
type attributingEmitter struct {
	deltaRecorder
	id TickIdentity
}

func (a *attributingEmitter) AttributeTick(processID, pointStyleID int64) TickIdentity { return a.id }

// TestPoll_TheCountedReadCarriesTheAttributedIdentity: the stroke is counted
// under the PLC's part and the attributed style, not the reporting point's.
func TestPoll_TheCountedReadCarriesTheAttributedIdentity(t *testing.T) {
	t.Parallel()
	em := &attributingEmitter{}
	r := newTickRigEmitting(t, em)
	other, err := r.db.CreateStyle("STYLE-B", "", r.proc)
	testutil.MustNoErr(t, err, "style")
	em.id = TickIdentity{StyleID: other, CATID: "1002", Kind: TickTarget}
	r.pass(4)
	reads := em.counted()
	if len(reads) != 1 || reads[0].ID.StyleID != other || reads[0].ID.CATID != "1002" {
		t.Errorf("counted reads = %+v, want one under style %d on 1002", reads, other)
	}
}
