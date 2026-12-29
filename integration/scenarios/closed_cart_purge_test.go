//go:build docker

package scenarios

import (
	"testing"
	"time"

	"shingo/protocol"

	coreorders "shingocore/store/orders"

	"shingoedge/domain"
	"shingoedge/logship"
	"shingoedge/store/catalog"
	"shingoedge/store/processes"
)

// TestScenario_SeatRepair_ACartClosedLongerThanBothPurgesKeepStaysClosed: a produce
// RELEASE closes cart a at its seat, 3 parts on it, and no robot comes for longer than
// the station and Core keep their logs. Both purges run, and no row of either log says
// that a is closed. The seat repair the station then asks still sends no landing: the 6
// parts made since the RELEASE are held, and with the next one they go on cart b when it
// lands. A landing of a would have put them on a, whose count is shipped.
func TestScenario_SeatRepair_ACartClosedLongerThanBothPurgesKeepStaysClosed(t *testing.T) {
	t.Parallel()
	r := newSwapRig(t, "edge.closed-long", protocol.ClaimRoleProduce)
	mustNil(t, r.edgeDB.UpsertPayloadCatalog(&catalog.CatalogEntry{ID: 1, Name: "PART-A", Code: "PART-A", UOPCapacity: 100}),
		"the part's pack, the most a seat holds between carts")
	r.land(r.a)
	r.bus.PumpAll()
	r.read(103, "3 parts on cart a")
	left, err := processes.LeaveSeat(r.edgeDB.DB, r.seat, processes.Leave{BinID: &r.a, Close: true, By: "the RELEASE"})
	if err != nil || !left {
		t.Fatalf("the RELEASE closed nothing (%v)", err)
	}
	mustNil(t, processes.SetRuntimeLinesidePayload(r.edgeDB.DB, r.seat, "", false, string(domain.CarrierDeparted)),
		"the RELEASE's departure, which lets the seat hold what is made between carts")
	r.read(105, "2 parts before the robot")
	r.shipAll()
	mustNil(t, r.edge.Heartbeat(), "the heartbeat")
	r.bus.PumpAll()

	_, err = r.ship.Purge(time.Now().Add(logship.Keep + time.Hour))
	mustNil(t, err, "the station's purge")
	_, err = r.coreDB.Exec(`UPDATE station_log SET applied_at = now() - interval '91 days'`)
	mustNil(t, err, "Core's rows, 91 days old")
	_, err = r.coreDB.PurgeOldStationLog(90, time.Now())
	mustNil(t, err, "Core's purge")
	const says = `SELECT count(*) FROM station_log WHERE kind = 'release'`
	var atEdge, atCore int
	mustNil(t, r.edgeDB.QueryRow(says).Scan(&atEdge), "the station's RELEASE rows")
	mustNil(t, r.coreDB.QueryRow(says).Scan(&atCore), "Core's RELEASE rows")
	if atEdge+atCore != 0 {
		t.Errorf("%d RELEASE rows left at the station and %d at Core, want none: a seat's closed cart needs no row", atEdge, atCore)
	}

	// saw is the seat as its ask names it to Core.
	saw := func() (saw protocol.SeatSaw) {
		t.Helper()
		rt, err := r.edgeDB.GetProcessNodeRuntime(r.seat)
		mustNil(t, err, "the seat")
		if saw.PlacedSeq = rt.PlacedSeq; rt.ActiveBinID != nil {
			saw.BinID = *rt.ActiveBinID
		}
		if rt.ClosedBinID != nil {
			saw.ClosedBinID = *rt.ClosedBinID
		}
		return saw
	}
	node, err := r.edgeDB.GetProcessNode(r.seat)
	mustNil(t, err, "the seat's node")
	asked := saw()
	said, err := r.bins.Reseat(r.station, node.CoreNodeName, &asked)
	mustNil(t, err, "the seat repair")
	sent := 0
	r.bus.RewriteCoreToEdge(func(raw []byte) []byte { sent++; return raw })
	r.bus.PumpAll()
	if now := saw(); sent != 0 || !said.Landed || said.BinID != r.a || now.BinID != 0 || now.ClosedBinID != r.a {
		t.Errorf("the seat repair (%+v) sent the station %d landings and the seat holds bin %d open and %d closed, want "+
			"none sent, none open and %d closed", said, sent, now.BinID, now.ClosedBinID, r.a)
	}
	r.read(109, "4 parts more")
	r.lift(r.a)
	const next = "the-next-cart"
	order := &coreorders.Order{EdgeUUID: next, StationUID: r.station, OrderType: protocol.OrderTypeRetrieve,
		Status: protocol.StatusInTransit, DeliveryNode: node.CoreNodeName}
	mustNil(t, r.coreDB.CreateOrder(order), "the next cart's order at Core")
	_, err = r.edgeDB.CreateOrder(next, protocol.OrderTypeRetrieve, &r.seat, true, 1, node.CoreNodeName, "", "", protocol.Height{}, false,
		"PART-A", "", "")
	mustNil(t, err, "the next cart's order at the station")
	_, err = r.bins.ApplyMultiBinArrival(order.ID, []coreorders.BinArrivalInstruction{{BinID: r.b, ToNodeID: r.seatID}})
	mustNil(t, err, "the next cart lands")
	r.bus.PumpAll()
	r.read(110, "a part on cart b")
	r.shipAll()
	if got, want := r.books(), (swapBooks{CoreA: 3, CoreB: 7, EdgeCart: r.b, EdgeCount: 7}); got != want {
		t.Errorf("after the next cart landed the books are %+v, want %+v: the parts made since the RELEASE are the next "+
			"cart's", got, want)
	}
}
