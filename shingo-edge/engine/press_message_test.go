package engine

// press_message_test.go: one press is one message. What a press does to a bin and
// the order that bin is then owed go to Core together: sent as two, the second
// can fail where the first did not, and the bin stands changed with nothing
// coming for it. A press that makes two orders sends one message for each.
//
// The table is every door of the station's pages that reaches the engine, and
// exactly what a press of it puts on the wire. The doors that only write the
// station's own settings are pressed, route by route, by the door walk
// (cmd/shingoedge), whose fixtures say what each leaves in the outbox.
// PIN: TestDoorWalk_EveryWriteToAStationViewIsAnnounced

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/internal/askbridge"
	"shingoedge/orders"
	"shingoedge/release"
	"shingoedge/store/processes"
	"shingoedge/uop"
)

// What a message is about, by its label (askbridge.Label).
const (
	aboutOrder  = "order"  // makes, ends or releases an order
	aboutBin    = "bin"    // changes what Core holds of a bin
	aboutAct    = "act"    // ends and starts work of more than one order at Core
	aboutRecord = "record" // tells Core what happened here; nothing moves on it
)

var pressMessages = map[string]string{
	protocol.TypeOrderRequest:           aboutOrder,
	protocol.TypeComplexOrderRequest:    aboutOrder,
	protocol.TypeOrderCancel:            aboutOrder,
	protocol.TypeOrderRelease:           aboutOrder,
	"ask " + protocol.AskBinPush:        aboutOrder,
	"ask " + protocol.AskLoaderRetrieve: aboutOrder,
	"ask " + protocol.AskSpareKeep:      aboutOrder,
	protocol.TypeOrderIngest:            aboutBin,
	"ask " + protocol.AskBinLoad:        aboutBin,
	"ask " + protocol.AskBinClear:       aboutBin,
	"ask " + protocol.AskBinCount:       aboutBin,
	"ask " + protocol.AskClearHome:      aboutBin,
	"ask " + protocol.AskQualityHold:    aboutBin,
	"ask " + protocol.AskChangeoverAct:  aboutAct,
	"ask " + protocol.AskPartCreate:     aboutRecord,
	protocol.TypeOrderReceipt:           aboutRecord,
	protocol.SubjectDemandOrigin:        aboutRecord,
	protocol.SubjectSupplyRefusal:       aboutRecord,
	protocol.SubjectLinesideBucketLevel: aboutRecord,
}

// Why a press sends more than one message.
const (
	oneForEachOrder = "one for each order"
	anEpisode       = "the order, and the record of the demand it serves"
	aReceipt        = "the tap, and the receipt of the bin it is made on, whose order it ends"
)

// Why a press sends a bin's change and an order apart.
const (
	asTwo = "the full is booked at the press, though its robot may be held a while yet; both messages must arrive, in this order"
	// PIN: TestLanding_RePushesOnlyItsOwnLoader
	nextBin = "the order is for the window's next bin, not the one cleared: a lost ask is made again when that one's trip lands"
)

// pressRow is one door in one state, and what the press sends, in order.
type pressRow struct {
	door, name string // the verb the page calls, and the state
	prep       func(t *testing.T) (*Engine, func() error)
	sends      []string
	why        string // more than one message: why
	apart      string // a bin's change and an order as two messages: why
}

