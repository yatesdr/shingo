package engine

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/orders"
	"shingoedge/store/processes"
)

// order_buttons_test.go: the buttons that send an order about a bin (SEND TO
// QUALITY HOLD, VERIFY GOOD, a recall, SEND BACK), pressed while Core is silent,
// and Core's refusal of one.

// The load and the hold the station last saw on bin 42, at every spot.
const buttonEpoch = 7

var buttonHeldAt = time.Date(2026, 5, 1, 9, 0, 0, 0, time.UTC)

// orderButtons is the four buttons, each on bin 42 at its spot. at is the tile
// it was pressed on, from the spot the order takes the bin from.
var orderButtons = []struct {
	name, word, at, from string
	press                func(t *testing.T, eng *Engine, node int64) error
}{
	{"SEND TO QUALITY HOLD", "QUALITY HOLD", "PLN-B", "PLN-B", func(_ *testing.T, eng *Engine, node int64) error {
		_, err := eng.SendBinToQualityHold(node, drawn(eng, node), "pat")
		return err
	}},
	{"VERIFY GOOD on its tile", "VERIFY GOOD", "QH-1", "QH-1", func(_ *testing.T, eng *Engine, _ int64) error {
		_, err := eng.ReleaseFromContainment("QH-1", drawnHeld(eng, 42), "pat")
		return err
	}},
	{"a recall", "RECALL", "FG-1", "FG-1", func(_ *testing.T, eng *Engine, _ int64) error {
		created, refused, err := eng.RecallContainedPayload("PART-HOLD", "pat")
		if err == nil && created == 0 {
			err = errors.New(strings.Join(refused, "; "))
		}
		return err
	}},
	{"SEND BACK", "SEND BACK", sbPress, sbOut, func(_ *testing.T, eng *Engine, node int64) error {
		_, err := eng.SendBack(node, orders.SeenBin{ID: 42, Epoch: buttonEpoch})
		return err
	}},
}

// buttonStation is a station whose copies show bin 42 at the spot of button b,
// from a Core that takes presses from the log, or not. The quality hold is a group whose one
// spot stands on the station under its own name.
func buttonStation(t *testing.T, b string, keeps bool) (*Engine, int64) {
	t.Helper()
	if b == "SEND BACK" {
		c := seedSendBackPress(t, testEngineDB(t))
		cart := sbCart(sbOut, "SYN-42", 42, 24)
		cart.Epoch = buttonEpoch
		c.hold(t, cart, sbCart(sbPress, "SB-FRONT", 76, 0))
		coreTakesPresses(c.eng, keeps)
		return hearsCore(c.eng), c.press
	}
	eng := newCoverageEngine(t)
	node := seedHoldNode(t, eng.db, "PLN-B")
	line, err := eng.db.GetProcessNode(node)
	testutil.MustNoErr(t, err, "the line")
	for i, name := range []string{"QH-1", "FG-1"} {
		id, err := eng.db.CreateProcessNode(processes.NodeInput{ProcessID: line.ProcessID, CoreNodeName: name,
			Code: name, Name: name, Sequence: 2 + i, Enabled: true})
		testutil.MustNoErr(t, err, name)
		_, err = eng.db.EnsureProcessNodeRuntime(id)
		testutil.MustNoErr(t, err, "runtime")
	}
	row := func(node string) protocol.NodeBinsRow {
		return protocol.NodeBinsRow{Node: node, BinID: 42, BinLabel: "SYN-42", PayloadCode: "PART-HOLD", Occupied: true, Epoch: buttonEpoch}
	}
	holdActableBins(t, eng, row("PLN-B"), row("FG-1"))
	holdActableContainment(t, eng, protocol.ContainmentDestination{Node: "CONT-1", Children: []string{"CONT-1.QH-1"},
		Bins: []protocol.ContainmentBin{{Node: "CONT-1.QH-1", BinID: 42, Label: "SYN-42", PayloadCode: "PART-HOLD",
			Epoch: buttonEpoch, HoldAt: &buttonHeldAt}}})
	coreTakesPresses(eng, keeps)
	return hearsCore(eng), node
}

