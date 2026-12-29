// A seat made where a cart stands, counted at Core, across both modules: the
// Edge's write (a flow save, a screen's positions) makes the seat, its claims
// report and the seat's seat repair reach Core, Core answers, and the seat's
// draws count on the cart.
//
//go:build docker

package scenarios

import (
	"errors"
	"fmt"
	"testing"

	"shingo/protocol"

	corestore "shingocore/store"
	corebins "shingocore/store/bins"
	corenodes "shingocore/store/nodes"

	"shingoedge/domain"
	edgeengine "shingoedge/engine"
	edgemessaging "shingoedge/messaging"
	"shingoedge/store/stations"
	edgeuop "shingoedge/uop"
)

// madeSeatNode is the node the Edge's write newly claims, where the cart stands.
const madeSeatNode = "KSR-NEW"

// cartAtAnUnclaimedNode is cart X of A, counted 40, at KSR-NEW, a node no
// station claims, with no placement there and declared with no station at no
// stamp (v213 at an unclaimed node). The Edge's inventory sink and claims
// publisher are wired as cmd/shingoedge/main.go wires them (the test Edge
// leaves both unwired), and the cell's claims are sent.
func cartAtAnUnclaimedNode(c *ksrCell) (*corebins.Bin, *edgemessaging.PlantClaimsPublisher) {
	t := c.t
	t.Helper()
	coreDB := c.core.eng.DB()
	c.edge.Engine.SetInventoryDeltaSink(edgeuop.New(c.edge.DB, "edge.test", c.edge.DB, c.edge.DB))
	at := &corenodes.Node{Name: madeSeatNode, Enabled: true}
	mustNil(t, coreDB.CreateNode(at), "node "+madeSeatNode)
	x := &corebins.Bin{BinTypeID: c.typeA.ID, Label: "KSR-NEW-CART", NodeID: &at.ID, Status: "available"}
	mustNil(t, coreDB.CreateBin(x), "cart X")
	mustNil(t, coreDB.SetBinManifest(x.ID, `{"items":[]}`, ksrPartA, 40), "X's manifest")
	mustNil(t, coreDB.ConfirmBinManifest(x.ID, ""), "X's confirm")
	_, err := coreDB.Exec(`INSERT INTO bin_declarations (bin_id, count, op, edge, stamp)
		VALUES ($1, 40, 'upgrade', false, 0)`, x.ID)
	mustNil(t, err, "v213's declaration")
	placed, err := corestore.NodePlacedAt(coreDB, at.ID)
	mustNil(t, err, "the placement at "+madeSeatNode)
	if placed.Seq != 0 {
		t.Fatalf("fixture: X stands at %s at stamp %d, want none: a station claims the node already", madeSeatNode,
			placed.Seq)
	}
	eng := c.edge.Engine
	pub := edgemessaging.NewPlantClaimsPublisher(c.edge.DB, "edge.test", 0)
	pub.Reported, pub.ReportedAll, pub.Sent = eng.ClaimsReported, eng.ClaimsReportedAll, eng.ClaimsSent
	eng.SetClaimsSource(pub)
	mustNil(t, pub.PublishChanged(c.processID), "the cell's claims")
	c.settle()
	return x, pub
}

// addClaimAtMadeSeatNode saves A's claim at KSR-NEW beside the line's, as the
// flow composer saves one. A save that finds no word on KSR-NEW in the bins
// copy refuses with a retry and watches the node (runningMoveOccupancy); the
// person's retry saves.
func addClaimAtMadeSeatNode(c *ksrCell) {
	t := c.t
	t.Helper()
	eng := c.edge.Engine
	line, err := c.edge.DB.GetStyleNodeClaimByNode(c.styleA, ksrLine)
	mustNil(t, err, "the line's claim")
	added := domain.Collapse(*line)
	added.CoreNodeName = madeSeatNode
	save := func() error {
		fp, err := eng.FlowFingerprint(c.processID, c.styleA)
		mustNil(t, err, "fingerprint")
		_, err = eng.SaveFlow(c.processID, edgeengine.FlowSaveRequest{Source: domain.ClaimSourceAdmin,
			CalledBy: "syn-made", ToStyleID: c.styleA, Cells: []domain.FlowCell{domain.Collapse(*line), added},
			Fingerprint: fp})
		return err
	}
	err = save()
	if errors.Is(err, edgeengine.ErrRunningPositionMove) {
		c.settle()
		err = save()
	}
	mustNil(t, err, "the flow save")
}

