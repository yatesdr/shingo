// The last count wins, by when it was made, wherever it was made: a line's
// count of its bin and a person's at Core's bins page, made while the station
// is cut off from Core. Both sides real: the count goes through the station's
// own door and Core's, the station's log through its shipper, Core's word and
// its corrections through its outbox. By hand: when the messages are carried,
// the readings' times (stampedStrokes) and the station's two link rows
// (lastCountCell.cutRows).
//
//go:build docker

package scenarios

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/router"

	coremessaging "shingocore/messaging"
	"shingocore/service"
	corestationlog "shingocore/store/stationlog"

	"shingoedge/store/stationlog"
	edgeharness "shingoedge/testharness"
	edgeuop "shingoedge/uop"
)

// lastCountCell is a counted consume cell whose seat holds the line's bin from
// Core's landing, with Core's corrections of the station's seats sent as a
// plant's are.
type lastCountCell struct {
	*ksrCell
	bin int64
	// base is when the cell stood ready; the station last heard Core cutBefore
	// earlier.
	base time.Time
}

// cutBefore is how long before the cell stood ready its station last heard
// Core, in the cases that are cut off.
const cutBefore = 10 * time.Minute

func newLastCountCell(t *testing.T, edit ...func(*ksrOpts)) *lastCountCell {
	t.Helper()
	o := ksrOpts{role: protocol.ClaimRoleConsume, mode: protocol.SwapModeTwoRobot, plain: true, counted: true, mirror: true}
	for _, f := range edit {
		f(&o)
	}
	c := &lastCountCell{ksrCell: newKsrCell(t, o)}
	coreDB := c.core.eng.DB()
	c.edge.Engine.SetInventoryDeltaSink(edgeuop.New(c.edge.DB, "edge.test", c.edge.DB, c.edge.DB))
	c.side.Data.SetLogCorrectionSender(coremessaging.NewLogCorrectionSender(coreDB,
		service.EpochAnnounce{Topic: "shingo.dispatch", CoreStation: "core"}))
	c.hearsCounts()
	// A person's move at Core takes the bin off the line and sets it back, so
	// the seat holds it told its landing's stamp.
	c.bin = c.lineBin()
	for _, name := range []string{ksrOutStg, ksrLine} {
		to, err := coreDB.GetNodeByName(name)
		mustNil(t, err, "node "+name)
		b, err := coreDB.GetBin(c.bin)
		mustNil(t, err, "the line's bin")
		_, err = c.core.eng.BinService().MoveByHand(b, to.ID)
		mustNil(t, err, "the bin moved to "+name)
		c.settle()
	}
	rt, err := c.edge.DB.GetProcessNodeRuntime(c.nodeID)
	mustNil(t, err, "the seat")
	if rt.ActiveBinID == nil || *rt.ActiveBinID != c.bin || rt.ToldSeq == nil || *rt.ToldSeq <= 0 {
		t.Fatalf("fixture: the seat holds %s told %s, want bin %d told its landing's stamp",
			pinInt64OrNil(rt.ActiveBinID), pinInt64OrNil(rt.ToldSeq), c.bin)
	}
	// The station measures its clock on one heartbeat's answer and the next tells Core.
	var ms *int64
	for i := 0; i < 10 && ms == nil; i++ {
		mustNil(t, c.edge.Heartbeat(), "the heartbeat")
		c.settle()
		mustNil(t, coreDB.QueryRow(`SELECT clock_offset_ms FROM edge_registry WHERE station_uid = 'edge.test'`).Scan(&ms),
			"the station's clock at Core")
	}
	if ms == nil {
		t.Fatal("fixture: ten heartbeats, and Core has no reading of the station's clock")
	}
	c.base = time.Now()
	return c
}

// hearsCounts has the cell's Edge take Core's word of a count and its
// corrections, which the harness Edge does not route, as
// cmd/shingoedge/main.go routes them.
func (c *ksrCell) hearsCounts() {
	words := router.NewSubject()
	router.RegisterSubject(words, protocol.SubjectUOPAdjustment, func(_ *protocol.Envelope, adj *protocol.UOPAdjustment) {
		c.edge.Engine.HandleUOPAdjustment(*adj)
	})
	router.RegisterSubject(words, protocol.SubjectLogCorrection, c.edge.Engine.HandleLogCorrection)
	routeFirst(c.edge.Ingestor, words)
}

// stampedStrokes is n strokes of the line at at (a time on the station's
// clock), a second apart.
func (c *lastCountCell) stampedStrokes(n int, at time.Time) {
	c.t.Helper()
	for i := range n {
		edgeharness.CountStroke(c.edge.Engine, c.processID, c.styleA, at.Add(time.Duration(i)*time.Second))
	}
}

// cutRow is the station's word on its link: that it has not heard Core since
// cutBefore the base, or that it hears Core again at at.
func (c *lastCountCell) cutRow(kind stationlog.Kind, at time.Time) {
	c.t.Helper()
	_, err := stationlog.Append(c.edge.DB.DB, kind, stationlog.Link{At: stationlog.Stamp(at),
		LastAck: stationlog.Stamp(c.base.Add(-cutBefore))})
	mustNil(c.t, err, "the station's word on its link")
}

