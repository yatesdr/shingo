// A keep-staged two-robot consume cell, end to end across the two modules:
// a call, a payload changeover and the changeover's cancel.
//
//go:build docker

package scenarios

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"shingo/integration/harness"
	"shingo/protocol"

	coreconfig "shingocore/config"
	coreengine "shingocore/engine"
	"shingocore/fleet/simulator"
	corestore "shingocore/store"
	corebins "shingocore/store/bins"
	corenodes "shingocore/store/nodes"
	coreorders "shingocore/store/orders"
	corepayloads "shingocore/store/payloads"
	coreharness "shingocore/testharness"

	"shingoedge/domain"
	edgeengine "shingoedge/engine"
	edgemessaging "shingoedge/messaging"
	"shingoedge/store/processes"
	"shingoedge/store/stations"
	edgeharness "shingoedge/testharness"
)

const (
	kscLine   = "KSC-LINE"
	kscSpot   = "KSC-SPOT"
	kscMarket = "KSC-MKT"
	kscDest   = "KSC-DEST"
	kscPartA  = "KSC-PA"
	kscPartB  = "KSC-PB"
)

type kscCore struct {
	eng *coreengine.Engine
	sim *simulator.SimulatorBackend
}

// startKeepStagedCore starts a Core engine on the fleet simulator over its own
// database, stopped at the test's end.
func startKeepStagedCore(t *testing.T) kscCore {
	t.Helper()
	return startCoreOn(t, coreharness.OpenDB(t), simulator.New())
}

// startCoreOn starts Core's engine on db and the fleet sim, which a Core started
// again on them finds as the last one left them.
func startCoreOn(t *testing.T, db *corestore.DB, sim *simulator.SimulatorBackend) kscCore {
	t.Helper()
	cfg := coreconfig.Defaults()
	cfg.Messaging.StationID = "core"
	eng := coreengine.New(coreengine.Config{
		AppConfig: cfg, DB: db, Fleet: sim, LogFunc: t.Logf,
	})
	eng.Start()
	t.Cleanup(eng.Stop)
	return kscCore{eng: eng, sim: sim}
}