// drawXToNothing checks the seat at KSR-NEW holds X at 40, draws it to 0 at
// the line's strokes, and asks Core's count of X: 0 when every draw counted.
func drawXToNothing(c *ksrCell, x *corebins.Bin, why string) {
	t := c.t
	t.Helper()
	seat, err := c.edge.DB.GetProcessNodeByCoreNodeName(madeSeatNode)
	mustNil(t, err, "the seat made")
	rt, err := c.edge.DB.GetProcessNodeRuntime(seat.ID)
	mustNil(t, err, "the seat's runtime")
	if rt.ActiveBinID == nil || *rt.ActiveBinID != x.ID || rt.RemainingUOPCached != 40 {
		c.notReached(fmt.Sprintf("the seat at %s holds %v at %d, want X (%d) at 40: no draw would be X's",
			madeSeatNode, rt.ActiveBinID, rt.RemainingUOPCached, x.ID))
	}
	tickN(c, c.processID, c.styleA, 40)
	c.settle()
	rt, err = c.edge.DB.GetProcessNodeRuntime(seat.ID)
	mustNil(t, err, "the seat's runtime after the draws")
	got, err := c.core.eng.DB().GetBin(x.ID)
	mustNil(t, err, "X at Core")
	if got.UOPRemaining != 0 {
		t.Errorf("Core holds %d after the seat at %s drew X from 40 to %d; want 0: %s", got.UOPRemaining,
			madeSeatNode, rt.RemainingUOPCached, why)
	}
}

// TestScenario_MadeSeat_AFlowSaveAtACartsNodeCountsItsDrawsAtCore: cart X
// stands at KSR-NEW, which no station claims (cartAtAnUnclaimedNode). The
// Edge's flow save adds A's claim at KSR-NEW to the running style, which makes
// a seat there; the bus carries what the save sent before the claims report is
// built, sim 12's order, and the report then goes as the spec-change loop
// publishes it after its window. The seat holds X at 40 and draws it to 0;
// Core counts every draw: X holds 0.
//
// Scar: in sim 12 the made seat's seat repair reached Core before the claim;
// Core answered with no stamp, the seat bound the cart with none, and Core
// held 40 while the line drew it to 0.
func TestScenario_MadeSeat_AFlowSaveAtACartsNodeCountsItsDrawsAtCore(t *testing.T) {
	t.Parallel()
	c := newKsrCell(t, ksrOpts{role: protocol.ClaimRoleConsume, mode: protocol.SwapModeTwoRobot, plain: true,
		counted: true})
	x, pub := cartAtAnUnclaimedNode(c)
	addClaimAtMadeSeatNode(c)
	// What the save sent reaches Core before the claims report is built; the
	// report goes as the spec-change loop publishes it, after its window.
	c.settle()
	mustNil(t, pub.PublishChanged(c.processID), "the claims report after the window")
	c.settle()
	drawXToNothing(c, x, "the seat's draws count on X when the claim reaches Core before the seat repair it answers")
}

// TestScenario_MadeSeat_AScreenPositionAtACartsNodeCountsItsDrawsAtCore: cart
// X stands at KSR-NEW, which no station claims (cartAtAnUnclaimedNode), and the
// Edge has Core's node list naming it. A person puts KSR-NEW on a new screen of
// the line's process, which makes a seat there (a position is a claim at Core);
// the bus carries what the save sent before the claims report, which goes as
// the spec-change loop publishes it after its window. A's claim at KSR-NEW is
// then saved and reported, so the line's strokes draw there. The seat holds X
// at 40 and draws it to 0; Core counts every draw: X holds 0.
func TestScenario_MadeSeat_AScreenPositionAtACartsNodeCountsItsDrawsAtCore(t *testing.T) {
	t.Parallel()
	c := newKsrCell(t, ksrOpts{role: protocol.ClaimRoleConsume, mode: protocol.SwapModeTwoRobot, plain: true,
		counted: true})
	x, pub := cartAtAnUnclaimedNode(c)
	c.askNodeList()
	c.settle()
	screen, err := c.edge.DB.CreateOperatorStation(stations.Input{ProcessID: c.processID, Code: "KSR-SCREEN",
		Name: "KSR-SCREEN", Enabled: true})
	mustNil(t, err, "the screen")
	_, err = c.edge.Engine.StationService().SetNodes(screen, []string{madeSeatNode})
	mustNil(t, err, "the screen's positions save")
	// What the save sent reaches Core before the claims report the save asks
	// for, which the spec-change loop publishes after its window.
	c.settle()
	mustNil(t, pub.PublishChanged(c.processID), "the claims report after the window")
	c.settle()
	addClaimAtMadeSeatNode(c)
	c.settle()
	mustNil(t, pub.PublishChanged(c.processID), "the claim's report")
	c.settle()
	drawXToNothing(c, x, "the seat's draws count on X when the position reaches Core before the seat repair it "+
		"answers")
}

