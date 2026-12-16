// Core's corrections of a station's seats, from a real Edge's log to a real
// Core and back: the Edge's shipper sends its rows as log.page, Core judges
// them and keeps a count correction (shingocore/store/stationlog), Core's
// sender sends it as log.correction (shingocore/messaging), and the Edge takes
// it as a row of its log (shingoedge/engine HandleLogCorrection).
//
//go:build docker

package scenarios

import (
	"fmt"
	"reflect"
	"testing"

	"shingo/protocol"
	"shingo/protocol/router"

	coreharness "shingocore/testharness"

	coremessaging "shingocore/messaging"
	"shingocore/service"
	"shingocore/store/audit"
	coreplantclaims "shingocore/store/plantclaims"
	corelog "shingocore/store/stationlog"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
	edgeuop "shingoedge/uop"
)

// correctionRig is a logRig whose Edge takes log.correction as main.go routes
// it, with Core's sender, a seat at node on the Edge and the carts Core
// placed there: x arrived (2801) and was lifted (2802), and b, declared 30 at
// Core, arrived (2803) and landed at the seat with that count.
type correctionRig struct {
	*logRig
	send *coremessaging.LogCorrectionSender
	node string
	seat int64
	b    int64
}

func newCorrectionRig(t *testing.T, station, node string) *correctionRig {
	t.Helper()
	r := &correctionRig{logRig: newLogRig(t, station), node: node}
	r.beat()
	r.shipAll()
	sub := router.NewSubject()
	router.RegisterSubject(sub, protocol.SubjectLogCorrection, r.edge.Engine.HandleLogCorrection)
	inner := r.edge.Ingestor.Dispatch
	r.edge.Ingestor.Dispatch = func(env *protocol.Envelope) {
		var d protocol.Data
		if env.Type == protocol.TypeData && env.DecodePayload(&d) == nil && d.Subject == protocol.SubjectLogCorrection {
			sub.Dispatch(env, &d)
			return
		}
		inner(env)
	}
	r.send = coremessaging.NewLogCorrectionSender(r.coreDB,
		service.EpochAnnounce{Topic: "shingo.dispatch", CoreStation: "core.test"})

	// Core: the node, the carts and their placements, naming the station's
	// era as Core holds it.
	var era int64
	mustNil(t, r.coreDB.QueryRow(`SELECT era FROM station_log_applied WHERE station_uid = $1`, station).Scan(&era),
		"the station's era at Core")
	var nodeID int64
	mustNil(t, r.coreDB.QueryRow(`INSERT INTO nodes (name) VALUES ($1) RETURNING id`, node).Scan(&nodeID), "the node")
	binType := coreharness.SetupStandardData(t, r.coreDB).BinType.ID
	cart := func() int64 {
		var id int64
		mustNil(t, r.coreDB.QueryRow(`INSERT INTO bins (bin_type_id, payload_code) VALUES ($1, 'PART-A') RETURNING id`,
			binType).Scan(&id), "a cart")
		return id
	}
	x := cart()
	r.b = cart()
	mustNil(t, audit.AppendBinUOP(r.coreDB.DB, r.b, nil, 30, audit.OpSetForProduction, "test", nil, "PART-A", "test",
		audit.BinUOPContext{}), "declare b at 30")
	for _, p := range []struct {
		seq, cart int64
		arrive    bool
	}{{2801, x, true}, {2802, x, false}, {2803, r.b, true}} {
		q := `INSERT INTO bin_placements (seq, bin_id, source, to_node_id, to_station_uid, to_era, to_applied)
			VALUES ($1, $2, 'arrival', $3, $4, $5, 0)`
		if !p.arrive {
			q = `INSERT INTO bin_placements (seq, bin_id, source, from_node_id, from_station_uid, from_era, from_applied)
				VALUES ($1, $2, 'lift', $3, $4, $5, 0)`
		}
		_, err := r.coreDB.Exec(q, p.seq, p.cart, nodeID, station, era)
		mustNil(t, err, "a placement")
	}

	// The Edge: a consume seat at the node, and b landing there at 30, through
	// the count's writer as an Edge runs it.
	db := r.edgeDB
	r.edge.Engine.SetInventoryDeltaSink(edgeuop.New(db, station, db, db))
	process, err := db.CreateProcess(node+"-PROC", "", "", "", false)
	mustNil(t, err, "the process")
	r.seat, err = db.CreateProcessNode(processes.NodeInput{ProcessID: process, CoreNodeName: node, Code: "C1",
		Name: "the seat", Sequence: 1, Enabled: true})
	mustNil(t, err, "the seat")
	style, err := db.CreateStyle(node+"-STYLE", "", process)
	mustNil(t, err, "the style")
	mustNil(t, db.SetActiveStyle(process, &style), "the style active")
	_, err = upsertClaimLegacySimple(db, processes.NodeClaimInput{StyleID: style, CoreNodeName: node,
		Role: protocol.ClaimRoleConsume, SwapMode: protocol.SwapModeSimple, PayloadCode: "PART-A", UOPCapacity: 50})
	mustNil(t, err, "the claim")
	_, err = db.EnsureProcessNodeRuntime(r.seat)
	mustNil(t, err, "the seat's runtime")
	r.edge.Engine.HandleBinLanded(protocol.BinLanded{BinID: r.b, CoreNodeName: node, Count: 30, Epoch: 1,
		PayloadCode: "PART-A", PayloadKnown: true, PlacedSeq: 2803})
	if got := r.edgeCount(); got != 30 {
		t.Fatalf("b landed at the seat at %d, want 30", got)
	}
	return r
}

