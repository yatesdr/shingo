//go:build docker

package scenarios

// A count Core has not answered, and the CLEAR, UNLOAD, PUSH or LOAD pressed
// after it at the same loader's window. Both sides real: the presses go through
// the station's own doors, Core clears the bin or sends it on, books what it
// held at the CMS boundary the window lies in, and the fleet simulator carries
// the bin. By hand: when the messages are carried, and which are lost.

import (
	"fmt"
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
	{name: "LOAD", door: lsoLoad, tap: func(e *edgeengine.Engine, window int64) error {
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
	case "PUSH", "LOAD":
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
	r.giveUp("the COUNT, its answer held back", r.count, func() bool {
		r.bus.PumpEdgeOutbox()
		return r.answersHeld() == 1
	})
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
		r.bus.PumpEdgeOutbox()
		return lost
	})
	r.bus.RewriteEdgeToCore(nil)
}

// answersAreLost drops every answer Core holds for the station.
func (r *ccRig) answersAreLost() {
	r.t.Helper()
	_, err := r.core.eng.DB().Exec(`UPDATE outbox SET sent_at = now() WHERE sent_at IS NULL AND msg_type = $1`,
		"data.reply."+protocol.SubjectEdgeAnswer)
	mustNil(r.t, err, "Core's answers lost")
}

