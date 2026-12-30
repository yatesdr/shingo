//go:build docker

package scenarios

// A count Core has not answered, and the CLEAR, UNLOAD, PUSH or LOAD pressed
// after it at the same loader's window. Both sides real: the presses go through
// the station's own doors, Core clears the bin or sends it on, books what it
// held at the CMS boundary the window lies in, and the fleet simulator carries
// the bin. By hand: when the messages are carried, and which are lost.

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"shingo/protocol"

	corematerial "shingocore/material"
	coreservice "shingocore/service"
	corenodes "shingocore/store/nodes"
	coreplantclaims "shingocore/store/plantclaims"
	corestationlog "shingocore/store/stationlog"

	"shingoedge/domain"
	edgeengine "shingoedge/engine"
	edgemessaging "shingoedge/messaging"
	edgeorders "shingoedge/orders"
	"shingoedge/store/processes"
	edgeuop "shingoedge/uop"
)

const (
	ccPart = "SYN-CC-PART"
	ccRoom = "SYN2"

	ccManifest = `{"items":[{"catid":"` + ccPart + `","qty":1}]}`

	// The bin holds ccHeld as Core counts it; the person at the window counts
	// ccCounted, and one at Core, later, ccAtCore. A LOAD puts a full one of
	// ccLoaded in its place.
	ccHeld, ccCounted, ccAtCore, ccLoaded = 30, 25, 28, 35
)

// ccPress is a press that takes the place of a count at a window.
type ccPress struct {
	name string
	door lsoDoor
	tap  func(e *edgeengine.Engine, window int64) error
	// wrote is the bin's ledger after it, where n is what the bin held.
	wrote func(n int) string
	left  func(n int) int // what the bin holds after it
	stays bool            // on the window, which holds it
}

var ccPresses = []ccPress{
	{name: "CLEAR", door: lsoClear, tap: func(e *edgeengine.Engine, window int64) error {
		return e.ClearBin(window, drawnAt(e, window), "", false, nil)
	},
		wrote: func(n int) string { return fmt.Sprintf("cycle_count %d>%d, clear_for_reuse %d>0", ccHeld, n, n) },
		left:  func(int) int { return 0 }},
	{name: "UNLOAD", door: lsoClear, tap: func(e *edgeengine.Engine, window int64) error {
		return e.ClearBin(window, drawnAt(e, window), "", true, nil)
	},
		wrote: func(n int) string { return fmt.Sprintf("cycle_count %d>%d, clear_for_reuse %d>0", ccHeld, n, n) },
		left:  func(int) int { return 0 }},
	{name: "PUSH", door: lsoLoad, tap: func(e *edgeengine.Engine, window int64) error { return e.PushBin(window, drawnAt(e, window)) },
		wrote: func(n int) string { return fmt.Sprintf("cycle_count %d>%d", ccHeld, n) },
		left:  func(n int) int { return n }},
	// It brings no count: the count goes to Core ahead of it.
	{name: "REPLACE PARTIAL", door: lsoLoad, tap: func(e *edgeengine.Engine, window int64) error {
		n := int64(ccLoaded)
		return e.LoadBin(window, drawnAt(e, window), ksrPartA, &n, nil)
	},
		wrote: func(n int) string {
			return fmt.Sprintf("cycle_count %d>%d, clear_for_reuse %d>0, set_for_production 0>%d, manifest_confirmed %d>%d",
				ccHeld, n, n, ccLoaded, ccLoaded, ccLoaded)
		},
		left: func(int) int { return ccLoaded }, stays: true},
}

// ccRig is a window inside a storeroom's boundary with a bin of ccHeld on it,
// at a station Core counts from its log.
type ccRig struct {
	*lsoRig
	press ccPress
	mark  ppMark
	// The line that draws from the window's bin, nil for none.
	line *ccLine
}

type ccLine struct{ process, node, style int64 }

