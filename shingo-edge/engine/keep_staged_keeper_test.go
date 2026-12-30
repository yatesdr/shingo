package engine

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/orders"
	"shingoedge/store"
	"shingoedge/store/processes"
)

// THE KEEPER ON THE EDGE: when it asks Core to keep a spot (spare.keep), what it
// says, and which switch stops it. What the spot needs is Core's to decide
// (Core's dispatch/plan.KeepSpot). Most tests seed a keep-staged consume cell with a
// bare spot and a Core that answers the ask.

func holdingSwap(t *testing.T, db *store.DB, nodeID int64) {
	t.Helper()
	claim := keeperClaimByID(t, db, nodeID)
	a, _ := BuildTwoRobotSwapSteps(claim)
	leg := mkSwapLeg(t, db, nodeID, "floor-swap", a, "")
	testutil.MustNoErr(t, db.UpdateOrderStatus(leg.ID, string(protocol.StatusQueued)), "queued")
	testutil.MustNoErr(t, db.UpdateProcessNodeRuntimeOrders(nodeID, &leg.ID, nil), "slot")
}

// coreTakesTheSpare writes an order's plan as Core sends it back when its robot
// lifts the spare standing on spot: the fetch that names the spot lifts there,
// and the hop that set the fetched bin down there is gone.
func coreTakesTheSpare(t *testing.T, eng *Engine, orderID int64, spot string) {
	t.Helper()
	steps, err := eng.storedStepsOf(orderID)
	testutil.MustNoErr(t, err, "the plan as sent")
	fetch := slices.IndexFunc(steps, func(s protocol.ComplexOrderStep) bool { return s.SpareNode == spot })
	if fetch < 0 {
		t.Fatalf("fixture: no fetch of %+v names %s", steps, spot)
	}
	fitted := slices.Clone(steps[:fetch])
	if rest := steps[fetch+1:]; len(rest) > 0 && rest[0].Action == protocol.ActionDropoff && rest[0].Node == spot {
		fitted = append(fitted, rest[1:]...) // its later lift at the spot takes the spare
	} else {
		take := steps[fetch]
		take.Node = spot
		fitted = append(append(fitted, take), rest...)
	}
	raw, err := json.Marshal(fitted)
	testutil.MustNoErr(t, err, "encode the plan")
	testutil.MustNoErr(t, eng.db.UpdateOrderStepsJSON(orderID, string(raw)), "Core's plan")
}

func keeperClaimByID(t *testing.T, db *store.DB, nodeID int64) *processes.NodeClaim {
	t.Helper()
	node, err := db.GetProcessNode(nodeID)
	testutil.MustNoErr(t, err, "node")
	return requestedClaimAtNode(db, node)
}

// spotOrder is an order Core made for a kept spot as it reaches the Edge, its
// projection (ApplyOrderProjection), with its row: a queued retrieve unless p says
// otherwise.
func spotOrder(t *testing.T, eng *Engine, uuid string, p protocol.OrderProjection) *domain.Order {
	t.Helper()
	p.OrderUUID, p.Quantity, p.Version = uuid, 1, 1
	if p.OrderType == "" {
		p.OrderType = protocol.OrderTypeRetrieve
	}
	if p.Status == "" {
		p.Status = string(protocol.StatusQueued)
	}
	_, err := eng.ApplyOrderProjection(p)
	testutil.MustNoErr(t, err, "Core's order for the spot")
	o, err := eng.db.GetOrderByUUID(uuid)
	testutil.MustNoErr(t, err, "its row")
	return o
}

// ksRefill is Core's refill of keepStagedCell's spot, on its way.
func ksRefill(t *testing.T, eng *Engine) *domain.Order {
	t.Helper()
	return spotOrder(t, eng, "core-refill", protocol.OrderProjection{SourceNode: ksMarket, DeliveryNode: ksSpot,
		PayloadCode: ksPart, OriginClass: protocol.OriginClassNoDemand})
}

