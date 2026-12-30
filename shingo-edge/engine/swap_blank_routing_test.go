package engine

import (
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/engine/changeover"
	"shingoedge/store"
	"shingoedge/store/processes"
)

// A LINE'S BLANK ROUTING. A row saved before the save asked for both ends, or
// written around it, reaches the station with one blank: the outbound
// destination, where the old carrier goes, or the inbound source, where the new
// one comes from. Core refuses at intake a step that names neither, so REQUEST
// refuses each in one sentence that names the mode, and no other order the line
// makes is sent without a source.

// swapModes is every mode BuildSwapDispatch builds.
var swapModes = []protocol.SwapMode{
	protocol.SwapModeSingleRobot,
	protocol.SwapModeTwoRobot,
	protocol.SwapModeTwoRobotPressIndex,
	protocol.SwapModeSequential,
}

// TestBuildSwapDispatch_EveryModeRefusesABlankRoutingEnd: each swap mode, for
// both roles, refuses a blank outbound destination and a blank inbound source,
// each in one sentence that names the mode.
//
// Scar: Sequential A/B and 1-Robot Swap sent the robot a dropoff with no node.
func TestBuildSwapDispatch_EveryModeRefusesABlankRoutingEnd(t *testing.T) {
	t.Parallel()
	ends := []struct {
		name, says string
		blank      func(*processes.NodeClaim)
	}{
		{"no_destination", "requires an outbound destination (where the old bin goes)",
			func(c *processes.NodeClaim) { c.OutboundDestination = "" }},
		{"no_source", "requires an inbound source (where the new bin comes from)",
			func(c *processes.NodeClaim) { c.InboundSource = "" }},
	}
	for _, role := range []protocol.ClaimRole{protocol.ClaimRoleProduce, protocol.ClaimRoleConsume} {
		for _, mode := range swapModes {
			for _, end := range ends {
				t.Run(string(role)+"/"+string(mode)+"/"+end.name, func(t *testing.T) {
					t.Parallel()
					c := dispatchClaim(mode)
					c.Role = role
					end.blank(c)
					d, err := BuildSwapDispatch(dispatchNode(), c)
					if err == nil {
						t.Fatalf("a swap with %s was accepted: %+v", end.name, d.Orders)
					}
					if d != nil {
						t.Errorf("a refused dispatch came back with legs: %+v", d)
					}
					want := "node CORE-NODE: " + swapModeWordFor(mode) + " " + end.says
					if err.Error() != want {
						t.Errorf("refusal = %q\n           want %q (one sentence for every mode)", err.Error(), want)
					}
				})
			}
		}
	}
}

// blankSources turns every stored claim into a row saved before the save asked
// for a source.
func blankSources(t *testing.T, db *store.DB) {
	t.Helper()
	_, err := db.DB.Exec(`UPDATE style_node_claims SET inbound_source = ''`)
	testutil.MustNoErr(t, err, "blank the source")
}

// TestABlankSource_HoldsEveryOrderTheLineMakes: beside the swap REQUEST makes,
// each order a line makes for a row with no inbound source stays at the
// station: Robot 3's follow-on, SEND BACK (both of its orders), a Sequential
// position's Order B, and the kept spot's refill, whose tile says why.
func TestABlankSource_HoldsEveryOrderTheLineMakes(t *testing.T) {
	t.Parallel()
	t.Run("Robot 3's follow-on", func(t *testing.T) {
		t.Parallel()
		eng, db, nodeID, _, r2 := robot3Pair(t, protocol.RefillByOwnRobot)
		blankSources(t, db)
		eng.HandleBinPickedUp(r2.UUID, 501, "INDEX-B")
		if got := followOnsTo(t, db, nodeID, "INDEX-B"); len(got) != 0 {
			t.Errorf("the lift ordered a bin from %q, want none ordered from nowhere", got[0].SourceNode)
		}
	})
	t.Run("SEND BACK", func(t *testing.T) {
		t.Parallel()
		c := seedSendBackPress(t, testEngineDB(t))
		blankSources(t, c.db)
		_, err := c.eng.SendBack(c.press, drawn(c.eng, c.outside))
		if want := sbPress + ": Index Swap requires an inbound source"; err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("SEND BACK = %v, want refused naming %q", err, want)
		}
		rows, err := c.db.ListActiveOrdersByProcessNode(c.outside)
		testutil.MustNoErr(t, err, "the outside's orders")
		if len(rows) != 0 {
			t.Errorf("a refused SEND BACK made %d orders, want neither the move nor the pull", len(rows))
		}
	})
	t.Run("a Sequential position's Order B", func(t *testing.T) {
		t.Parallel()
		db := testEngineDB(t)
		nodeID := seedLineSwapClaim(t, db, "SEQN", protocol.SwapModeSequential)
		eng := testEngine(t, db)
		eng.wireEventHandlers()
		res, err := eng.RequestNodeMaterial(nodeID, 1)
		testutil.MustNoErr(t, err, "REQUEST")
		rt, err := db.GetProcessNodeRuntime(nodeID)
		testutil.MustNoErr(t, err, "runtime")
		if rt.ActiveOrderID == nil {
			t.Fatalf("fixture: REQUEST left no Order A (%+v)", res)
		}
		blankSources(t, db)
		releaseAtLine(t, eng, *rt.ActiveOrderID, nodeID)
		if got := ordersDroppingAt(t, db, "SEQN-LINE"); len(got) != 0 {
			t.Errorf("the release made Order B %v with no place to fetch from, want none", got)
		}
	})
	t.Run("the kept spot's refill", func(t *testing.T) {
		t.Parallel()
		eng, db, _ := keeperCell(t)
		blankSources(t, db)
		if asks := sweeps(t, eng, 1); len(asks) != 0 {
			t.Errorf("Core was asked for %+v, want nothing asked with no place to fetch from", asks)
		}
		if w := eng.KeepStagedNote(ksLine); w.Note != "No inbound source is set for this line." {
			t.Errorf("board word = %+v, want it to say which place is missing", w)
		}
	})
}