func newCcRig(t *testing.T, press ccPress, line bool) *ccRig {
	t.Helper()
	press.door.counted = true
	r := &ccRig{lsoRig: newLsoRig(t, press.door, nil), press: press}
	r.hearsCounts()
	db := r.core.eng.DB()

	part, err := r.core.eng.PayloadService().GetByCode(ksrPartA)
	mustNil(t, err, "the part")
	mustNil(t, r.core.eng.PayloadService().UpdateWithSetsSeen(part, coreservice.PayloadSets{
		Manifest: &[]coreservice.ManifestLine{{PartNumber: ccPart, PartsPerCycle: 1}}}, true), "the part's template")
	ngrp, err := db.GetNodeTypeByCode("NGRP")
	mustNil(t, err, "NGRP type")
	dock := &corenodes.Node{Name: "CC-DOCK", IsSynthetic: true, NodeTypeID: &ngrp.ID, Enabled: true}
	mustNil(t, db.CreateNode(dock), "the dock")
	mustNil(t, db.SetNodeProperty(dock.ID, corematerial.CMSStoreroomProperty, ccRoom), "the dock is a storeroom")
	_, err = db.Exec(`UPDATE nodes SET parent_id = $1 WHERE id = $2`, dock.ID, r.windowID)
	mustNil(t, err, "the window in the dock")
	if line {
		r.lineAtTheWindow()
	}

	switch press.name {
	case "PUSH", "REPLACE PARTIAL":
		r.holdLoaded()
		r.load(ccHeld)
		// The station holds no copy of the template's lines, so its LOAD names none.
		_, err = db.Exec(`UPDATE bins SET manifest = $2 WHERE id = $1`, r.bin.ID, ccManifest)
		mustNil(t, err, "the bin's part")
	case "UNLOAD":
		// The window is the partial home of a line that makes the part, so its
		// bin is a held partial.
		mustNil(t, db.ReplacePlantClaims("CC-MAKER",
			[]coreplantclaims.StyleRow{{ProcessID: "CC-MAKER", StyleID: "CC-S", ConfigGen: 1, IsActive: true}},
			[]coreplantclaims.ClaimRow{{ProcessID: "CC-MAKER", StyleID: "CC-S", CoreNodeName: ksrLine,
				Role: protocol.ClaimRoleProduce, SwapMode: protocol.SwapModeSequential, PayloadCode: ksrPartA,
				OutboundDestination: ksrMktA, PartialDestination: lsoWindow}}, 0), "the line that keeps partials here")
	}
	if press.name == "CLEAR" || press.name == "UNLOAD" {
		mustNil(t, db.SetBinManifest(r.bin.ID, ccManifest, ksrPartA, ccHeld), "the bin")
		mustNil(t, db.ConfirmBinManifest(r.bin.ID, ""), "the bin confirmed")
	}
	mustNil(t, r.edge.Heartbeat(), "the heartbeat, which gives Core the station's clock")
	r.settle()
	r.bus.PushBins()
	r.settle()
	r.bin, err = db.GetBin(r.bin.ID)
	mustNil(t, err, "the bin")
	if r.bin.UOPRemaining != ccHeld {
		t.Fatalf("fixture: the bin holds %d, want %d", r.bin.UOPRemaining, ccHeld)
	}
	r.mark = r.ppMark()
	return r
}

// uses is n strokes of the line on the window's bin.
func (r *ccRig) uses(n int) { tickN(r.ksrCell, r.line.process, r.line.style, n) }

func (r *ccRig) count() error {
	return r.edge.Engine.RecordBinCount(r.window, drawnAt(r.edge.Engine, r.window), ccCounted, "window-counter")
}

func (r *ccRig) tap() error { return r.press.tap(r.edge.Engine, r.window) }