// countAtCore is a person's count at Core's bins page, made at at.
func (c *lastCountCell) countAtCore(n int, at time.Time) {
	c.t.Helper()
	db := c.core.eng.DB()
	b, err := db.GetBin(c.bin)
	mustNil(c.t, err, "the bin")
	_, err = c.core.eng.BinService().RecordCount(b, n, "core-counter")
	mustNil(c.t, err, fmt.Sprintf("the count of %d at Core", n))
	_, err = db.Exec(`UPDATE bin_declarations SET declared_at = $2
		WHERE id = (SELECT max(id) FROM bin_declarations WHERE bin_id = $1)`, c.bin, at)
	mustNil(c.t, err, "when the count was made")
}

// countAtTheLine is the operator's count at the station while it cannot reach
// Core: the press is a row of the station's log, and waits.
func (c *lastCountCell) countAtTheLine(n int) {
	c.t.Helper()
	c.giveUp(fmt.Sprintf("the count of %d with Core out of reach", n), func() error {
		return c.edge.Engine.RecordBinCount(c.nodeID, drawnAt(c.edge.Engine, c.nodeID), n, "line-counter")
	}, nil)
}

// What waits for the link when it comes back, each held until its turn (arrive).
const (
	theLog  = "the log"     // the station's pages, a count made at the line among their rows
	theWord = "Core's word" // of each count made at Core
)

// arrive brings the link back with what waits for it landing in order, each with
// all it causes before the next goes: the station's answers, Core's corrections.
func (c *lastCountCell) arrive(order []string) {
	c.t.Helper()
	if apart := holdBack(c.t, c.edge.DB.DB); apart.ids != nil {
		c.t.Fatalf("fixture: %d messages wait on the station apart from its log", len(apart.ids))
	}
	word := holdBack(c.t, c.core.eng.DB().DB)
	if word.ids == nil {
		c.t.Fatal("fixture: Core has no word of its count for the station")
	}
	for _, what := range order {
		if what == theLog {
			c.settle()
			continue
		}
		word.letGo(c.t)
		c.bus.PumpAll()
	}
	c.settle()
}

// heldBack is what holdBack keeps from the bus: rows of one side's outbox.
type heldBack struct {
	db  *sql.DB
	ids []int64
}

// holdBack keeps what waits unsent on db's outbox from the bus until letGo: the
// messages of the types named (outbox.msg_type), or every one when none is.
func holdBack(t *testing.T, db *sql.DB, types ...string) heldBack {
	t.Helper()
	h := heldBack{db: db}
	which := ""
	if len(types) > 0 {
		which = ` AND msg_type IN ('` + strings.Join(types, `', '`) + `')`
	}
	rows, err := db.Query(`UPDATE outbox SET sent_at = CURRENT_TIMESTAMP WHERE sent_at IS NULL` + which + ` RETURNING id`)
	mustNil(t, err, "hold messages back")
	for rows.Next() {
		var id int64
		mustNil(t, rows.Scan(&id), "hold messages back")
		h.ids = append(h.ids, id)
	}
	mustNil(t, rows.Err(), "hold messages back")
	mustNil(t, rows.Close(), "hold messages back")
	return h
}

func (h heldBack) letGo(t *testing.T) {
	t.Helper()
	for _, id := range h.ids {
		_, err := h.db.Exec(`UPDATE outbox SET sent_at = NULL WHERE id = $1`, id)
		mustNil(t, err, "let a message go")
	}
}

// wantCount fails unless Core holds the bin at n and the seat shows n.
func (c *lastCountCell) wantCount(when string, n int, why string) {
	c.t.Helper()
	b, err := c.core.eng.DB().GetBin(c.bin)
	mustNil(c.t, err, "the bin")
	rt, err := c.edge.DB.GetProcessNodeRuntime(c.nodeID)
	mustNil(c.t, err, "the seat")
	if b.UOPRemaining != n || rt.RemainingUOPCached != n {
		c.t.Errorf("%s: Core holds the bin at %d and the seat shows %d, want both %d: %s", when, b.UOPRemaining,
			rt.RemainingUOPCached, n, why)
	}
}

