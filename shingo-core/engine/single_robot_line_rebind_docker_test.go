//go:build docker

package engine

import (
	"encoding/json"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/dispatch"
	"shingocore/fleet/simulator"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// The single_robot consume swap crosses the bind seam twice in one order
// (BuildSingleSwapSteps):
//
//	1 pickup(InboundSource)     fetch the fresh carrier
//	2 dropoff(InboundStaging)   park it
//	3 wait(LINE)                drive to the line and hold   <- dispatch stops here
//	4 pickup(LINE)              lift the spent carrier       <- Edge UNBINDS here
//	5 dropoff(OutboundStaging)  park the spent one
//	6 pickup(InboundStaging)    collect the fresh carrier
//	7 dropoff(LINE)             PLACE IT                     <- Edge must REBIND here
//	8 pickup(OutboundStaging)   collect the spent one again
//	9 dropoff(OutboundDest)     take it to the market        <- the order's DeliveryNode
//
// Step 7 is an intermediate dropoff: the rebind rides the landing
// handleStoreBlockCompleted writes, and with it lost the node stays unbound.

// singleRobotSwapSteps is BuildSingleSwapSteps' shape, written out so this test
// does not depend on the Edge package. Verified against the builder.
func singleRobotSwapSteps(t *testing.T, line, inStage, outStage, source, outDest string) string {
	t.Helper()
	steps := []protocol.ComplexOrderStep{
		{Action: protocol.ActionPickup, Node: source},
		{Action: protocol.ActionDropoff, Node: inStage},
		{Action: protocol.ActionWait, Node: line},
		{Action: protocol.ActionPickup, Node: line},
		{Action: protocol.ActionDropoff, Node: outStage},
		{Action: protocol.ActionPickup, Node: inStage},
		{Action: protocol.ActionDropoff, Node: line},
		{Action: protocol.ActionPickup, Node: outStage},
		{Action: protocol.ActionDropoff, Node: outDest},
	}
	b, err := json.Marshal(steps)
	testutil.MustNoErr(t, err, "marshal single_robot steps")
	return string(b)
}

// landingsAt returns every landing sitting in the outbox for coreNodeName: the
// message that rebinds the seat.
func landingsAt(t *testing.T, db *store.DB, coreNodeName string) []protocol.BinLanded {
	t.Helper()
	rows, err := db.DB.Query(`SELECT payload FROM outbox ORDER BY id`)
	testutil.MustNoErr(t, err, "read outbox")
	defer rows.Close()

	var out []protocol.BinLanded
	for rows.Next() {
		var payload []byte
		if err := rows.Scan(&payload); err != nil {
			continue
		}
		if !strings.Contains(string(payload), coreNodeName) {
			continue
		}
		// The envelope nests the subject payload under "p": {subject, data}.
		// Decoded structurally rather than by substring — an assertion that
		// matched on the raw bytes would pass on an envelope whose body meant
		// something else entirely.
		var env struct {
			P struct {
				Subject string          `json:"subject"`
				Data    json.RawMessage `json:"data"`
			} `json:"p"`
		}
		if err := json.Unmarshal(payload, &env); err != nil || len(env.P.Data) == 0 {
			continue
		}
		var adj protocol.BinLanded
		if err := json.Unmarshal(env.P.Data, &adj); err != nil {
			continue
		}
		if env.P.Subject == protocol.SubjectBinLanded && adj.CoreNodeName == coreNodeName {
			out = append(out, adj)
		}
	}
	return out
}

// TestSingleRobotSwap_LineDropoffAnnouncesTheRebind pins that a single_robot
// consume swap's line dropoff (step 7) emits a landing, the Core half of the
// rebind; whether the Edge processes it is the Edge's test.
//
// Scar: a sim run froze a weld cell, its line node unbound with a full carrier
// standing on it; no test had driven this sequence on either side of the wire.
func TestSingleRobotSwap_LineDropoffAnnouncesTheRebind(t *testing.T) {
	t.Parallel()

	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	eng := newTestEngine(t, db, simulator.New())

	line := sd.LineNode
	market := sd.StorageNode
	inStage := &nodes.Node{Name: "SR-IN-STAGE", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(inStage), "create inbound staging")
	outStage := &nodes.Node{Name: "SR-OUT-STAGE", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(outStage), "create outbound staging")

	ord := &orders.Order{
		EdgeUUID:     "single-robot-rebind",
		StationUID:   "line-1",
		OrderType:    dispatch.OrderTypeComplex,
		Status:       dispatch.StatusInTransit,
		Coordinated:  true,
		SourceNode:   market.Name,
		DeliveryNode: market.Name, // step 9 — the order ENDS at the market
		ProcessNode:  line.Name,
		PayloadCode:  sd.Payload.Code,
		StepsJSON:    singleRobotSwapSteps(t, line.Name, inStage.Name, outStage.Name, market.Name, market.Name),
	}
	testutil.MustNoErr(t, db.CreateOrder(ord), "create single_robot swap order")

	// The state at step 7: the robot is carrying the FRESH carrier (picked up at
	// step 6 from inbound staging), so it is at _TRANSIT under this order's
	// claim. The spent carrier was parked at outbound staging at step 5 — still
	// claimed, but not at _TRANSIT, which is what lets resolveDropoffBin find
	// exactly one.
	var transitID int64
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT id FROM nodes WHERE name='_TRANSIT'`).Scan(&transitID),
		"lookup _TRANSIT")
	fresh := testdb.CreateBinAtNode(t, db, sd.Payload.Code, transitID, "SR-FRESH")
	spent := testdb.CreateBinAtNode(t, db, sd.Payload.Code, outStage.ID, "SR-SPENT")
	testdb.ClaimBinForTest(t, db, fresh.ID, ord.ID)
	testdb.ClaimBinForTest(t, db, spent.ID, ord.ID)
	// Its carts: the fresh one lifted at the market, the spent one at the line.
	testdb.SeedCarts(t, db, ord.ID, map[int]int64{0: fresh.ID, 3: spent.ID})

	// Step 7: the line dropoff block finishes.
	eng.handleStoreBlockCompleted(BlockCompletedEvent{
		OrderID:  ord.ID,
		BlockID:  "sr-b7",
		Location: line.Name,
		BinTask:  "JackUnload",
	}, false)

	// The fresh carrier is recorded on the line.
	testdb.RequireBinAtNode(t, db, fresh.ID, line.ID)

	got := landingsAt(t, db, line.Name)
	if len(got) == 0 {
		t.Fatalf("NO landing was emitted for %s on the single_robot line dropoff.\n"+
			"Step 7 is where the consume node rebinds. The landing is the one message that "+
			"binds an empty slot, so without this the node stays unbound with no releaser — "+
			"active_bin_id NULL, SimMachineReady stops the cell, and nothing re-asks. That is WELD-2.",
			line.Name)
	}
	if got[0].BinID != fresh.ID {
		t.Errorf("the announcement names bin %d, want the FRESH carrier %d — binding the wrong bin "+
			"attributes the cell's ticks to a carrier that is driving away", got[0].BinID, fresh.ID)
	}
}

// TestSingleRobotSwap_LineRebindIsSilentlyDisarmedByATrailingTransitBin
// characterizes a step-7 set-down resolveDropoffBin declines: both carriers at
// _TRANSIT under the order's claim (step 5's store never landed). No landing
// is written at the line, so no rebind leaves Core, and the fresh carrier
// stays at _TRANSIT while the node reads empty. resolveDropoffBin now resolves
// by the order's rows and the cart in hand (bins.InHandAmong), not by counting
// bins at _TRANSIT; the decline is made audible by the test below.
func TestSingleRobotSwap_LineRebindIsSilentlyDisarmedByATrailingTransitBin(t *testing.T) {
	t.Parallel()

	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	eng := newTestEngine(t, db, simulator.New())

	line := sd.LineNode
	market := sd.StorageNode
	inStage := &nodes.Node{Name: "SRD-IN-STAGE", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(inStage), "create inbound staging")
	outStage := &nodes.Node{Name: "SRD-OUT-STAGE", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(outStage), "create outbound staging")

	ord := &orders.Order{
		EdgeUUID:     "single-robot-rebind-disarmed",
		StationUID:   "line-1",
		OrderType:    dispatch.OrderTypeComplex,
		Status:       dispatch.StatusInTransit,
		Coordinated:  true,
		SourceNode:   market.Name,
		DeliveryNode: market.Name,
		ProcessNode:  line.Name,
		PayloadCode:  sd.Payload.Code,
		StepsJSON:    singleRobotSwapSteps(t, line.Name, inStage.Name, outStage.Name, market.Name, market.Name),
	}
	testutil.MustNoErr(t, db.CreateOrder(ord), "create single_robot swap order")

	var transitID int64
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT id FROM nodes WHERE name='_TRANSIT'`).Scan(&transitID),
		"lookup _TRANSIT")
	// BOTH carriers at _TRANSIT: step 5 did not land, so the spent one is still
	// recorded as in flight when the fresh one is picked up at step 6.
	fresh := testdb.CreateBinAtNode(t, db, sd.Payload.Code, transitID, "SRD-FRESH")
	spent := testdb.CreateBinAtNode(t, db, sd.Payload.Code, transitID, "SRD-SPENT")
	testdb.ClaimBinForTest(t, db, fresh.ID, ord.ID)
	testdb.ClaimBinForTest(t, db, spent.ID, ord.ID)

	eng.handleStoreBlockCompleted(BlockCompletedEvent{
		OrderID:  ord.ID,
		BlockID:  "srd-b7",
		Location: line.Name,
		BinTask:  "JackUnload",
	}, false)

	if got := landingsAt(t, db, line.Name); len(got) != 0 {
		t.Fatalf("resolveDropoffBin now resolves a two-bin _TRANSIT state — this characterization is "+
			"stale and the disarm it records may be closed. Re-derive before deleting it. got: %+v", got)
	}
	// And the carrier is left at _TRANSIT: the node reads empty while a bin
	// physically stands on it.
	testdb.RequireBinAtNode(t, db, fresh.ID, transitID)
}

