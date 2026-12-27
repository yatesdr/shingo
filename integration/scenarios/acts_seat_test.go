//go:build docker

package scenarios

// A person's press that waits while the station is cut off, and the rows its
// station logs behind it: what the bin holds at Core, on the seat and on the
// tile once the link is back. Both sides real: the presses go through the
// station's own doors and Core's, the strokes through the count rule and the
// log. By hand: when the messages are carried, the press apart from the log's
// pages wherever it travels beside them.

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"shingo/protocol"

	"shingocore/service"
	corebins "shingocore/store/bins"

	"shingoedge/store/stationlog"
)

// The ways Core tells the station what a press, or a count made at Core, left in
// its bin, as Core's outbox names them.
const (
	theAnswer       = "data.reply." + protocol.SubjectEdgeAnswer
	theAnnouncement = "data." + protocol.SubjectUOPAdjustment
	theCorrection   = "data." + protocol.SubjectLogCorrection
)

// actsCell is a line whose position a loader at Core has for a home, the one
// place where a LOAD or a CLEAR and a line's strokes meet on one seat. The
// line takes its bins straight off it, so no bin on it has a trip out.
type actsCell struct{ *lastCountCell }

func newActsCell(t *testing.T) *actsCell {
	t.Helper()
	c := &actsCell{newLastCountCell(t, func(o *ksrOpts) { o.nodeList = true })}
	loaders := c.core.eng.LoaderService()
	id, err := loaders.CreateLoader(service.LoaderCreate{Name: "ACTS-LOADER", Role: string(protocol.ClaimRoleProduce),
		InboundSource: ksrDest, PulledDirectly: true, Replenishment: protocol.LoaderReplenishmentOperator})
	mustNil(t, err, "the loader")
	mustNil(t, loaders.SetPayload(id, ksrPartA, 0), "its part")
	line, err := c.core.eng.DB().GetNodeByName(ksrLine)
	mustNil(t, err, "the line")
	mustNil(t, loaders.SetHome(id, line.ID, "", "home", 0), "its window")
	c.askNodeList()
	c.settle()
	return c
}

func (c *actsCell) load(n int64) error {
	return c.edge.Engine.LoadBin(c.nodeID, drawnAt(c.edge.Engine, c.nodeID), ksrPartA, &n, nil)
}

func (c *actsCell) clear() error {
	return c.edge.Engine.ClearBin(c.nodeID, drawnAt(c.edge.Engine, c.nodeID), "", false, nil)
}

func (c *actsCell) count(n int) error {
	return c.edge.Engine.RecordBinCount(c.nodeID, drawnAt(c.edge.Engine, c.nodeID), n, "line-counter")
}

// wantDone is wantCount after a press Core has done: the line's tile, which shows
// the seat's count, says nothing of the press any more.
func (c *actsCell) wantDone(when string, n int, why string) {
	c.t.Helper()
	c.wantCount(when, n, why)
	if said := c.edge.Engine.LocalNodeBins().Presses[ksrLine]; said != nil {
		c.t.Errorf("%s: the line's tile says %+v, want nothing of a press Core has done", when, *said)
	}
}

func (c *actsCell) strokes(n int) { tickN(c.ksrCell, c.processID, c.styleA, n) }

// tap is a press made with the link up, which Core takes.
func (c *ksrCell) tap(what string, door func() error) {
	c.t.Helper()
	mustNil(c.t, c.answered(door), what)
}

// answered is what a press made with the link up is told, once everything it set
// moving has landed.
func (c *ksrCell) answered(door func() error) error {
	c.t.Helper()
	err := c.bus.Asking(door)
	c.settle()
	return err
}

// again is a press made a second time while the first waits for Core, whatever
// the station says of it.
func (c *ksrCell) again(what string, press func() error) {
	c.t.Helper()
	c.t.Logf("%s pressed again: the station says %v", what, c.unheard(what, press, nil))
}

// rowsArrive carries the station's log to Core, the presses in it among its rows:
// Core has applied every row written so far.
func (c *ksrCell) rowsArrive() {
	c.t.Helper()
	head, err := stationlog.Head(c.edge.DB.DB)
	mustNil(c.t, err, "the station log's head")
	mustNil(c.t, c.ship.ShipPending(), "ship the station log")
	c.bus.PumpEdgeOutbox()
	var applied int64
	mustNil(c.t, c.core.eng.DB().QueryRow(`SELECT applied_id FROM station_log_applied WHERE station_uid = 'edge.test'`).
		Scan(&applied), "Core's applied row")
	if applied < head.ID {
		c.t.Fatalf("fixture: Core has applied the station's log to row %d, want %d", applied, head.ID)
	}
}