func pressRows() []pressRow {
	const S, D = protocol.StatusStaged, protocol.StatusDispatched
	const request, complexRequest = protocol.TypeOrderRequest, protocol.TypeComplexOrderRequest
	const cancel, letGo, ingest = protocol.TypeOrderCancel, protocol.TypeOrderRelease, protocol.TypeOrderIngest
	const receipt, episode, refusal = protocol.TypeOrderReceipt, protocol.SubjectDemandOrigin, protocol.SubjectSupplyRefusal
	ask := func(kind string) string { return "ask " + kind }
	atRelease := func(build func(h *relHarness), act func(h *relHarness) error) func(t *testing.T) (*Engine, func() error) {
		return func(t *testing.T) (*Engine, func() error) {
			h := newRelHarness(t)
			build(h)
			return h.eng, func() error { return act(h) }
		}
	}
	atWindow := func(part string, press func(e *Engine, id int64) error) func(t *testing.T) (*Engine, func() error) {
		return func(t *testing.T) (*Engine, func() error) {
			eng, core, nodeID := tapWindow(t, "PM-W1")
			core.set("PM-W1", true, part)
			return eng, func() error { return press(eng, nodeID) }
		}
	}
	atLine := func(role protocol.ClaimRole, mode protocol.SwapMode, before func(w *buttonWorld), press func(e *Engine, w *buttonWorld) error) func(t *testing.T) (*Engine, func() error) {
		return func(t *testing.T) (*Engine, func() error) {
			w := newButtonWorld(t, role, mode)
			before(w)
			return w.eng, func() error { return press(w.eng, w) }
		}
	}
	atLoader := func(role protocol.ClaimRole, press func(e *Engine, id int64) error) func(t *testing.T) (*Engine, func() error) {
		return func(t *testing.T) (*Engine, func() error) {
			db := testEngineDB(t)
			eng := testEngine(t, db)
			answerLoaderAsks(t, eng)
			nodeID := seedCapManualSwap(t, db, "PM-PROC", "PM-L1", role, []string{"PART-L"}, 0, false)
			seedCoreLoader(t, eng, sharedLoaderInfo("PM-L1", string(role), "operator", "PART-L", 0, 0))
			return eng, func() error { return press(eng, nodeID) }
		}
	}
	atCard := func(before, press func(f *loaderFixture) error) func(t *testing.T) (*Engine, func() error) {
		return func(t *testing.T) (*Engine, func() error) {
			f := seedLoaderCard(t)
			f.call(t, "PART-A")
			testutil.MustNoErr(t, before(f), "fixture")
			return f.eng, func() error { return press(f) }
		}
	}
	refuse := func(f *loaderFixture) error { return f.eng.RefuseSupply(f.nodeID, "PART-A", "op") }
	atSendBack := func(sent bool, press func(c sbCell) error) func(t *testing.T) (*Engine, func() error) {
		return func(t *testing.T) (*Engine, func() error) {
			c := seedSendBackPress(t, testEngineDB(t))
			if sent {
				_, err := c.eng.SendBack(c.press, drawn(c.eng, c.outside))
				testutil.MustNoErr(t, err, "SEND BACK")
			}
			return c.eng, func() error { return press(c) }
		}
	}
	inChangeover := func(press func(f cancelFx) error) func(t *testing.T) (*Engine, func() error) {
		return func(t *testing.T) (*Engine, func() error) {
			f := openCancelFx(t, false)
			return f.eng, func() error { return press(f) }
		}
	}
	atManager := func(press func(m *orders.Manager) error) func(t *testing.T) (*Engine, func() error) {
		return func(t *testing.T) (*Engine, func() error) {
			eng := newCoverageEngine(t)
			return eng, func() error { return press(eng.orderMgr) }
		}
	}
	nothing := func(*buttonWorld) {}
	asked := func(w *buttonWorld) { w.request() }
	const oneRobot, twoRobot = protocol.SwapModeSingleRobot, protocol.SwapModeTwoRobot
	const produce, consume = protocol.ClaimRoleProduce, protocol.ClaimRoleConsume

	return []pressRow{
		// a loader's window: the tap and the bin's trip out are Core's one act
		{door: "LoadBin", prep: atWindow("", func(e *Engine, id int64) error {
			return e.LoadBin(id, drawn(e, id), "PART-W", declaredUOP(5), scManifest)
		}),
			sends: []string{ask(protocol.AskBinLoad)}},
		{door: "LoadBin", name: "on an empty nobody received", prep: atDeliveredWindow(true, func(e *Engine, id int64) error {
			return e.LoadBin(id, drawn(e, id), "PART-W", declaredUOP(5), scManifest)
		}), sends: []string{receipt, ask(protocol.AskBinLoad)}, why: aReceipt},
		{door: "ClearBin", prep: atWindow("PART-W", func(e *Engine, id int64) error { return e.ClearBin(id, drawn(e, id), "", false, nil) }),
			sends: []string{ask(protocol.AskBinClear)}},
		{door: "ClearBin", name: "of a full nobody received", prep: atDeliveredWindow(false, func(e *Engine, id int64) error {
			return e.ClearBin(id, drawn(e, id), "", false, nil)
		}), sends: []string{receipt, ask(protocol.AskBinClear)}, why: aReceipt},
		{door: "ClearBin", name: "at a loader that asks for its own empties", prep: func(t *testing.T) (*Engine, func() error) {
			eng, nodeID := aLoadersWindow(t, windowKinds[0], "PART-W")
			return eng, func() error { return eng.ClearBin(nodeID, drawn(eng, nodeID), "", false, nil) }
		}, sends: []string{ask(protocol.AskBinClear), ask(protocol.AskLoaderRetrieve)}, why: "the tap, and the window's next bin", apart: nextBin},
		{door: "PushBin", name: "at an unloader with a window free", prep: func(t *testing.T) (*Engine, func() error) {
			f := newSynthUGFixture(t, "PM", true)
			f.core.set(f.nCore, true, "")
			return f.eng, func() error { return f.eng.PushBin(f.n, drawn(f.eng, f.n)) }
		}, sends: []string{ask(protocol.AskBinPush), ask(protocol.AskLoaderRetrieve)}, why: "the bin's trip out, and the free window's next bin"},
		{door: "PushBin", prep: atWindow("", func(e *Engine, id int64) error { return e.PushBin(id, drawn(e, id)) }),
			sends: []string{ask(protocol.AskBinPush)}},
		{door: "RequestEmptyBin", name: "at a loader's window", prep: atLoader(produce, func(e *Engine, id int64) error { _, err := e.RequestEmptyBin(id, "PART-L", nil); return err }),
			sends: []string{episode, ask(protocol.AskLoaderRetrieve)}, why: anEpisode},
		{door: "RequestFullBin", prep: atLoader(consume, func(e *Engine, id int64) error { _, err := e.RequestFullBin(id, "PART-L", nil); return err }),
			sends: []string{episode, ask(protocol.AskLoaderRetrieve)}, why: anEpisode},
		{door: "CreateRetrieveForAPI", name: "two, at a loader's window", prep: atLoader(produce, func(e *Engine, _ int64) error {
			_, err := e.CreateRetrieveForAPI(APIRetrieveRequest{RetrieveEmpty: true, Quantity: 1, DeliveryNode: "PM-L1", PayloadCode: "PART-L", Count: 2})
			return err
		}), sends: []string{ask(protocol.AskLoaderRetrieve)}},
		{door: "CreateRetrieveForAPI", name: "two, anywhere else", prep: atLoader(produce, func(e *Engine, _ int64) error {
			_, err := e.CreateRetrieveForAPI(APIRetrieveRequest{Quantity: 1, DeliveryNode: "PM-ELSEWHERE", PayloadCode: "PART-L", Count: 2})
			return err
		}), sends: []string{request, request}, why: oneForEachOrder},
		{door: "RecordBinCount", prep: countedSeat, sends: []string{ask(protocol.AskBinCount)}},
		{door: "ClearLoaderHome", prep: fullHome, sends: []string{ask(protocol.AskClearHome)}},
		{door: "RefuseSupply", prep: atCard(func(*loaderFixture) error { return nil }, refuse), sends: []string{refusal}},
		{door: "UndoSupplyRefusal", prep: atCard(refuse, func(f *loaderFixture) error { return f.eng.UndoSupplyRefusal(f.nodeID, "PART-A") }), sends: []string{refusal}},
		{door: "AckSupplyRefusal", prep: atCard(refuse, func(f *loaderFixture) error {
			return f.eng.AckSupplyRefusal(f.nodeID, f.core, "PART-A", protocol.SupplyRefusalChoiceWait)
		}), sends: []string{refusal}},

		// a line: its request, and calling it off
		{door: "RequestNodeMaterial", name: "a 1-Robot Swap", prep: atLine(consume, oneRobot, nothing, pressRequest),
			sends: []string{episode, complexRequest}, why: anEpisode},
		{door: "RequestNodeMaterial", name: "a 2-Robot Swap", prep: atLine(consume, twoRobot, nothing, pressRequest),
			sends: []string{episode, complexRequest, complexRequest}, why: anEpisode + ", " + oneForEachOrder},
		{door: "RequestProduceSwap", name: "a 1-Robot Swap", prep: atLine(produce, oneRobot, nothing, pressRequest),
			sends: []string{episode, complexRequest}, why: anEpisode},
		{door: "RequestProduceSwap", name: "a 2-Robot Swap", prep: atLine(produce, twoRobot, nothing, pressRequest),
			sends: []string{episode, complexRequest, complexRequest}, why: anEpisode + ", " + oneForEachOrder},
		{door: "RequestEmptyBin", name: "at a bare line", prep: atLine(produce, oneRobot, func(w *buttonWorld) { w.bare(ksLine) },
			func(e *Engine, w *buttonWorld) error { _, err := e.RequestEmptyBin(w.node, "", nil); return err }),
			sends: []string{episode, complexRequest}, why: anEpisode},
		{door: "CancelRequest", name: "a 1-Robot Swap", prep: atLine(produce, oneRobot, asked, pressCancelRequest), sends: []string{cancel}},
		{door: "CancelRequest", name: "a 2-Robot Swap", prep: atLine(produce, twoRobot, asked, pressCancelRequest),
			sends: []string{cancel, cancel}, why: oneForEachOrder},
		{door: "CancelOrderByPerson", prep: atLine(produce, oneRobot, asked, func(e *Engine, w *buttonWorld) error {
			return e.orderMgr.CancelOrderByPerson(w.lastOrder(), "op")
		}), sends: []string{cancel}},
		{door: "SendBack", prep: atSendBack(false, func(c sbCell) error { _, err := c.eng.SendBack(c.press, drawn(c.eng, c.outside)); return err }),
			sends: []string{request, request}, why: oneForEachOrder + ": the bin away, and the empty in its place"},
		{door: "CancelSendBack", prep: atSendBack(true, func(c sbCell) error { _, err := c.eng.CancelSendBack(c.press); return err }),
			sends: []string{cancel, cancel}, why: oneForEachOrder},
		{door: "RestartKeeper", prep: func(t *testing.T) (*Engine, func() error) {
			eng, _, nodeID := keeperCell(t)
			endedRefill(t, eng, endByPerson)
			return eng, func() error { return eng.RestartKeeper(nodeID, domain.KeeperKeepStaged) }
		}, sends: []string{ask(protocol.AskSpareKeep)}},

		// RELEASE: a line's bin goes with the count the release carries, and a
		// full with its paperwork apart
		{door: "ReleaseOrderWithLineside", name: "a consume line's bin", prep: atRelease(pairAt(pairSpec{mode: twoRobot, role: consume}, "evac", S, "supply", D), orderClick("evac", dispPartial(5))),
			sends: []string{letGo}},
		{door: "ReleaseOrderWithLineside", name: "a full", prep: atRelease(pairAt(pairSpec{mode: twoRobot}, "evac", S, "supply", D), orderClick("evac", dispEmpty)),
			sends: []string{ingest, letGo}, why: "the full's count and its robot", apart: asTwo},
		{door: "ReleaseStagedOrders", name: "a consume pair", prep: atRelease(pairAt(pairSpec{mode: twoRobot, role: consume}, "evac", S, "supply", S), pairClick(dispPartial(0))),
			sends: []string{letGo, letGo}, why: oneForEachOrder},
		{door: "ReleaseStagedOrders", name: "a full and its empty", prep: atRelease(pairAt(pairSpec{mode: twoRobot}, "evac", S, "supply", S), pairClick(dispEmpty)),
			sends: []string{ingest, letGo, letGo}, why: "the full's count, and " + oneForEachOrder, apart: asTwo},
		{door: "ReleaseChangeoverWaitFor", prep: atRelease(coAt(coSpec{mode: twoRobot}, "evac", S, "supply", S), tileClick(release.PurposeReady, dispNone)),
			sends: []string{ingest, letGo, letGo}, why: "the full's count, and " + oneForEachOrder, apart: asTwo},
		{door: "ReleaseNodeWithRemainingUOP", prep: atRelease(func(h *relHarness) { h.seedNode(pairSpec{mode: oneRobot, role: consume}) }, materialTap(5)),
			sends: []string{request}},

		// containment: the hold and its release ride the bin's move
		{door: "SendBinToQualityHold", prep: atHold(func(e *Engine, node int64) error {
			_, err := e.SendBinToQualityHold(node, drawn(e, node), "station-3")
			return err
		}), sends: []string{request}},
		{door: "ReleaseFromContainment", prep: atHold(func(e *Engine, _ int64) error {
			_, err := e.ReleaseFromContainment("CONT-1", drawnHeld(e, 42), "quality")
			return err
		}), sends: []string{request}},
		{door: "RecallContainedPayload", name: "one bin", prep: atHold(func(e *Engine, _ int64) error {
			_, _, err := e.RecallContainedPayload("PART-HOLD", "quality")
			return err
		}), sends: []string{request}},
		{door: "ClearBinQualityHold", prep: atHold(func(e *Engine, _ int64) error { return e.ClearBinQualityHold(drawnHeld(e, 42), "quality") }), sends: []string{ask(protocol.AskQualityHold)}},

		// a changeover: Core's one act on the old orders, then the new style's
		{door: "StartChangeover", prep: func(t *testing.T) (*Engine, func() error) {
			db := testEngineDB(t)
			processID, _, _, to, _, _ := seedChangeoverScenario(t, db)
			eng := testEngineWithOrderBridge(t, db)
			return eng, func() error { _, err := eng.StartChangeover(processID, to, "test", "", true); return err }
		}, sends: []string{ask(protocol.AskChangeoverAct), episode, complexRequest, complexRequest}, why: "the act, the new style's demand, and " + oneForEachOrder},
		{door: "CancelChangeover", prep: inChangeover(func(f cancelFx) error { return f.eng.CancelChangeover(f.processID, true) }),
			sends: []string{ask(protocol.AskChangeoverAct), episode}, why: "the act, and the end of the demand it served"},
		{door: "SetProcessActiveStyle", name: "the style it is changing to", prep: inChangeover(func(f cancelFx) error { return f.eng.SetProcessActiveStyle(f.processID, &f.co.ToStyleID) }),
			sends: []string{ask(protocol.AskChangeoverAct), episode}, why: "the act, and the end of the demand it served"},
		{door: "SwitchNodeToTarget", prep: inChangeover(func(f cancelFx) error {
			node, err := f.db.GetProcessNodeByCoreNodeName("CO-NODE")
			if err != nil {
				return err
			}
			return f.eng.SwitchNodeToTarget(f.processID, node.ID)
		})},
		{door: "CompleteProcessProductionCutover", prep: func(t *testing.T) (*Engine, func() error) {
			eng := testEngine(t, testEngineDB(t))
			processID, _, _, _ := openGreenChangeover(t, eng, "")
			return eng, func() error { return eng.CompleteProcessProductionCutover(processID) }
		}},
		{door: "ReplanChangeoverNode", name: "a 1-Robot Swap", prep: failedChangeoverLeg, sends: []string{complexRequest}},

		// the Orders page's forms, and an admin's
		{door: "CreateMoveOrder", prep: atManager(func(m *orders.Manager) error {
			_, err := m.CreateMoveOrder(nil, 1, "PM-FROM", "PM-TO", false, orders.NoDemand())
			return err
		}), sends: []string{request}},
		{door: "CreateComplexOrder", prep: atManager(func(m *orders.Manager) error {
			_, err := m.CreateComplexOrder(nil, 1, "PM-TO", "", []protocol.ComplexOrderStep{
				{Action: protocol.ActionPickup, Node: "PM-FROM"}, {Action: protocol.ActionDropoff, Node: "PM-TO"}}, orders.NoDemand())
			return err
		}), sends: []string{complexRequest}},
		{door: "QueueIngestManifest", prep: atManager(func(m *orders.Manager) error {
			return m.QueueIngestManifest("PART-I", "PM-BIN", 0, 0, "PM-FROM", 5, nil, "2026-01-02T03:04:05Z")
		}), sends: []string{ingest}},
		{door: "ConfirmDelivery", prep: atLine(produce, oneRobot, func(w *buttonWorld) {
			w.request()
			w.setStatus(w.lastOrder(), protocol.StatusDelivered)
		}, func(e *Engine, w *buttonWorld) error { return e.orderMgr.ConfirmDelivery(w.lastOrder(), 0) }), sends: []string{receipt}},
		{door: "AdminClearLinesideBucket", prep: func(t *testing.T) (*Engine, func() error) {
			db, eng, _, bucket := adminPileFixture(t, "PM-PILE", 12)
			eng.SetInventoryDeltaSink(uop.New(db, "stn-test", db, db))
			return eng, func() error { return eng.AdminClearLinesideBucket(bucket) }
		}, sends: []string{protocol.SubjectLinesideBucketLevel}},
		{door: "CreatePart", prep: newPart, sends: []string{ask(protocol.AskPartCreate)}},
	}
}