// TestABlankSource_TheChangeoverGoesOnWithoutTheOrder: START into a style whose
// row names no inbound source goes on where the trip needs no source of its own
// (rule 13's fields), and the position's orders wait: its task is in error,
// saying which place is missing. With the source filled in, Retry makes them.
func TestABlankSource_TheChangeoverGoesOnWithoutTheOrder(t *testing.T) {
	t.Parallel()
	type scenario func(*testing.T, *store.DB) (processID, nodeID, fromStyleID, toStyleID int64)
	swapOf := func(mode protocol.SwapMode) scenario {
		return func(t *testing.T, db *store.DB) (int64, int64, int64, int64) {
			return seedPhase3SwapScenarioMode(t, db, mode)
		}
	}
	for name, seed := range map[string]scenario{
		"an add":                seedAddNodeScenario,
		"a staged 1-Robot Swap": swapOf(protocol.SwapModeSingleRobot),
		"a staged 2-Robot Swap": swapOf(protocol.SwapModeTwoRobot),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			db := testEngineDB(t)
			processID, nodeID, _, toStyleID := seed(t, db)
			blankSources(t, db)
			eng := testEngine(t, db)
			eng.wireEventHandlers()
			co, _ := startChangeover(t, eng, db, processID, toStyleID)
			task, err := db.GetChangeoverNodeTaskByNode(co.ID, nodeID)
			testutil.MustNoErr(t, err, "the node's task")
			if task.State != domain.NodeTaskError || !strings.Contains(task.SkipNote, "the entering style's Inbound source") {
				t.Errorf("the task is %s, reason %q; want an error naming the entering style's inbound source", task.State, task.SkipNote)
			}
			live, err := db.ListActiveOrdersByProcessNode(nodeID)
			testutil.MustNoErr(t, err, "the position's orders")
			if len(live) != 0 {
				t.Fatalf("START made %d orders at the position, want none", len(live))
			}

			_, err = db.DB.Exec(`UPDATE style_node_claims SET inbound_source = 'SOURCE-NEW' WHERE style_id = ?`, toStyleID)
			testutil.MustNoErr(t, err, "fill the source in")
			testutil.MustNoErr(t, eng.ReplanChangeoverNode(processID, nodeID), "Retry")
			if live, err = db.ListActiveOrdersByProcessNode(nodeID); err != nil || len(live) == 0 {
				t.Errorf("Retry with the source filled in made %d orders (%v), want the position's", len(live), err)
			}
		})
	}
}

// TestABlankSource_ALoadersAddIsNotHeld: a loader's claim keeps its own rule for
// a blank source, so the changeover plans its add as it did.
func TestABlankSource_ALoadersAddIsNotHeld(t *testing.T) {
	t.Parallel()
	for mode, held := range map[protocol.SwapMode]bool{protocol.SwapModeManualSwap: false, protocol.SwapModeTwoRobot: true} {
		to := &processes.NodeClaim{CoreNodeName: "N1", Role: protocol.ClaimRoleConsume, SwapMode: mode, PayloadCode: "PART-X"}
		a := planNodeActionIn(changeoverPlaces{}, toolingAt{}, ChangeoverNodeDiff{CoreNodeName: "N1", Situation: SituationAdd, ToClaim: to},
			&processes.Node{ID: 1, Name: "N1"}, false, nil)
		if (a.Err != nil) != held || a.SupplyOrder == nil {
			t.Errorf("%s: the add is planned with error %v, order %v; want held = %v", mode, a.Err, a.SupplyOrder, held)
		}
	}
}