// coreDoesIt has Core do the press that waits, its answer kept at Core.
func (c *ksrCell) coreDoesIt() {
	c.t.Helper()
	for start := time.Now(); c.answersHeld() == 0; time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > 30*time.Second {
			c.t.Fatal("Core has not answered the press that waits on the station")
		}
		mustNil(c.t, c.ship.ShipPending(), "ship the station log")
		c.bus.PumpEdgeOutbox()
	}
}

// hears brings Core's messages of the types named to the station in that order,
// each with all it causes before the next, and then the rest.
func (c *ksrCell) hears(types ...string) {
	c.t.Helper()
	db := c.core.eng.DB().DB
	var held []heldBack
	for _, what := range types {
		h := holdBack(c.t, db, what)
		if len(h.ids) == 0 {
			c.t.Fatalf("fixture: Core has no %s for the station", what)
		}
		held = append(held, h)
	}
	for _, h := range append(held, holdBack(c.t, db)) {
		h.letGo(c.t)
		c.bus.PumpAll()
	}
	c.settle()
}

// TestScenario_Acts_ALoadTakesTheStrokesBehindIt: the station is cut off, a
// person LOADs 60 at a line's seat, and the line draws five of them before Core
// hears of the LOAD. The bin holds 55, at Core, on the seat and on the tile,
// which shows the seat's count, whatever the seat held when it was pressed and
// whichever of Core's two messages about the LOAD lands first.
// cost: 6 leaves, each its own Core, Edge and databases: the number is told on two messages and read on both sides.
func TestScenario_Acts_ALoadTakesTheStrokesBehindIt(t *testing.T) {
	t.Parallel()
	for _, seat := range []struct {
		name string
		make func(c *actsCell)
	}{
		{"a seat known empty by an answered CLEAR", func(c *actsCell) { c.tap("the CLEAR", c.clear) }},
		{"a seat with a delivered empty of no known part", (*actsCell).emptyLands},
		{"a seat whose bin holds the part", (*actsCell).partial},
	} {
		for _, first := range [][]string{{theAnnouncement, theAnswer}, {theAnswer, theAnnouncement}} {
			t.Run(seat.name+"/"+first[0]+" first", func(t *testing.T) {
				t.Parallel()
				c := newActsCell(t)
				seat.make(c)
				c.giveUp("the LOAD of 60", func() error { return c.load(60) }, nil)
				c.strokes(5)
				c.rowsArrive() // the five strokes are applied at Core before it does the LOAD
				c.coreDoesIt()
				c.hears(first...)
				c.wantDone("the link back", 55, "60 less the 5 drawn since the LOAD")
			})
		}
	}
}

// emptyLands is an empty of the line's carrier set down where the line's bin
// was: Core says no part of it, and the seat records none it knows.
func (c *actsCell) emptyLands() {
	c.t.Helper()
	db := c.core.eng.DB()
	c.takeLineBinOff()
	from, err := db.GetNodeByName(ksrDest + "-2")
	mustNil(c.t, err, "a slot")
	line, err := db.GetNodeByName(ksrLine)
	mustNil(c.t, err, "the line")
	empty := &corebins.Bin{BinTypeID: c.typeA.ID, Label: "ACTS-EMPTY", NodeID: &from.ID, Status: "available"}
	mustNil(c.t, db.CreateBin(empty), "an empty")
	c.settle()
	c.moveByHand(empty, line.ID, "the empty set down at the line")
	c.settle()
	c.bin = empty.ID
	rt, err := c.edge.DB.GetProcessNodeRuntime(c.nodeID)
	mustNil(c.t, err, "the seat")
	if rt.ActiveBinID == nil || *rt.ActiveBinID != empty.ID || rt.LinesidePayloadKnown {
		c.t.Fatalf("fixture: the seat holds bin %s, its part known %v (%q), want the empty %d of no known part",
			pinInt64OrNil(rt.ActiveBinID), rt.LinesidePayloadKnown, rt.LinesidePayloadCode, empty.ID)
	}
}

// TestScenario_Acts_ALaterCorrectionLandsBeforeTheAnswer: Core does a LOAD of 60
// with five strokes behind it, a person at Core then counts the bin at 50, and
// the line draws one more. Core's correction, as of a row after the LOAD,
// reaches the station before the LOAD's answer does. The answer does not put
// the older number back: the tile ends on Core's 49.
// cost: about 8 s: its own Core, Edge and databases: the two messages are Core's and the number is the seat's.
func TestScenario_Acts_ALaterCorrectionLandsBeforeTheAnswer(t *testing.T) {
	t.Parallel()
	c := newActsCell(t)
	c.partial()
	c.giveUp("the LOAD of 60", func() error { return c.load(60) }, nil)
	c.strokes(5)
	c.rowsArrive() // the five strokes are applied at Core before it does the LOAD
	c.coreDoesIt()
	c.countAtCore(50, time.Now())
	c.strokes(1)
	c.rowsArrive() // Core's correction goes with the page after its count
	c.hears(theCorrection, theAnswer, theAnnouncement)
	c.wantDone("the answer last", 49, "Core's 50 is the last count, and the line used 1 after it")
}