func pressRequest(_ *Engine, w *buttonWorld) error { w.request(); return nil }

func pressCancelRequest(e *Engine, w *buttonWorld) error {
	_, err := e.CancelRequest(w.node)
	return err
}

// atDeliveredWindow is a stage 2's window whose bin stands under an order that is
// delivered and not received: an empty's or a full's.
func atDeliveredWindow(empty bool, press func(e *Engine, id int64) error) func(t *testing.T) (*Engine, func() error) {
	return func(t *testing.T) (*Engine, func() error) {
		eng, core, nodeID := tapWindow(t, "PM-W1")
		part := "PART-W"
		if empty {
			part = ""
		}
		core.set("PM-W1", true, part)
		id, err := eng.db.CreateOrder("pm-brought", orders.TypeRetrieve, &nodeID, empty, 1, "PM-W1", "", "MARKET", protocol.Height{}, false, part, "", "")
		testutil.MustNoErr(t, err, "the order that brought the bin")
		testutil.MustNoErr(t, eng.db.UpdateOrderStatus(id, string(protocol.StatusDelivered)), "delivered")
		return eng, func() error { return press(eng, nodeID) }
	}
}

// countedSeat is RECORD COUNT at an unloader's window.
func countedSeat(t *testing.T) (*Engine, func() error) {
	db := testEngineDB(t)
	nodeID, claimID := seedManualSwapClaim(t, db, "PM-COUNT", protocol.ClaimRoleConsume, "PART-RC", "EMPTY-TOTES")
	eng := testEngine(t, db)
	eng.SetInventoryDeltaSink(&fakeDeltaSink{db: db})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "bin_id": 42, "uop_remaining": 200, "delta_epoch": 9})
	}))
	t.Cleanup(srv.Close)
	bridgeCore(t, eng, srv.URL)
	bin := int64(42)
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeWithBinAndEpoch(nodeID, &claimID, &bin, 4, 25), "the seat's bin")
	return eng, func() error { return eng.RecordBinCount(nodeID, drawn(eng, nodeID), 200, "op") }
}