// endByPerson, else Core's word, is how endedRefill ends a refill.
const endByPerson protocol.Status = "a person"

// endedRefill is Core's refill of the spot ended: by a person at the Orders page
// (endByPerson), or by Core's word, an order.update nobody asked for. Each end
// writes its hold on the keep-staged keeper (orders keeper_hold.go) before the
// end runs it.
func endedRefill(t *testing.T, eng *Engine, how protocol.Status) {
	t.Helper()
	o, want := ksRefill(t, eng), how
	if how == endByPerson {
		want = protocol.StatusCancelled
		testutil.MustNoErr(t, eng.orderMgr.CancelOrderByPerson(o.ID, "Pat"), "the person's cancel")
	}
	word := orders.CoreWord{Status: want, Version: 2, Detail: "fleet stop"}
	testutil.MustNoErr(t, eng.orderMgr.ApplyCoreWord(o.UUID, word), "Core's word")
	if got, err := eng.db.GetOrder(o.ID); err != nil || got.Status != want {
		t.Fatalf("the refill reads %+v (%v), want it %s", got, err, want)
	}
}

func keeperCell(t *testing.T) (*Engine, *store.DB, int64) {
	t.Helper()
	eng, db, nodeID, _ := keepStagedCell(t, protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot,
		map[string]protocol.NodeBinInfo{ksLine: {Occupied: true, PayloadCode: ksPart}, ksSpot: {}})
	return eng, db, nodeID
}

// spotAsks is what Core was asked for spot and has not answered, in words, each
// different ask once: "keep <part> for <line>", "clear <part> for <line>" for one
// that brings nothing (Fill false), "left by <line>" for a spot no line keeps.
func spotAsks(t *testing.T, eng *Engine, spot string) []string {
	t.Helper()
	var out []string
	for _, a := range spareAsks(t, eng) {
		words := "keep " + a.PayloadCode + " for " + a.Line
		switch {
		case a.PayloadCode == "":
			words = "left by " + a.Line
		case !a.Fill:
			words = "clear " + a.PayloadCode + " for " + a.Line
		}
		if a.Spot == spot && !slices.Contains(out, words) {
			out = append(out, words)
		}
	}
	return out
}

// wantSpotAsks fails unless spotAsks reads want.
func wantSpotAsks(t *testing.T, eng *Engine, when, spot string, want ...string) {
	t.Helper()
	if got := spotAsks(t, eng, spot); !slices.Equal(got, want) {
		t.Errorf("%s: Core was asked %q for %s, want %q", when, got, spot, want)
	}
}

// sweeps runs the level sweep n times and gives the asks out after them, each
// left unanswered.
func sweeps(t *testing.T, eng *Engine, n int) []protocol.SpareKeepRequest {
	t.Helper()
	for i := 0; i < n; i++ {
		eng.sweepCellLevels()
	}
	return spareAsks(t, eng)
}

// ksWrongBin is a bin that is not the spare standing on the spot, as Core
// names it: another part, its id and its label.
var ksWrongBin = protocol.NodeBinInfo{Occupied: true, PayloadCode: "PART-OTHER", BinID: 150, BinLabel: "BIN-W"}