// countedAtCore is a person's count at Core's bins page, made now.
func (r *ccRig) countedAtCore() {
	r.t.Helper()
	b, err := r.core.eng.DB().GetBin(r.bin.ID)
	mustNil(r.t, err, "the bin")
	_, err = r.core.eng.BinService().RecordCount(b, ccAtCore, "core-counter")
	mustNil(r.t, err, "the count at Core")
	// Postgres's clock is its container's, and may stand behind this one, which
	// timed the station's count.
	_, err = r.core.eng.DB().Exec(`UPDATE bin_declarations SET declared_at = declared_at + interval '1 minute'
		WHERE id = (SELECT max(id) FROM bin_declarations WHERE bin_id = $1)`, r.bin.ID)
	mustNil(r.t, err, "the count at Core is the later")
}

// countLeaves presses COUNT and carries it to Core, whose answer waits.
func (r *ccRig) countLeaves() {
	r.t.Helper()
	r.giveUp("the COUNT, its answer held back", r.count, nil)
	r.coreDoesIt()
}

// countIsLost presses COUNT, which leaves the station and never reaches Core.
func (r *ccRig) countIsLost() {
	r.t.Helper()
	lost := false
	r.bus.RewriteEdgeToCore(func(raw []byte) []byte {
		if strings.Contains(string(raw), `"kind":"`+protocol.AskBinCount+`"`) {
			lost = true
			return []byte("lost") // a header Core's reader cannot read: dropped
		}
		return raw
	})
	r.giveUp("the COUNT, lost", r.count, func() bool {
		mustNil(r.t, r.ship.ShipPending(), "ship the station log")
		r.bus.PumpEdgeOutbox()
		return lost
	})
	r.bus.RewriteEdgeToCore(nil)
}

// answersAreLost drops every answer Core holds for the station, a minute ago: Core
// sends one again on the first heartbeat from then.
func (r *ccRig) answersAreLost() {
	r.t.Helper()
	db := r.core.eng.DB()
	_, err := db.Exec(`UPDATE outbox SET sent_at = now() WHERE sent_at IS NULL AND msg_type = $1`,
		"data.reply."+protocol.SubjectEdgeAnswer)
	mustNil(r.t, err, "Core's answers lost")
	_, err = db.Exec(`UPDATE station_acts SET closed_at = closed_at - interval '1 minute' WHERE closed_at IS NOT NULL`)
	mustNil(r.t, err, "the minute since")
}

// presses is the press with nothing carried: it goes out and waits, and the tile
// says every press that waits there in the order they were made, each with its
// time: those ahead, then it. Behind a CLEAR that waits a CLEAR is that one, and
// a LOAD has no partial left to replace.
func (r *ccRig) presses(ahead ...string) {
	r.t.Helper()
	r.giveUp("the "+r.press.name+" after it", r.tap, nil)
	waits := append(ahead, r.press.name)
	if slices.Contains(ahead, "CLEAR") {
		switch r.press.name {
		case "CLEAR":
			waits = ahead
		case "REPLACE PARTIAL":
			waits[len(ahead)] = "LOAD"
		}
	}
	const since = ` sent, waiting for Core since \d\d:\d\d`
	want := regexp.MustCompile("^" + strings.Join(waits, since+"; ") + since + "$")
	said := r.edge.Engine.LocalNodeBins().Presses
	if p := said[lsoWindow]; len(said) != 1 || p == nil || !want.MatchString(p.Text) || p.Refused {
		r.t.Errorf("the window's tile says %+v, want %s waiting, each with its time, and nothing else", p,
			strings.Join(waits, ", then "))
	}
}

// ccFate is what became of the count before the press took its place, and how
// the press went; n is what Core must find in the bin.
type ccFate struct {
	name string
	run  func(r *ccRig)
	n    int
	// of is the press it is run through, "" for every one.
	of string
}

// after is press as it goes in f: a PUSH behind a CLEAR finds the bin emptied,
// which stays on the window, with the link up or down.
func (f ccFate) after(press ccPress) ccPress {
	if press.name == "PUSH" && strings.Contains(f.name, "a CLEAR") {
		press.wrote, press.left, press.stays = ccPresses[0].wrote, ccPresses[0].left, true
	}
	return press
}