// hearsCore wires eng's order events to its handlers, as a running station's are.
func hearsCore(eng *Engine) *Engine {
	eng.orderMgr = orders.NewManager(eng.db, &orderEmitter{bus: eng.Events}, "test.station")
	eng.wireEventHandlers()
	return eng
}

// movesOut is every move on the outbox, first first.
func movesOut(t *testing.T, eng *Engine) (out []protocol.OrderRequest) {
	t.Helper()
	msgs := findOutboxByType(t, eng.db, protocol.TypeOrderRequest)
	sort.Slice(msgs, func(i, j int) bool { return msgs[i].ID < msgs[j].ID })
	for _, m := range msgs {
		var env protocol.Envelope
		testutil.MustNoErr(t, json.Unmarshal(m.Payload, &env), "envelope")
		var req protocol.OrderRequest
		testutil.MustNoErr(t, env.DecodePayload(&req), "request")
		if req.OrderType == protocol.OrderTypeMove {
			if !env.ExpiresAt.IsZero() {
				t.Errorf("the move %s expires at %v", req.OrderUUID, env.ExpiresAt)
			}
			out = append(out, req)
		}
	}
	return out
}

// refuseMove is Core's order.error for m, answered at its birth.
func refuseMove(t *testing.T, eng *Engine, m protocol.OrderRequest, why string) {
	t.Helper()
	testutil.MustNoErr(t, eng.orderMgr.HandleDispatchReply(m.OrderUUID, orders.ReplyError, "", "", why), "Core refuses "+m.OrderUUID)
}

// failMove is Core's word of an order it issued and then failed, and the
// order.error it sends behind it.
func failMove(t *testing.T, eng *Engine, uuid, why string) {
	t.Helper()
	testutil.MustNoErr(t, eng.orderMgr.ApplyCoreUpdate(&protocol.OrderUpdate{OrderUUID: uuid, Status: string(protocol.StatusFailed),
		Version: 2, ErrorCode: string(protocol.TermNodeError), Detail: why}), "Core fails "+uuid)
	testutil.MustNoErr(t, eng.orderMgr.HandleDispatchReply(uuid, orders.ReplyError, "", "", why), "Core's order.error for "+uuid)
}

// TestOrderButton_WhileCoreIsSilent: each button pressed while Core is silent
// sends its order on the bin the station last saw, naming the load of it, and a
// VERIFY GOOD the hold. A second press while the first waits sends nothing and
// says what it waits on, as a notice. Core's refusal is said on the tile it was
// pressed on until the next press there. An older Core's station refuses the
// press, and sends nothing.
func TestOrderButton_WhileCoreIsSilent(t *testing.T) {
	t.Parallel()
	for _, b := range orderButtons {
		t.Run(b.name, func(t *testing.T) {
			t.Parallel()
			eng, node := buttonStation(t, b.name, true)
			coreSilent(eng)
			testutil.MustNoErr(t, b.press(t, eng, node), "pressed while Core is silent")
			moves := movesOut(t, eng)
			if len(moves) != 1 {
				t.Fatalf("it sent %d moves, want 1", len(moves))
			}
			m := moves[0]
			if short := m.SourceNode[strings.LastIndex(m.SourceNode, ".")+1:]; m.BinID != 42 || m.Epoch != buttonEpoch || short != b.from {
				t.Errorf("sent for bin %d, load %d, at %s; want 42, %d, %s", m.BinID, m.Epoch, m.SourceNode, buttonEpoch, b.from)
			}
			if seen := m.HoldAt != nil && m.HoldAt.Equal(buttonHeldAt); seen != (b.word == "VERIFY GOOD") {
				t.Errorf("it names the hold put on at %v", m.HoldAt)
			}

			o, err := eng.db.GetOrderByUUID(m.OrderUUID)
			testutil.MustNoErr(t, err, "the order")
			err = b.press(t, eng, node)
			var out *PressOut
			if waits := domain.PressWaits(b.word, o.CreatedAt); err == nil || !strings.HasSuffix(err.Error(), waits) || (b.word != "RECALL" && !errors.As(err, &out)) {
				t.Errorf("a second press = %v, want the notice %q", err, waits)
			}
			if n := len(movesOut(t, eng)); n != 1 {
				t.Errorf("a second press left %d moves out, want the first alone", n)
			}

			refuseMove(t, eng, m, "the bin changed since you looked")
			if got, want := tileSays(eng, b.at), b.word+" refused: the bin changed since you looked"; got != want {
				t.Errorf("refused, the tile says %q, want %q", got, want)
			}
			testutil.MustNoErr(t, b.press(t, eng, node), "the next press")
			if got := tileSays(eng, b.at); got != "" {
				t.Errorf("pressed again, the tile still says %q of the last", got)
			}
		})
		t.Run(b.name+", an older Core", func(t *testing.T) {
			t.Parallel()
			eng, node := buttonStation(t, b.name, false)
			coreSilent(eng)
			if err := b.press(t, eng, node); err == nil || !strings.Contains(err.Error(), "Core has not answered") || len(movesOut(t, eng)) != 0 {
				t.Errorf("pressed = %v with %d moves out, want it refused and none", err, len(movesOut(t, eng)))
			}
		})
	}
}