// TestScenario_KeepStagedCell_CallChangeoverCancel runs Core's real engine on
// the fleet simulator, its handlers over the Bus and its bins feed giving the
// Edge the spot it reads on each decision. The Edge engine's tests count what
// each decision creates; this asserts Core takes each for what it is: the short
// swap's spot pickup lifts the spare, a return is a plain order, the
// changeover's market swap waits behind the return, and the cancel's act at
// Core ends every order whose robot has lifted nothing, the return's too, so
// the spare stays on the spot for the staying part and nothing is ordered.
func TestScenario_KeepStagedCell_CallChangeoverCancel(t *testing.T) {
	t.Parallel()
	core := startKeepStagedCore(t)
	coreDB, sim := core.eng.DB(), core.sim

	// ── Core: the cell, its spot and a market of one-bin slots ──
	stor, err := coreDB.GetNodeTypeByCode("STOR")
	if err != nil {
		stor = &corenodes.NodeType{Code: "STOR", Name: "Storage Slot"}
		mustNil(t, coreDB.CreateNodeType(stor), "STOR type")
	}
	ngrp, err := coreDB.GetNodeTypeByCode("NGRP")
	mustNil(t, err, "NGRP type")
	node := func(n *corenodes.Node) *corenodes.Node {
		n.Enabled = true
		mustNil(t, coreDB.CreateNode(n), "node "+n.Name)
		return n
	}
	line, spot := node(&corenodes.Node{Name: kscLine}), node(&corenodes.Node{Name: kscSpot})
	node(&corenodes.Node{Name: kscDest})
	market := node(&corenodes.Node{Name: kscMarket, IsSynthetic: true, NodeTypeID: &ngrp.ID})
	var slots []*corenodes.Node
	for i := 1; i <= 8; i++ {
		slots = append(slots, node(&corenodes.Node{
			Name: kscMarket + "-" + string(rune('0'+i)), ParentID: &market.ID, NodeTypeID: &stor.ID,
		}))
	}
	tote := &corebins.BinType{Code: "KSC-TOTE"}
	mustNil(t, coreDB.CreateBinType(tote), "bin type")
	for _, code := range []string{kscPartA, kscPartB} {
		pl := &corepayloads.Payload{Code: code, UOPCapacity: 40}
		mustNil(t, coreDB.CreatePayload(pl), "payload "+code)
		mustNil(t, coreDB.SetPayloadBinTypes(pl.ID, []int64{tote.ID}), "carrier rule "+code)
	}
	full := func(label, payload string, at *corenodes.Node) *corebins.Bin {
		b := &corebins.Bin{BinTypeID: tote.ID, Label: label, NodeID: &at.ID, Status: "available"}
		mustNil(t, coreDB.CreateBin(b), "bin "+label)
		mustNil(t, coreDB.SetBinManifest(b.ID, `{"items":[]}`, payload, 40), "manifest "+label)
		mustNil(t, coreDB.ConfirmBinManifest(b.ID, ""), "confirm "+label)
		return b
	}
	lineBin := full("KSC-LINE-BIN", kscPartA, line)
	spare := full("KSC-SPARE", kscPartA, spot)
	full("KSC-A1", kscPartA, slots[0])
	full("KSC-A2", kscPartA, slots[1])
	full("KSC-B1", kscPartB, slots[2])
	full("KSC-B2", kscPartB, slots[3])
	full("KSC-B3", kscPartB, slots[4])

	// ── Edge: one line node, two styles keeping the same spot ──
	edge := edgeharness.NewEdge(t, "edge.test")
	processID, err := edge.DB.CreateProcess("KSC-PROC", "keep-staged cell", "", "", false)
	mustNil(t, err, "process")
	stationID, err := edge.DB.CreateOperatorStation(stations.Input{
		ProcessID: processID, Code: "KSC-ST", Name: "KSC Station", Sequence: 1, Enabled: true,
	})
	mustNil(t, err, "station")
	nodeID, err := edge.DB.CreateProcessNode(processes.NodeInput{
		ProcessID: processID, OperatorStationID: &stationID, CoreNodeName: kscLine,
		Code: "KSC1", Name: kscLine, Sequence: 1, Enabled: true,
	})
	mustNil(t, err, "process node")
	_, err = edge.DB.EnsureProcessNodeRuntime(nodeID)
	mustNil(t, err, "runtime")
	styleA, err := edge.DB.CreateStyle("KSC-A", "", processID)
	mustNil(t, err, "style A")
	styleB, err := edge.DB.CreateStyle("KSC-B", "", processID)
	mustNil(t, err, "style B")
	mustNil(t, edge.DB.SetActiveStyle(processID, &styleA), "active style")
	var claimA int64
	for _, s := range []struct {
		style int64
		part  string
	}{{styleA, kscPartA}, {styleB, kscPartB}} {
		id, err := edge.DB.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
			StyleID: s.style, CoreNodeName: kscLine, Role: protocol.ClaimRoleConsume,
			SwapMode: protocol.SwapModeTwoRobot, PayloadCode: s.part, UOPCapacity: 40,
			InboundSource: kscMarket, InboundStaging: kscSpot, OutboundDestination: kscDest,
			KeepStagedNode: domain.Ptr(kscSpot),
		})
		mustNil(t, err, "claim "+s.part)
		if s.style == styleA {
			claimA = id
		}
	}
	mustNil(t, edge.DB.SetProcessNodeRuntime(nodeID, &claimA, 30), "runtime claim")

	// Core's tables as main builds them, less what this cell leaves out (demand
	// origins are never routed here), and every hook but the bins feed's
	// (FeedHooks). The claims reach Core's mirror as at the plant: Core reads
	// there the home of a bin taken off the spot (dispatch.Dispatcher.TakeHome).
	coreSide := coreharness.NewCore(t, core.eng,
		coreharness.RoutesOnly(protocol.TypeOrderRequest, protocol.TypeComplexOrderRequest, protocol.TypeOrderCancel,
			protocol.TypeOrderReceipt, protocol.TypeOrderRelease, protocol.SubjectEdgeAsk,
			protocol.SubjectBinsWatch, protocol.SubjectEdgeHeartbeat, protocol.SubjectPlantClaims),
		coreharness.HooksOnly(coreharness.FeedHooks...))
	bus := harness.NewBus(t,
		harness.EdgeSide{EdgeStore: edge.DB, EdgeIngestor: edge.Ingestor},
		harness.CoreSide{CoreStore: coreDB, CoreIngestor: coreSide.Ingestor},
	)
	harness.StartBinsFeed(t, bus, coreSide.Data, edge)
	mustNil(t, edgemessaging.NewPlantClaimsPublisher(edge.DB, "edge.test", 0).PublishChanged(processID),
		"publish plant claims")
	settle := func() {
		for i := 0; i < 20; i++ {
			if bus.PumpAll() == 0 {
				time.Sleep(50 * time.Millisecond)
				if bus.PumpAll() == 0 {
					return
				}
			}
		}
	}
	settle()

	// step sorts what one step made — the Edge rows newer than the last step —
	// into the swap's legs, the spot's refills and its returns.
	type made struct {
		legs, refills, returns []domain.Order
	}
	var seen int64
	step := func() made {
		rows, err := edge.DB.ListOrdersByProcess(processID)
		mustNil(t, err, "edge rows")
		var m made
		top := seen
		for _, o := range rows {
			if o.ID <= seen {
				continue
			}
			top = max(top, o.ID)
			switch {
			case o.OrderType == protocol.OrderTypeComplex:
				m.legs = append(m.legs, o)
			case o.OrderType == protocol.OrderTypeRetrieve && o.DeliveryNode == kscSpot:
				m.refills = append(m.refills, o)
			case o.OrderType == protocol.OrderTypeMove && o.SourceNode == kscSpot:
				m.returns = append(m.returns, o)
			default:
				t.Errorf("unexpected order %d: %s %s->%s", o.ID, o.OrderType, o.SourceNode, o.DeliveryNode)
			}
		}
		seen = top
		return m
	}
	coreOf := func(o domain.Order) *coreorders.Order {
		t.Helper()
		c, err := coreDB.GetOrderByUUID(o.UUID)
		mustNil(t, err, "core order for edge "+o.UUID)
		return c
	}
	edgeStatus := func(o domain.Order) protocol.Status {
		t.Helper()
		e, err := edge.DB.GetOrder(o.ID)
		mustNil(t, err, "edge order")
		return e.Status
	}
	inGroup := func(name string, group *corenodes.Node) bool {
		n, err := coreDB.GetNodeByDotName(name)
		return err == nil && (n.ID == group.ID || (n.ParentID != nil && *n.ParentID == group.ID))
	}
	holds := func(c *coreorders.Order) int64 {
		if coreCart(c) == nil {
			return 0
		}
		return *coreCart(c)
	}

	// ── 1. The call: the short swap lifts the spare, and asks nothing of the
	// spot — the keeper refills it once the spare is lifted ──
	if _, err := edge.Engine.RequestNodeMaterial(nodeID, 1); err != nil {
		t.Fatalf("call: %v", err)
	}
	settle()
	call := step()
	if len(call.legs) != 2 || len(call.refills) != 0 || len(call.returns) != 0 {
		t.Fatalf("call made legs=%d refills=%d returns=%d, want 2, 0, 0",
			len(call.legs), len(call.refills), len(call.returns))
	}
	lifted := map[int64]bool{}
	for _, leg := range call.legs {
		c := coreOf(leg)
		if c.VendorOrderID == "" {
			t.Errorf("call leg %s: Core status %q (%s), want it with the fleet", leg.UUID, c.Status, c.QueueCause)
		}
		lifted[holds(c)] = true
	}
	if !lifted[spare.ID] || !lifted[lineBin.ID] {
		t.Fatalf("the call's legs hold bins %v, want the spare %d and the line's bin %d", lifted, spare.ID, lineBin.ID)
	}
	// The call's robots are recalled at Core. The spot is left where a finished
	// call leaves it: one spare of the running part standing.
	callOrders := append([]domain.Order{}, call.legs...)
	for _, o := range callOrders {
		c := coreOf(o)
		if protocol.IsTerminal(c.Status) {
			continue // a leg's cancel takes its sibling with it
		}
		mustNil(t, core.eng.CancelOrder(c.ID, "scenario"), "recall "+o.UUID)
	}
	settle()
	for _, o := range callOrders {
		if s := edgeStatus(o); s != protocol.StatusCancelled {
			t.Fatalf("recalled order %d reads %q at Edge, want cancelled", o.ID, s)
		}
	}
	step()

	// ── 2. The payload changeover: the spare goes back, and the new part comes
	// on the market swap, staging on the spot behind the return. The start
	// orders no refill: the keeper's, behind the leg. ──
	if _, err := edge.Engine.StartProcessChangeover(processID, styleB, "scenario", ""); err != nil {
		t.Fatalf("changeover: %v", err)
	}
	settle()
	co := step()
	if len(co.legs) != 2 || len(co.refills) != 0 || len(co.returns) != 1 {
		t.Fatalf("changeover made legs=%d refills=%d returns=%d, want 2, 0, 1",
			len(co.legs), len(co.refills), len(co.returns))
	}
	// The return is Core's take-home (dispatch.Dispatcher.KeepSpare), to the
	// market its part comes from, and the station holds it as Core made it.
	ret := co.returns[0]
	if c := coreOf(ret); holds(c) != spare.ID || c.VendorOrderID == "" || ret.DeliveryNode != c.DeliveryNode ||
		ret.PayloadCode != kscPartA || !inGroup(c.DeliveryNode, market) {
		t.Fatalf("return: Core holds bin %d vendor %q to %q, Edge to %q carrying %q; want the spare %d with the "+
			"fleet, to one slot of %s at both, carrying %s", holds(c), c.VendorOrderID, c.DeliveryNode,
			ret.DeliveryNode, ret.PayloadCode, spare.ID, kscMarket, kscPartA)
	}
	for _, leg := range co.legs {
		if c := coreOf(leg); c.VendorOrderID != "" || holds(c) == spare.ID {
			t.Fatalf("changeover leg %s went with Core holding bin %d: the supply must wait behind the return "+
				"for the spot, never take the spare", leg.UUID, holds(c))
		}
	}
	// A robot takes the return and has lifted nothing yet. Edge learns an
	// order is with the fleet at its waybill.
	sim.DriveStateWithRobot(coreOf(ret).VendorOrderID, "RUNNING", "KSC-AMR")
	settle()
	if s := edgeStatus(ret); protocol.ChangeoverStartActionFor(s) == protocol.ChangeoverStartCancel {
		t.Fatalf("the return reads %q at Edge with a robot on it, want it with the fleet", s)
	}

	// ── 3. The cancel: Core's act ends every order whose robot has lifted
	// nothing, the return's too. The spare stays on the spot, the staying
	// part's, and neither the cancel nor the keeper orders anything. ──
	mustNil(t, cancelSent(bus.Asking(func() error { return edge.Engine.CancelProcessChangeover(processID) })), "cancel")
	settle()
	wantNoChangeover(t, edge, processID)
	for _, o := range append(co.legs, ret) {
		if c := coreOf(o); c.Status != protocol.StatusCancelled {
			t.Errorf("after cancel, %s %d reads %q at Core, want cancelled", o.OrderType, o.ID, c.Status)
		}
	}
	if b, err := coreDB.GetBin(spare.ID); err != nil || b.NodeID == nil || *b.NodeID != spot.ID {
		t.Errorf("the spare is not on %s after the cancel ended its return (%v)", kscSpot, err)
	}
	if after := step(); len(after.legs) != 0 || len(after.returns) != 0 || len(after.refills) != 0 {
		t.Fatalf("the cancel made legs=%d refills=%d returns=%d, want nothing: the spare stays on the spot",
			len(after.legs), len(after.refills), len(after.returns))
	}
}

// cancelSent is what a CANCEL answered, nil also for the notice that it is not
// finished yet: a tap waits two real seconds for Core (engine.AskWait), which a
// busy machine outlasts, and the changeover is then cancelled by itself when
// Core's answer is in. The caller lets that come and asks wantNoChangeover.
func cancelSent(err error) error {
	if errors.Is(err, edgeengine.ErrCancelAwaitsCore) {
		return nil
	}
	return err
}

// wantNoChangeover fails unless the process has no changeover open.
func wantNoChangeover(t *testing.T, edge *edgeharness.Edge, processID int64) {
	t.Helper()
	if co, err := edge.DB.GetActiveProcessChangeover(processID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("after CANCEL the process has changeover %+v open (%v), want none", co, err)
	}
}