var ccFates = []ccFate{
	{"the count is answered", func(r *ccRig) {
		mustNil(r.t, r.bus.Asking(r.count), "the COUNT")
		r.presses()
	}, ccCounted, "CLEAR"},
	{"the count had not left", func(r *ccRig) {
		r.giveUp("the COUNT", r.count, nil)
		r.presses("COUNT")
	}, ccCounted, ""},
	{"the count had not left, and the station restarts", func(r *ccRig) {
		r.giveUp("the COUNT", r.count, nil)
		r.presses("COUNT")
		r.restarts()
	}, ccCounted, ""},
	{"the count is answered late", func(r *ccRig) {
		r.countLeaves()
		r.presses("COUNT")
	}, ccCounted, ""},
	{"the count's answer is lost, and the station restarts", func(r *ccRig) {
		r.countLeaves()
		r.answersAreLost()
		r.restarts()
		r.presses()
	}, ccCounted, ""},
	{"the count is lost on the way", func(r *ccRig) {
		r.countIsLost()
		r.presses("COUNT")
	}, ccCounted, "CLEAR"},
	{"the count is lost on the way, and the station restarts", func(r *ccRig) {
		r.countIsLost()
		r.restarts()
		r.presses()
	}, ccCounted, "CLEAR"},
	{"the bin was counted at Core since, and the count had not left", func(r *ccRig) {
		r.giveUp("the COUNT", r.count, nil)
		r.countedAtCore()
		r.presses("COUNT")
	}, ccAtCore, "CLEAR"},
	{"the count is refused, late", func(r *ccRig) {
		r.giveUp("the COUNT", r.count, nil)
		r.countedAtCore()
		r.coreDoesIt()
		r.presses("COUNT")
	}, ccAtCore, "CLEAR"},
	{"the count had not left, and a CLEAR was pressed between", func(r *ccRig) {
		r.giveUp("the COUNT", r.count, nil)
		r.clearsFirst()
		r.presses("COUNT", "CLEAR")
	}, ccCounted, ""},
	{"the count and a CLEAR pressed between are answered", func(r *ccRig) {
		mustNil(r.t, r.bus.Asking(r.count), "the COUNT")
		mustNil(r.t, r.bus.Asking(r.clear), "a CLEAR before it")
		r.settle() // Core tells its bins feed after it has answered, and the PUSH names the load the tile draws
		var stays *edgeengine.TripError
		if err := r.bus.Asking(r.tap); !errors.As(err, &stays) {
			r.t.Errorf("the PUSH of the bin the CLEAR emptied says %v, want why it does not go", err)
		}
	}, ccCounted, "PUSH"},
	{"the count had not left, a CLEAR was pressed between, and the station restarts", func(r *ccRig) {
		r.giveUp("the COUNT", r.count, nil)
		r.clearsFirst()
		r.presses("COUNT", "CLEAR")
		r.restarts()
	}, ccCounted, "REPLACE PARTIAL"},
	{"the count is at Core, and a CLEAR that did not leave was pressed between", func(r *ccRig) {
		r.countLeaves()
		r.clearsFirst()
		r.presses("COUNT", "CLEAR")
	}, ccCounted, "REPLACE PARTIAL"},
}

// clearsFirst is a CLEAR at the window that waits there, ahead of the press.
func (r *ccRig) clearsFirst() {
	r.t.Helper()
	r.giveUp("a CLEAR before it", r.clear, nil)
}

func (r *ccRig) clear() error {
	return r.edge.Engine.ClearBin(r.window, drawnAt(r.edge.Engine, r.window), "", false, nil)
}

func (r *ccRig) restarts() {
	r.t.Helper()
	r.restartEdge(func() {})
	r.hearsCounts()
}

// wrote is the ledger's rows of the bin since the rig stood ready, each its op
// and the count before and after it.
func (r *ccRig) wrote() string {
	r.t.Helper()
	return r.wroteSince(r.bin.ID, r.mark)
}

