// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.

package engine

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/corecopy"
	"shingoedge/domain"
	"shingoedge/store/processes"
)

// Quality containment's engine verbs, against a stubbed Core (the same
// httptest pattern core_client_error_test.go pins) and a real SQLite store:
//
//	SendBinToQualityHold   — the station's hold: the bin at a produce node
//	                       with a containment route walks into it by a move
//	                       naming the bin and asking for its hold, and the
//	                       double-tap guard refuses a
//	                       second tap while a move is in flight.
//	ReleaseFromContainment — Verify Good: the bin must still be standing at
//	                       the containment node, the claim's outbound is the
//	                       release target, and an ambiguous claim set is
//	                       refused rather than guessed.
//
// The Core stub answers /api/telemetry/bin-quality-hold (recorded, asserted).
// What stands at a node is the bins table's (holdActableBins), and at a
// containment node the containment copy's (holdActableContainment).

type holdStubCore struct {
	mu      sync.Mutex
	holds   []int64
	unholds []int64
}

func (s *holdStubCore) server() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		switch {
		case r.URL.Path == "/api/telemetry/bin-quality-hold":
			var body struct {
				BinID int64 `json:"bin_id"`
				Hold  bool  `json:"hold"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.Hold {
				s.holds = append(s.holds, body.BinID)
			} else {
				s.unholds = append(s.unholds, body.BinID)
			}
			_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
		default:
			http.NotFound(w, r)
		}
	}))
}

func (s *holdStubCore) holdCalls() (holds, unholds []int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int64(nil), s.holds...), append([]int64(nil), s.unholds...)
}

// seedHoldNode seeds a process + active style + one produce node whose claim
// declares a containment route, the shape the station's hold button needs.
func seedHoldNode(t *testing.T, db interface {
	CreateProcess(string, string, string, string, bool) (int64, error)
	CreateStyle(string, string, int64) (int64, error)
	SetActiveStyle(int64, *int64) error
	CreateProcessNode(processes.NodeInput) (int64, error)
	UpsertStyleNodeClaim(domain.CoreNodeKinds, processes.NodeClaimInput) (int64, error)
	EnsureProcessNodeRuntime(int64) (*processes.RuntimeState, error)
}, coreNode string) int64 {
	t.Helper()
	processID, err := db.CreateProcess("HOLD-PROC", "quality hold", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	nodeID, err := db.CreateProcessNode(processes.NodeInput{
		ProcessID: processID, CoreNodeName: coreNode, Code: "HN1", Name: "Hold Node", Sequence: 1, Enabled: true,
	})
	testutil.MustNoErr(t, err, "create node")
	styleID, err := db.CreateStyle("HOLD-STYLE", "", processID)
	testutil.MustNoErr(t, err, "create style")
	var active = styleID
	testutil.MustNoErr(t, db.SetActiveStyle(processID, &active), "set active")
	_, err = db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID: styleID, CoreNodeName: coreNode, Role: "produce",
		SwapMode: "two_robot_press_index", PayloadCode: "PART-HOLD", UOPCapacity: 30,
		PairedCoreNode: coreNode + "-B", OutboundDestination: "FG-1",
		ContainmentDestination: "CONT-1",
		InboundSource:          "SRC-GROUP",
	})
	testutil.MustNoErr(t, err, "upsert claim")
	if _, err := db.EnsureProcessNodeRuntime(nodeID); err != nil {
		t.Fatalf("runtime: %v", err)
	}
	return nodeID
}

func TestSendBinToQualityHold_HoldsThePresentBin(t *testing.T) {
	t.Parallel()
	eng := newCoverageEngine(t)
	stub := &holdStubCore{}
	srv := stub.server()
	t.Cleanup(srv.Close)
	bridgeCore(t, eng, srv.URL)

	nodeID := seedHoldNode(t, eng.db, "PLN-HOLD")
	holdActableBins(t, eng, protocol.NodeBinsRow{Node: "PLN-HOLD", BinID: 42, PayloadCode: "PART-HOLD", Occupied: true})

	order, err := eng.SendBinToQualityHold(nodeID, drawn(eng, nodeID), "station-3")
	testutil.MustNoErr(t, err, "SendBinToQualityHold")
	if order.SourceNode != "PLN-HOLD" || order.DeliveryNode != "CONT-1" {
		t.Errorf("order = %s → %s, want PLN-HOLD → CONT-1", order.SourceNode, order.DeliveryNode)
	}
	if order.PayloadCode != "PART-HOLD" {
		t.Errorf("payload = %q, want PART-HOLD carried", order.PayloadCode)
	}
	// The hold is one Core act: the move names bin 42 and asks for its hold,
	// and no separate marker call is made (it was one, best-effort, before).
	if holds, _ := stub.holdCalls(); len(holds) != 0 {
		t.Errorf("hold marker calls = %v, want none: the move carries the hold", holds)
	}
	moves := moveRequestsFrom(t, eng, "PLN-HOLD")
	if len(moves) != 1 || moves[0].BinID != 42 || moves[0].QualityHoldBy != "station-3" {
		t.Errorf("hold moves = %+v, want one naming bin 42 held by station-3", moves)
	}
}

func TestSendBinToQualityHold_RefusesWithoutRouteOrBin(t *testing.T) {
	t.Parallel()
	eng := newCoverageEngine(t)
	stub := &holdStubCore{}
	srv := stub.server()
	t.Cleanup(srv.Close)
	bridgeCore(t, eng, srv.URL)

	nodeID := seedHoldNode(t, eng.db, "PLN-HOLD2")

	// Nothing held in the bins table: refused with the waiting-on-Core sentence
	// (site 8 of the reads), and nothing is moved.
	if _, err := eng.SendBinToQualityHold(nodeID, drawn(eng, nodeID), "s"); err == nil ||
		err.Error() != "Core has not answered for PLN-HOLD2, nothing was done" {
		t.Errorf("hold with no table: err = %v, want the waiting-on-Core sentence", err)
	}

	// No bin at the node: nothing to hold.
	holdActableBins(t, eng, protocol.NodeBinsRow{Node: "PLN-HOLD2"},
		protocol.NodeBinsRow{Node: "PLN-NOROUTE", BinID: 7, PayloadCode: "PART-X", Occupied: true})
	if _, err := eng.SendBinToQualityHold(nodeID, drawn(eng, nodeID), "s"); err == nil || !strings.Contains(err.Error(), "no bin at node") {
		t.Errorf("hold with no bin: err = %v, want the no-bin refusal", err)
	}
	if moves := moveRequestsFrom(t, eng, "PLN-HOLD2"); len(moves) != 0 {
		t.Errorf("refused holds created moves: %+v", moves)
	}

	// A bin, but the claim has no containment route (reseed without one).
	processID, err := eng.db.CreateProcess("HOLD-PROC-NOROUTE", "", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	node2, err := eng.db.CreateProcessNode(processes.NodeInput{
		ProcessID: processID, CoreNodeName: "PLN-NOROUTE", Code: "HN2", Name: "No Route", Sequence: 1, Enabled: true,
	})
	testutil.MustNoErr(t, err, "create node")
	styleID, err := eng.db.CreateStyle("HOLD-STYLE-NOROUTE", "", processID)
	testutil.MustNoErr(t, err, "create style")
	var active = styleID
	_ = eng.db.SetActiveStyle(processID, &active)
	_, err = eng.db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID: styleID, CoreNodeName: "PLN-NOROUTE", Role: "produce",
		SwapMode: "two_robot_press_index", PayloadCode: "PART-X", UOPCapacity: 10,
		PairedCoreNode: "PLN-NOROUTE-B", OutboundDestination: "FG-9",
		InboundSource: "SRC-GROUP",
	})
	testutil.MustNoErr(t, err, "upsert claim")
	_, err = eng.db.EnsureProcessNodeRuntime(node2)
	testutil.MustNoErr(t, err, "ensure runtime")
	// (the table holds a bin at PLN-NOROUTE, above)
	_, err = eng.SendBinToQualityHold(node2, drawn(eng, node2), "s")
	if err == nil || !strings.Contains(err.Error(), "no containment destination") {
		t.Errorf("err = %v, want the configure-the-claim refusal", err)
	}
}

func TestReleaseFromContainment_AmbiguityAndHappyPath(t *testing.T) {
	t.Parallel()
	eng := newCoverageEngine(t)
	stub := &holdStubCore{}
	srv := stub.server()
	t.Cleanup(srv.Close)
	bridgeCore(t, eng, srv.URL)

	nodeID := seedHoldNode(t, eng.db, "PLN-REL")
	// The containment node is a registered process node too (the floor
	// registers it; the release move is keyed on its process-node id).
	parent, err := eng.db.GetProcessNode(nodeID)
	testutil.MustNoErr(t, err, "read seeded node")
	contID, err := eng.db.CreateProcessNode(processes.NodeInput{
		ProcessID: parent.ProcessID, CoreNodeName: "CONT-1", Code: "CN1", Name: "Containment", Sequence: 2, Enabled: true,
	})
	testutil.MustNoErr(t, err, "create containment node")
	_, err = eng.db.EnsureProcessNodeRuntime(contID)
	testutil.MustNoErr(t, err, "ensure runtime")

	// Happy path: the bin is standing at the containment node.
	holdActableContainment(t, eng, protocol.ContainmentDestination{Node: "CONT-1", Children: []string{},
		Bins: []protocol.ContainmentBin{{Node: "CONT-1", BinID: 42, PayloadCode: "PART-HOLD"}}})
	order, err := eng.ReleaseFromContainment("CONT-1", drawnHeld(eng, 42), "quality")
	testutil.MustNoErr(t, err, "ReleaseFromContainment")
	if order.SourceNode != "CONT-1" || order.DeliveryNode != "FG-1" {
		t.Errorf("order = %s → %s, want CONT-1 → FG-1", order.SourceNode, order.DeliveryNode)
	}
	// The release is one Core act: the move names bin 42 and asks for the end of
	// its hold, and no separate marker call is made (it was one, best-effort).
	if holds, unholds := stub.holdCalls(); len(holds)+len(unholds) != 0 {
		t.Errorf("hold marker calls = %v and %v, want none: the move carries the release", holds, unholds)
	}
	if moves := moveRequestsFrom(t, eng, "CONT-1"); len(moves) != 1 || moves[0].BinID != 42 || !moves[0].QualityRelease {
		t.Errorf("release moves = %+v, want one naming bin 42 and releasing it", moves)
	}
	// The bin reaches the FG drop: the next press is for another bin's stay.
	testutil.MustNoErr(t, eng.db.UpdateOrderStatus(order.ID, string(protocol.StatusConfirmed)), "the release confirmed")

	// Stale screen: the bin is gone from the node — refused, not walked.
	holdActableContainment(t, eng, protocol.ContainmentDestination{Node: "CONT-1", Children: []string{}, Bins: []protocol.ContainmentBin{}})
	if _, err := eng.ReleaseFromContainment("CONT-1", drawnHeld(eng, 42), "quality"); err == nil ||
		!strings.Contains(err.Error(), "not at") {
		t.Errorf("err = %v, want the stale-screen refusal", err)
	}

	// A SHARED hold group is legitimate: a second producer routes its
	// contained bins to the same spot with a DIFFERENT outbound, and the
	// BIN'S PAYLOAD disambiguates the release. The PART-HOLD bin still
	// releases to FG-1 (its own producer's outbound) despite the second
	// claim covering the same node.
	otherProc, err := eng.db.CreateProcess("HOLD-PROC-B", "", "", "", false)
	testutil.MustNoErr(t, err, "create second process")
	otherStyle, err := eng.db.CreateStyle("HOLD-STYLE-B", "", otherProc)
	testutil.MustNoErr(t, err, "create second style")
	_, err = eng.db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID: otherStyle, CoreNodeName: "PLN-OTHER", Role: "produce",
		SwapMode: "two_robot_press_index", PayloadCode: "PART-OTHER", UOPCapacity: 5,
		PairedCoreNode: "PLN-OTHER-B", OutboundDestination: "FG-2",
		ContainmentDestination: "CONT-1",
		InboundSource:          "SRC-GROUP",
	})
	testutil.MustNoErr(t, err, "upsert second producer's claim")
	holdActableContainment(t, eng, protocol.ContainmentDestination{Node: "CONT-1", Children: []string{},
		Bins: []protocol.ContainmentBin{{Node: "CONT-1", BinID: 42, PayloadCode: "PART-HOLD"}}})
	order2, err := eng.ReleaseFromContainment("CONT-1", drawnHeld(eng, 42), "quality")
	testutil.MustNoErr(t, err, "release through a shared group")
	if order2.DeliveryNode != "FG-1" {
		t.Errorf("shared-group release went to %s, want FG-1 (the bin's payload picks the outbound)", order2.DeliveryNode)
	}
	testutil.MustNoErr(t, eng.db.UpdateOrderStatus(order2.ID, string(protocol.StatusConfirmed)), "the second release confirmed")

	// The other payload's bin releases to the OTHER producer's outbound.
	holdActableContainment(t, eng, protocol.ContainmentDestination{Node: "CONT-1", Children: []string{},
		Bins: []protocol.ContainmentBin{{Node: "CONT-1", BinID: 99, PayloadCode: "PART-OTHER"}}})
	order3, err := eng.ReleaseFromContainment("CONT-1", drawnHeld(eng, 99), "quality")
	testutil.MustNoErr(t, err, "release the second payload")
	if order3.DeliveryNode != "FG-2" {
		t.Errorf("PART-OTHER release went to %s, want FG-2", order3.DeliveryNode)
	}

	// A copy that may not be decided from (Core has not answered for longer
	// than the decision rule allows) refuses with its sentence, and nothing
	// is walked (site 9 of the reads: the containment copy, under Actable).
	before := len(moveRequestsFrom(t, eng, "CONT-1"))
	eng.feeds.now = func() time.Time { return time.Now().Add(corecopy.ActableAckWithin + time.Second) }
	_, err = eng.ReleaseFromContainment("CONT-1", drawnHeld(eng, 99), "quality")
	if err == nil || err.Error() != "Core has not answered for CONT-1, nothing was done" {
		t.Errorf("not actable: err = %v, want the waiting-on-Core sentence", err)
	}
	if after := len(moveRequestsFrom(t, eng, "CONT-1")); after != before {
		t.Errorf("not actable: moves %d → %d, want none created", before, after)
	}
}

// TestRecallContainedPayload_EachMoveNamesItsBinAndHold: the recall walks a
// contained bin from its FG outbound into containment by a move that names the
// bin and asks for its hold, as the station's hold does; no separate marker
// call is made. A place two lines send their bins to is walked once.
func TestRecallContainedPayload_EachMoveNamesItsBinAndHold(t *testing.T) {
	t.Parallel()
	eng := newCoverageEngine(t)
	stub := &holdStubCore{}
	srv := stub.server()
	t.Cleanup(srv.Close)
	bridgeCore(t, eng, srv.URL)

	lineID := seedHoldNode(t, eng.db, "PLN-RECALL")
	line, err := eng.db.GetProcessNode(lineID)
	testutil.MustNoErr(t, err, "the line")
	proc, err := eng.db.GetProcess(line.ProcessID)
	testutil.MustNoErr(t, err, "the line's process")
	_, err = eng.db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID: *proc.ActiveStyleID, CoreNodeName: "PLN-RECALL-2", Role: "produce", SwapMode: "two_robot_press_index",
		PayloadCode: "PART-HOLD", UOPCapacity: 30, PairedCoreNode: "PLN-RECALL-2-B", OutboundDestination: "FG-1",
		ContainmentDestination: "CONT-1", InboundSource: "SRC-GROUP",
	})
	testutil.MustNoErr(t, err, "a second line of the part, to the same outbound")
	procID, err := eng.db.CreateProcess("FG-PROC", "fg", "", "", false)
	testutil.MustNoErr(t, err, "fg process")
	_, err = eng.db.CreateProcessNode(processes.NodeInput{ProcessID: procID, CoreNodeName: "FG-1", Code: "FG1",
		Name: "FG outbound", Sequence: 1, Enabled: true})
	testutil.MustNoErr(t, err, "fg node")
	// Nothing held in the bins table: the claim's refusal is the waiting-on-Core
	// sentence, and nothing is recalled (site 10 of the reads).
	created, refusals, err := eng.RecallContainedPayload("PART-HOLD", "quality-lead")
	testutil.MustNoErr(t, err, "RecallContainedPayload, no table")
	if created != 0 || len(refusals) != 1 || refusals[0] != "Core has not answered for FG-1, nothing was done" {
		t.Fatalf("recall with no table = %d created, refusals %v, want none and the waiting-on-Core sentence", created, refusals)
	}

	holdActableBins(t, eng, protocol.NodeBinsRow{Node: "FG-1", BinID: 43, PayloadCode: "PART-HOLD", Occupied: true})
	created, refusals, err = eng.RecallContainedPayload("PART-HOLD", "quality-lead")
	testutil.MustNoErr(t, err, "RecallContainedPayload")
	if created != 1 || len(refusals) != 0 {
		t.Fatalf("recall = %d created, refusals %v, want one", created, refusals)
	}
	if holds, _ := stub.holdCalls(); len(holds) != 0 {
		t.Errorf("hold marker calls = %v, want none: the move carries the hold", holds)
	}
	moves := moveRequestsFrom(t, eng, "FG-1")
	if len(moves) != 1 || moves[0].BinID != 43 || moves[0].QualityHoldBy != "quality-lead" || moves[0].DeliveryNode != "CONT-1" {
		t.Errorf("recall moves = %+v, want one to CONT-1 naming bin 43 held by quality-lead", moves)
	}
}

// TestQualityHold_EachMoveNamesTheBinOnTheFloorAtThePress: QUALITY HOLD walks
// the bin on the line into containment, and VERIFY GOOD walks it back out.
// Each move names the bin that stood at its node when the button was pressed,
// so a move Core reads late lifts that bin or none, not another of its part
// set down there since. QUALITY HOLD at a curtained line is a complex order,
// and its pickup names the bin.
func TestQualityHold_EachMoveNamesTheBinOnTheFloorAtThePress(t *testing.T) {
	t.Parallel()
	eng := newCoverageEngine(t)
	stub := &holdStubCore{}
	srv := stub.server()
	t.Cleanup(srv.Close)
	bridgeCore(t, eng, srv.URL)
	lineID := seedHoldNode(t, eng.db, "PLN-NAMES")
	line, err := eng.db.GetProcessNode(lineID)
	testutil.MustNoErr(t, err, "read the line's node")
	contID, err := eng.db.CreateProcessNode(processes.NodeInput{ProcessID: line.ProcessID, CoreNodeName: "CONT-1",
		Code: "CN1", Name: "Containment", Sequence: 2, Enabled: true})
	testutil.MustNoErr(t, err, "create the containment node")
	_, err = eng.db.EnsureProcessNodeRuntime(contID)
	testutil.MustNoErr(t, err, "ensure runtime")

	for _, press := range []struct {
		name, node string
		press      func(t *testing.T) error
	}{
		{"QUALITY HOLD", "PLN-NAMES", func(t *testing.T) error {
			holdActableBins(t, eng, protocol.NodeBinsRow{Node: "PLN-NAMES", BinID: 42, PayloadCode: "PART-HOLD", Occupied: true})
			_, err := eng.SendBinToQualityHold(lineID, drawn(eng, lineID), "quality")
			return err
		}},
		{"VERIFY GOOD", "CONT-1", func(t *testing.T) error {
			holdActableContainment(t, eng, protocol.ContainmentDestination{Node: "CONT-1", Children: []string{},
				Bins: []protocol.ContainmentBin{{Node: "CONT-1", BinID: 42, PayloadCode: "PART-HOLD"}}})
			_, err := eng.ReleaseFromContainment("CONT-1", drawnHeld(eng, 42), "quality")
			return err
		}},
	} {
		t.Run(press.name, func(t *testing.T) {
			testutil.MustNoErr(t, press.press(t), press.name)
			moves := moveRequestsFrom(t, eng, press.node)
			if len(moves) != 1 {
				t.Fatalf("%s sent %d moves from %s, want 1", press.name, len(moves), press.node)
			}
			if m := moves[0]; m.BinID != 42 {
				t.Errorf("%s's move %s to %s names bin %d (0 is none), want 42, the bin on the floor when it was pressed",
					press.name, m.SourceNode, m.DeliveryNode, m.BinID)
			}
		})
	}
	t.Run("QUALITY HOLD at a curtained line", func(t *testing.T) {
		moves, err := eng.db.ListActiveOrdersByProcessNodeAndType(lineID, protocol.OrderTypeMove)
		testutil.MustNoErr(t, err, "the plain hold's move")
		for _, m := range moves {
			testutil.MustNoErr(t, eng.db.UpdateOrderStatus(m.ID, string(protocol.StatusConfirmed)), "the plain hold ended")
		}
		testutil.MustNoErr(t, eng.db.SetProcessNodeCurtain(lineID, true, "SYN-PLC", "SYN-CURTAIN", boolPtr(true)), "the curtain")
		_, err = eng.SendBinToQualityHold(lineID, drawn(eng, lineID), "quality")
		testutil.MustNoErr(t, err, "QUALITY HOLD")
		sent := findOutboxByType(t, eng.db, protocol.TypeComplexOrderRequest)
		if len(sent) != 1 {
			t.Fatalf("%d complex orders sent, want the hold's one", len(sent))
		}
		var env protocol.Envelope
		testutil.MustNoErr(t, json.Unmarshal(sent[0].Payload, &env), "the envelope")
		var req protocol.ComplexOrderRequest
		testutil.MustNoErr(t, env.DecodePayload(&req), "the hold's request")
		lifts := 0
		for _, s := range req.Steps {
			if s.Action != protocol.ActionPickup {
				continue
			}
			lifts++
			if s.BinID != 42 || s.Takes != protocol.TakesOld {
				t.Errorf("the hold's pickup at %s names bin %d (0 is none) and takes %q, want 42, the old bin", s.Node, s.BinID, s.Takes)
			}
		}
		if lifts != 1 {
			t.Errorf("the hold lifts %d times, want once: %+v", lifts, req.Steps)
		}
		if holds, _ := stub.holdCalls(); req.QualityHoldBy != "quality" || len(holds) != 0 {
			t.Errorf("the request asks for a hold by %q and %v marker calls went beside it, want quality's and none", req.QualityHoldBy, holds)
		}
	})
}

// TestReleaseFromContainment_ASecondTapSendsNoSecondRobot: VERIFY GOOD tapped
// again while its move is live is refused, as QUALITY HOLD's second tap is, and
// clears no hold; once the move has ended the button works again. While Core has
// not taken the move the answer says so: TestOrderButton_WhileCoreIsSilent.
func TestReleaseFromContainment_ASecondTapSendsNoSecondRobot(t *testing.T) {
	t.Parallel()
	eng := newCoverageEngine(t)
	stub := &holdStubCore{}
	srv := stub.server()
	t.Cleanup(srv.Close)
	bridgeCore(t, eng, srv.URL)
	line, err := eng.db.GetProcessNode(seedHoldNode(t, eng.db, "PLN-TAP"))
	testutil.MustNoErr(t, err, "read the line's node")
	contID, err := eng.db.CreateProcessNode(processes.NodeInput{ProcessID: line.ProcessID, CoreNodeName: "CONT-1",
		Code: "CN1", Name: "Containment", Sequence: 2, Enabled: true})
	testutil.MustNoErr(t, err, "create the containment node")
	_, err = eng.db.EnsureProcessNodeRuntime(contID)
	testutil.MustNoErr(t, err, "ensure runtime")
	holdActableContainment(t, eng, protocol.ContainmentDestination{Node: "CONT-1", Children: []string{},
		Bins: []protocol.ContainmentBin{{Node: "CONT-1", BinID: 42, PayloadCode: "PART-HOLD"}}})

	first, err := eng.ReleaseFromContainment("CONT-1", drawnHeld(eng, 42), "quality")
	testutil.MustNoErr(t, err, "VERIFY GOOD")
	testutil.MustNoErr(t, eng.db.UpdateOrderStatus(first.ID, string(protocol.StatusAcknowledged)), "Core takes the move")
	if _, err := eng.ReleaseFromContainment("CONT-1", drawnHeld(eng, 42), "quality"); err == nil || !strings.Contains(err.Error(), "already in flight") {
		t.Errorf("the second tap: err = %v, want the already-in-flight refusal", err)
	}
	if moves := moveRequestsFrom(t, eng, "CONT-1"); len(moves) != 1 || !moves[0].QualityRelease {
		t.Errorf("two taps sent %+v from CONT-1, want one move, releasing the bin", moves)
	}

	testutil.MustNoErr(t, eng.db.UpdateOrderStatus(first.ID, string(protocol.StatusCancelled)), "the move ended")
	_, err = eng.ReleaseFromContainment("CONT-1", drawnHeld(eng, 42), "quality")
	testutil.MustNoErr(t, err, "VERIFY GOOD once the first move has ended")
}

// TestQualityHold_TheMovesAreTheLiveNodes: the containment release and the
// recall key their move on the live process node of the name they act at
// (GetProcessNodeByCoreNodeName), never on a retired row that carried the name
// before it. Neither node is on a screen: a seat derived from the claims
// resolves as a person's does.
func TestQualityHold_TheMovesAreTheLiveNodes(t *testing.T) {
	t.Parallel()
	eng := newCoverageEngine(t)
	stub := &holdStubCore{}
	srv := stub.server()
	t.Cleanup(srv.Close)
	bridgeCore(t, eng, srv.URL)

	parent, err := eng.db.GetProcessNode(seedHoldNode(t, eng.db, "PLN-LIVE"))
	testutil.MustNoErr(t, err, "read seeded node")
	// liveAfterRetired retires a row at name and makes its live successor.
	liveAfterRetired := func(name, code string) int64 {
		old, err := eng.db.CreateProcessNode(processes.NodeInput{ProcessID: parent.ProcessID, CoreNodeName: name,
			Code: code + "0", Name: name + " old", Sequence: 2, Enabled: true})
		testutil.MustNoErr(t, err, "create the row retired")
		testutil.MustNoErr(t, eng.db.DeleteProcessNode(old), "retire it")
		live, err := eng.db.CreateProcessNode(processes.NodeInput{ProcessID: parent.ProcessID, CoreNodeName: name,
			Code: code + "1", Name: name, Sequence: 3, Enabled: true})
		testutil.MustNoErr(t, err, "create the live row")
		_, err = eng.db.EnsureProcessNodeRuntime(live)
		testutil.MustNoErr(t, err, "ensure runtime")
		return live
	}
	cont, fg := liveAfterRetired("CONT-1", "CN"), liveAfterRetired("FG-1", "FG")

	holdActableContainment(t, eng, protocol.ContainmentDestination{Node: "CONT-1", Children: []string{},
		Bins: []protocol.ContainmentBin{{Node: "CONT-1", BinID: 42, PayloadCode: "PART-HOLD"}}})
	order, err := eng.ReleaseFromContainment("CONT-1", drawnHeld(eng, 42), "quality")
	testutil.MustNoErr(t, err, "ReleaseFromContainment")
	if order.ProcessNodeID == nil || *order.ProcessNodeID != cont {
		t.Errorf("release move's process node = %s, want the live CONT-1 row %d", orderRef(order.ProcessNodeID), cont)
	}
	if rt := runtimeOf(t, eng, cont); rt.ActiveOrderID == nil || *rt.ActiveOrderID != order.ID {
		t.Errorf("live CONT-1 active order = %s, want the release move %d", orderRef(rt.ActiveOrderID), order.ID)
	}

	holdActableBins(t, eng, protocol.NodeBinsRow{Node: "FG-1", BinID: 43, PayloadCode: "PART-HOLD", Occupied: true})
	created, refusals, err := eng.RecallContainedPayload("PART-HOLD", "quality-lead")
	testutil.MustNoErr(t, err, "RecallContainedPayload")
	if created != 1 || len(refusals) != 0 {
		t.Fatalf("recall = %d created, refusals %v, want one", created, refusals)
	}
	moves, err := eng.db.ListActiveOrdersByProcessNodeAndType(fg, protocol.OrderTypeMove)
	testutil.MustNoErr(t, err, "list the live FG-1 row's moves")
	if len(moves) != 1 {
		t.Errorf("live FG-1 row's moves = %d, want the recall's one", len(moves))
	}
}

// moveRequestsFrom is the move order.requests out of node on the outbox.
func moveRequestsFrom(t *testing.T, eng *Engine, node string) []protocol.OrderRequest {
	t.Helper()
	var moves []protocol.OrderRequest
	for _, m := range findOutboxByType(t, eng.db, protocol.TypeOrderRequest) {
		var env protocol.Envelope
		testutil.MustNoErr(t, json.Unmarshal(m.Payload, &env), "unmarshal envelope")
		var req protocol.OrderRequest
		testutil.MustNoErr(t, env.DecodePayload(&req), "decode order request")
		if req.OrderType == protocol.OrderTypeMove && req.SourceNode == node {
			moves = append(moves, req)
		}
	}
	return moves
}
