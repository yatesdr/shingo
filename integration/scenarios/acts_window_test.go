//go:build docker

package scenarios

// The presses a person makes at a loader's window while the station is cut off,
// and the robot that comes for the bin: what Core does of them, and when a
// robot may be sent, once the link is back. Both sides real, as in
// acts_seat_test.go.

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"shingoedge/store/stationlog"
)

// actsWindow is a window whose station's log reaches Core, with the bin its
// door works on it.
type actsWindow struct{ *lsoRig }

func newActsWindow(t *testing.T, door lsoDoor) *actsWindow {
	t.Helper()
	door.counted = true
	r := &actsWindow{newLsoRig(t, door, nil)}
	mustNil(t, r.edge.Heartbeat(), "the heartbeat, which names the station's log to Core")
	r.settle()
	return r
}

func (r *actsWindow) loads(n int64) error {
	return r.edge.Engine.LoadBin(r.window, drawnAt(r.edge.Engine, r.window), ksrPartA, &n, nil)
}

func (r *actsWindow) presses() error { return r.door.tap(r.edge.Engine, r.window) }

// link writes the station's word on its link, as of at.
func (r *actsWindow) link(kind stationlog.Kind, at time.Time) {
	r.t.Helper()
	_, err := stationlog.Append(r.edge.DB.DB, kind, stationlog.Link{At: stationlog.Stamp(at)})
	mustNil(r.t, err, "the station's word on its link")
}

// robots counts the orders a robot was sent on for a bin on the window.
func (r *actsWindow) robots() (n int) {
	r.t.Helper()
	mustNil(r.t, r.core.eng.DB().QueryRow(`SELECT count(*) FROM orders WHERE source_node = $1 AND vendor_order_id <> ''`,
		lsoWindow).Scan(&n), "the robots sent to the window")
	return n
}

// wantStands fails unless the bin is on the window, holding n, and no robot was
// sent for it.
func (r *actsWindow) wantStands(when string, n int, why string) {
	r.t.Helper()
	b, err := r.core.eng.DB().GetBin(r.bin.ID)
	mustNil(r.t, err, "the bin")
	if sent := r.robots(); sent != 0 || r.binAt(b.Label) != lsoWindow || b.UOPRemaining != n {
		r.t.Errorf("%s: %d robot(s) sent for the bin, want none, and the bin on the window with %d: %s; %s", when, sent, n,
			why, r.stands())
	}
}

// TestScenario_Acts_ALoadBehindAClearThatWaits: the station is cut off for an
// hour. A person CLEARs the bin at an unloader's window, puts parts in it again
// and LOADs it. With the link back Core does both, in the order they were
// pressed, and the empty's trip out, which the CLEAR makes and the LOAD ends,
// sends no robot between them.
// cost: about 9 s: its own Core, Edge and databases: the presses wait on one side and the robot is the other's.
func TestScenario_Acts_ALoadBehindAClearThatWaits(t *testing.T) {
	t.Parallel()
	r := newActsWindow(t, lsoClear)
	mark := r.ppMark()
	r.link(stationlog.KindCoreNotHeard, time.Now().Add(-time.Hour))
	r.giveUp("the CLEAR", r.presses, nil)
	r.giveUp("the LOAD of 35 behind it", func() error { return r.loads(35) }, nil)
	r.link(stationlog.KindCoreHeard, time.Now())
	// The scanner passes as soon as a bin has changed, so a trip a robot may
	// have between the two presses is taken there.
	eng, data := r.core.eng, r.side.Data
	eng.SetBinChangedFunc(func(binID int64) {
		data.BinsChanged(binID)
		eng.EmitBinRowChanged(binID)
		eng.RunFulfillmentScan()
	})
	r.rowsArrive() // the row that Core is heard again is applied before Core does either press
	r.coreDoesIt()
	r.quiet()
	want := "clear_for_reuse 40>0, set_for_production 0>35, manifest_confirmed 35>35"
	if got := r.wroteSince(r.bin.ID, mark); got != want {
		t.Errorf("Core wrote %q of the bin, want %q: the CLEAR and then the LOAD", got, want)
	}
	r.wantStands("the link back", 35, "it was filled again before a robot could have it")
}