// TestOrderButton_ACountWaitingThereStays: a COUNT waits for Core at the tile a
// button is pressed on. Neither the button nor Core's refusal of its order takes
// the count's place: the tile still says it waits, and the next CLEAR or PUSH
// there still brings it.
func TestOrderButton_ACountWaitingThereStays(t *testing.T) {
	t.Parallel()
	for _, b := range orderButtons {
		if b.word == "RECALL" { // pressed on no tile
			continue
		}
		t.Run(b.name, func(t *testing.T) {
			t.Parallel()
			eng, node := buttonStation(t, b.name, true)
			rows := maps.Clone(eng.LocalNodeBins().Rows)
			bin := rows[b.at]
			if !bin.Occupied {
				bin = protocol.NodeBinsRow{Node: b.at, BinID: 42, BinLabel: "SYN-42", PayloadCode: "PART-HOLD", Occupied: true}
			}
			bin.Epoch = buttonEpoch
			rows[b.at] = bin
			holdActableBins(t, eng, slices.Collect(maps.Values(rows))...)
			eng.setAskKinds([]string{protocol.AskBinCount})
			eng.asks.mu.Lock()
			eng.asks.waitClock = waitRunOut{clock.Real()}
			eng.asks.mu.Unlock()
			at, err := eng.db.GetProcessNodeByCoreNodeName(b.at)
			testutil.MustNoErr(t, err, "the tile's node")
			if err := eng.RecordBinCount(at.ID, drawn(eng, at.ID), 31, "pat"); !errors.Is(err, ErrAskPending) {
				t.Fatalf("the COUNT = %v, want sent", err)
			}
			waits := tileSays(eng, b.at)

			testutil.MustNoErr(t, b.press(t, eng, node), b.name)
			refuseMove(t, eng, movesOut(t, eng)[0], "no")

			if got := tileSays(eng, b.at); got != waits || !strings.HasPrefix(got, "COUNT") {
				t.Errorf("the tile says %q, want %q", got, waits)
			}
		})
	}
}

// TestOrderButton_BeforeCoresFirstAck: a station that has just started, with no
// word kept of what Core does, sends no order about a bin from the rows it kept
// and says that Core has not answered. With a held list that names a load it
// does: only a Core that checks a late order sends one.
func TestOrderButton_BeforeCoresFirstAck(t *testing.T) {
	t.Parallel()
	for _, b := range orderButtons {
		t.Run(b.name, func(t *testing.T) {
			t.Parallel()
			eng, node := buttonStation(t, b.name, true)
			readsCopiesBack(eng)
			beforeAnyAck(eng) // nor a word of it kept
			if err := b.press(t, eng, node); err == nil || !strings.Contains(err.Error(), "Core has not answered") || len(movesOut(t, eng)) != 0 {
				t.Errorf("pressed = %v with %d moves out, want it refused and none", err, len(movesOut(t, eng)))
			}

			snap := protocol.ContainmentSnapshot{Digest: "names a load", HeldBins: []protocol.HeldBinRow{{BinID: 42, HoldAt: &buttonHeldAt, Epoch: buttonEpoch}}}
			if held := eng.copies.Containment(); held != nil {
				snap.Destinations = held.Destinations
			}
			testutil.MustNoErr(t, eng.ApplyContainmentSnapshot(snap), "the held list")
			if err := b.press(t, eng, node); err != nil || len(movesOut(t, eng)) != 1 {
				t.Errorf("with a held list that names a load, pressed = %v with %d moves out, want 1", err, len(movesOut(t, eng)))
			}
		})
	}
}