// TestKeepSpot_ARightSpareAsksNothing: the sweep asks for each spot whose copy
// does not show the spare there (bare, a wrong bin, or a copy that cannot say),
// naming the spot, the line, the part, how the bin travels and where from. While
// the copy shows the spare it asks nothing, so a steady line sends nothing. With
// the line's swap waiting it asks all the same: the copy shows no quality hold.
// MUTATION: skip on right alone; the waiting swap's row asks nothing.
func TestKeepSpot_ARightSpareAsksNothing(t *testing.T) {
	t.Parallel()
	for _, role := range []protocol.ClaimRole{protocol.ClaimRoleConsume, protocol.ClaimRoleProduce} {
		want := protocol.SpareKeepRequest{Spot: ksSpot, Line: ksLine, PayloadCode: ksPart,
			Empty: role == protocol.ClaimRoleProduce, Fill: true, Source: ksMarket, OriginClass: protocol.OriginClassNoDemand}
		for _, c := range []struct {
			name string
			spot protocol.NodeBinInfo
			then func(*Engine)
			swap protocol.Status // the line's swap, none for ""
			asks int
		}{
			{"the spare standing", onDeckCarrier(role), nil, "", 0},
			{"the spare standing, the line's swap waiting", onDeckCarrier(role), nil, protocol.StatusQueued, 1},
			{"the spare standing, the line's swap on its way", onDeckCarrier(role), nil, protocol.StatusInTransit, 0},
			{"bare", protocol.NodeBinInfo{}, nil, "", 1},
			{"a wrong bin", ksWrongBin, nil, "", 1},
			{"not known since a restart, Core heard", onDeckCarrier(role), binsNotBack, "", 1},
		} {
			t.Run(string(role)+"/"+c.name, func(t *testing.T) {
				t.Parallel()
				eng, db, nodeID, _ := keepStagedCell(t, role, protocol.SwapModeTwoRobot,
					map[string]protocol.NodeBinInfo{ksLine: {Occupied: true, PayloadCode: ksPart}, ksSpot: c.spot})
				if c.then != nil {
					c.then(eng)
				}
				if c.swap != "" {
					steps, _ := BuildTwoRobotSwapSteps(keeperClaimByID(t, db, nodeID))
					leg := mkSwapLeg(t, db, nodeID, "ks-swap", steps, "")
					testutil.MustNoErr(t, db.UpdateOrderStatus(leg.ID, string(c.swap)), "the swap's status")
				}
				asks := sweeps(t, eng, 1)
				if len(asks) != c.asks || (c.asks == 1 && asks[0] != want) {
					t.Fatalf("one sweep asked %+v, want %d of %+v", asks, c.asks, want)
				}
				if w := eng.KeepStagedNote(ksLine); w != (domain.KeepStagedWord{}) {
					t.Errorf("board word = %+v before Core said anything, want none", w)
				}
			})
		}
	}
}