// TestScenario_Acts_ALoadOnAPartialOfItsOwnPart: a LOAD of 60 on a bin with 30 of
// that part left takes the 30 off and puts the 60 on as one press, and the rows
// Core has applied since the press leave it at 60.
// cost: about 8 s: its own Core, Edge and databases: the press waits on one and is done on the other.
func TestScenario_Acts_ALoadOnAPartialOfItsOwnPart(t *testing.T) {
	t.Parallel()
	c := newActsCell(t)
	c.partial()
	c.giveUp("the LOAD of 60", func() error { return c.load(60) }, nil)
	c.cutRow(stationlog.KindCoreHeard, time.Now())
	c.rowsArrive() // the row that Core is heard again, after the press, is applied before Core does the LOAD
	c.coreDoesIt()
	c.settle()
	c.wantDone("the link back", 60, "the 30 left went with the old tote")
}

// TestScenario_Acts_APressBehindACountMadeAtCore: a press waits on the station
// while a person at Core counts its bin at 40, later than the press. A CLEAR
// goes through, for the bin was emptied: it stays at 0 after the line's next
// stroke, and the doubt list names it with both numbers, as it does a RELEASE's
// clear (TestRelease_AClearBehindALaterCountStaysAtZeroAndIsNamed). A LOAD is
// refused, as a count made at the line would be, and its tile says the bin was
// counted at Core since.
// cost: 2 leaves, each its own Core, Edge and databases: the press is made on one side and the count on the other.
func TestScenario_Acts_APressBehindACountMadeAtCore(t *testing.T) {
	t.Parallel()
	// counted has the press wait out an outage in which the line draws one and
	// then the bin is counted at 40 at Core: Core places its count by its time,
	// after the stroke's row, and has applied both before it does the press.
	counted := func(c *actsCell, what string, press func() error) {
		c.t.Helper()
		c.cutRow(stationlog.KindCoreNotHeard, c.base.Add(150*time.Second-cutBefore))
		c.giveUp(what, press, nil)
		c.stampedStrokes(1, c.base.Add(time.Minute))
		c.countAtCore(40, c.base.Add(2*time.Minute))
		c.cutRow(stationlog.KindCoreHeard, c.base.Add(10*time.Minute))
		c.rowsArrive()
		c.coreDoesIt()
		c.settle()
	}
	t.Run("a CLEAR", func(t *testing.T) {
		t.Parallel()
		c := newActsCell(t)
		counted(c, "the CLEAR", c.clear)
		c.wantDone("the link back", 0, "the person emptied it")
		c.strokes(1)
		c.settle()
		c.wantCount("after the next stroke", 0, "an empty bin takes no stroke")
		v, err := c.core.eng.InventoryService().Loop(context.Background(), time.Now(), 30*time.Minute,
			service.LoopMarks{FarBelowZeroPct: 10, OverRangePct: 10})
		mustNil(t, err, "the inventory page")
		named := ""
		for _, d := range v.Doubt {
			if d.BinID == c.bin && d.Count != nil {
				named += fmt.Sprintf("%s %d against %d;", d.Reason, d.UOP, *d.Count)
			}
		}
		if named != "counts_apart 0 against 40;" {
			t.Errorf("the doubt list says %q of the bin, want its two numbers, 0 against 40", named)
		}
	})
	t.Run("a LOAD", func(t *testing.T) {
		t.Parallel()
		c := newActsCell(t)
		c.partial()
		counted(c, "the LOAD of 60", func() error { return c.load(60) })
		c.wantCount("the link back", 40, "the count made at Core is the last word on the bin")
		if got := c.edge.Engine.LocalNodeBins().Presses[ksrLine]; got == nil || !got.Refused ||
			!strings.Contains(got.Text, "LOAD") || !strings.Contains(got.Text, "was counted at 40 at Core at ") {
			t.Errorf("the line's tile says %+v, want the LOAD refused because the bin was counted at 40 at Core since", got)
		}
	})
}

// partial is the line's bin drawn down to 30, and its tile saying so.
func (c *actsCell) partial() {
	c.t.Helper()
	c.strokes(10)
	c.settle()
	c.bus.PushBins()
	c.settle()
	c.wantCount("before the press", 30, "40 less the 10 drawn")
}