// draws stands in for two of the Edge's strokes on b, each a part off the
// seat's count and a draw row (stationlog.AppendDraw, the stroke path's
// writer): a read-failed catch-up whose stop began while the seat held no told
// stamp, so the Edge sent none from before the stop (engine catchUpTolds),
// then a stroke. Core flags the catch-up: it cannot say which cart the parts
// are on. A catch-up with one arrival in its stretch (step 4) or nothing moving
// would leave Core and the Edge agreeing, and the Edge's taking a correction
// could not be seen; a jump is no catch-up since step 1. It returns the
// second's row.
func (r *correctionRig) draws() stationlog.Ref {
	r.t.Helper()
	in := protocol.StrokeInput{CountSettings: protocol.CountSettings{Role: protocol.ClaimRoleConsume}, Part: "PART-A",
		Parts: 1, CartPresent: true, CartPart: "PART-A", CartPartRecorded: true, Count: 10}
	var ref stationlog.Ref
	for _, d := range []stationlog.Draw{{CatchUp: stationlog.CatchUpFailed}, {}} {
		_, err := r.edgeDB.DB.Exec(`UPDATE process_node_runtime_states SET remaining_uop_cached = remaining_uop_cached - 1
			WHERE process_node_id = ?`, r.seat)
		mustNil(r.t, err, "the stroke's count")
		d.Seat, d.Node, d.Rule, d.In, d.Out = r.seat, r.node, protocol.CountRuleVersion, in, protocol.Stroke(in)
		ref, err = stationlog.AppendDraw(r.edgeDB.DB, d)
		mustNil(r.t, err, "the stroke's draw row")
	}
	return ref
}

func (r *correctionRig) edgeCount() int {
	r.t.Helper()
	rt, err := r.edgeDB.GetProcessNodeRuntime(r.seat)
	mustNil(r.t, err, "read the seat")
	return rt.RemainingUOPCached
}

// due is Core's corrections due to the station, "kind|cart|count@era|as of".
func (r *correctionRig) due() []string {
	r.t.Helper()
	cs, err := r.coreDB.DueLogCorrections(r.station)
	mustNil(r.t, err, "the corrections due")
	out := []string{}
	for _, c := range cs {
		count := "-"
		if c.Count != nil {
			count = fmt.Sprint(*c.Count)
		}
		out = append(out, fmt.Sprintf("%s|%d|%s@%d|%d", c.Kind, c.Cart, count, c.AsOfEra, c.AsOf))
	}
	return out
}

// sendAll has Core's sender send what is due and the bus carry it.
func (r *correctionRig) sendAll() int {
	r.t.Helper()
	n, err := r.send.Send(r.station)
	mustNil(r.t, err, "Core's send")
	r.bus.PumpAll()
	return n
}

// TestScenario_StationLog_AnEdgeTakingEachCorrectionEndsOnCoresCount (CS16):
// cart b, declared 30 at Core, is at the seat. Each of two pages of the Edge's
// log carries a catch-up the Edge charged to b, which Core flags (draws), and
// a stroke that stands on b, so the Edge holds 26 and Core 28. Core holds 29 as of the first page's stroke row, then 28 as of the
// second's. Sent between the pages (and taken by the Edge after it wrote the
// second page's rows, which it re-applies), then 28 as of the later row as a
// correction of its own; or unsent between them, moved in place to 28 as of
// the later row: either way the Edge, taking each correction as it arrives,
// ends on Core's 28, and nothing more is sent.
func TestScenario_StationLog_AnEdgeTakingEachCorrectionEndsOnCoresCount(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		sent bool
	}{{"sent", true}, {"unsent", false}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newCorrectionRig(t, "edge.correct-"+c.name, "CORR-"+c.name)
			r2 := r.draws()
			r.shipAll()
			if got, want := r.due(), []string{fmt.Sprintf("count|%d|29@%d|%d", r.b, r2.Era, r2.ID)}; !reflect.DeepEqual(got, want) {
				t.Fatalf("after the first page Core holds due %q, want b's 29 as of the stroke's row %q", got, want)
			}
			if c.sent {
				n, err := r.send.Send(r.station)
				mustNil(t, err, "Core's send between the pages")
				if n != 1 {
					t.Fatalf("Core sent %d between the pages, want 1", n)
				}
			}
			r4 := r.draws()
			if got := r.edgeCount(); got != 26 {
				t.Fatalf("the Edge counts %d after its four strokes, want 26", got)
			}
			r.shipAll() // the second page to Core, and a sent correction to the Edge
			if c.sent {
				if got := r.edgeCount(); got != 27 {
					t.Errorf("sent: the Edge took 29 as of row %d and holds %d, want 27: 29 less its two strokes since",
						r2.ID, got)
				}
			}
			if got, want := r.due(), []string{fmt.Sprintf("count|%d|28@%d|%d", r.b, r4.Era, r4.ID)}; !reflect.DeepEqual(got, want) {
				t.Fatalf("after the second page Core holds due %q, want b's 28 as of the later row %q", got, want)
			}
			if n := r.sendAll(); n != 1 {
				t.Errorf("Core sent %d after the second page, want 1", n)
			}
			f, err := corelog.Fold(r.coreDB.DB, r.b)
			mustNil(t, err, "Core's fold of b")
			if got := r.edgeCount(); got != 28 || f.Count != 28 {
				t.Errorf("the Edge holds %d and Core folds b to %d, want both 28", got, f.Count)
			}
			if n := r.sendAll(); n != 0 || len(r.due()) != 0 || r.edgeCount() != 28 {
				t.Errorf("sent again: %d sent, due %q, the Edge holds %d; want none, none, 28", n, r.due(), r.edgeCount())
			}
		})
	}
}

