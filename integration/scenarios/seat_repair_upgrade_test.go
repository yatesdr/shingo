// The seat repair after an upgrade, across both modules: a seat the upgraded
// Edge finds bound to a cart Core retired, or holds at another node, with no
// word of it to the Edge, is cleared by the seat repair, and nothing is drawn
// at it on the way. The cell is the 4x2-shaped one (newW6Cell): its restart
// stands in for the upgrade (one build on both sides of it, the upgraded one,
// whose seat repair is the path under test), and its loops run on tickers the
// test fires.
//
//go:build docker

package scenarios

import (
	"encoding/json"
	"fmt"
	"testing"

	"shingo/protocol"

	corebins "shingocore/store/bins"
	corenodes "shingocore/store/nodes"

	"shingoedge/domain"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
)

// TestScenario_SeatRepair_ASeatOnACartCoreRetiredOrHoldsElsewhereClearsAfterTheUpgrade: RUN runs, and two produce
// seats, W6-P6 and W6-P7, are claimed by ALT alone and hold carts landed by hand. Core retires one cart and a person
// moves the other away while the bus drops Core's words to the Edge (an older Core that told no station); the Edge
// restarts (the upgrade) and the line runs. On the Edge's own clock, fired here, the first floor pass asks nothing,
// the one after two confirming heartbeat acks asks (Engine.compareSeats), and Core's answer of no cart there clears
// each seat (applySeatRepair): no cart, the repair leave row, and no draw at it while the line drew at its own.
//
// cost: about 13 s: one newW6Cell (its own Core, Edge and databases), a restart and 14 poll-pass cycles; the path
// crosses Core's bins feed, the ask and the Edge's leave, which no single-module tier has
func TestScenario_SeatRepair_ASeatOnACartCoreRetiredOrHoldsElsewhereClearsAfterTheUpgrade(t *testing.T) {
	t.Parallel()
	c := newW6Cell(t, w6Opts{})
	coreDB, edb := c.core.eng.DB(), c.edge.DB

	cartType, err := coreDB.GetBinTypeByCode("W6-CART")
	mustNil(t, err, "the cell's cart type")
	park, err := coreDB.GetNodeByName(w6Dest + "-9")
	mustNil(t, err, "a destination slot")
	away, err := coreDB.GetNodeByName(w6Dest + "-10")
	mustNil(t, err, "another destination slot")

	// The two seats, each with its cart landed by a person's move at Core.
	type parked struct {
		name string
		at   int64 // Core's node
		node int64 // the Edge's process node: the seat
		cart *corebins.Bin
	}
	seats := []*parked{{name: "W6-P6"}, {name: "W6-P7"}}
	for i, s := range seats {
		n := &corenodes.Node{Name: s.name, Enabled: true}
		mustNil(t, coreDB.CreateNode(n), "node "+s.name)
		s.at = n.ID
		s.node, err = edb.CreateProcessNode(processes.NodeInput{ProcessID: c.processID, CoreNodeName: s.name,
			Code: fmt.Sprintf("W6P%d", 6+i), Name: s.name, Sequence: 6 + i, Enabled: true})
		mustNil(t, err, "seat "+s.name)
		_, err = edb.EnsureProcessNodeRuntime(s.node)
		mustNil(t, err, "runtime "+s.name)
		_, err = edb.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
			StyleID: c.alt, CoreNodeName: s.name, Role: protocol.ClaimRoleProduce, SwapMode: protocol.SwapModeTwoRobot,
			PayloadCode: "MIRROR-R", UOPCapacity: w6Full, InboundSource: w6Market, OutboundDestination: w6Dest,
		})
		mustNil(t, err, "ALT's claim at "+s.name)
		s.cart = &corebins.Bin{BinTypeID: cartType.ID, Label: s.name + "-CART", NodeID: &park.ID, Status: "available"}
		mustNil(t, coreDB.CreateBin(s.cart), "cart "+s.cart.Label)
		mustNil(t, coreDB.SetBinManifest(s.cart.ID, `{"items":[]}`, "MIRROR-R", w6Full), "manifest "+s.cart.Label)
		mustNil(t, coreDB.ConfirmBinManifest(s.cart.ID, ""), "confirm "+s.cart.Label)
	}
	c.bus.PushBins() // the watch list names the new seats
	for _, s := range seats {
		b, err := coreDB.GetBin(s.cart.ID)
		mustNil(t, err, "cart "+s.cart.Label)
		c.moveByHand(b, s.at, "the hand move to "+s.name)
	}
	c.settle()
	holds := func(s *parked) (open, closed int64) {
		rt, err := edb.GetProcessNodeRuntime(s.node)
		mustNil(t, err, "runtime "+s.name)
		if rt.ActiveBinID != nil {
			open = *rt.ActiveBinID
		}
		if rt.ClosedBinID != nil {
			closed = *rt.ClosedBinID
		}
		return open, closed
	}
	for _, s := range seats {
		if open, _ := holds(s); open != s.cart.ID {
			c.dump("before the upgrade")
			t.Fatalf("%s holds bin %d before the upgrade, want its cart %d landed: the pin has no seat to clear", s.name,
				open, s.cart.ID)
		}
	}

	// Before the Edge stops for its upgrade, Core retires W6-P6's cart and a
	// person moves W6-P7's away, each through its door, which tells the seat
	// it leaves; the bus drops every word Core sends the Edge from here to the
	// stop, as an older Core sent none. The restart's bus carries Core's words
	// again.
	c.bus.RewriteCoreToEdge(func([]byte) []byte { return nil })
	_, err = c.core.eng.BinService().Retire(seats[0].cart.ID)
	mustNil(t, err, "retire "+seats[0].cart.Label)
	moved, err := coreDB.GetBin(seats[1].cart.ID)
	mustNil(t, err, "cart "+seats[1].cart.Label)
	c.moveByHand(moved, away.ID, "the hand move of "+seats[1].cart.Label+" away")
	c.settle()
	mark, err := stationlog.Head(edb.DB)
	mustNil(t, err, "the station log's head before the upgrade")
	c.restart("the upgrade")
	edb = c.edge.DB

	// The line runs (it counts once its first loads reach the counter, w6Depth
	// cycles on), and the first floor pass sees both differences: no ask
	// before two acks have confirmed Core's copy.
	c.cycle(w6Depth + 3)
	c.tickers.stranded.pass(t, "the first floor pass")
	c.settle()
	for _, s := range seats {
		if open, _ := holds(s); open != s.cart.ID {
			t.Fatalf("%s holds bin %d after the first floor pass, want its cart %d still: the repair asks only once "+
				"two acks have confirmed Core's copy (seatRepairConfirms)", s.name, open, s.cart.ID)
		}
	}

	// Two heartbeats, each acked; the line runs; the next floor pass asks.
	for i := 1; i <= 2; i++ {
		mustNil(t, c.edge.Heartbeat(), fmt.Sprintf("heartbeat %d", i))
		c.settle()
	}
	c.cycle(3)
	c.tickers.stranded.pass(t, "the floor pass after two confirmed acks")
	c.settle()

	rows := seatLogSince(t, c, mark)
	drawn := 0
	for _, r := range rows {
		if r.kind == string(stationlog.KindDraw) && r.Seat != 0 {
			drawn++
		}
	}
	if drawn == 0 {
		t.Fatal("the line drew at no seat since the upgrade: the absence of a draw at the cleared seats judges nothing")
	}
	for _, s := range seats {
		if open, closed := holds(s); open != 0 || closed != 0 {
			t.Errorf("%s holds bin %d (closed %d) after two confirmed acks and a floor pass, want no cart: Core "+
				"holds no cart at %s, and the seat repair clears what the seat held", s.name, open, closed, s.name)
		}
		var repair, draws int
		var atSeat []seatLogRow
		for _, r := range rows {
			if r.Seat != s.node {
				continue
			}
			atSeat = append(atSeat, r)
			switch {
			case r.kind == string(stationlog.KindLeave) && r.By == stationlog.WordRepair && r.Cart == s.cart.ID:
				repair++
			case r.kind == string(stationlog.KindDraw):
				draws++
			}
		}
		if repair != 1 {
			t.Errorf("%s: %d repair leave row(s) for bin %d in the station log since the upgrade, want 1; the seat's "+
				"rows: %v", s.name, repair, s.cart.ID, atSeat)
		}
		if draws != 0 {
			t.Errorf("%s: %d draw(s) logged at the seat since the upgrade, want none (the line drew %d at its own "+
				"positions): a seat the running style does not claim is never charged", s.name, draws, drawn)
		}
	}
}