// TestKeepSpot_WhatEachSwitchAsks: a person's stop asks nothing at all, and names
// a wrong bin standing on the spot, since only a person moves it then. Every
// other hold stops only the refill: a wrong bin is still asked home (Fill false),
// a bare spot asks nothing.
//
// Scar: the line's switch reached only auto-reorder, so a line switched off still
// called robots to its keep-staged spot.
func TestKeepSpot_WhatEachSwitchAsks(t *testing.T) {
	t.Parallel()
	lineOff := func(t *testing.T, eng *Engine, nodeID int64) {
		node, err := eng.db.GetProcessNode(nodeID)
		testutil.MustNoErr(t, err, "node")
		testutil.MustNoErr(t, eng.FlipAutoReorder(node.ProcessID, false, "Pat", domain.FlipFromProcesses), "the line off")
	}
	hold := func(h domain.KeeperHold, by string) func(*testing.T, *Engine, int64) {
		return func(t *testing.T, eng *Engine, nodeID int64) {
			holdAt(t, eng, nodeID, domain.KeeperKeepStaged, h, time.Now(), by)
		}
	}
	for _, c := range []struct {
		name string
		hold func(*testing.T, *Engine, int64)
		kind domain.KeeperHold
		spot protocol.NodeBinInfo
		asks int // to take the bin home; none asks for a refill
		note string
	}{
		{"a person's stop, bare", hold(domain.HoldPerson, "Pat"), domain.HoldPerson, protocol.NodeBinInfo{}, 0, "Stopped by Pat"},
		{"a person's stop, a wrong bin", hold(domain.HoldPerson, "Pat"), domain.HoldPerson, ksWrongBin, 0,
			"Bin BIN-W blocks KS-SPOT. Move it, or restart."},
		{"a retry, bare", hold(domain.HoldRetry, domain.KeeperByCore), domain.HoldRetry, protocol.NodeBinInfo{}, 0, "Until "},
		{"a retry, a wrong bin", hold(domain.HoldRetry, domain.KeeperByCore), domain.HoldRetry, ksWrongBin, 1, "Until "},
		{"idle, bare", hold(domain.HoldIdle, domain.KeeperByCore), domain.HoldIdle, protocol.NodeBinInfo{}, 0, "fixture"},
		{"idle, a wrong bin", hold(domain.HoldIdle, domain.KeeperByCore), domain.HoldIdle, ksWrongBin, 1, "fixture"},
		{"the line off, bare", lineOff, domain.HoldLineOff, protocol.NodeBinInfo{}, 0, "Switched off for the line by Pat"},
		{"the line off, a wrong bin", lineOff, domain.HoldLineOff, ksWrongBin, 1, "Switched off for the line by Pat"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			eng, _, nodeID, _ := keepStagedCell(t, protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot,
				map[string]protocol.NodeBinInfo{ksLine: {Occupied: true, PayloadCode: ksPart}, ksSpot: c.spot})
			c.hold(t, eng, nodeID)
			eng.sweepCellLevels()
			asks := takeSpareAsks(t, eng, protocol.SpareKeepResponse{})
			if len(asks) != c.asks || (c.asks == 1 && asks[0].Fill) {
				t.Fatalf("asked %+v, want %d and none for a refill", asks, c.asks)
			}
			w := eng.KeepStagedNote(ksLine)
			if w.Hold != c.kind || !strings.Contains(w.Note, c.note) {
				t.Errorf("board word = %+v, want a %q hold saying %q", w, c.kind, c.note)
			}
		})
	}
}

// TestKeepSpot_CoresSentenceIsTheTiles: what Core did not do for the spot, it
// says, and the tile carries that sentence until Core has nothing to say. An ask
// Core does not answer, or answers that it could not decide, changes nothing on the
// tile and holds nothing, and the next pass asks again.
func TestKeepSpot_CoresSentenceIsTheTiles(t *testing.T) {
	t.Parallel()
	eng, db, nodeID := keeperCell(t)
	const say = "An order is still bringing a bin to KS-SPOT."
	eng.sweepCellLevels()
	takeSpareAsks(t, eng, protocol.SpareKeepResponse{Say: say})
	if w := eng.KeepStagedNote(ksLine); w.Note != say || w.Hold != domain.HoldNone {
		t.Fatalf("board word = %+v, want %q", w, say)
	}
	eng.sweepCellLevels()
	if w := eng.KeepStagedNote(ksLine); w.Note != say {
		t.Errorf("board word = %+v with the next ask unanswered, want it as it was", w)
	}
	for range 2 {
		asks := answerSpareAsks(t, eng, protocol.EdgeAnswer{Status: protocol.AnswerFailed, Sentence: "Core could not look at KS-SPOT. Press again."})
		st, _, err := processes.KeepStagedState(db.DB, nodeID)
		testutil.MustNoErr(t, err, "the keeper's row")
		held := domain.KeepStagedHeld(st, nil, eng.reconcilerClock().Now()).Hold
		if w := eng.KeepStagedNote(ksLine); len(asks) != 1 || w.Note != say || w.Hold != domain.HoldNone || held != domain.HoldNone {
			t.Errorf("%d asks answered that Core could not: board word = %+v, the keeper held %q; want one, it as it was and no hold", len(asks), w, held)
		}
		eng.sweepCellLevels()
	}
	takeSpareAsks(t, eng, protocol.SpareKeepResponse{Made: []string{"core-refill"}})
	if w := eng.KeepStagedNote(ksLine); w.Note != "" {
		t.Errorf("board word = %+v once Core made the refill, want none", w)
	}
}