// TestSendBack_RefusedTakesItsPullWithIt: SEND BACK is two orders and one press.
// When Core refuses the cart's move and a cart still stands outside, the tops &
// bottoms are called off, since they have nowhere to go and would keep SEND BACK
// off the screen; with the outside bare they still come. A move that Core issued
// and then failed is not refused: the tile says nothing of it and the pull stands.
// Core refuses none for a drop it could not read: it issues the move, which waits
// (Core's TestOrderMessage_ADropThatCannotBeReadWaits).
func TestSendBack_RefusedTakesItsPullWithIt(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		stand  bool
		failed bool // Core issued the move, then failed it
		pulls  bool
		says   string
	}{
		{name: "a cart still stands outside", stand: true, says: "SEND BACK refused: no"},
		{name: "the outside is bare", pulls: true, says: "SEND BACK refused: no"},
		{name: "a cart still stands outside, and Core failed it later", stand: true, failed: true, pulls: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			eng, press := buttonStation(t, "SEND BACK", true)
			sent, err := eng.SendBack(press, orders.SeenBin{ID: 42, Epoch: buttonEpoch})
			testutil.MustNoErr(t, err, "SEND BACK")
			if !c.stand {
				holdActableBins(t, eng, protocol.NodeBinsRow{Node: sbOut, State: protocol.BinsStateEmpty}, sbCart(sbPress, "SB-FRONT", 76, 0))
			}
			if move := movesOut(t, eng)[0]; c.failed {
				failMove(t, eng, move.OrderUUID, "no")
			} else {
				refuseMove(t, eng, move, "no")
			}
			pull, err := eng.db.GetOrder(sent.Pull.ID)
			testutil.MustNoErr(t, err, "the pull")
			if live := !protocol.IsTerminal(pull.Status); live != c.pulls {
				t.Errorf("the tops & bottoms are %s", pull.Status)
			}
			if got := tileSays(eng, sbPress); got != c.says {
				t.Errorf("the tile says %q, want %q", got, c.says)
			}
		})
	}
}

// TestLineRequest_WhatTheTileSaysOfARefusal: a line's request that Core refuses
// is said at the line, a pair's once with the first refusal's reason, until the
// line's next request or its next bin. A changeover's leg is not the line's
// request: what became of it is its position's task's to say.
func TestLineRequest_WhatTheTileSaysOfARefusal(t *testing.T) {
	t.Parallel()
	line := func(h *relHarness) {
		h.steadyPair(pairSpec{mode: protocol.SwapModeTwoRobot, role: protocol.ClaimRoleConsume})
	}
	both := seq(refuse("evac", "no_source"), refuse("supply", "no_room"))
	const said = "Request refused: stub: Core refused (no_source)"
	for _, c := range []struct {
		name  string
		build func(h *relHarness)
		act   func(h *relHarness) error
		want  string
	}{
		{"asked", line, seq(), ""},
		{"both robots refused", line, both, said},
		{"asked again", line, seq(both, func(h *relHarness) error { _, err := h.eng.RequestNodeMaterial(h.nodeID, 1); return err }), ""},
		{"a bin landed", line, seq(both, lands("supply", 40)), ""},
		{"a changeover's robots refused", coAt(coSpec{mode: protocol.SwapModeTwoRobot, role: protocol.ClaimRoleConsume}), both, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := newRelHarness(t)
			c.build(h)
			testutil.MustNoErr(t, c.act(h), "what happened")
			got := ""
			if p := h.eng.LocalNodeBins().RequestsAt(fxPress); p != nil {
				if got = p.Text; !p.Refused {
					t.Errorf("the tile says %q as no refusal", got)
				}
			}
			if got != c.want {
				t.Errorf("the tile says %q, want %q", got, c.want)
			}
		})
	}
}

