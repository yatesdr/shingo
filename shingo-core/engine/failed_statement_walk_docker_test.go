//go:build docker

package engine

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/dispatch"
	"shingocore/internal/testdb"
	"shingocore/service"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// passWalk is one plan whose pass TestPass_AFailedStatementChangesNoOutcome fails,
// a statement at a time: in how many parts, the plant it runs in, its order, or its
// pair, and what the order waits for in a pass with no fault, "" for one that is sent.
// asked is the station's message for it, which TestDoor_AFailedStatementEndsNoNewOrder
// fails as Core takes it in; nil where the door has none.
type passWalk struct {
	parts int
	plant func(t *testing.T, db *store.DB)
	order func(t *testing.T, eng *Engine, db *store.DB, name string) []string
	waits string
	asked func(t *testing.T, eng *Engine, db *store.DB, name string) (send func() []string)
}

// station is the message of one plain order, to be sent to Core.
func station(eng *Engine, req protocol.OrderRequest) (send func() []string) {
	req.Quantity = 1
	return func() []string {
		eng.dispatcher.HandleOrderRequest(&protocol.Envelope{Src: protocol.Address{Role: protocol.RoleEdge, Station: "line-1"}}, &req)
		return []string{req.OrderUUID}
	}
}

// stationMovesFromWK is moveFromWK's move as a station asks for it.
func stationMovesFromWK(to string) func(*testing.T, *Engine, *store.DB, string) func() []string {
	return func(t *testing.T, eng *Engine, db *store.DB, name string) func() []string {
		var bin int64
		testutil.MustNoErr(t, db.QueryRow(`SELECT id FROM bins WHERE label='WK-BIN'`).Scan(&bin), "the bin")
		return station(eng, protocol.OrderRequest{OrderUUID: name, OrderType: protocol.OrderTypeMove, PayloadCode: "PART-A",
			SourceNode: "WK-FROM", DeliveryNode: to, BinID: bin})
	}
}

// swapOfWK is the two-robot swap, which Core knows by its messages alone.
func swapOfWK(t *testing.T, eng *Engine, _ *store.DB, name string) []string {
	pinSwapLegs(&pinRig{t: t, eng: eng}, "PART-A", "LINE1-IN", name+"-supply", name+"-evac",
		[]protocol.ComplexOrderStep{pinPick("WK-FRESH"), {Action: protocol.ActionDropoff, Node: "WK-STAGE", ExclusiveSlot: true},
			pinStationWait("WK-STAGE"), pinPick("WK-STAGE"), pinDrop("LINE1-IN")},
		[]protocol.ComplexOrderStep{pinStationWait("LINE1-IN"), pinPick("LINE1-IN"), pinDrop("WK-OUT-GRP")})
	return []string{name + "-supply", name + "-evac"}
}

// moveFromWK makes a move of the bin on WK-FROM.
func moveFromWK(to string) func(*testing.T, *Engine, *store.DB, string) []string {
	return func(t *testing.T, _ *Engine, db *store.DB, name string) []string {
		var bin int64
		testutil.MustNoErr(t, db.QueryRow(`SELECT id FROM bins WHERE label='WK-BIN'`).Scan(&bin), "the bin")
		testdb.CreateOrder(t, db, func(o *orders.Order) {
			o.EdgeUUID, o.OrderType, o.Status, o.PayloadCode = name, protocol.OrderTypeMove, protocol.StatusPending, "PART-A"
			o.SourceIntent, o.SourceNode, o.DeliveryNode, o.NamedBinID = "local", "WK-FROM", to, &bin
		})
		return []string{name}
	}
}

// binOnWK stands the bin that moveFromWK moves on WK-FROM.
func binOnWK(t *testing.T, db *store.DB) {
	from := &nodes.Node{Name: "WK-FROM", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(from), "the move's source")
	testdb.CreateBinAtNode(t, db, "PART-A", from.ID, "WK-BIN")
}