// fullHome is a loader's home with a full on it, cleared.
func fullHome(t *testing.T) (*Engine, func() error) {
	db := testEngineDB(t)
	nodeID := seedHome(t, db, "PM-HOME-PROC", "PM-HOME")
	_, err := db.EnsureProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "runtime")
	bin := int64(41)
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeWithBinAndEpoch(nodeID, nil, &bin, 3, 12), "the home's full")
	srv, _, _, _ := homeClearCore(t, http.StatusOK, protocol.ClearHomeResponse{Status: "ok", Arm: protocol.ClearArmSpot,
		ParentUUID: "core-clear-pm", BinID: 41, DeltaEpoch: 7})
	eng := testEngine(t, db)
	bridgeCore(t, eng, srv.URL)
	return eng, func() error { _, err := eng.ClearLoaderHome(nodeID, drawn(eng, nodeID)); return err }
}

// atHold is a line with a containment route, its bin 42 on the line, on the
// finished-goods outbound and in containment, for the door that takes it there.
func atHold(press func(e *Engine, node int64) error) func(t *testing.T) (*Engine, func() error) {
	return func(t *testing.T) (*Engine, func() error) {
		eng := newCoverageEngine(t)
		stub := &holdStubCore{}
		srv := stub.server()
		t.Cleanup(srv.Close)
		bridgeCore(t, eng, srv.URL)
		nodeID := seedHoldNode(t, eng.db, "PM-LINE")
		line, err := eng.db.GetProcessNode(nodeID)
		testutil.MustNoErr(t, err, "the line")
		for i, name := range []string{"CONT-1", "FG-1"} {
			id, err := eng.db.CreateProcessNode(processes.NodeInput{ProcessID: line.ProcessID, CoreNodeName: name, Code: name, Name: name, Sequence: i + 2, Enabled: true})
			testutil.MustNoErr(t, err, name)
			_, err = eng.db.EnsureProcessNodeRuntime(id)
			testutil.MustNoErr(t, err, name+"'s runtime")
		}
		holdActableBins(t, eng, protocol.NodeBinsRow{Node: "PM-LINE", BinID: 42, PayloadCode: "PART-HOLD", Occupied: true},
			protocol.NodeBinsRow{Node: "FG-1", BinID: 43, PayloadCode: "PART-HOLD", Occupied: true})
		holdActableContainment(t, eng, protocol.ContainmentDestination{Node: "CONT-1", Children: []string{},
			Bins: []protocol.ContainmentBin{{Node: "CONT-1", BinID: 42, PayloadCode: "PART-HOLD"}}})
		return eng, func() error { return press(eng, nodeID) }
	}
}

