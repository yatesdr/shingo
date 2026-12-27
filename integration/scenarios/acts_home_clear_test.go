//go:build docker

package scenarios

// A home's clear that Core has committed and not finished when it stops: what
// the station and a second press are told once Core is back on its database.
// Both sides real, as in acts_seat_test.go; the fleet outlives Core, as a
// plant's does.

import (
	"fmt"
	"runtime"
	"slices"
	"testing"
	"time"

	"shingo/integration/harness"
	"shingo/protocol"

	coreengine "shingocore/engine"
	corebins "shingocore/store/bins"
	coreorders "shingocore/store/orders"
	coreharness "shingocore/testharness"

	"shingoedge/store/stationlog"
)

// homeClearRig is a dedicated loader's home with a full on it and a partial of
// its part on the loader's first buffer spot, the second free, and the loader's
// screen, whose BIN OFF HOME says the full was used up.
type homeClearRig struct {
	*ksrCell
	home int64 // the home's process node on the station
}

func newHomeClearRig(t *testing.T) *homeClearRig {
	t.Helper()
	r := &homeClearRig{ksrCell: newKsrCell(t, ksrOpts{role: protocol.ClaimRoleConsume, mode: protocol.SwapModeSequential,
		plain: true, bareSpot: true, nodeList: true, mirror: true, counted: true, home: true, buffers: 2})}
	db := r.core.eng.DB()
	spot, err := db.GetNodeByName("KSR-BUF-1")
	mustNil(t, err, "the buffer spot")
	partial := &corebins.Bin{BinTypeID: r.typeA.ID, Label: "ACTS-PARTIAL", NodeID: &spot.ID, Status: "available"}
	mustNil(t, db.CreateBin(partial), "the partial")
	mustNil(t, db.SetBinManifest(partial.ID, `{"items":[]}`, ksrPartA, 15), "its parts")
	mustNil(t, db.ConfirmBinManifest(partial.ID, ""), "its parts confirmed")

	all, err := r.core.eng.LoaderService().List()
	mustNil(t, err, "the loader")
	proc, err := r.edge.DB.CreateProcess("ACTS-OPS", "the loader's screen", "", "", false)
	mustNil(t, err, "the loader's process")
	_, err = r.edge.Engine.StationService().CreateLoaderBoard(fmt.Sprintf("loader:%d", all[0].ID), proc)
	mustNil(t, err, "the loader's screen")
	home, err := r.edge.DB.GetProcessNodeByCoreNodeName(ksrHomeA)
	mustNil(t, err, "the home on the screen")
	r.home = home.ID
	mustNil(t, r.edge.Heartbeat(), "the heartbeat, which names the station's log to Core")
	r.settle()
	r.bus.PushBins()
	r.settle()
	return r
}

func (r *homeClearRig) binOffHome() error {
	_, err := r.edge.Engine.ClearLoaderHome(r.home, drawnAt(r.edge.Engine, r.home))
	return err
}

// issued is what the clears at Core made, each clear's own order first.
func (r *homeClearRig) issued() []*coreorders.Order {
	r.t.Helper()
	rows, err := r.core.eng.DB().Query(`SELECT o.id FROM orders o LEFT JOIN orders p ON p.id = o.parent_order_id
		WHERE o.edge_uuid LIKE $1 OR p.edge_uuid LIKE $1 ORDER BY o.id`, coreorders.ClearUUIDPrefix+"%")
	mustNil(r.t, err, "the clear's orders")
	defer rows.Close()
	var out []*coreorders.Order
	for rows.Next() {
		var id int64
		mustNil(r.t, rows.Scan(&id), "the clear's orders")
		out = append(out, r.mustOrder(id))
	}
	mustNil(r.t, rows.Err(), "the clear's orders")
	return out
}

// coreStopsAtTheCommit carries the press to a Core that stops as soon as the
// clear is committed: the goroutine that does it goes no further than Core's
// first word of it.
func (r *homeClearRig) coreStopsAtTheCommit() {
	r.t.Helper()
	stops := func() {
		if len(r.issued()) > 0 {
			runtime.Goexit()
		}
	}
	old := r.core.eng
	old.EventBus().Subscribe(func(coreengine.Event) { stops() })
	old.SetBinChangedFunc(func(int64) { stops() })
	r.rowsArrive() // the row that Core is heard again is applied before Core does the clear
	read := make(chan struct{})
	go func() {
		defer close(read)
		r.bus.PumpEdgeOutbox()
	}()
	<-read
	for start := time.Now(); len(r.issued()) == 0; time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > 30*time.Second {
			r.t.Fatal("fixture: Core has not begun the clear")
		}
	}
	old.Stop()
}

// coreStarts starts Core again on its database and its fleet.
func (r *homeClearRig) coreStarts() {
	r.t.Helper()
	db := r.core.eng.DB()
	r.core = startCoreOn(r.t, db, r.core.sim)
	r.side = coreharness.NewCore(r.t, r.core.eng, r.sideOpts...)
	r.bus = harness.NewBus(r.t, r.edgeSide(),
		harness.CoreSide{CoreStore: db, CoreIngestor: r.side.Ingestor})
	harness.StartBinsFeed(r.t, r.bus, r.side.Data, r.edge)
	r.core.eng.Dispatcher().SweepLaneWaiters() // a plant's Core does, each minute: a clear cut short goes on
	r.settle()
}

// TestScenario_Acts_AHomeClearCoreHadCommittedWhenItStopped: Core stops between
// the commit of a home's clear and the rest of it, a person presses again, and
// Core starts. The clear was taken, and that is what the station hears: the
// home's tile says nothing of a press that waits or is refused, the second as
// little as the first, and the clear's two moves are on the station.
// cost: about 10 s: its own Core, Edge and databases, and a restart of Core: the press is one's and the commit the other's.
func TestScenario_Acts_AHomeClearCoreHadCommittedWhenItStopped(t *testing.T) {
	t.Parallel()
	r := newHomeClearRig(t)
	r.giveUp("BIN OFF HOME", r.binOffHome, nil)
	_, err := stationlog.Append(r.edge.DB.DB, stationlog.KindCoreHeard, stationlog.Link{At: stationlog.Stamp(time.Now())})
	mustNil(t, err, "the station's word on its link")
	r.coreStopsAtTheCommit()
	r.again("BIN OFF HOME", r.binOffHome)
	r.coreStarts()
	r.tick()

	if said := r.edge.Engine.LocalNodeBins().Presses[ksrHomeA]; said != nil {
		t.Errorf("the home's tile says %+v of a clear Core had taken, want nothing", *said)
	}
	var here, moves []string
	for _, o := range r.issued() {
		if o.ParentOrderID != nil {
			moves = append(moves, o.EdgeUUID)
		}
		if _, err := r.edge.DB.GetOrderByUUID(o.EdgeUUID); err == nil {
			here = append(here, o.EdgeUUID)
		}
	}
	if len(moves) != 2 || slices.ContainsFunc(moves, func(m string) bool { return !slices.Contains(here, m) }) {
		t.Errorf("the clear has the moves %v at Core, and the station holds %v of the clear and its moves: want two moves, both "+
			"on the station", moves, here)
	}
}