// wroteSince is wrote of any bin.
func (c *ksrCell) wroteSince(bin int64, mark ppMark) string {
	c.t.Helper()
	rows, err := c.core.eng.DB().Query(`SELECT op, before_uop, after_uop FROM bin_uop_ledger
		WHERE bin_id = $1 AND id > $2 AND op <> 'lifted' ORDER BY id`, bin, mark.ledger)
	mustNil(c.t, err, "the bin's ledger")
	defer rows.Close()
	var out []string
	for rows.Next() {
		var op string
		var before, after *int
		mustNil(c.t, rows.Scan(&op, &before, &after), "a row of the bin's ledger")
		out = append(out, fmt.Sprintf("%s %v>%v", op, pinIntOrNil(before), pinIntOrNil(after)))
	}
	mustNil(c.t, rows.Err(), "the bin's ledger")
	return strings.Join(out, ", ")
}

// TestScenario_CarriedCount_ThePressAfterItTakesItsNumber: a person counts the
// bin at a window at 25 where Core holds 30, and before Core has answered presses
// CLEAR, UNLOAD, PUSH or a LOAD that puts a full bin in its place. The bin goes at
// 25, and CMS is told so, whether the count had left the station or not, was
// answered late, or lost, and across a restart of the station. One Core refuses, for
// a person counted the bin there since, is refused all the same, and the bin goes
// at that person's number. Each press made is done, in the order made: behind a
// CLEAR a PUSH leaves the emptied bin, as it does with the link up.
// cost: 28 leaves, each its own Core, Edge and databases, some with a station
// restart: the number is the station's and the booking Core's.
func TestScenario_CarriedCount_ThePressAfterItTakesItsNumber(t *testing.T) {
	t.Parallel()
	for _, press := range ccPresses {
		for _, fate := range ccFates {
			if fate.of != "" && fate.of != press.name {
				continue
			}
			t.Run(press.name+", "+fate.name, func(t *testing.T) {
				t.Parallel()
				r := newCcRig(t, press, false)
				press := fate.after(press)
				fate.run(r)
				mustNil(t, r.edge.Heartbeat(), "the station's next heartbeat")
				r.settle()
				if got := r.edge.Engine.PendingAsks(); got != 0 {
					t.Errorf("the station holds %d presses out, want none", got)
				}
				r.quiet()

				b, err := r.core.eng.DB().GetBin(r.bin.ID)
				mustNil(t, err, "the bin")
				if want := fmt.Sprintf("%s-%d@%s", ccPart, fate.n, ccRoom); r.cms(r.mark, r.bin.ID) != want {
					t.Errorf("CMS is told %s, want %s: what the bin held when %s was pressed", r.cms(r.mark, r.bin.ID), want, press.name)
				}
				if got, want := r.wrote(), press.wrote(fate.n); got != want {
					t.Errorf("the bin's ledger says %q, want %q", got, want)
				}
				at := press.door.out + "-"
				if press.stays {
					at = lsoWindow
				}
				if left := press.left(fate.n); b.UOPRemaining != left || !strings.HasPrefix(r.binAt(b.Label), at) {
					t.Errorf("want the bin with %d at %s; %s; the window's tile says %+v", left, at, r.stands(),
						r.edge.Engine.LocalNodeBins().Presses[lsoWindow])
				}
				if f, err := corestationlog.Fold(r.core.eng.DB().DB, r.bin.ID); err != nil || f.Count != b.UOPRemaining {
					t.Errorf("Core holds the bin at %d and folds it to %d (%v)", b.UOPRemaining, f.Count, err)
				}
				rt, err := r.edge.DB.GetProcessNodeRuntime(r.window)
				mustNil(t, err, "the window's seat")
				if rt.RemainingUOPCached != 0 {
					t.Errorf("the window's seat shows %d and holds no bin, want 0", rt.RemainingUOPCached)
				}
			})
		}
	}
}