// failedChangeoverLeg is a changeover's position whose one leg failed, for Retry.
func failedChangeoverLeg(t *testing.T) (*Engine, func() error) {
	db := testEngineDB(t)
	processID, nodeID, _, to := seedPhase3SwapScenarioMode(t, db, protocol.SwapModeSingleRobot)
	eng := testEngine(t, db)
	eng.wireEventHandlers()
	co, _ := startChangeover(t, eng, db, processID, to)
	task, err := db.GetChangeoverNodeTaskByNode(co.ID, nodeID)
	testutil.MustNoErr(t, err, "the position's task")
	leg, err := db.GetOrder(*task.OldMaterialReleaseOrderID)
	testutil.MustNoErr(t, err, "its leg")
	testutil.MustNoErr(t, db.UpdateOrderStatus(leg.ID, string(orders.StatusFailed)), "the leg failed")
	emitOrderFailed(eng, leg.ID, leg.UUID, leg.OrderType, "swap failed")
	return eng, func() error { return eng.ReplanChangeoverNode(processID, nodeID) }
}

// newPart is CREATE PART at a Core that makes it.
func newPart(t *testing.T) (*Engine, func() error) {
	f := newMintFixture(t)
	f.eng.setAskKinds([]string{protocol.AskPartCreate})
	f.eng.setBinTypeFamilies(map[string]string{synNewPart.BinTypeCode: synNewPart.BinTypeCode})
	answerPartAsks(t, f.eng, func(r protocol.PartCreateRequest) *protocol.EdgeAnswer { return newPartAnswer(t, r, 511, false) })
	return f.eng, func() error { _, err := f.eng.CreatePart(f.plant.ProcessID, synNewPart); return err }
}