// TestKeepSpot_ACoreThatDoesNotAnswerIt: with a Core that has not been updated
// the tile says so, whatever stands on the spot, and nothing is asked; the line's
// REQUEST still sends its swap. Until the word of this run's first ack is taken
// nothing is said or asked, whatever Core answered in the run before: it may
// have been updated since, or put back.
func TestKeepSpot_ACoreThatDoesNotAnswerIt(t *testing.T) {
	t.Parallel()
	const old = "Core must be updated."
	for name, spot := range map[string]protocol.NodeBinInfo{"bare": {}, "the spare standing": {Occupied: true, PayloadCode: ksPart}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			eng, db, nodeID, _ := keepStagedCell(t, protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot,
				map[string]protocol.NodeBinInfo{ksLine: {Occupied: true, PayloadCode: ksPart}, ksSpot: spot})
			beforeAnyAck(eng)
			if asks := sweeps(t, eng, 1); len(asks) != 0 || eng.KeepStagedNote(ksLine).Note != "" {
				t.Fatalf("before any ack: asked %+v, board %+v, want nothing", asks, eng.KeepStagedNote(ksLine))
			}
			for _, kind := range []string{protocol.AskChangeoverAct, protocol.AskSpareKeep} {
				lastRunsWord(t, eng, kind)
				if asks := sweeps(t, eng, 1); len(asks) != 0 || eng.KeepStagedNote(ksLine).Note != "" {
					t.Fatalf("on the last run's word that Core answers %s: asked %+v, board %+v, want nothing", kind, asks, eng.KeepStagedNote(ksLine))
				}
			}
			eng.setAskKinds(nil)
			answerChangeovers(eng) // an ack from a Core with no spare.keep
			if asks := sweeps(t, eng, 1); len(asks) != 0 || eng.KeepStagedNote(ksLine).Note != old {
				t.Fatalf("asked %+v, board %+v, want nothing asked and %q", asks, eng.KeepStagedNote(ksLine), old)
			}
			_, err := eng.RequestNodeMaterial(nodeID, 1)
			testutil.MustNoErr(t, err, "REQUEST")
			if n := len(liveSwapLegs(t, db, nodeID)); n != 2 {
				t.Errorf("REQUEST made %d swap legs, want both", n)
			}
		})
	}
}

// TestKeepSpot_ARestartReadsAsASilentCore: with Core away, the tile of a station
// that has just started reads as that of one that was running when Core went,
// but for Core's own last sentence, which is held in memory. It asks nothing,
// though the run before heard that Core answers.
func TestKeepSpot_ARestartReadsAsASilentCore(t *testing.T) {
	t.Parallel()
	person := func(t *testing.T, eng *Engine, nodeID int64) {
		holdAt(t, eng, nodeID, domain.KeeperKeepStaged, domain.HoldPerson, time.Now(), "Pat")
	}
	retry := func(t *testing.T, eng *Engine, nodeID int64) {
		holdAt(t, eng, nodeID, domain.KeeperKeepStaged, domain.HoldRetry, time.Now(), domain.KeeperByCore)
	}
	noSource := func(t *testing.T, eng *Engine, nodeID int64) {
		_, err := eng.db.DB.Exec(`UPDATE style_node_claims SET inbound_source = '' WHERE core_node_name = ?`, ksLine)
		testutil.MustNoErr(t, err, "no source")
	}
	for _, c := range []struct {
		name string
		spot protocol.NodeBinInfo
		then func(*testing.T, *Engine, int64)
		note string
	}{
		{"a bare spot", protocol.NodeBinInfo{}, nil, ""},
		{"the spare standing", protocol.NodeBinInfo{Occupied: true, PayloadCode: ksPart}, nil, ""},
		{"a person's stop, a wrong bin", ksWrongBin, person, "Stopped by Pat"},
		{"a retry, a wrong bin", ksWrongBin, retry, "Until "},
		{"no inbound source", protocol.NodeBinInfo{}, noSource, "No inbound source is set for this line."},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			eng, _, nodeID, _ := keepStagedCell(t, protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot,
				map[string]protocol.NodeBinInfo{ksLine: {Occupied: true, PayloadCode: ksPart}, ksSpot: c.spot})
			if c.then != nil {
				c.then(t, eng, nodeID)
			}
			again := restartedEdge(t, eng)
			if !again.CoreAnswers(protocol.AskSpareKeep) {
				t.Fatal("fixture: the restarted station has no word that Core answers spare.keep")
			}
			coreSilent(eng)

			for state, e := range map[string]*Engine{"running, Core away": eng, "just started, Core away": again} {
				if asks := sweeps(t, e, 1); len(asks) != 0 {
					t.Errorf("%s: asked %+v, want nothing", state, asks)
				}
				if note := e.KeepStagedNote(ksLine).Note; !strings.HasPrefix(note, c.note) || (c.note == "" && note != "") {
					t.Errorf("%s: the tile says %q, want %q", state, note, c.note)
				}
			}
			if was, is := eng.KeepStagedNote(ksLine), again.KeepStagedNote(ksLine); was != is {
				t.Errorf("the tile reads %+v just started and %+v running", is, was)
			}
		})
	}
}