var passWalks = map[string]passWalk{
	"a retrieve out of a lane": {
		2,
		func(t *testing.T, db *store.DB) {
			_, _, slots := laneGroup(t, db, "WK-SRC", 1, 2)
			testdb.CreateBinAtNode(t, db, "PART-A", slots[0][0].ID, "WK-BIN")
		},
		func(t *testing.T, _ *Engine, db *store.DB, name string) []string {
			testdb.CreateOrder(t, db, func(o *orders.Order) {
				o.EdgeUUID, o.OrderType, o.Status, o.PayloadCode = name, protocol.OrderTypeRetrieve, protocol.StatusPending, "PART-A"
				o.SourceIntent, o.DeliveryNode = "full", "LINE1-IN"
			})
			return []string{name}
		}, "",
		func(_ *testing.T, eng *Engine, _ *store.DB, name string) func() []string {
			return station(eng, protocol.OrderRequest{OrderUUID: name, OrderType: protocol.OrderTypeRetrieve, PayloadCode: "PART-A", DeliveryNode: "LINE1-IN"})
		}},
	"a move into a group": {
		3,
		func(t *testing.T, db *store.DB) {
			laneGroup(t, db, "WK-DST", 1, 2)
			binOnWK(t, db)
		},
		moveFromWK("WK-DST-GRP"), "", stationMovesFromWK("WK-DST-GRP")},
	"a move into a full group": {
		2,
		func(t *testing.T, db *store.DB) {
			_, _, slots := laneGroup(t, db, "WK-DST", 1, 2)
			for i, slot := range slots[0] {
				testdb.CreateBinAtNode(t, db, "PART-A", slot.ID, fmt.Sprintf("WK-FULL%d", i))
			}
			binOnWK(t, db)
		},
		moveFromWK("WK-DST-GRP"), "WK-DST-GRP", stationMovesFromWK("WK-DST-GRP")},
	"a move to a loader's window": {
		2,
		func(t *testing.T, db *store.DB) {
			binOnWK(t, db)
			win := &nodes.Node{Name: "WK-WIN", Enabled: true}
			testutil.MustNoErr(t, db.CreateNode(win), "the window")
			loaders := service.NewLoaderService(db, nil)
			loader, err := loaders.CreateLoader(service.LoaderCreate{Name: "WK-LOADER", Role: string(protocol.ClaimRoleProduce)})
			testutil.MustNoErr(t, err, "the loader")
			testutil.MustNoErr(t, loaders.SetHome(loader, win.ID, "", "", 0), "its window")
		},
		moveFromWK("WK-WIN"), "", stationMovesFromWK("WK-WIN")},
	"a move of a locked bin": {
		1,
		func(t *testing.T, db *store.DB) {
			laneGroup(t, db, "WK-DST", 1, 2)
			binOnWK(t, db)
			_, err := db.Exec(`UPDATE bins SET locked=true, locked_by='test' WHERE label='WK-BIN'`)
			testutil.MustNoErr(t, err, "lock it")
		},
		moveFromWK("WK-DST-GRP"), "WK-BIN is locked", nil}, // its door refuses it
	"a two-robot swap": {
		8,
		func(t *testing.T, db *store.DB) {
			laneGroup(t, db, "WK-OUT", 1, 2)
			for _, name := range []string{"WK-FRESH", "WK-STAGE"} {
				testutil.MustNoErr(t, db.CreateNode(&nodes.Node{Name: name, Enabled: true}), name)
			}
			for _, name := range []string{"WK-FRESH", "LINE1-IN"} {
				n, err := db.GetNodeByDotName(name)
				testutil.MustNoErr(t, err, name)
				testdb.CreateBinAtNode(t, db, "PART-A", n.ID, "ON-"+name)
			}
		},
		swapOfWK, "",
		func(t *testing.T, eng *Engine, db *store.DB, name string) func() []string {
			return func() []string { return swapOfWK(t, eng, db, name) }
		}},
}

// silent is what an order says while it waits for Core's own database.
const silent = "Core's database did not answer. Core tries again by itself."

// leftAt is where the passes left one order, but for its name and its job's: its
// status and ends, what it holds and carries, and what the fleet was sent and not
// told to cancel.
func leftAt(t *testing.T, db *store.DB, back *testdb.MockTrackingBackend, uuid string) string {
	t.Helper()
	o := testdb.RequireOrder(t, db, uuid)
	var held string
	testutil.MustNoErr(t, db.QueryRow(`SELECT
		coalesce((SELECT string_agg(r.resource_kind||' '||r.state||' '||coalesce(n.name,'')||coalesce(b.label,''), ', ' ORDER BY r.resource_kind, r.state, n.name, b.label)
			FROM reservations r LEFT JOIN nodes n ON n.id=r.node_id LEFT JOIN bins b ON b.id=r.bin_id WHERE r.order_id=$1), 'nothing')
		|| '; carries ' || coalesce((SELECT string_agg(ob.bin_id||'@'||ob.pick_step||'-'||ob.drop_step, ',' ORDER BY ob.bin_id, ob.pick_step)
			FROM order_bins ob WHERE ob.order_id=$1), 'nothing')
		|| '; has claimed ' || (SELECT count(*) FROM bins WHERE claimed_by=$1) || ' bin(s), ' || (SELECT count(*) FROM nodes WHERE claimed_by=$1) || ' node(s)'`,
		o.ID).Scan(&held), "what "+uuid+" holds")
	sent := " nothing"
	for _, req := range back.CreateRequests() {
		if req.ExternalID == uuid && !slices.Contains(back.CancelRequests(), req.OrderID) {
			sent = strings.TrimSuffix(sent, " nothing") + fmt.Sprintf(" [complete=%t", req.Complete)
			for _, b := range req.Blocks {
				sent += " " + b.Location + "/" + b.BinTask
			}
			for _, tail := range back.ReleaseCalls() {
				if tail.VendorOrderID == req.OrderID {
					sent += fmt.Sprintf("; then complete=%t", tail.Complete)
					for _, b := range tail.Blocks {
						sent += " " + b.Location + "/" + b.BinTask
					}
				}
			}
			sent += "]"
		}
	}
	return fmt.Sprintf("%s, %s to %s, %d wait(s) passed; holds %s; sent%s", o.Status, o.SourceNode, o.DeliveryNode, o.WaitIndex, held, sent)
}