// pressed is what press puts on eng's wire, in order: each outbox row by its
// label, answered or not, and each direct send but the bins watch, which only
// says what the station looks at. It waits for the work the press hands off.
func pressed(t *testing.T, eng *Engine, press func() error) (labels []string, bodies []json.RawMessage, pressErr error) {
	t.Helper()
	var head int64
	testutil.MustNoErr(t, eng.db.QueryRow(`SELECT COALESCE(MAX(id), 0) FROM outbox`).Scan(&head), "the outbox's head")
	w := &twiceWorld{t: t, db: eng.db, eng: eng}
	w.wireSends()
	pressErr = press()
	if _, ok := eng.loops.seen.(*spawnWatch); ok {
		w.settle()
	}
	rows, err := eng.db.Query(`SELECT msg_type, payload FROM outbox WHERE id > ? ORDER BY id`, head)
	testutil.MustNoErr(t, err, "the outbox")
	defer rows.Close()
	for rows.Next() {
		var typ string
		var payload []byte
		testutil.MustNoErr(t, rows.Scan(&typ, &payload), "an outbox row")
		labels, bodies = append(labels, askbridge.Label(typ, payload)), append(bodies, payload)
	}
	testutil.MustNoErr(t, rows.Err(), "the outbox")
	for _, line := range w.sends() {
		if !strings.HasPrefix(line, "data:"+protocol.SubjectBinsWatch) {
			labels = append(labels, "direct "+line)
		}
	}
	return labels, bodies, pressErr
}