// TestScenario_StationLog_ASecondCountAtCoreAtOneRowReachesTheEdge (CS23):
// cart b, declared 30 and landed at the seat, stands at a node the station
// claims at Core. A person counts b at Core, 25, as of the station's applied
// row; Core sends it and the Edge takes 25. Counted again at Core at the same
// row, 22, the count is a correction of its own, sent, and the Edge takes 22.
// Counted twice more at that row before a send, 20 then 18, the unsent one
// moves in place: one send, and the Edge ends on Core's 18. Each count is the
// audit door's (audit.AppendBinUOP), which declares it and keeps the
// correction, and no count announcement, so only the corrections reach the
// Edge.
func TestScenario_StationLog_ASecondCountAtCoreAtOneRowReachesTheEdge(t *testing.T) {
	t.Parallel()
	r := newCorrectionRig(t, "edge.correct-recount", "CORR-RECOUNT")
	_, err := r.coreDB.ReplacePlantClaimsFromStation("CORR-RECOUNT-PROC", r.station,
		[]coreplantclaims.StyleRow{{ProcessID: "CORR-RECOUNT-PROC", StyleID: "CORR-RECOUNT-STYLE", IsActive: true}},
		[]coreplantclaims.ClaimRow{{ProcessID: "CORR-RECOUNT-PROC", StyleID: "CORR-RECOUNT-STYLE", CoreNodeName: r.node,
			Role: protocol.ClaimRoleConsume, SwapMode: protocol.SwapModeSimple, PayloadCode: "PART-A", UOPCapacity: 50}},
		nil, 0)
	mustNil(t, err, "Core mirrors the station's claim at the node")
	_, err = r.coreDB.Exec(`UPDATE bins SET node_id = (SELECT id FROM nodes WHERE name = $1) WHERE id = $2`, r.node, r.b)
	mustNil(t, err, "b stands at the node at Core")
	var era, row int64
	mustNil(t, r.coreDB.QueryRow(`SELECT era, applied_id FROM station_log_applied WHERE station_uid = $1`, r.station).
		Scan(&era, &row), "the station's applied row")
	count := func(n int) {
		t.Helper()
		mustNil(t, audit.AppendBinUOP(r.coreDB.DB, r.b, nil, n, audit.OpCycleCount, "test", nil, "PART-A", "counter",
			audit.BinUOPContext{}), fmt.Sprintf("a count of %d at Core", n))
	}
	ends := func(what string, want int, sent int) {
		t.Helper()
		if n := r.sendAll(); n != sent {
			t.Errorf("%s: Core sent %d, want %d", what, n, sent)
		}
		f, err := corelog.Fold(r.coreDB.DB, r.b)
		mustNil(t, err, "Core's fold of b")
		if got := r.edgeCount(); got != want || f.Count != want {
			t.Errorf("%s: the Edge holds %d and Core folds b to %d, want both %d", what, got, f.Count, want)
		}
	}
	count(25)
	if got, want := r.due(), []string{fmt.Sprintf("count|%d|25@%d|%d", r.b, era, row)}; !reflect.DeepEqual(got, want) {
		t.Fatalf("after the first count at Core: due %q, want b's 25 as of the applied row %q", got, want)
	}
	ends("the first count, sent", 25, 1)
	count(22)
	if got, want := r.due(), []string{fmt.Sprintf("count|%d|22@%d|%d", r.b, era, row)}; !reflect.DeepEqual(got, want) {
		t.Errorf("after a second count at the same row, the first sent: due %q, want b's 22 %q", got, want)
	}
	ends("the second count at the row, sent", 22, 1)
	count(20)
	count(18)
	if got, want := r.due(), []string{fmt.Sprintf("count|%d|18@%d|%d", r.b, era, row)}; !reflect.DeepEqual(got, want) {
		t.Errorf("after two more counts at the row before a send: due %q, want the later moved in place %q", got, want)
	}
	ends("two more counts at the row, sent once", 18, 1)
	ends("nothing more", 18, 0)
}