// TestPass_AFailedStatementChangesNoOutcome: whichever one statement of a pass
// fails, once, one healthy pass after it, the lanes' own sweep and the robot's
// report leave every order where a pass with no fault does: not ended, sent by the
// same road to the same place, holding the same; and an order that the fault stopped
// says so. A write that fails after the fleet has taken the job is no exception: Core
// cancels that job and asks again. Two in a row are one
// (TestPass_AnAskNobodyCanCloseWaitsForAPerson).
//
// cost: some 420 statements fail in turn, each on orders of its own; the parts keep
// it to the time of about 40 of them.
func TestPass_AFailedStatementChangesNoOutcome(t *testing.T) {
	t.Parallel()
	for name, walk := range passWalks {
		for part := range walk.parts {
			t.Run(fmt.Sprintf("%s, part %d", name, part+1), func(t *testing.T) {
				t.Parallel()
				walkStatements(t, walk, part+1, walk.parts, false)
			})
		}
	}
}

// TestDoor_AFailedStatementEndsNoNewOrder: whichever one statement fails while Core
// takes a station's order in, the order is taken and ends where one with no fault
// does, or it was not written and the station is told that Core failed. It is never
// refused, or ended, for something that is not there.
//
// cost: some 180 statements fail in turn, each on orders of its own.
func TestDoor_AFailedStatementEndsNoNewOrder(t *testing.T) {
	t.Parallel()
	for name, walk := range passWalks {
		if walk.asked != nil {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				walkStatements(t, walk, 1, 1, true)
			})
		}
	}
}

// refusedAsFault drops from uuids each order that Core did not write, which its
// station must have been told is Core's own failure.
func refusedAsFault(t *testing.T, db *store.DB, uuids []string) (written []string) {
	t.Helper()
	for _, uuid := range uuids {
		if _, err := db.GetOrderByUUID(uuid); err == nil {
			written = append(written, uuid)
			continue
		}
		var said string
		if err := db.QueryRow(`SELECT convert_from(payload,'UTF8') FROM outbox WHERE msg_type=$1 AND convert_from(payload,'UTF8') LIKE '%"order_uuid":"'||$2||'"%'
			ORDER BY id DESC LIMIT 1`, protocol.TypeOrderError, uuid).Scan(&said); err != nil || !strings.Contains(said, `"internal_error"`) {
			_, said, _ = strings.Cut(said, `"p":`)
			t.Errorf("%s was not written, and its station is told %s (%v); want Core's own failure", uuid, said, err)
		}
	}
	return written
}