// TestPress_IsOneMessage presses every door and holds what it sends to its row.
// A row may hold more than one message only with a reason (why), and a message
// that changes a bin beside one about an order only with a reason of its own
// (apart): the bin's change and the order it owes belong in one.
// cost: 46 leaves, one a door, each its own station and database: what a press sends is read off its outbox.
func TestPress_IsOneMessage(t *testing.T) {
	t.Parallel()
	for _, r := range pressRows() {
		name := r.door
		if r.name != "" {
			name += "/" + r.name
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			about := map[string]bool{}
			for _, m := range r.sends {
				if pressMessages[m] == "" {
					t.Errorf("pressMessages does not say what %q is about: an order, a bin, an act or a record", m)
				}
				about[pressMessages[m]] = true
			}
			if len(r.sends) > 1 && r.why == "" {
				t.Errorf("a press of %s sends %d messages and its row does not say why", r.door, len(r.sends))
			}
			if apart := about[aboutBin] && about[aboutOrder]; apart != (r.apart != "") {
				t.Errorf("%s sends a bin's change and an order apart: %v, and its row's reason is %q. Put the order in the message that "+
					"changes the bin (BinLoadRequest.CoreSends, OrderRequest.QualityHoldBy), or write the reason", r.door, apart, r.apart)
			}
			eng, press := r.prep(t)
			got, _, err := pressed(t, eng, press)
			testutil.MustNoErr(t, err, "the press")
			if !slices.Equal(got, r.sends) {
				t.Errorf("a press of %s put %q on the wire, want %q. One press is one message: if the new one is about the same bin or "+
					"order, put it in the one there is", r.door, got, r.sends)
			}
		})
	}
}