// seatLogRow is a station log row as the pin reads it: its key and kind, and
// the seat fields of its body (a draw's and a seat row's).
type seatLogRow struct {
	era, id int64
	kind    string
	Seat    int64  `json:"seat"`
	Cart    int64  `json:"cart"`
	By      string `json:"by"`
}

func (r seatLogRow) String() string {
	return fmt.Sprintf("%d/%d:%s seat=%d cart=%d by=%q", r.era, r.id, r.kind, r.Seat, r.Cart, r.By)
}

// seatLogSince is the Edge's live station log after mark, in key order.
func seatLogSince(t *testing.T, c *w6Cell, mark stationlog.Ref) []seatLogRow {
	t.Helper()
	q, err := c.edge.DB.Query(`SELECT era, id, kind, body FROM station_log
		WHERE era > 0 AND (era > ? OR (era = ? AND id > ?)) ORDER BY era, id`, mark.Era, mark.Era, mark.ID)
	mustNil(t, err, "the station log")
	defer q.Close()
	var out []seatLogRow
	for q.Next() {
		var r seatLogRow
		var body string
		mustNil(t, q.Scan(&r.era, &r.id, &r.kind, &body), "a log row")
		mustNil(t, json.Unmarshal([]byte(body), &r), "a log row's body")
		out = append(out, r)
	}
	mustNil(t, q.Err(), "the station log")
	return out
}