// presses is the press with nothing carried: it goes out and waits, and the
// tile says it alone.
func (r *ccRig) presses() {
	r.t.Helper()
	r.giveUp("the "+r.press.name+" after it", r.tap, nil)
	said := r.edge.Engine.LocalNodeBins().Presses
	if p := said[lsoWindow]; len(said) != 1 || p == nil || !strings.HasPrefix(p.Text, r.press.name+" sent") || p.Refused {
		r.t.Errorf("the window's tile says %+v, want the %s waiting and nothing else", p, r.press.name)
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

var ccFates = []ccFate{
	{"the count is answered", func(r *ccRig) {
		mustNil(r.t, r.bus.Asking(r.count), "the COUNT")
		r.presses()
	}, ccCounted, "CLEAR"},
	{"the count had not left", func(r *ccRig) {
		r.giveUp("the COUNT", r.count, nil)
		r.presses()
	}, ccCounted, ""},
	{"the count had not left, and the station restarts", func(r *ccRig) {
		r.giveUp("the COUNT", r.count, nil)
		r.presses()
		r.restarts()
	}, ccCounted, ""},
	{"the count is answered late", func(r *ccRig) {
		r.countLeaves()
		r.presses()
	}, ccCounted, ""},
	{"the count's answer is lost, and the station restarts", func(r *ccRig) {
		r.countLeaves()
		r.answersAreLost()
		r.restarts()
		r.presses()
	}, ccCounted, ""},
	{"the count is lost on the way", func(r *ccRig) {
		r.countIsLost()
		r.presses()
	}, ccCounted, "CLEAR"},
	{"the count is lost on the way, and the station restarts", func(r *ccRig) {
		r.countIsLost()
		r.restarts()
		r.presses()
	}, ccCounted, "CLEAR"},
	{"the bin was counted at Core since, and the count had not left", func(r *ccRig) {
		r.giveUp("the COUNT", r.count, nil)
		r.countedAtCore()
		r.presses()
	}, ccAtCore, "CLEAR"},
	{"the count is refused, late", func(r *ccRig) {
		r.giveUp("the COUNT", r.count, nil)
		r.countedAtCore()
		for r.answersHeld() == 0 {
			r.bus.PumpEdgeOutbox()
		}
		r.presses()
	}, ccAtCore, "CLEAR"},
	{"the count had not left, and a CLEAR was pressed between", func(r *ccRig) {
		r.giveUp("the COUNT", r.count, nil)
		r.clearsFirst()
		r.presses()
	}, ccCounted, ""},
	{"the count had not left, a CLEAR was pressed between, and the station restarts", func(r *ccRig) {
		r.giveUp("the COUNT", r.count, nil)
		r.clearsFirst()
		r.presses()
		r.restarts()
	}, ccCounted, "LOAD"},
	{"the count is at Core, and a CLEAR that did not leave was pressed between", func(r *ccRig) {
		r.countLeaves()
		r.clearsFirst()
		r.presses()
	}, ccCounted, "LOAD"},
}

// clearsFirst is a CLEAR at the window that waits there, for the press to take
// its place.
func (r *ccRig) clearsFirst() {
	r.t.Helper()
	r.giveUp("a CLEAR before it", func() error {
		return r.edge.Engine.ClearBin(r.window, drawnAt(r.edge.Engine, r.window), "", false, nil)
	}, nil)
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
	rows, err := r.core.eng.DB().Query(`SELECT op, before_uop, after_uop FROM bin_uop_ledger
		WHERE bin_id = $1 AND id > $2 AND op <> 'lifted' ORDER BY id`, r.bin.ID, r.mark.ledger)
	mustNil(r.t, err, "the bin's ledger")
	defer rows.Close()
	var out []string
	for rows.Next() {
		var op string
		var before, after *int
		mustNil(r.t, rows.Scan(&op, &before, &after), "a row of the bin's ledger")
		out = append(out, fmt.Sprintf("%s %v>%v", op, pinIntOrNil(before), pinIntOrNil(after)))
	}
	mustNil(r.t, rows.Err(), "the bin's ledger")
	return strings.Join(out, ", ")
}

// TestScenario_CarriedCount_ThePressAfterItTakesItsNumber: a person counts the
// bin at a window at 25 where Core holds 30, and before Core has answered
// presses CLEAR, UNLOAD or PUSH. The bin is cleared, or sent on, at 25, and CMS
// is told 25 left the storeroom, whether the count had left the station or not,
// was answered late, or lost, and across a restart of the station; so it is with
// a LOAD that puts a full bin in its place, which the count goes ahead of. A
// count Core refuses because a person counted the bin there since is refused all
// the same, and the bin goes at that person's number.
// cost: 27 leaves, each its own Core, Edge and databases, some with a station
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
				fate.run(r)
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
					t.Errorf("want the bin with %d at %s; %s", left, at, r.stands())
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
// from the window's bin while the station is cut off, and CLEAR, LOAD or PUSH
// reaches Core before the strokes do, with a count of 25 made 3 strokes before it
// or with none. The strokes stay inside the load the press ended: the cleared bin
// holds 0, the new load what the LOAD said. A bin sent on takes them along. A CLEAR
// that brings a count books the bin out at 22, as it stood; one that brings none at
// Core's number, without the strokes to come. On the ordinary day Core has them.
// cost: 7 leaves, each its own Core, Edge and databases: the strokes are the
// station's and the count Core's.
func TestScenario_CarriedCount_StrokesBeforeAPressMoveNothingAfterIt(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		press   ccPress
		counted bool
		late    bool // the strokes reach Core after the press
		booked  int  // what a CLEAR or a LOAD books out, 0 for a PUSH
		held    int  // what the bin held as it was pressed
	}{
		{"CLEAR, Core has the strokes", ccPresses[0], false, false, 25, 25},
		{"LOAD, Core has the strokes", ccPresses[3], false, false, 25, 25},
		{"CLEAR, the strokes come after", ccPresses[0], false, true, 30, 25},
		{"PUSH, the strokes come after", ccPresses[2], false, true, 0, 25},
		{"LOAD, the strokes come after", ccPresses[3], false, true, 30, 25},
		{"COUNT and CLEAR, the strokes come after", ccPresses[0], true, true, 22, 22},
		{"COUNT and PUSH, the strokes come after", ccPresses[2], true, true, 0, 22},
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
			if c.late {
				r.presses()
				r.bus.PumpEdgeOutbox()
			} else {
				r.settle()
			}
			if n := strokes(); (n == 0) != c.late {
				t.Fatalf("fixture: Core has %d strokes before the %s", n, c.press.name)
			}
			if !c.late {
				mustNil(t, r.bus.Asking(r.tap), "the "+c.press.name)
			}
			if c.press.name != "PUSH" {
				booked := fmt.Sprintf("%s-%d@%s", ccPart, c.booked, ccRoom)
				wrote := fmt.Sprintf("clear_for_reuse %d>0", c.booked)
				if c.counted {
					wrote = "cycle_count 30>25, " + wrote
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
				t.Errorf("the strokes come: Core holds the bin at %d and folds it to %d, want %d at %s; %s", b.UOPRemaining, folded.Count,
					left, at, r.stands())
			}
			if n := strokes(); n != 5 {
				t.Errorf("fixture: Core has %d strokes of the line, want 5", n)
			}
		})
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