// TestScenario_CarriedCount_StrokesBeforeAPressMoveNothingAfterIt: a line draws
// from the window's bin before a CLEAR, a LOAD or a PUSH, with a count of 25 made 3
// strokes before it or with none, and the station's log brings Core all of it in the
// order it was made. The strokes stay inside the load the press ended: the cleared
// bin holds 0, the new load what the LOAD said. A bin sent on takes them along. The
// press books the bin out as it stood: at 25, and behind the count at 22.
// cost: 5 leaves, each its own Core, Edge and databases: the strokes are the
// station's and the count Core's.
func TestScenario_CarriedCount_StrokesBeforeAPressMoveNothingAfterIt(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		press   ccPress
		counted bool // the station is cut off: the count and the press wait with the strokes
		held    int  // what the bin held as it was pressed
	}{
		{"CLEAR", ccPresses[0], false, 25},
		{"PUSH", ccPresses[2], false, 25},
		{"REPLACE PARTIAL", ccPresses[3], false, 25},
		{"COUNT and CLEAR", ccPresses[0], true, 22},
		{"COUNT and PUSH", ccPresses[2], true, 22},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newCcRig(t, c.press, true)
			db := r.core.eng.DB()
			strokes := func() (n int) {
				mustNil(t, db.QueryRow(`SELECT count(*) FROM station_log WHERE kind = 'draw'`).Scan(&n), "the strokes at Core")
				return n
			}
			r.uses(2)
			if c.counted {
				r.giveUp("the COUNT", r.count, nil)
			}
			r.uses(3)
			if c.counted {
				r.presses("COUNT")
				if n := strokes(); n != 0 {
					t.Fatalf("fixture: Core has %d strokes before the %s", n, c.press.name)
				}
				r.settle()
			} else {
				r.settle()
				mustNil(t, r.bus.Asking(r.tap), "the "+c.press.name)
			}
			if c.press.name != "PUSH" {
				booked := fmt.Sprintf("%s-%d@%s", ccPart, c.held, ccRoom)
				wrote := fmt.Sprintf("clear_for_reuse %d>0", c.held)
				if c.counted {
					wrote = "cycle_count 28>25, " + wrote // the 2 strokes before the count are ahead of it
				}
				if c.press.stays {
					wrote += ", set_for_production 0>35, manifest_confirmed 35>35"
				}
				if got := r.cms(r.mark, r.bin.ID); got != booked || r.wrote() != wrote {
					t.Errorf("CMS is told %s and the bin's ledger says %q, want %s and %q", got, r.wrote(), booked, wrote)
				}
			}
			r.settle()
			r.quiet()
			b, err := db.GetBin(r.bin.ID)
			mustNil(t, err, "the bin")
			folded, err := corestationlog.Fold(db.DB, r.bin.ID)
			mustNil(t, err, "the bin's fold")
			at := c.press.door.out + "-"
			if c.press.stays {
				at = lsoWindow
			}
			if left := c.press.left(c.held); b.UOPRemaining != left || folded.Count != left || !strings.HasPrefix(r.binAt(b.Label), at) {
				t.Errorf("Core holds the bin at %d and folds it to %d, want %d at %s; %s", b.UOPRemaining, folded.Count,
					left, at, r.stands())
			}
			if n := strokes(); n != 5 {
				t.Errorf("fixture: Core has %d strokes of the line, want 5", n)
			}
		})
	}
}