// walkStatements fails every step'th statement of walk's pass, or of its door's
// taking its message in, from the first'th on.
func walkStatements(t *testing.T, walk passWalk, first, step int, door bool) {
	db, counter := testdb.OpenCounted(t)
	testdb.SetupTestData(t, db)
	walk.plant(t, db)
	back := testdb.NewTrackingBackend()
	eng := newTestEngine(t, db, back)
	born := false // a door does not ask for its order while it is being made
	eng.fulfillment.Door(func() { eng.fulfillment.HoldWhile(func() bool { return !born }) })
	run := func(n int) (failed, left, says string) {
		born = false
		name, uuids := fmt.Sprintf("wk-%d", n), []string(nil)
		if door {
			send := walk.asked(t, eng, db, name)
			failed = testdb.FailNth(counter, n, func() { uuids = send() })
			asked := len(uuids)
			if uuids = refusedAsFault(t, db, uuids); len(uuids) < asked {
				left = "refused"
			}
			born = true
		} else {
			uuids = walk.order(t, eng, db, name)
			born = true
			failed = testdb.FailNth(counter, n, func() { eng.fulfillment.RunOnce() })
		}
		for _, uuid := range uuids {
			if o := testdb.RequireOrder(t, db, uuid); protocol.IsAcquiring(o.Status) {
				says += o.QueueReason
			}
		}
		eng.fulfillment.RunOnce()
		eng.dispatcher.SweepLaneWaiters()
		for _, uuid := range uuids {
			if o := testdb.RequireOrder(t, db, uuid); o.Status == protocol.StatusDispatched {
				testutil.MustNoErr(t, eng.dispatcher.Lifecycle().MarkInTransit(o, "", "fleet", protocol.OrderUpdate{}), "its robot reports")
			}
			left += "\n      " + leftAt(t, db, back, uuid)
		}
		for _, sql := range []string{`DELETE FROM reservations`, `UPDATE bins SET claimed_by=NULL`,
			`UPDATE nodes SET claimed_by=NULL`, `UPDATE orders SET status='cancelled', asked_vendor_order_id=''`} {
			_, err := db.Exec(sql)
			testutil.MustNoErr(t, err, "put the plant back: "+sql)
		}
		return failed, left, says
	}
	_, want, _ := run(0)
	if strings.Contains(want, "sent nothing") != (walk.waits != "") {
		t.Fatalf("fixture: where a pass with no fault leaves the orders:%s", want)
	}
	for n := first; ; n += step {
		failed, left, says := run(n)
		if failed == "" {
			return
		}
		if left != want && !strings.HasPrefix(left, "refused") {
			t.Errorf("statement %d failed, a healthy pass came after it, and the orders are%s\n   where a pass with no fault leaves them%s\n   %.200s",
				n, left, want, failed)
		}
		if says = strings.ReplaceAll(says, silent, ""); says != "" && (walk.waits == "" || !strings.Contains(says, walk.waits)) {
			t.Errorf("statement %d failed, and after its pass the orders wait for %q; want %q\n   %.200s", n, says, silent, failed)
		}
	}
}

// TestPass_AnAskNobodyCanCloseWaitsForAPerson: the fleet took the job, and neither
// that nor the end of the ask could be written. Core cancelled the job, and what the
// ask says is all that is left of it, so no pass asks again: the order keeps its ask
// and what it holds until a person ends it.
func TestPass_AnAskNobodyCanCloseWaitsForAPerson(t *testing.T) {
	t.Parallel()
	testdb.ExpectAskLeftOpen(t, "the write that closes it is what fails")
	walk := passWalks["a retrieve out of a lane"]
	db, counter := testdb.OpenCounted(t)
	testdb.SetupTestData(t, db)
	walk.plant(t, db)
	back := testdb.NewTrackingBackend()
	eng := newTestEngine(t, db, back)
	born := false
	eng.fulfillment.Door(func() { eng.fulfillment.HoldWhile(func() bool { return !born }) })
	walk.order(t, eng, db, "wk-ask")
	born = true
	failed := 0
	counter.FailWhen(func(sql string) bool {
		answer := strings.Contains(sql, "vendor_state='CREATED'") || strings.Contains(sql, "SET asked_vendor_order_id=''")
		if answer {
			failed++
		}
		return answer
	})
	eng.fulfillment.RunOnce()
	counter.FailWhen(nil)
	for range 2 {
		eng.fulfillment.RunOnce()
		eng.dispatcher.SweepLaneWaiters()
	}
	o := testdb.RequireOrder(t, db, "wk-ask")
	if asked, cancelled := len(back.CreateRequests()), len(back.CancelRequests()); failed < 2 || !o.AskOpen() || asked != 1 || cancelled != 1 {
		t.Fatalf("%d write(s) failed, and after two healthy passes it is %s, its ask open %t, %d job(s) asked for and %d cancelled; "+
			"want its ask open, and one job, cancelled", failed, o.Status, o.AskOpen(), asked, cancelled)
	}
	if left := leftAt(t, db, back, "wk-ask"); !strings.Contains(left, "has claimed 1 bin(s)") {
		t.Errorf("it waits for a person and has let go of its bin: %s", left)
	}
	eng.dispatcher.Lifecycle().CancelOrder(o, "", "a person ends it", dispatch.CancelCause{Code: protocol.TermOperatorCancelled, Actor: "test"})
	if left := leftAt(t, db, back, "wk-ask"); !strings.HasPrefix(left, "cancelled") || !strings.Contains(left, "holds nothing") {
		t.Errorf("a person ended it, and it is %s", left)
	}
}