// TestSingleRobotSwap_UnresolvedLineRebindRaisesAnAlarm pins that the decline
// is audible: a durable recovery_actions row naming the order, the node and
// what the operator can do. Core's durable "should have happened and did not"
// surface, carrying the Edge's DeliveredNotBound instruction, because no
// Core-to-Edge alarm subject exists. Narrow on purpose: only a decline at the
// order's own process node, the placement whose failure leaves a cell unbound;
// a decline at a staging or market slot stays at debug
// (TestStoreBlockDecline_AtAStagingSlotStaysQuiet).
func TestSingleRobotSwap_UnresolvedLineRebindRaisesAnAlarm(t *testing.T) {
	t.Parallel()

	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	eng := newTestEngine(t, db, simulator.New())

	line := sd.LineNode
	market := sd.StorageNode
	inStage := &nodes.Node{Name: "SRA-IN-STAGE", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(inStage), "create inbound staging")
	outStage := &nodes.Node{Name: "SRA-OUT-STAGE", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(outStage), "create outbound staging")

	ord := &orders.Order{
		EdgeUUID:     "single-robot-rebind-alarm",
		StationUID:   "line-1",
		OrderType:    dispatch.OrderTypeComplex,
		Status:       dispatch.StatusInTransit,
		Coordinated:  true,
		SourceNode:   market.Name,
		DeliveryNode: market.Name,
		ProcessNode:  line.Name,
		PayloadCode:  sd.Payload.Code,
		StepsJSON:    singleRobotSwapSteps(t, line.Name, inStage.Name, outStage.Name, market.Name, market.Name),
	}
	testutil.MustNoErr(t, db.CreateOrder(ord), "create single_robot swap order")

	var transitID int64
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT id FROM nodes WHERE name='_TRANSIT'`).Scan(&transitID),
		"lookup _TRANSIT")
	fresh := testdb.CreateBinAtNode(t, db, sd.Payload.Code, transitID, "SRA-FRESH")
	spent := testdb.CreateBinAtNode(t, db, sd.Payload.Code, transitID, "SRA-SPENT")
	testdb.ClaimBinForTest(t, db, fresh.ID, ord.ID)
	testdb.ClaimBinForTest(t, db, spent.ID, ord.ID)

	eng.handleStoreBlockCompleted(BlockCompletedEvent{
		OrderID:  ord.ID,
		BlockID:  "sra-b7",
		Location: line.Name,
		BinTask:  "JackUnload",
	}, false)

	var n int
	var detail string
	err := db.DB.QueryRow(
		`SELECT count(*), COALESCE(max(detail),'') FROM recovery_actions
		  WHERE action = $1 AND target_type = 'order' AND target_id = $2`,
		"line_rebind_unannounced", ord.ID).Scan(&n, &detail)
	testutil.MustNoErr(t, err, "read recovery_actions")
	if n == 0 {
		t.Fatal("the rebind was NOT announced and NOTHING said so.\n" +
			"A cell is now standing with a full carrier and no binding, and the only trace is a " +
			"debug line. This is the alarm that makes it audible.")
	}
	if !strings.Contains(detail, line.Name) {
		t.Errorf("the alarm does not name the node (%q) — the operator's first question is WHICH cell.\ndetail: %s",
			line.Name, detail)
	}
	if !strings.Contains(detail, "Record Count") {
		t.Errorf("the alarm carries no operator instruction. The front door is a count correction, "+
			"which binds through HandleUOPAdjustment's repair arm.\ndetail: %s", detail)
	}
}

// TestStoreBlockDecline_AtAStagingSlotStaysQuiet is the narrowness assertion.
// The same resolveDropoffBin decline at a node that is NOT the order's process
// node is ordinary — an intermediate store whose bin the order is coming back
// for — and must not raise an alarm, or the alarm becomes noise and stops being
// read.
func TestStoreBlockDecline_AtAStagingSlotStaysQuiet(t *testing.T) {
	t.Parallel()

	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	eng := newTestEngine(t, db, simulator.New())

	line := sd.LineNode
	market := sd.StorageNode
	outStage := &nodes.Node{Name: "SRQ-OUT-STAGE", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(outStage), "create outbound staging")

	ord := &orders.Order{
		EdgeUUID:     "staging-decline-quiet",
		StationUID:   "line-1",
		OrderType:    dispatch.OrderTypeComplex,
		Status:       dispatch.StatusInTransit,
		SourceNode:   market.Name,
		DeliveryNode: market.Name,
		ProcessNode:  line.Name,
		PayloadCode:  sd.Payload.Code,
		StepsJSON:    singleRobotSwapSteps(t, line.Name, "SRQ-IN", outStage.Name, market.Name, market.Name),
	}
	testutil.MustNoErr(t, db.CreateOrder(ord), "create order")

	// No bin at _TRANSIT at all: resolveDropoffBin declines for the other reason.
	eng.handleStoreBlockCompleted(BlockCompletedEvent{
		OrderID:  ord.ID,
		BlockID:  "srq-b5",
		Location: outStage.Name,
		BinTask:  "JackUnload",
	}, false)

	var n int
	testutil.MustNoErr(t, db.DB.QueryRow(
		`SELECT count(*) FROM recovery_actions WHERE action = $1 AND target_id = $2`,
		"line_rebind_unannounced", ord.ID).Scan(&n), "read recovery_actions")
	if n != 0 {
		t.Fatalf("a decline at a STAGING slot raised %d line-rebind alarm(s). That decline is "+
			"ordinary — the order is coming back for that bin — and an alarm on it is the "+
			"cry-wolf every other floor in this codebase warns about", n)
	}
}