// TestReleaseFromContainment_AGroupsSpotByEitherName: Core names a spot of a
// group by its group and its own name, and the containment page and a tile may
// carry its own name alone. VERIFY GOOD finds the bin, and the station's spot, by
// either.
func TestReleaseFromContainment_AGroupsSpotByEitherName(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ station, pressed string }{
		{"QH-9", "QH-9"}, {"QH-9", "CONT-1.QH-9"}, {"CONT-1.QH-9", "QH-9"}, {"CONT-1.QH-9", "CONT-1.QH-9"},
	} {
		t.Run("the station's "+c.station+", pressed at "+c.pressed, func(t *testing.T) {
			t.Parallel()
			eng := newCoverageEngine(t)
			line, err := eng.db.GetProcessNode(seedHoldNode(t, eng.db, "PLN-G"))
			testutil.MustNoErr(t, err, "the line")
			spot, err := eng.db.CreateProcessNode(processes.NodeInput{ProcessID: line.ProcessID, CoreNodeName: c.station,
				Code: "QH9", Name: "Hold 9", Sequence: 2, Enabled: true})
			testutil.MustNoErr(t, err, "the spot")
			holdActableContainment(t, eng, protocol.ContainmentDestination{Node: "CONT-1", Children: []string{"CONT-1.QH-8", "CONT-1.QH-9"},
				Bins: []protocol.ContainmentBin{{Node: "CONT-1.QH-8", BinID: 41, PayloadCode: "PART-HOLD"},
					{Node: "CONT-1.QH-9", BinID: 42, PayloadCode: "PART-HOLD"}}})
			if _, err := eng.ReleaseFromContainment(c.pressed, drawnHeld(eng, 41), "pat"); err == nil {
				t.Error("it released a bin that stands at another of the group's spots")
			}
			o, err := eng.ReleaseFromContainment(c.pressed, drawnHeld(eng, 42), "pat")
			testutil.MustNoErr(t, err, "VERIFY GOOD")
			if o.ProcessNodeID == nil || *o.ProcessNodeID != spot || o.SourceNode != c.station {
				t.Errorf("the release is from %s on node %v, want %s on %d", o.SourceNode, o.ProcessNodeID, c.station, spot)
			}
		})
	}
}

// TestOrderButton_AcrossARestart: a button's order is its own record, so a
// station that restarts while Core is silent still has it to send, says a second
// press waits on it, and shows Core's refusal when it comes.
func TestOrderButton_AcrossARestart(t *testing.T) {
	t.Parallel()
	for _, b := range orderButtons {
		t.Run(b.name, func(t *testing.T) {
			t.Parallel()
			before, node := buttonStation(t, b.name, true)
			coreSilent(before)
			testutil.MustNoErr(t, b.press(t, before, node), "pressed while Core is silent")

			// The new process holds the same bins, kept, and has heard no Core yet.
			eng := testEngine(t, before.db)
			readsCopiesBack(eng)
			coreTakesPresses(eng, true)
			coreSilent(hearsCore(eng))
			moves := movesOut(t, eng)
			if len(moves) != 1 {
				t.Fatalf("after the restart %d moves are out, want 1", len(moves))
			}
			if err := b.press(t, eng, node); err == nil || !strings.Contains(err.Error(), b.word+" sent, waiting for Core since") {
				t.Errorf("a second press = %v, want what the first waits on", err)
			}
			refuseMove(t, eng, moves[0], "no")
			if got, want := tileSays(eng, b.at), b.word+" refused: no"; got != want {
				t.Errorf("the tile says %q, want %q", got, want)
			}
		})
	}
}