// TestKeepSpot_ACoreThatIsAwayIsNotAsked: with Core quiet for longer than a
// heartbeat, no pass puts an ask on the outbox, for the spot a line keeps or for
// one it has left, and the tile keeps the word it has. The first pass after
// Core's next ack asks for both.
func TestKeepSpot_ACoreThatIsAwayIsNotAsked(t *testing.T) {
	t.Parallel()
	const left = "SPOT-LEFT"
	eng, _, nodeID := keeperCell(t)
	testutil.MustNoErr(t, processes.LeaveSpot(eng.db.DB, nodeID, left), "leave a spot")
	sweeps(t, eng, 1)
	if asks := takeSpareAsks(t, eng, protocol.SpareKeepResponse{Say: "The market has none."}); len(asks) != 2 {
		t.Fatalf("fixture: with Core heard a pass asked %+v, want one ask for each spot", asks)
	}
	word := eng.KeepStagedNote(ksLine)

	heard := eng.feeds.now
	coreSilent(eng)
	if asks := sweeps(t, eng, 3); len(asks) != 0 {
		t.Errorf("three passes with Core away put %d asks on the outbox (%+v), want none", len(asks), asks)
	}
	if got := eng.KeepStagedNote(ksLine); got != word || word.Note == "" {
		t.Errorf("the tile reads %+v with Core away, want the word it had: %+v", got, word)
	}

	eng.feeds.now = heard
	ackHeld(eng)
	sweeps(t, eng, 1)
	wantSpotAsks(t, eng, "Core back", ksSpot, "keep "+ksPart+" for "+ksLine)
	wantSpotAsks(t, eng, "Core back", left, "left by "+ksLine)
}

// TestKeepSpot_TheLiftAsksWhateverTheCopyShows: Core's word that a bin was lifted
// at the spot asks at once, though the bins copy still shows the spare there, so
// the next one comes behind the lift and not at the swap's end. A lift anywhere
// else asks nothing.
func TestKeepSpot_TheLiftAsksWhateverTheCopyShows(t *testing.T) {
	t.Parallel()
	eng, db, nodeID, claim := keepStagedCell(t, protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot,
		map[string]protocol.NodeBinInfo{ksLine: {Occupied: true, PayloadCode: ksPart}, ksSpot: {Occupied: true, PayloadCode: ksPart}})
	supply, _ := BuildTwoRobotSwapSteps(claim)
	leg := mkSwapLeg(t, db, nodeID, "lift-swap", supply, "")
	coreTakesTheSpare(t, eng, leg.ID, ksSpot)
	testutil.MustNoErr(t, db.UpdateOrderStatus(leg.ID, string(protocol.StatusInTransit)), "with the fleet")
	eng.HandleBinPickedUp(leg.UUID, 7, ksLine)
	if asks := spareAsks(t, eng); len(asks) != 0 {
		t.Fatalf("a lift at the line asked %+v, want nothing", asks)
	}
	eng.HandleBinPickedUp(leg.UUID, 7, ksSpot)
	if asks := spareAsks(t, eng); len(asks) != 1 || !asks[0].Fill {
		t.Errorf("the lift at the spot asked %+v, want one refill", asks)
	}
}