// TestScenario_Acts_ARefilledBinIsNotTakenAsAnEmpty: a CLEAR has made the empty's
// trip out, which waits for a free place. A person fills the bin again and
// LOADs it, and Core cannot write the LOAD, however often it tries. A place
// comes free. No robot takes the bin, which Core still has for an empty, until
// a person has pressed again.
//
// Core tries a press again at most once a minute: the rig moves that minute
// (triesAgain).
// cost: about 10 s: its own Core, Edge and databases: the parts are known on one side and the robot is the other's.
func TestScenario_Acts_ARefilledBinIsNotTakenAsAnEmpty(t *testing.T) {
	t.Parallel()
	r := newActsWindow(t, lsoClear)
	db := r.core.eng.DB()
	for i := 2; i <= 6; i++ {
		r.standAt(fmt.Sprintf("%s-%d", ksrDest, i))
	}
	r.tap("the CLEAR", r.presses)
	r.quiet()
	if trips := r.trips(); len(trips) != 1 || r.robots() != 0 {
		t.Fatalf("fixture: want one trip waiting for a place, and no robot; %s", r.stands())
	}
	for _, q := range []string{
		`CREATE FUNCTION acts_no_load() RETURNS trigger LANGUAGE plpgsql AS
			$$ BEGIN RAISE EXCEPTION 'the rig refuses the row' USING ERRCODE = 'check_violation'; END $$`,
		`CREATE TRIGGER acts_no_load BEFORE INSERT ON bin_uop_ledger FOR EACH ROW
			WHEN (NEW.op = 'set_for_production') EXECUTE FUNCTION acts_no_load()`} {
		_, err := db.Exec(q)
		mustNil(t, err, "Core cannot write a LOAD")
	}
	r.giveUp("the LOAD of 35", func() error { return r.loads(35) }, nil)
	r.link(stationlog.KindCoreHeard, time.Now())
	r.rowsArrive() // the row that Core is heard again is applied before Core tries the LOAD
	r.triesAgain()
	_, err := db.Exec(`DROP TRIGGER acts_no_load ON bin_uop_ledger`)
	mustNil(t, err, "Core can write a LOAD again")

	free, err := db.GetNodeByName(ksrOutStg)
	mustNil(t, err, "a place elsewhere")
	r.moveByHand(r.binsAt(ksrDest + "-6")[0], free.ID, "a bin off the empties' place")
	r.quiet()
	r.wantStands("a place is free", 0, "it holds the parts of a LOAD Core could not write")
	if t.Failed() {
		return // the bin has left: there is none to LOAD again
	}
	r.tap("the LOAD pressed again", func() error { return r.loads(35) })
	r.quiet()
	r.wantStands("after the second LOAD", 35, "it is a full, and an unloader sends out empties")
}

// triesAgain carries the messages, the station's heartbeats with them, a minute
// apart by Core's record of its last try, until the LOAD waits for Core no more.
func (r *actsWindow) triesAgain() {
	r.t.Helper()
	for i := 0; i < 100; i++ {
		if said := r.edge.Engine.LocalNodeBins().Presses[lsoWindow]; said == nil || !strings.Contains(said.Text, "waiting for Core") {
			r.t.Logf("the window's tile says %+v", said)
			return
		}
		_, err := r.core.eng.DB().Exec(`UPDATE station_acts SET tried_at = tried_at - interval '1 minute' WHERE closed_at IS NULL`)
		mustNil(r.t, err, "the minute between two tries")
		mustNil(r.t, r.edge.Heartbeat(), "the heartbeat")
		r.settle()
	}
	r.t.Fatalf("Core has not said what became of the LOAD: the tile says %+v", r.edge.Engine.LocalNodeBins().Presses[lsoWindow])
}

// TestScenario_Acts_ASecondPushIsTheFirst: with the station cut off a person
// pushes the bin the window holds, and pushes it again. One order takes it.
// cost: about 9 s: its own Core, Edge and databases: a press is kept on one side and its trip is the other's.
func TestScenario_Acts_ASecondPushIsTheFirst(t *testing.T) {
	t.Parallel()
	r := newActsWindow(t, lsoLoad)
	r.holdLoaded()
	r.tap("the LOAD", r.presses)
	push := func() error { return r.edge.Engine.PushBin(r.window, drawnAt(r.edge.Engine, r.window)) }
	r.giveUp("the PUSH", push, nil)
	r.again("PUSH", push)
	r.link(stationlog.KindCoreHeard, time.Now())
	r.rowsArrive() // the row that Core is heard again is applied before Core does either
	r.coreDoesIt()
	r.quiet()
	r.wantOne(ksrMktA+"-", 40)
}