// TestScenario_CarriedCount_StrokesAfterAPressAreInTheSeatsCount: a line makes
// five strokes on the window's bin between a LOAD or a CLEAR and Core's word of
// it. Core counts them on top of what the press set, and so does the line's seat,
// whichever of Core's answer and its announcement comes first, and whether or not
// Core had the strokes when it wrote the press.
// cost: 6 leaves, each its own Core, Edge and databases: the strokes are the
// station's and the count Core's.
func TestScenario_CarriedCount_StrokesAfterAPressAreInTheSeatsCount(t *testing.T) {
	t.Parallel()
	for _, press := range []ccPress{ccPresses[0], ccPresses[3]} {
		for first, heard := range map[string][]string{"the announcement": {theAnnouncement, theAnswer},
			"the answer": {theAnswer, theAnnouncement}, "the strokes": {theAnnouncement, theAnswer}} {
			t.Run(press.name+", "+first+" first", func(t *testing.T) {
				t.Parallel()
				r := newCcRig(t, press, true)
				db := r.core.eng.DB()
				r.giveUp("the "+press.name, func() error { return press.tap(r.edge.Engine, r.line.node) }, nil)
				if first == "the strokes" {
					r.uses(5)
				}
				r.coreDoesIt()
				if first != "the strokes" {
					r.uses(5)
				}
				r.hears(heard...)
				r.quiet()

				b, err := db.GetBin(r.bin.ID)
				mustNil(t, err, "the bin")
				rt, err := r.edge.DB.GetProcessNodeRuntime(r.line.node)
				mustNil(t, err, "the line's seat")
				if want := press.left(ccHeld) - 5; b.UOPRemaining != want || rt.ActiveBinID == nil || *rt.ActiveBinID != b.ID ||
					rt.RemainingUOPCached != want || rt.ActiveBinEpoch != b.DeltaEpoch {
					t.Errorf("Core holds the bin at %d of load %d and the line's seat at %d of load %d, want %d at both",
						b.UOPRemaining, b.DeltaEpoch, rt.RemainingUOPCached, rt.ActiveBinEpoch, want)
				}
			})
		}
	}
}

// lineAtTheWindow is a line that draws its part straight from the window's bin,
// counted by its own counter: set up through the station's own doors, which let a
// second process have a loader's window for its position, and its own order brings
// it the bin.
func (r *ccRig) lineAtTheWindow() {
	r.t.Helper()
	t, edb, eng := r.t, r.edge.DB, r.edge.Engine
	eng.SetInventoryDeltaSink(edgeuop.New(edb, "edge.test", edb, edb))
	proc, err := edb.CreateProcess("CC-LINE", "a line at the window", "", "", false)
	mustNil(t, err, "the line's process")
	_, err = eng.StationService().SetLoosePositions(proc, []string{lsoWindow})
	mustNil(t, err, "the window is the line's position")
	nodes, err := edb.ListProcessNodesByProcess(proc)
	mustNil(t, err, "the line's node")
	style, err := edb.CreateStyle("CC-LINE-S", "", proc)
	mustNil(t, err, "the line's style")
	mustNil(t, edb.SetActiveStyle(proc, &style), "the style active")
	_, err = eng.StyleService().UpsertClaim(eng.CoreNodeKinds(), processes.NodeClaimInput{StyleID: style,
		CoreNodeName: lsoWindow, Role: protocol.ClaimRoleConsume, SwapMode: protocol.SwapModeSequential, PayloadCode: ksrPartA,
		UOPCapacity: 40, ReorderPoint: 0, InboundSource: ksrMktA, InboundStaging: ksrSpot, OutboundStaging: ksrOutStg,
		OutboundDestination: ksrDest, KeepStagedNode: domain.Ptr(""), AutoReorder: domain.Ptr(false)})
	mustNil(t, err, "the line's claim")
	mustNil(t, edgemessaging.NewPlantClaimsPublisher(edb, "edge.test", 0).PublishChanged(proc), "its claims")
	r.line = &ccLine{process: proc, node: nodes[0].ID, style: style}

	mustNil(t, eng.OrderManager().ConfirmDelivery(r.brought.ID, 1), "the bin received")
	r.settle()
	off, err := r.core.eng.DB().GetNodeByName(ksrOutStg)
	mustNil(t, err, "a spot off the window")
	b, err := r.core.eng.DB().GetBin(r.bin.ID)
	mustNil(t, err, "the bin")
	_, err = r.core.eng.BinService().MoveByHand(b, off.ID)
	mustNil(t, err, "the bin off the window")
	r.settle()
	o, err := eng.OrderManager().CreateMoveOrder(&r.line.node, 1, ksrOutStg, lsoWindow, false, edgeorders.NoDemand())
	mustNil(t, err, "the line's order")
	r.land("the line's bin", *o)
	mustNil(t, eng.OrderManager().ConfirmDelivery(o.ID, 1), "the line has it")
	r.settle()
}