// TestScenario_LastCount_WinsByWhenItWasMade: the station is cut off from Core
// with strokes going on. A count made at Core stands where its time puts it
// among the station's strokes: the strokes before it are inside it, and the
// ones after it come off it. A count pressed at the line before it does not
// replace it; one pressed after it does. The two agree whichever of the station's
// log, the line's count in it, and Core's word lands first once the link is back.
// cost: about 20 s: 8 leaves, each its own Core, Edge and databases: the two counts are made on two sides, and the
// number is read on both.
func TestScenario_LastCount_WinsByWhenItWasMade(t *testing.T) {
	t.Parallel()
	const minute = time.Minute
	for _, tc := range []struct {
		name string
		cut  func(c *lastCountCell)
		want int
		why  string
	}{
		{"both counts", func(c *lastCountCell) {
			c.stampedStrokes(3, c.base.Add(-5*minute))
			c.countAtTheLine(35)
			c.stampedStrokes(2, c.base.Add(minute))
			c.countAtCore(30, c.base.Add(2*minute))
			c.stampedStrokes(4, c.base.Add(3*minute))
		}, 26, "Core's 30 is the last count, and the line used 4 after it"},
		{"Core's count alone", func(c *lastCountCell) {
			c.stampedStrokes(5, c.base.Add(-5*minute))
			c.countAtCore(30, c.base)
			c.stampedStrokes(4, c.base.Add(minute))
		}, 26, "the 5 used before Core's 30 are inside it, and the line used 4 after it"},
		{"two counts at Core", func(c *lastCountCell) {
			c.stampedStrokes(5, c.base.Add(-5*minute))
			c.countAtCore(20, c.base.Add(-2*minute))
			c.countAtCore(30, c.base)
			c.stampedStrokes(4, c.base.Add(minute))
		}, 26, "Core's 30 is the last count, and the line used 4 after it"},
		{"the other order", func(c *lastCountCell) {
			c.stampedStrokes(3, c.base.Add(-5*minute))
			c.countAtCore(30, c.base.Add(-3*minute))
			c.stampedStrokes(2, c.base.Add(-2*minute))
			c.countAtTheLine(35)
			c.stampedStrokes(4, c.base.Add(minute))
		}, 31, "the line's 35 is the last count, and the line used 4 after it"},
	} {
		for _, order := range [][]string{{theLog, theWord}, {theWord, theLog}} {
			t.Run(tc.name+"/"+strings.Join(order, ", "), func(t *testing.T) {
				t.Parallel()
				c := newLastCountCell(t)
				c.stampedStrokes(1, c.base.Add(time.Minute-cutBefore))
				c.cutRow(stationlog.KindCoreNotHeard, c.base.Add(150*time.Second-cutBefore))
				tc.cut(c)
				c.cutRow(stationlog.KindCoreHeard, c.base.Add(10*minute))
				c.arrive(order)
				c.wantCount("the link back", tc.want, tc.why)
				if got := c.edge.Engine.LocalNodeBins().Presses[ksrLine]; (got != nil) != (tc.name == "both counts") ||
					(got != nil && !(got.Refused && strings.Contains(got.Text, "was counted at 30 at Core at "))) {
					t.Errorf("the line's tile says %+v of the last press, want Core's refusal of a count it was counted after, "+
						"and nothing of any other", got)
				}
			})
		}
	}
}

// TestScenario_LastCount_WithTheLinkUpCoresCountStandsAtTheRowItHeld: with the
// link up nothing is placed by a clock. A count made at Core stands at the
// station's row Core had applied, so a stroke still on its way then comes off
// it, whether the station's clock is right or a minute off either way.
func TestScenario_LastCount_WithTheLinkUpCoresCountStandsAtTheRowItHeld(t *testing.T) {
	t.Parallel()
	c := newLastCountCell(t)
	for _, off := range []time.Duration{0, -time.Minute, time.Minute} {
		_, err := c.core.eng.DB().Exec(`UPDATE edge_registry SET clock_offset_ms = $1 WHERE station_uid = 'edge.test'`,
			off.Milliseconds())
		mustNil(t, err, "the station's clock as its heartbeat told it")
		now := time.Now()
		c.stampedStrokes(2, now.Add(off-3*time.Second)) // still on their way
		c.countAtCore(30, now)
		c.stampedStrokes(4, now.Add(off+time.Second))
		c.settle()
		c.wantCount(fmt.Sprintf("the station's clock %v off", off), 24,
			"Core's 30 at the row it held, and the 6 strokes it had not applied then")
	}
}

// TestScenario_LastCount_CoresCountIsLaterThanTheLinesItHolds: a station at
// v0.24.2 sends the line's count as an ask, which reaches Core ahead of the
// station's rows before it. A person's count at Core then is the later of the two,
// on the bin and on the seat, once the rows have come.
func TestScenario_LastCount_CoresCountIsLaterThanTheLinesItHolds(t *testing.T) {
	t.Parallel()
	c := newLastCountCell(t)
	c.withAnOlderPeer()
	c.stampedStrokes(3, time.Now()) // still on their way
	c.giveUp("the line's count", func() error {
		return c.edge.Engine.RecordBinCount(c.nodeID, drawnAt(c.edge.Engine, c.nodeID), 35, "line-counter")
	}, func() bool {
		c.bus.PumpEdgeOutbox()
		return c.answersHeld() == 1
	})
	c.countAtCore(30, time.Now())
	c.stampedStrokes(4, time.Now())
	c.settle()
	c.wantCount("the rows come", 26, "Core's 30 is the last count, and the line used 4 after it")
	if f, err := corestationlog.Fold(c.core.eng.DB().DB, c.bin); err != nil || f.Count != 26 {
		t.Errorf("Core folds the bin to %d (%v), want 26", f.Count, err)
	}
}