// TestScenario_Acts_AHeartbeatMadeBeforeThePressIsReadAfterIt: a heartbeat the
// station made before a person counted the bin at 33 reaches Core behind the
// page of rows written after it, while the count is still being done. The count
// is done, and nothing is taken back.
// cost: about 9 s: its own Core, Edge and databases: the order is on the wire between the two.
func TestScenario_Acts_AHeartbeatMadeBeforeThePressIsReadAfterIt(t *testing.T) {
	t.Parallel()
	c := newActsCell(t)
	db := c.core.eng.DB()
	env, err := protocol.NewDataEnvelope(protocol.SubjectEdgeHeartbeat,
		protocol.Address{Role: protocol.RoleEdge, Station: "edge.test"}, protocol.Address{Role: protocol.RoleCore},
		c.edge.Engine.HeartbeatBody())
	mustNil(t, err, "the heartbeat")
	c.countAtTheLine(33)
	c.cutRow(stationlog.KindCoreHeard, time.Now())
	mustNil(t, c.ship.ShipPending(), "ship the station log")
	c.edge.Engine.SentToCore(protocol.SubjectEdgeHeartbeat, env.ID)
	mustNil(t, c.edge.Engine.SendEnvelope(env), "the heartbeat")

	// The bin is locked at Core, so the count cannot finish before the heartbeat
	// is read, where Core reads on while it does a press.
	acks := func() (n int) {
		mustNil(t, db.QueryRow(`SELECT count(*) FROM outbox WHERE msg_type = $1`,
			"data.reply."+protocol.SubjectEdgeHeartbeatAck).Scan(&n), "Core's answers to heartbeats")
		return n
	}
	before := acks()
	tx, err := db.Begin()
	mustNil(t, err, "lock the bin")
	_, err = tx.Exec(`SELECT 1 FROM bins WHERE id = $1 FOR UPDATE`, c.bin)
	mustNil(t, err, "lock the bin")
	read := make(chan struct{})
	go func() {
		defer close(read)
		c.bus.PumpEdgeOutbox()
	}()
	for start := time.Now(); acks() == before && time.Since(start) < 2*time.Second; {
		time.Sleep(10 * time.Millisecond)
	}
	mustNil(t, tx.Rollback(), "let the bin go")
	<-read
	if acks() == before {
		t.Fatal("fixture: Core has not read the heartbeat")
	}
	c.coreDoesIt()
	c.settle()
	c.wantDone("the link back", 33, "the count was pressed, and nobody took it back")
}

// TestScenario_Acts_TheSecondCountIsTheLast: a person counts the bin at 40, or at
// 33, the line draws two, and the person counts it again, at 33, while Core has not
// heard of the first, or has and its answer is on the way. With one drawn since,
// the bin holds 32.
// cost: 4 leaves, each its own Core, Edge and databases: the counts wait on one side and are placed on the other.
func TestScenario_Acts_TheSecondCountIsTheLast(t *testing.T) {
	t.Parallel()
	for _, first := range []int{40, 33} {
		for _, left := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d, which has reached Core %v", first, left), func(t *testing.T) {
				t.Parallel()
				c := newActsCell(t)
				c.countAtTheLine(first)
				if left {
					c.coreDoesIt()
				}
				c.strokes(2)
				c.countAtTheLine(33)
				c.strokes(1)
				c.rowsArrive() // the stroke after the second count is applied at Core before it does that count
				c.settle()
				c.wantDone("the link back", 32, "33 is the last count, and the line used 1 after it")
			})
		}
	}
}

// TestScenario_Acts_TheSameButtonTwiceIsOnePress: with the station cut off, a
// person presses a button and then, seeing nothing move, presses it again. Core
// does it once.
// cost: 3 leaves, each its own Core, Edge and databases: a press is kept on one side and done on the other.
func TestScenario_Acts_TheSameButtonTwiceIsOnePress(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		press func(c *actsCell) error
		op    string // what Core's ledger calls it
		left  int
	}{
		{"COUNT", func(c *actsCell) error { return c.count(33) }, "cycle_count", 33},
		{"CLEAR", (*actsCell).clear, "clear_for_reuse", 0},
		{"LOAD", func(c *actsCell) error { return c.load(60) }, "set_for_production", 60},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := newActsCell(t)
			c.partial()
			done := func() (n int) {
				mustNil(t, c.core.eng.DB().QueryRow(`SELECT count(*) FROM bin_uop_ledger WHERE bin_id = $1 AND op = $2`,
					c.bin, tc.op).Scan(&n), "the bin's ledger")
				return n
			}
			before := done()
			c.giveUp("the "+tc.name, func() error { return tc.press(c) }, nil)
			c.again(tc.name, func() error { return tc.press(c) })
			c.cutRow(stationlog.KindCoreHeard, time.Now())
			c.rowsArrive() // the row that Core is heard again is applied before Core does either
			c.settle()
			if n := done() - before; n != 1 {
				t.Errorf("Core did the %s %d times, want once", tc.name, n)
			}
			c.wantDone("the link back", tc.left, "what one "+tc.name+" leaves")
		})
	}
}