// TestScenario_MadeSeat_AnEdgeKilledInsideTheClaimsWindowBindsToldTheClaimsStamp:
// cart X stands at W6-MADE, claimed by no station, at no stamp. A flow save
// adds a RUN claim there, making a seat whose seat repair waits in memory for
// the claims report; the Edge stops inside that window and boots again on its
// database. The registration's full report puts the claim at Core, which
// stamps X's placement; the floor pass after two confirming acks asks, and
// the seat binds X told that stamp.
// cost: about 12 s: one newW6Cell and a restart; the path crosses the Edge's
// boot, Core's claim mirror and the ask, which no single-module tier has
func TestScenario_MadeSeat_AnEdgeKilledInsideTheClaimsWindowBindsToldTheClaimsStamp(t *testing.T) {
	t.Parallel()
	c := newW6Cell(t, w6Opts{})
	coreDB := c.core.eng.DB()
	const made = "W6-MADE"
	at := &corenodes.Node{Name: made, Enabled: true}
	mustNil(t, coreDB.CreateNode(at), "node "+made)
	cartType, err := coreDB.GetBinTypeByCode("W6-CART")
	mustNil(t, err, "the cell's cart type")
	x := &corebins.Bin{BinTypeID: cartType.ID, Label: made + "-CART", NodeID: &at.ID, Status: "available"}
	mustNil(t, coreDB.CreateBin(x), "cart X")
	mustNil(t, coreDB.SetBinManifest(x.ID, `{"items":[]}`, w6RunParts[0], w6Full), "X's manifest")
	mustNil(t, coreDB.ConfirmBinManifest(x.ID, ""), "X's confirm")
	if placed, err := corestore.NodePlacedAt(coreDB, at.ID); err != nil || placed.Seq != 0 {
		t.Fatalf("fixture: X stands at %s at stamp %d (%v), want none: a station claims the node already", made,
			placed.Seq, err)
	}
	// The claims publisher, wired on each engine as cmd/shingoedge/main.go
	// wires it.
	claims := func() *edgemessaging.PlantClaimsPublisher {
		eng := c.edge.Engine
		pub := edgemessaging.NewPlantClaimsPublisher(c.edge.DB, w6Edge, 0)
		pub.Reported, pub.ReportedAll, pub.Sent = eng.ClaimsReported, eng.ClaimsReportedAll, eng.ClaimsSent
		eng.SetClaimsSource(pub)
		return pub
	}
	mustNil(t, claims().PublishAll(), "the cell's claims")
	c.settle()

	// The flow save, as the flow composer saves one: RUN's cells and one more
	// at W6-MADE. A save that finds no word on W6-MADE in the bins copy
	// refuses with a retry; the person's retry saves.
	var cells []domain.FlowCell
	for _, p := range w6Pos {
		claim, err := c.edge.DB.GetStyleNodeClaimByNode(c.run, p)
		mustNil(t, err, "RUN's claim at "+p)
		cells = append(cells, domain.Collapse(*claim))
	}
	added := cells[0]
	added.CoreNodeName = made
	save := func() error {
		fp, err := c.edge.Engine.FlowFingerprint(c.processID, c.run)
		mustNil(t, err, "fingerprint")
		_, err = c.edge.Engine.SaveFlow(c.processID, edgeengine.FlowSaveRequest{Source: domain.ClaimSourceAdmin,
			CalledBy: "syn-made", ToStyleID: c.run, Cells: append(cells, added), Fingerprint: fp})
		return err
	}
	err = save()
	if errors.Is(err, edgeengine.ErrRunningPositionMove) {
		c.settle()
		err = save()
	}
	mustNil(t, err, "the flow save")
	c.settle() // what the save sent; its claims report has not gone
	seat, err := c.edge.DB.GetProcessNodeByCoreNodeName(made)
	mustNil(t, err, "the seat made")
	rt, err := c.edge.DB.GetProcessNodeRuntime(seat.ID)
	mustNil(t, err, "the seat's runtime")
	if rt.ActiveBinID != nil {
		c.notReached(fmt.Sprintf("the seat at %s holds bin %d before the stop, want none: its seat repair waits "+
			"for the claims report", made, *rt.ActiveBinID))
	}

	c.restart("the stop inside the claims window")
	mustNil(t, claims().PublishAll(), "the full report the registration's ack sends")
	c.settle()
	placed, err := corestore.NodePlacedAt(coreDB, at.ID)
	mustNil(t, err, "X's placement at "+made)
	if placed.Seq == 0 {
		c.notReached(fmt.Sprintf("Core took the claim at %s and holds X there at no stamp: no claim's stamp to tell",
			made))
	}
	// The first floor pass sees the seat differ from Core's copy; it asks once
	// two acks have confirmed that copy (seatRepairConfirms).
	c.tickers.stranded.pass(t, "the first floor pass")
	c.settle()
	for i := 1; i <= 2; i++ {
		mustNil(t, c.edge.Heartbeat(), fmt.Sprintf("heartbeat %d", i))
		c.settle()
	}
	c.tickers.stranded.pass(t, "the floor pass after two confirmed acks")
	c.settle()
	rt, err = c.edge.DB.GetProcessNodeRuntime(seat.ID)
	mustNil(t, err, "the seat's runtime after the floor pass")
	if rt.ActiveBinID == nil || *rt.ActiveBinID != x.ID || rt.ToldSeq == nil || *rt.ToldSeq != placed.Seq {
		t.Errorf("after the restart the seat at %s holds %v told %v, want X (%d) told %d, the stamp Core gave X's "+
			"placement when it took the claim: its draws are judged against that stay", made,
			pinInt64OrNil(rt.ActiveBinID), pinInt64OrNil(rt.ToldSeq), x.ID, placed.Seq)
	}
}