// TestRefill_AProduceChangeoverAsksForAnEmptyWithOrWithoutASource: a position the
// new style adds, held for a tool change, wants an empty at a produce line
// whatever its source says, and so does a changeover's leg built by hand.
//
// Scar: with a blank source the held add lost the empty, and asked for a full.
func TestRefill_AProduceChangeoverAsksForAnEmptyWithOrWithoutASource(t *testing.T) {
	t.Parallel()
	for _, source := range []string{"IN", ""} {
		for _, staging := range []string{"IN-STG", ""} {
			for _, empty := range []bool{true, false} {
				a := changeover.NodeAction{CoreNodeName: "N1", SupplyOrder: &changeover.OrderSpec{Retrieve: &changeover.RetrieveOrderSpec{
					RetrieveEmpty: empty, SourceNode: source, DeliveryNode: "N1", PayloadCode: "PART-X"}}}
				holdInbound(&a, staging, "")
				for _, s := range a.SupplyOrder.Complex.Steps {
					if s.Action == protocol.ActionPickup && s.Empty != empty {
						t.Errorf("an add from %q held at %q lifts an empty: %v, want %v", source, staging, s.Empty, empty)
					}
				}
			}
		}
		to := &processes.NodeClaim{CoreNodeName: "N1", Role: protocol.ClaimRoleProduce, PayloadCode: "PART-X", InboundSource: source}
		a := changeover.NodeAction{SupplyOrder: complexSpecWithPayload("N1", "N1",
			[]protocol.ComplexOrderStep{{Action: protocol.ActionPickup, Node: source, Takes: protocol.TakesNew}}, true, "PART-X")}
		markChangeoverRefillEmpty(&a, nil, to)
		if !a.SupplyOrder.Complex.Steps[0].Empty {
			t.Errorf("a changeover's refill from %q asks for a full, want an empty", source)
		}
	}
}

// swapModeWordFor is the page's name for a mode, as the refusal says it.
func swapModeWordFor(mode protocol.SwapMode) string {
	return map[protocol.SwapMode]string{
		protocol.SwapModeSingleRobot:        "1‑Robot Swap",
		protocol.SwapModeTwoRobot:           "2‑Robot Swap",
		protocol.SwapModeTwoRobotPressIndex: "Index Swap",
		protocol.SwapModeSequential:         "Sequential A/B",
	}[mode]
}

// refillPickups is every pickup a mode's request makes at its inbound source:
// with the source blank, the pickups that name no node. Sequential A/B's fetch
// is its Order B, made at Order A's release (BuildSequentialBackfillSteps).
func refillPickups(t *testing.T, c *processes.NodeClaim) []protocol.ComplexOrderStep {
	t.Helper()
	var steps []protocol.ComplexOrderStep
	switch {
	case c.InboundSource == "": // the door refuses it; the pickup itself is the builder's
		return []protocol.ComplexOrderStep{refillPickup(c, c)}
	case c.SwapMode == protocol.SwapModeSequential:
		steps = BuildSequentialBackfillSteps(c)
	default:
		d, err := BuildSwapDispatch(dispatchNode(), c)
		testutil.MustNoErr(t, err, "BuildSwapDispatch")
		steps = append(append(steps, d.steps(0)...), d.steps(1)...)
	}
	var out []protocol.ComplexOrderStep
	for _, s := range steps {
		if s.Action == protocol.ActionPickup && s.Node == c.InboundSource {
			out = append(out, s)
		}
	}
	return out
}

func TestRefill_AProduceRefillAsksForAnEmptyWithOrWithoutASource(t *testing.T) {
	t.Parallel()
	for _, mode := range swapModes {
		for _, source := range []string{"INBOUND-SRC", ""} {
			mode, source := mode, source
			t.Run(string(mode)+"/source="+source, func(t *testing.T) {
				t.Parallel()
				c := dispatchClaim(mode)
				c.InboundSource = source
				pickups := refillPickups(t, c)
				if len(pickups) == 0 {
					t.Fatalf("no refill pickup at the inbound source %q", source)
				}
				for _, p := range pickups {
					if !p.Empty {
						t.Errorf("produce refill pickup at %q asks for a FULL bin of the part (Empty=false): Core would hunt stock where the position needs an empty", source)
					}
				}
			})
		}
	}
}

func TestRefill_AConsumeRefillAsksForItsPartWithOrWithoutASource(t *testing.T) {
	t.Parallel()
	for _, mode := range swapModes {
		for _, source := range []string{"INBOUND-SRC", ""} {
			mode, source := mode, source
			t.Run(string(mode)+"/source="+source, func(t *testing.T) {
				t.Parallel()
				c := dispatchClaim(mode)
				c.Role = protocol.ClaimRoleConsume
				c.InboundSource = source
				for _, p := range refillPickups(t, c) {
					if p.Empty {
						t.Errorf("consume refill pickup at %q asks for an empty: a consume position takes a full of its part", source)
					}
				}
			})
		}
	}
}
