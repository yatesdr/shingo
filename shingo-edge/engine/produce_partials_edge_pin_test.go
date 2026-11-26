package engine

import (
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/store/processes"
)

// The Edge's part of produce partials: it authors the route, carries the
// operator's count and pick, and decides nothing about a carrier's contents.

// TestProducePartials_TheMaterialPageSendsALineCountedAtNothing: the Material
// page's RELEASE with no count typed carries the line's own count on the move
// (commitMaterial reads the cache), and a produce line counted at nothing sends
// 0, not no count. Core clears and claims a carrier released at 0, and gives
// one released with no count a plain claim that keeps whatever its row held
// (claimUnderReservationTx).
func TestProducePartials_TheMaterialPageSendsALineCountedAtNothing(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	_, nodeID, _, claimID := seedProduceNode(t, db, protocol.SwapModeTwoRobot)
	testutil.MustNoErr(t, db.SetProcessNodeRuntime(nodeID, &claimID, 0), "the line counted at nothing")
	bin := int64(77)
	testutil.MustNoErr(t, db.SetProcessNodeActiveBinID(nodeID, &bin), "the seat holds the line's carrier")
	eng := testEngine(t, db)

	release, err := eng.ReleaseNodeEmpty(nodeID)
	if err != nil || release == nil {
		t.Fatalf("the Material page's RELEASE: %v", err)
	}
	moves := sentMoves(t, db)["PRODUCE-NODE"]
	if len(moves) != 1 || moves[0].OrderUUID != release.UUID {
		t.Fatalf("%d moves from PRODUCE-NODE in the outbox, want the RELEASE's one", len(moves))
	}
	if moves[0].RemainingUOP == nil || *moves[0].RemainingUOP != 0 {
		t.Errorf("the move carries remaining %v, want the line's 0", moves[0].RemainingUOP)
	}
}

// TestProducePartials_ThePickNamesTheFetch: the operator's chosen held partial
// rides the swap's fetch, the pickup at the node the refill comes from (the
// claim's inbound source, or its keep-staged spot), and no other step, on every
// shape that fetches in the pair: single robot, two robot, and an index press
// whichever robot refills. Robot 2's leg opens on a pickup of the empty on
// deck, which is no fetch: the first Empty pickup named that one (a bin that
// is not there). A swap that fetches nothing in the pair (sequential: its
// backfill is made after the removal) refuses the pick by name.
func TestProducePartials_ThePickNamesTheFetch(t *testing.T) {
	t.Parallel()
	base := processes.NodeClaim{CoreNodeName: "PP-LINE", Role: protocol.ClaimRoleProduce,
		PayloadCode: "PP-X", InboundSource: "PP-MKT", InboundStaging: "PP-STG", OutboundStaging: "PP-OUT",
		OutboundDestination: "PP-DEST"}
	node := &processes.Node{Name: "PP-LINE", CoreNodeName: "PP-LINE"}
	for _, c := range []struct {
		name  string
		edit  func(*processes.NodeClaim)
		fetch string
	}{
		{"single robot", func(c *processes.NodeClaim) { c.SwapMode = protocol.SwapModeSingleRobot }, "PP-MKT"},
		{"two robot", func(c *processes.NodeClaim) { c.SwapMode = protocol.SwapModeTwoRobot }, "PP-MKT"},
		{"index press, Robot 1 refills", func(c *processes.NodeClaim) {
			c.SwapMode, c.PairedCoreNode = protocol.SwapModeTwoRobotPressIndex, "PP-BACK"
		}, "PP-MKT"},
		{"index press, Robot 2 refills", func(c *processes.NodeClaim) {
			c.SwapMode, c.PairedCoreNode, c.RefillBy = protocol.SwapModeTwoRobotPressIndex, "PP-BACK", protocol.RefillByIndexRobot
		}, "PP-MKT"},
		{"three-position index press, Robot 2 refills", func(c *processes.NodeClaim) {
			c.SwapMode, c.PairedCoreNode, c.SecondPairedCoreNode = protocol.SwapModeTwoRobotPressIndex, "PP-BACK", "PP-THIRD"
			c.RefillBy = protocol.RefillByIndexRobot
		}, "PP-MKT"},
		{"two robot from its spot", func(c *processes.NodeClaim) {
			c.SwapMode, c.KeepStagedNode = protocol.SwapModeTwoRobot, "PP-SPOT"
		}, "PP-SPOT"},
	} {
		claim := base
		c.edit(&claim)
		d, err := BuildSwapDispatch(node, &claim)
		if err != nil || d == nil {
			t.Fatalf("%s: no dispatch: %v", c.name, err)
		}
		testutil.MustNoErr(t, nameRefillBin(d, &claim, 42), c.name)
		named := 0
		for _, steps := range [][]protocol.ComplexOrderStep{d.StepsA, d.StepsB} {
			for _, s := range steps {
				if s.BinID == 0 {
					continue
				}
				named++
				if s.Action != protocol.ActionPickup || s.Node != c.fetch || s.BinID != 42 {
					t.Errorf("%s: bin 42 named on %+v, want the fetch at %s", c.name, s, c.fetch)
				}
			}
		}
		if named != 1 {
			t.Errorf("%s: %d steps name the pick, want exactly the fetch", c.name, named)
		}
	}

	seq := base
	seq.SwapMode, seq.PairedCoreNode, seq.InboundStaging, seq.OutboundStaging = protocol.SwapModeSequential, "PP-B", "", ""
	d, err := BuildSwapDispatch(node, &seq)
	if err != nil || d == nil {
		t.Fatalf("sequential: no dispatch: %v", err)
	}
	err = nameRefillBin(d, &seq, 42)
	if err == nil || !strings.Contains(err.Error(), "fetches no carrier") {
		t.Errorf("sequential: the pick = %v, want a refusal naming that the swap fetches no carrier", err)
	}
	for _, steps := range [][]protocol.ComplexOrderStep{d.StepsA, d.StepsB} {
		for _, s := range steps {
			if s.BinID != 0 {
				t.Errorf("sequential: a refused pick named bin %d on %+v", s.BinID, s)
			}
		}
	}
}