// pressesNoOne is every other verb the station's pages call on the engine, and
// why no row presses it.
var pressesNoOne = map[string]string{
	// a read, answered here or asked of Core
	"ChangeoverGateStatus": "reads", "CatidHealth": "reads", "CatidHealthSummary": "reads", "PostCutoverFlag": "reads",
	"CheckStyleCATIDPin": "reads", "FlowFingerprint": "reads", "PreviewChangeoverPlan": "reads", "PreviewFlow": "reads",
	"ListStationCounters": "reads", "CountingSlots": "reads", "StationCountables": "reads", "HeldPartials": "asks Core for a list",
	"ReadTag": "reads", "PressOf": "reads", "HeldForPartner": "reads", "AwaitCancel": "waits for Core's answer to a cancel", "Summary": "reads", "ListAnomalies": "reads", "ListDeadLetterOutbox": "reads", "GetOutboxMessage": "reads",
	// the station's own settings, which the door walk presses
	"FlipAutoReorder": "a setting",
	"SaveFlow":        "a setting; one that leaves a kept spot asks Core to clear it (TestKeepStagedSave_LeavingTheSpotAsksCoreToClearIt)",
	"MintStyle":       "a setting", "CreateStationCounter": "a setting",
	"UpdateStationCounter": "a setting", "DeleteStationCounter": "a setting", "SetCountedAtMany": "a setting",
	"EditProcessCounter": "a setting", "AddStyleCATID": "a setting", "StyleCATIDPinSaved": "a setting", "DeleteProcess": "a setting",
	"ConfirmPostCutoverFlag": "a setting", "DismissPostCutoverFlag": "a setting", "ApplyWarLinkConfig": "a setting", "ReconnectKafka": "a setting",
	// a press made of another's
	"SwitchOperatorStationToTarget": "SwitchNodeToTarget at each of the station's positions",
	"SubmitOrder":                   "a status of the station's own: the order was sent when it was made",
	// an admin's own message
	"SendEnvelope":           "the debug page's: the one envelope typed there",
	"RequeueOutbox":          "the diagnostics page's: a message already written, offered again",
	"RequestNodeSync":        "asks Core for the node list",
	"RequestCatalogSync":     "asks Core for the catalog",
	"RequestOrderStatusSync": "asks Core about the live orders",
}

// TestPress_EveryDoorHasARow: every verb the station's pages call on the engine
// is pressed by a row of pressRows or named in pressesNoOne.
func TestPress_EveryDoorHasARow(t *testing.T) {
	t.Parallel()
	named := map[string]string{}
	for verb, why := range pressesNoOne {
		named[verb] = why
	}
	for _, r := range pressRows() {
		if why := pressesNoOne[r.door]; why != "" {
			t.Errorf("%s has a row in pressRows and is in pressesNoOne (%q): keep one", r.door, why)
		}
		named[r.door] = "pressed"
	}
	found := map[string]int{}
	for verb := range pageVerbs(t) {
		found[verb]++
	}
	checkCensus(t, "the verbs the station's pages press (press it in pressRows, with exactly what it sends)", found, named)
}

// pageVerbs is every verb the station's pages (www) can call on the engine, with
// its parameters' names: the methods of EngineOrchestration, of each interface a
// handler asserts the engine to, and those a handler calls on the services that
// write to the outbox themselves.
func pageVerbs(t *testing.T) map[string][]string {
	t.Helper()
	verbs := map[string][]string{}
	services := []string{"OrderManager", "Reconciliation", "CoreSync"}
	files, err := filepath.Glob("../www/*.go")
	testutil.MustNoErr(t, err, "the pages' files")
	fset := token.NewFileSet()
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		testutil.MustNoErr(t, err, "parse "+path)
		service := map[string]bool{} // a variable that holds one of services
		isService := func(e ast.Expr) bool {
			if id, ok := e.(*ast.Ident); ok {
				return service[id.Name]
			}
			call, ok := e.(*ast.CallExpr)
			if !ok {
				return false
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			return ok && slices.Contains(services, sel.Sel.Name)
		}
		page := strings.HasPrefix(filepath.Base(path), "handlers_")
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.TypeSpec:
				if it, ok := x.Type.(*ast.InterfaceType); ok && (page || x.Name.Name == "EngineOrchestration") {
					for _, m := range it.Methods.List {
						if fn, ok := m.Type.(*ast.FuncType); ok {
							verbs[m.Names[0].Name] = paramNames(fn)
						}
					}
				}
			case *ast.AssignStmt:
				if id, ok := x.Lhs[0].(*ast.Ident); ok && isService(x.Rhs[0]) {
					service[id.Name] = true
				}
			case *ast.CallExpr:
				if sel, ok := x.Fun.(*ast.SelectorExpr); ok && isService(sel.X) {
					verbs[sel.Sel.Name] = nil
				}
			}
			return true
		})
	}
	return verbs
}

func paramNames(fn *ast.FuncType) []string {
	var names []string
	for _, p := range fn.Params.List {
		for _, n := range p.Names {
			names = append(names, n.Name)
		}
	}
	return names
}