// A refill Core or a person ended is not asked for again at once: a failure, a
// skip or a cancel of Core's own holds the keeper for its retry
// (domain.KeeperRetry), a person's cancel until a person restarts it. The engine
// is wired as at a plant, so the end runs the keeper at once (kickKeepSpot): the
// hold is written before it.
//
// Scar: at SPR five cancels drew five identical re-creations.
func TestKeepStagedKeeper_EndedRefillIsNotRecreated(t *testing.T) {
	t.Parallel()
	for _, ended := range []protocol.Status{protocol.StatusSkipped, endByPerson, protocol.StatusCancelled, protocol.StatusFailed} {
		t.Run(string(ended), func(t *testing.T) {
			t.Parallel()
			eng, db, nodeID := keeperCell(t)
			eng.orderMgr = orders.NewManager(db, &orderEmitter{bus: eng.Events}, "test.station")
			eng.wireEventHandlers()
			holdingSwap(t, db, nodeID)
			endedRefill(t, eng, ended)
			if asks := sweeps(t, eng, 5); len(asks) != 0 {
				t.Fatalf("the keeper asked again after a refill ended by %s: %+v", ended, asks)
			}
		})
	}
}

// TestKeepSpot_APersonsCancelWaitingOnCoreAsksNothing: from a person's CANCEL of
// the spot's own order on, nothing is asked for the spot, though the stop is
// written only once Core has cancelled it. A cancel Core refuses stops nothing,
// nor does a cancel of the line's own swap.
//
// Scar: the sweep asked while the cancel waited. Core took the cancel first, and
// the ask behind it found the spot bare and fetched the bin again.
func TestKeepSpot_APersonsCancelWaitingOnCoreAsksNothing(t *testing.T) {
	t.Parallel()
	cancel := func(t *testing.T, eng *Engine, o *domain.Order) {
		testutil.MustNoErr(t, eng.orderMgr.CancelOrderByPerson(o.ID, "Pat"), "the person's cancel")
	}
	for _, c := range []struct {
		name string
		do   func(*testing.T, *Engine, int64)
		asks int
	}{
		{"the refill, no cancel", func(t *testing.T, eng *Engine, _ int64) { ksRefill(t, eng) }, 1},
		{"the refill's cancel waiting", func(t *testing.T, eng *Engine, _ int64) { cancel(t, eng, ksRefill(t, eng)) }, 0},
		{"a wrong bin's take-home, its cancel waiting", func(t *testing.T, eng *Engine, _ int64) {
			cancel(t, eng, spotOrder(t, eng, "core-home", protocol.OrderProjection{OrderType: protocol.OrderTypeMove,
				SourceNode: ksSpot, DeliveryNode: ksMarket, OriginClass: protocol.OriginClassNoDemand}))
		}, 0},
		{"the refill's cancel refused", func(t *testing.T, eng *Engine, _ int64) {
			o := ksRefill(t, eng)
			cancel(t, eng, o)
			o, err := eng.db.GetOrder(o.ID)
			testutil.MustNoErr(t, err, "its row")
			in, err := domain.DecodeCancelIntent(o.CancelIntent)
			testutil.MustNoErr(t, err, "its cancel")
			if !eng.orderMgr.RefuseCancel(in.Env, o.UUID, "The bin is set down.") {
				t.Fatal("fixture: Core's refusal was not the cancel's")
			}
		}, 1},
		{"the line's swap, its cancel waiting", func(t *testing.T, eng *Engine, nodeID int64) {
			steps, _ := BuildTwoRobotSwapSteps(keeperClaimByID(t, eng.db, nodeID))
			leg := mkSwapLeg(t, eng.db, nodeID, "ks-swap", steps, "")
			testutil.MustNoErr(t, eng.orderMgr.ApplyCoreWord(leg.UUID, orders.CoreWord{Status: protocol.StatusQueued, Version: 1}), "Core's word")
			cancel(t, eng, leg)
		}, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			eng, _, nodeID := keeperCell(t)
			c.do(t, eng, nodeID)
			if asks := sweeps(t, eng, 1); len(asks) != c.asks {
				t.Errorf("one sweep asked %+v, want %d", asks, c.asks)
			}
		})
	}
}