// TestProducePartials_AHomeMayNotTakePartialsToUnload: a partial home is
// refused at save when it names a loader window (or its group) whose loader
// takes partly filled carriers to unload — the two say opposite things about
// the same carriers. Any other home saves.
func TestProducePartials_AHomeMayNotTakePartialsToUnload(t *testing.T) {
	t.Parallel()
	kinds := domain.CoreNodeKindsOf(map[string]protocol.NodeInfo{
		"STAGE2":      {Name: "STAGE2", NodeType: protocol.NodeClassNGRP, AcceptsPartials: true},
		"STAGE2.WIN1": {Name: "STAGE2.WIN1", AcceptsPartials: true},
		"PP-HOME":     {Name: "PP-HOME", NodeType: protocol.NodeClassNGRP},
	}, nil, false)
	for _, c := range []struct {
		home   string
		refuse bool
	}{{"STAGE2", true}, {"STAGE2.WIN1", true}, {"PP-HOME", false}, {"", false}} {
		in := domain.NodeClaimInput{CoreNodeName: "PP-LINE", Role: protocol.ClaimRoleProduce, PartialDestination: c.home}
		refused := false
		for _, f := range kinds.RefusedLegs(in) {
			if f.Field == "partial_destination" {
				refused = true
			}
		}
		if refused != c.refuse {
			t.Errorf("partial home %q: refused = %v, want %v", c.home, refused, c.refuse)
		}
	}
}

// TestProducePartials_AReturnedPartialCountsFromItsCount: a held partial called
// back to its line lands with the count Core holds for it, and the station
// counts from there — the pack completes at capacity, not at a fresh empty's
// zero. Core's landing carries the count (BinLanded.Count); the landing is the
// station's one bind.
func TestProducePartials_AReturnedPartialCountsFromItsCount(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	_, nodeID, _, _ := seedProduceNode(t, db, "")
	node, err := db.GetProcessNode(nodeID)
	if err != nil {
		t.Fatalf("node: %v", err)
	}
	eng := testEngine(t, db)
	eng.wireEventHandlers()
	eng.HandleBinLanded(protocol.BinLanded{BinID: 77, CoreNodeName: node.CoreNodeName, Count: 22, Epoch: 3,
		PayloadCode: "WIDGET-A", PayloadKnown: true, PlacedSeq: 1})
	rt, err := db.GetProcessNodeRuntime(nodeID)
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	if rt.ActiveBinID == nil || *rt.ActiveBinID != 77 || rt.RemainingUOPCached != 22 {
		t.Errorf("after the landing the seat holds bin %v counting %d, want bin 77 counting its 22",
			rt.ActiveBinID, rt.RemainingUOPCached)
	}
}