// A changeover start ends the refill coming to the spot while it holds the
// line's lock. The refill's completion cascade is delivered on the start's
// own goroutine and kicks the keeper, which must not wait for a lock its caller
// holds.
func TestKeepStagedKeeper_StartAbortingTheCellDoesNotWaitOnItself(t *testing.T) {
	t.Parallel()
	fx := seedKeepStagedChangeover(t,
		[]coClaim{{"L1", "SPOT", "SRC-OLD", "PART-OLD", protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot, true, false}},
		[]coClaim{{"L1", "SPOT", "SRC-NEW", "PART-NEW", protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot, true, false}},
		map[string]protocol.NodeBinInfo{"L1": {Occupied: true, PayloadCode: "PART-OLD"}, "SPOT": {}})
	// The production emitter: an abort's completion cascade runs in the caller.
	withCascade(fx)
	queueKeeperRefill(t, fx, "L1")
	holdingSwap(t, fx.db, fx.nodeIDs["L1"])

	// The start runs on the test's own goroutine, with no clock of its own; its
	// return is the answer, not its time (under -race a start that waits on
	// nothing has taken 32 s). A start that waits on its own lock never
	// returns, and go test -timeout fails it with every goroutine's stack.
	startKSChangeover(t, fx)
}

// A produce refill is an empty-in, which Core spells retrieve_empty. Under
// either spelling it is a refill: it does not work the cell, so the level
// keeper still asks for the swap.
func TestKeepStagedKeeper_ProduceRefillsUnderCoresSpelling(t *testing.T) {
	t.Parallel()
	eng, _, _, claim := keepStagedCell(t, protocol.ClaimRoleProduce, protocol.SwapModeTwoRobot,
		map[string]protocol.NodeBinInfo{ksLine: {Occupied: true}, ksSpot: {}})
	for _, spelling := range []protocol.OrderType{protocol.OrderTypeRetrieve, protocol.OrderTypeRetrieveEmpty} {
		o := spotOrder(t, eng, "core-"+string(spelling), protocol.OrderProjection{OrderType: spelling, RetrieveEmpty: true,
			SourceNode: ksMarket, DeliveryNode: ksSpot, PayloadCode: ksPart})
		if worksTheCell(o, claim) || eng.keeperOf(o) != domain.KeeperKeepStaged {
			t.Errorf("a %s to the spot works the cell or is not keep-staged's: the level keeper would never ask for the swap", spelling)
		}
	}
}

// spotSteps reports whether a leg's steps drop onto the spot, and whether they
// pick up from it.
func spotSteps(steps []protocol.ComplexOrderStep, spot string) (drops, lifts bool) {
	for _, s := range steps {
		if s.Node != spot {
			continue
		}
		switch s.Action {
		case protocol.ActionDropoff:
			drops = true
		case protocol.ActionPickup:
			lifts = true
		}
	}
	return drops, lifts
}
