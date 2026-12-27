// A catch-up across a swap, from a real Edge's read-failed stop to a real
// Core: the Edge's counter read fails, Core lifts the seat's cart and sets
// another down while it cannot be read, and the read that comes back counts
// the parts made meanwhile in one lump. Real: Core against Postgres (its
// tables, its BinService lift and move, which send the pickup and landing
// words, its log page and correction sender) and the Edge engine against
// SQLite (its PLC poll on a driven ticker, its words, its log and shipper).
// By hand: the PLC's counter value (the PLC cache), when the poll passes and
// the order in which the bus carries Core's words and the Edge's read.
//
//go:build docker

package scenarios

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"shingo/integration/harness"
	"shingo/protocol"
	"shingo/protocol/router"

	coremessaging "shingocore/messaging"
	coreservice "shingocore/service"
	corestore "shingocore/store"
	"shingocore/store/audit"
	coreorders "shingocore/store/orders"
	coreplantclaims "shingocore/store/plantclaims"
	coreharness "shingocore/testharness"

	"shingoedge/config"
	edgeengine "shingoedge/engine"
	"shingoedge/logship"
	edgestore "shingoedge/store"
	"shingoedge/store/processes"
	edgestationlog "shingoedge/store/stationlog"
	edgeharness "shingoedge/testharness"
	edgeuop "shingoedge/uop"
)

const swapPLC, swapTag = "SWAP-PLC", "COUNTER"

// swapRig is one station's seat at a node of Core's, of role (produce or
// consume), counted by the PLC tag SWAP-PLC/COUNTER, with carts a and b of
// PART-A in storage at Core, each declared at full (newSwapRig: 0 for
// produce, 50 for consume). Nothing runs on its own: the test passes the
// poll, ships the log and pumps the bus.
type swapRig struct {
	t       *testing.T
	station string
	full    int
	coreDB  *corestore.DB
	core    *coreharness.Tables
	bins    *coreservice.BinService
	seatID  int64 // Core's node
	a, b    int64
	edgeDB  *edgestore.DB
	edge    *edgeharness.Edge
	ship    *logship.Shipper
	bus     *harness.Bus
	poll    *passTicker
	seat    int64 // the Edge's seat
	value   int   // the counter's value in the PLC cache
}

func newSwapRig(t *testing.T, station string, role protocol.ClaimRole) *swapRig {
	t.Helper()
	full := 0
	if role == protocol.ClaimRoleConsume {
		full = 50
	}
	return newSwapRigOf(t, station, role, 100, full)
}

// newSwapRigOf is newSwapRig with the claim's capacity and the carts' count.
func newSwapRigOf(t *testing.T, station string, role protocol.ClaimRole, capacity, full int) *swapRig {
	t.Helper()
	r := &swapRig{t: t, station: station, full: full, coreDB: coreharness.OpenDB(t)}
	node := "SWAP-SEAT-" + string(role)

	// Core: the seat and a storage node, the station's claim at the seat (as
	// Core takes the station's plant.claims), and the two carts, declared.
	announce := coreservice.EpochAnnounce{Topic: "shingo.dispatch", CoreStation: "core.test"}
	r.bins = coreservice.NewBinService(r.coreDB, coreservice.NewBinManifestService(r.coreDB, announce))
	r.core = coreharness.NewTables(t, r.coreDB, nil,
		coreharness.RoutesOnly(protocol.SubjectEdgeHeartbeat, protocol.SubjectLogPage))
	r.core.Data.SetLogCorrectionSender(coremessaging.NewLogCorrectionSender(r.coreDB, announce))
	var storage int64
	mustNil(t, r.coreDB.QueryRow(`INSERT INTO nodes (name) VALUES ($1) RETURNING id`, node).Scan(&r.seatID), "the seat")
	mustNil(t, r.coreDB.QueryRow(`INSERT INTO nodes (name) VALUES ($1) RETURNING id`, node+"-STORE").Scan(&storage),
		"the storage node")
	_, err := r.coreDB.ReplacePlantClaimsFromStation(node+"-PROC", station,
		[]coreplantclaims.StyleRow{{ProcessID: node + "-PROC", StyleID: node + "-STYLE", IsActive: true}},
		[]coreplantclaims.ClaimRow{{ProcessID: node + "-PROC", StyleID: node + "-STYLE", CoreNodeName: node, Role: role,
			SwapMode: protocol.SwapModeSequential, PayloadCode: "PART-A", UOPCapacity: capacity}}, nil, 0)
	mustNil(t, err, "the station claims the seat at Core")
	cart := func(label string) int64 {
		id := coreharness.CreateBinAtNode(t, r.coreDB, "PART-A", storage, label).ID
		mustNil(t, r.coreDB.SetBinManifest(id, `{"items":[]}`, "PART-A", r.full), "the cart's count")
		mustNil(t, audit.AppendBinUOP(r.coreDB.DB, id, nil, r.full, audit.OpSetForProduction, "test", nil, "PART-A",
			"test", audit.BinUOPContext{}), "the cart's declaration")
		return id
	}
	r.a, r.b = cart(node+"-A"), cart(node+"-B")

	// The Edge: the process, its seat and claim, and its production
	// counter, then the engine with the poll on a ticker the test passes.
	db := edgeharness.OpenDB(t)
	process, err := db.CreateProcess(node+"-PROC", "", "", "", false)
	mustNil(t, err, "the process")
	r.seat, err = db.CreateProcessNode(processes.NodeInput{ProcessID: process, CoreNodeName: node, Code: "S1",
		Name: "the seat", Sequence: 1, Enabled: true})
	mustNil(t, err, "the seat")
	style, err := db.CreateStyle(node+"-STYLE", "", process)
	mustNil(t, err, "the style")
	mustNil(t, db.SetActiveStyle(process, &style), "the style active")
	_, err = upsertClaimLegacySimple(db, processes.NodeClaimInput{StyleID: style, CoreNodeName: node, Role: role,
		SwapMode: protocol.SwapModeSequential, PayloadCode: "PART-A", UOPCapacity: capacity,
		InboundSource: "SRC-GROUP", OutboundDestination: "DST-GROUP"})
	mustNil(t, err, "the claim")
	_, err = db.EnsureProcessNodeRuntime(r.seat)
	mustNil(t, err, "the seat's runtime")
	mustNil(t, db.SetProcessCounter(process, swapPLC, swapTag, true, "", true), "the counter")
	r.startEdge(db)
	r.read(100, "the first read, which seeds the counter")
	return r
}

// startEdge starts an Edge engine and its shipper on db, as a station starts on
// its file, with the poll on a ticker the test passes; the engine before it is
// stopped.
func (r *swapRig) startEdge(db *edgestore.DB) {
	t, station := r.t, r.station
	t.Helper()
	if r.edge != nil {
		r.edge.Engine.Stop()
	}
	r.edgeDB = db
	clk := &w6LoopClock{}
	eng := edgeengine.New(edgeengine.Config{DB: db, LogFunc: func(string, ...any) {}, PollClock: clk,
		AppConfig: &config.Config{StationUID: station, Counter: config.CounterConfig{JumpThreshold: 100000}}})
	eng.Start()
	t.Cleanup(eng.Stop)
	eng.SetInventoryDeltaSink(edgeuop.New(db, station, db, db))
	r.edge = edgeharness.WireEdge(t, eng, db, station)
	sub := router.NewSubject()
	router.RegisterSubject(sub, protocol.SubjectLogCorrection, eng.HandleLogCorrection)
	inner := r.edge.Ingestor.Dispatch
	r.edge.Ingestor.Dispatch = func(env *protocol.Envelope) {
		var d protocol.Data
		if env.Type == protocol.TypeData && env.DecodePayload(&d) == nil && d.Subject == protocol.SubjectLogCorrection {
			sub.Dispatch(env, &d)
			return
		}
		inner(env)
	}
	r.ship = shipLog(t, eng, db, station)
	r.bus = harness.NewBus(t, harness.EdgeSide{EdgeStore: db, EdgeIngestor: r.edge.Ingestor},
		harness.CoreSide{CoreStore: r.coreDB, CoreIngestor: r.core.Ingestor})
	mustNil(t, r.edge.Heartbeat(), "the heartbeat")
	r.bus.PumpAll()
	r.shipAll()
	for deadline := time.Now().Add(10 * time.Second); clk.ticker() == nil; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the Edge's poll never took its ticker")
		}
	}
	r.poll = clk.ticker()
}

// read puts v in the counter's place in the PLC cache and passes the poll.
func (r *swapRig) read(v int, what string) {
	r.t.Helper()
	r.value = v
	r.edge.Engine.PLCManager().SetTagValueForTest(swapPLC, swapTag, float64(v))
	r.poll.pass(r.t, what)
}

// fail makes the counter unreadable and passes the poll: the read fails and
// the Edge's stop opens.
func (r *swapRig) fail() {
	r.t.Helper()
	r.edge.Engine.PLCManager().SetTagValueForTest(swapPLC, swapTag, "unreadable")
	r.poll.pass(r.t, "the failed read")
}

// shipAll ships the Edge's log and lets the bus settle, twice: Core's
// corrections after a page reach the Edge, and the rows the Edge writes for
// them reach Core.
func (r *swapRig) shipAll() {
	r.t.Helper()
	for range 2 {
		mustNil(r.t, r.ship.ShipPending(), "a pass of the shipper")
		r.bus.PumpAll()
	}
}

// land sets cart down at the seat at Core as a robot order's settle does
// (BinService.ApplyMultiBinArrival), which sends the landing word; lift lifts
// it off (BinService.Lift), which sends the pickup. Neither is carried to the
// Edge until the bus is pumped.
func (r *swapRig) land(cart int64) {
	r.t.Helper()
	_, err := r.bins.ApplyMultiBinArrival(0, []coreorders.BinArrivalInstruction{{BinID: cart, ToNodeID: r.seatID}})
	mustNil(r.t, err, "the landing")
}

func (r *swapRig) lift(cart int64) {
	r.t.Helper()
	l, err := r.bins.Lift(cart, coreservice.PickupNotice{})
	mustNil(r.t, err, "the lift")
	if !l.Moved {
		r.t.Fatalf("the lift of cart %d moved nothing", cart)
	}
}

// swapBooks is the state both sides hold: Core's counts of a and b, the cart
// at the Edge's seat and its count there.
type swapBooks struct{ CoreA, CoreB, EdgeCart, EdgeCount int64 }

// books reads the rig's swapBooks.
func (r *swapRig) books() swapBooks {
	r.t.Helper()
	var s swapBooks
	mustNil(r.t, r.coreDB.QueryRow(`SELECT uop_remaining FROM bins WHERE id = $1`, r.a).Scan(&s.CoreA), "Core's a")
	mustNil(r.t, r.coreDB.QueryRow(`SELECT uop_remaining FROM bins WHERE id = $1`, r.b).Scan(&s.CoreB), "Core's b")
	rt, err := r.edgeDB.GetProcessNodeRuntime(r.seat)
	mustNil(r.t, err, "the Edge's seat")
	if rt.ActiveBinID != nil {
		s.EdgeCart = *rt.ActiveBinID
	}
	s.EdgeCount = int64(rt.RemainingUOPCached)
	return s
}

// catchUps is Core's verdicts on the station's catch-up draws,
// "row|verdict|cart|parts".
func (r *swapRig) catchUps() []string {
	r.t.Helper()
	rows, err := r.coreDB.Query(`SELECT COALESCE(m6_row::text, '-') || '|' || verdict || '|' ||
		COALESCE(cart::text, '-') || '|' || parts FROM station_log_verdicts
		WHERE station_uid = $1 AND kind = 'draw' AND catch_up ORDER BY era, id`, r.station)
	mustNil(r.t, err, "the catch-ups' verdicts")
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var s string
		mustNil(r.t, rows.Scan(&s), "a verdict")
		out = append(out, s)
	}
	mustNil(r.t, rows.Err(), "the verdicts")
	return out
}

// edgeCharged is the cart the Edge's catch-up draw charged, as its log holds
// it: the seat's cart when the read came back.
func (r *swapRig) edgeCharged() int64 {
	r.t.Helper()
	var cart int64
	mustNil(r.t, r.edgeDB.QueryRow(`SELECT json_extract(body, '$.cart') FROM station_log
		WHERE kind = 'draw' AND json_extract(body, '$.catch_up') = 'read_failed'`).Scan(&cart),
		"the Edge's one catch-up draw")
	return cart
}

// TestScenario_CatchUp_TheFirstCountAfterAnUpdateCountsInARestoredEra: a
// station restored from a backup is in the era Core opened for it, and Core
// sets aside each counter's first count there, since the station knows less
// than Core does. Then it takes the update to one table of counters (Edge v85)
// while its line makes 5 parts. Their count comes in as a start's catch-up, and
// Core counts it: the counter has counted in this era before, under the same
// number.
func TestScenario_CatchUp_TheFirstCountAfterAnUpdateCountsInARestoredEra(t *testing.T) {
	t.Parallel()
	r := newSwapRig(t, "edge.update-restored", protocol.ClaimRoleProduce)
	core := func(when string, want int64) {
		t.Helper()
		if got := r.books().CoreA; got != want {
			t.Fatalf("%s Core holds %d on the cart, want %d", when, got, want)
		}
	}
	aside := func(when string, want int) {
		t.Helper()
		var got int
		mustNil(t, r.coreDB.QueryRow(`SELECT COUNT(*) FROM station_log_first_since_close f
			JOIN station_log l ON l.station_uid = f.station_uid AND l.era = f.era AND l.id = f.id
			WHERE f.station_uid = $1 AND l.kind = 'reading'`, r.station).Scan(&got), "the counts set aside")
		if got != want {
			t.Fatalf("%s Core has set aside %d first counts, want %d", when, got, want)
		}
	}
	start := func(file, when string) *edgestore.DB {
		t.Helper()
		db, err := edgestore.Open(file)
		mustNil(t, err, "open the file "+when)
		t.Cleanup(func() { db.Close() })
		r.startEdge(db)
		return db
	}
	r.land(r.a)
	r.bus.PumpAll()
	r.read(103, "three parts")
	r.shipAll()
	backup := filepath.Join(t.TempDir(), "backup.db")
	_, err := r.edgeDB.Exec(`VACUUM INTO ?`, backup)
	mustNil(t, err, "the backup")
	r.read(110, "seven parts the backup does not hold")
	r.shipAll()
	core("before the restore", 10)

	db := start(backup, "of the backup")
	r.read(112, "the first count since the restore")
	r.shipAll()
	aside("after the restore", 1)
	core("after the restore", 10)
	r.read(114, "two parts")
	r.shipAll()
	core("with the era open", 12)

	r.edge.Engine.Stop()
	mustNil(t, db.Close(), "close the file")
	mustNil(t, edgestore.MigrateDown(backup, 85), "the file as the release before left it")
	start(backup, "after the update")
	r.read(119, "the five parts made over the update")
	r.shipAll()
	aside("after the update", 1)
	core("after the update", 17)
}

// TestScenario_CatchUp_ASwapDuringAStopEndsTheSameWhicheverArrivesFirst: a
// seat holds cart a, landed by Core, and counts 3 parts on it. Its counter's
// read fails; meanwhile Core lifts a and sets b down, and the read that comes
// back counts 30 parts in one lump. Core's words reach the Edge before the
// read (the Edge charges b) or after it (the Edge charges a, gone). Either
// way Core charges b, the one cart that arrived while the counter was not
// read (row 2), and both books end the same: a with its 3, b with the 30, at
// Core and at the seat. A produce seat adds the parts; a consume seat takes
// them. Before the final-fixes brief's step 4 Core flagged the catch-up and b
// ended at its full count on both sides: the 30 were on no cart.
func TestScenario_CatchUp_ASwapDuringAStopEndsTheSameWhicheverArrivesFirst(t *testing.T) {
	t.Parallel()
	for _, role := range []protocol.ClaimRole{protocol.ClaimRoleProduce, protocol.ClaimRoleConsume} {
		t.Run(string(role), func(t *testing.T) {
			t.Parallel()
			sign := int64(1)
			if role == protocol.ClaimRoleConsume {
				sign = -1
			}
			ends := map[string]swapBooks{}
			for _, wordsFirst := range []bool{true, false} {
				order := map[bool]string{true: "words first", false: "read first"}[wordsFirst]
				r := newSwapRig(t, fmt.Sprintf("edge.swap-%s-%t", role, wordsFirst), role)
				full := int64(r.full)
				r.land(r.a)
				r.bus.PumpAll()
				r.read(103, "three parts on a")
				r.shipAll()
				if got, want := r.books(), (swapBooks{full + 3*sign, full, r.a, full + 3*sign}); got != want {
					t.Fatalf("%s: before the stop the books are %+v, want %+v", order, got, want)
				}
				r.fail()
				r.lift(r.a)
				r.land(r.b)
				if wordsFirst {
					r.bus.PumpAll()
				}
				r.read(133, "the read that comes back, 30 parts in one lump")
				if got, want := r.edgeCharged(), map[bool]int64{true: r.b, false: r.a}[wordsFirst]; got != want {
					t.Fatalf("%s: the Edge's catch-up charged cart %d, want %d (b %d, a %d)", order, got, want, r.b, r.a)
				}
				r.shipAll()
				want := swapBooks{full + 3*sign, full + 30*sign, r.b, full + 30*sign}
				if got := r.books(); got != want {
					t.Errorf("%s: the books end %+v, want %+v: a keeps its 3 parts, b takes the 30", order, got, want)
				}
				if got, want := r.catchUps(), []string{fmt.Sprintf("2|charged_to|%d|%d", r.b, 30*sign)}; fmt.Sprint(got) != fmt.Sprint(want) {
					t.Errorf("%s: Core's verdicts on the catch-up are %q, want %q", order, got, want)
				}
				ends[order] = swapBooks{CoreA: r.books().CoreA - full, CoreB: r.books().CoreB - full,
					EdgeCount: r.books().EdgeCount - full}
			}
			if ends["words first"] != ends["read first"] {
				t.Errorf("the books moved %+v with the words first and %+v with the read first, want the same",
					ends["words first"], ends["read first"])
			}
		})
	}
}

// release releases the seat's cart as an operator does, in the two halves
// dispatch carries: the Edge's count statement and RELEASE row
// (store.DB.ReleaseCount; count nil declares the seat's own number), then
// Core's declaration of that count at the row, typed against the station's
// number (BinManifestService.AuditReleaseOverride and
// SyncOrClearForReleasedFenced, under an order holding the cart). A count of
// 0 releases it empty.
func (r *swapRig) release(count *int) {
	r.t.Helper()
	rt, err := r.edgeDB.GetProcessNodeRuntime(r.seat)
	mustNil(r.t, err, "the Edge's seat")
	own := rt.RemainingUOPCached
	node, err := r.coreDB.GetNode(r.seatID)
	mustNil(r.t, err, "Core's seat")
	written, ref, landed, err := r.edgeDB.ReleaseCount(0, processes.CarrierOf(rt), count, nil,
		edgestationlog.Release{Node: node.Name})
	mustNil(r.t, err, "the Edge's release")
	if !landed || rt.ActiveBinID == nil {
		r.t.Fatalf("the Edge's release wrote nothing: the seat holds %v", rt.ActiveBinID)
	}
	cart := *rt.ActiveBinID
	kind := protocol.DispositionReleasePartial
	if written == 0 {
		kind = protocol.DispositionReleaseEmpty
	}
	order := &coreorders.Order{EdgeUUID: fmt.Sprintf("split-%s-%d", r.station, ref.ID), StationUID: r.station,
		OrderType: "complex", Status: "staged", PayloadCode: "PART-A", Quantity: 1, SourceNode: node.Name}
	mustNil(r.t, r.coreDB.CreateOrder(order), "the release's order")
	coreharness.ClaimBinForTest(r.t, r.coreDB, cart, order.ID)
	manifest := coreservice.NewBinManifestService(r.coreDB, coreservice.EpochAnnounce{})
	mustNil(r.t, manifest.AuditReleaseOverride(cart, order.ID, &protocol.UOPDisposition{Kind: kind, Count: written,
		CountSuggested: &own}, "operator"), "the release's override audit")
	mustNil(r.t, manifest.SyncOrClearForReleasedFenced(cart, order.ID, &written, kind, "operator",
		&coreservice.ReleaseFence{Station: r.station, Log: &coreservice.LogAnchor{Station: r.station, Era: ref.Era,
			ID: ref.ID}}), "Core's release")
}

// doubt is the doubt list's catch-up lines for the rig's carts
// (InventoryService.Loop, stationlog.CatchUpBins), "cart reason parts", a or
// b for the cart, sorted. The rig's carts are set, never confirmed, so the
// list's other lines for them (unconfirmed) are the rig's and not read.
func (r *swapRig) doubt() []string {
	r.t.Helper()
	v, err := coreservice.NewInventoryService(r.coreDB).Loop(context.Background(), time.Now(), 30*time.Minute,
		coreservice.LoopMarks{FarBelowZeroPct: 10, OverRangePct: 10})
	mustNil(r.t, err, "the inventory loop")
	out := []string{}
	late := []string{coreservice.DoubtLateOnBin, coreservice.DoubtLateOnNone, coreservice.DoubtLeftUnread}
	for _, d := range v.Doubt {
		if name := map[int64]string{r.a: "a", r.b: "b"}[d.BinID]; name != "" && slices.Contains(late, d.Reason) {
			out = append(out, fmt.Sprintf("%s %s %d", name, d.Reason, d.Parts))
		}
	}
	slices.Sort(out)
	return out
}

// missing is a's lines on the discrepancy list
// (AuditService.ListBinUOPDiscrepancies), "op before->after", with the parts
// a split took as used.
func (r *swapRig) missing() []string {
	r.t.Helper()
	rows, err := coreservice.NewAuditService(r.coreDB).ListBinUOPDiscrepancies(500, 0)
	mustNil(r.t, err, "the discrepancy list")
	out := []string{}
	for _, row := range rows {
		if row.BinID != r.a {
			continue
		}
		line := fmt.Sprintf("%s %d->%d", row.Op, *row.BeforeUOP, *row.AfterUOP)
		var meta struct {
			Used *int `json:"catch_up_used"`
		}
		if row.Metadata != nil && json.Unmarshal([]byte(*row.Metadata), &meta) == nil && meta.Used != nil {
			line += fmt.Sprintf(" used %d", *meta.Used)
		}
		out = append(out, line)
	}
	return out
}

// took is what a split recorded taking from a (audit.OpCatchUpAbsorbed),
// "parts, the rest n to b", or "" for none.
func (r *swapRig) took() string {
	r.t.Helper()
	var parts, rest, to int64
	err := r.coreDB.QueryRow(`SELECT (metadata->>'parts')::int, (metadata->>'rest')::int,
		(metadata->>'charged_to')::bigint FROM bin_uop_ledger WHERE bin_id = $1 AND op = $2`, r.a,
		audit.OpCatchUpAbsorbed).Scan(&parts, &rest, &to)
	if errors.Is(err, sql.ErrNoRows) {
		return ""
	}
	mustNil(r.t, err, "what the split took from a")
	return fmt.Sprintf("%d, the rest %d to %s", parts, rest, map[int64]string{r.a: "a", r.b: "b"}[to])
}

// TestScenario_CatchUp_ASplitLumpEndsTheSameWhicheverArrivesFirst: a seat
// holds cart a (consume: 400, a of 1,000 drawn by 600; produce: 100 made).
// Its counter's read fails; a is released, Core lifts it and sets b down, and
// the read that comes back counts 1,000 parts in one lump, Core's words
// reaching the Edge before it or after. Released empty, or typed at 500, a's
// end is confirmed: the split takes the 400 a lost out of the lump, b takes
// 600, a keeps what its release declared, and neither is in doubt. Released
// at the station's own number, b takes the lump and both are listed. Parts
// the split took are not missing on the discrepancy list. The final-fixes
// brief's step 7: b took the whole lump in every case.
func TestScenario_CatchUp_ASplitLumpEndsTheSameWhicheverArrivesFirst(t *testing.T) {
	t.Parallel()
	typed := func(n int) *int { return &n }
	for _, c := range []struct {
		role         protocol.ClaimRole
		name         string
		count        *int // the release's count; nil, the seat's own
		full, before int  // a's and b's count at the start, and a's when the read fails
		lump         int
		a, b         int64
		doubt        []string
		missing      []string // a's lines on the discrepancy list
		took         string   // what the split recorded taking from a
	}{
		{protocol.ClaimRoleConsume, "released empty", typed(0), 1000, 400, 1000, 0, 400, []string{}, []string{},
			"400, the rest 600 to b"},
		{protocol.ClaimRoleConsume, "released empty, a lump of 300", typed(0), 1000, 400, 300, 0, 1000, []string{},
			[]string{"released_empty 100->0 used 300"}, "300, the rest 0 to b"},
		{protocol.ClaimRoleConsume, "released at its own number", nil, 1000, 400, 1000, 400, 0,
			[]string{"a left_unread 1000", "b late_on_bin 1000"}, []string{}, ""},
		{protocol.ClaimRoleProduce, "typed at 500", typed(500), 0, 100, 1000, 500, 600, []string{}, []string{},
			"400, the rest 600 to b"},
		{protocol.ClaimRoleProduce, "released at its own number", nil, 0, 100, 1000, 100, 1000,
			[]string{"a left_unread 1000", "b late_on_bin 1000"}, []string{}, ""},
	} {
		t.Run(string(c.role)+" "+c.name, func(t *testing.T) {
			t.Parallel()
			sign := int64(1)
			if c.role == protocol.ClaimRoleConsume {
				sign = -1
			}
			ends := map[string]swapBooks{}
			for _, wordsFirst := range []bool{true, false} {
				order := map[bool]string{true: "words first", false: "read first"}[wordsFirst]
				r := newSwapRigOf(t, fmt.Sprintf("edge.split-%s-%t-%d-%t", c.role, c.count == nil, c.lump, wordsFirst),
					c.role, 2000, c.full)
				r.land(r.a)
				r.bus.PumpAll()
				drawn := int(sign) * (c.before - c.full)
				r.read(100+drawn, "the parts on a before the stop")
				r.shipAll()
				if got, want := r.books(), (swapBooks{int64(c.before), int64(c.full), r.a, int64(c.before)}); got != want {
					t.Fatalf("%s: before the stop the books are %+v, want %+v", order, got, want)
				}
				r.fail()
				r.release(c.count)
				r.lift(r.a)
				r.land(r.b)
				if wordsFirst {
					r.bus.PumpAll()
				}
				r.read(100+drawn+c.lump, "the read that comes back, the parts made meanwhile in one lump")
				r.shipAll()
				if got, want := r.books(), (swapBooks{c.a, c.b, r.b, c.b}); got != want {
					t.Errorf("%s: the books end %+v, want %+v", order, got, want)
				}
				charged := c.b - int64(c.full)
				if got, want := r.catchUps(), []string{fmt.Sprintf("2|charged_to|%d|%d", r.b, charged)}; fmt.Sprint(got) != fmt.Sprint(want) {
					t.Errorf("%s: Core's verdicts on the catch-up are %q, want %q", order, got, want)
				}
				if got := r.doubt(); !slices.Equal(got, c.doubt) {
					t.Errorf("%s: the doubt list names %q, want %q", order, got, c.doubt)
				}
				if got := r.missing(); !slices.Equal(got, c.missing) {
					t.Errorf("%s: the discrepancy list shows a as %q, want %q", order, got, c.missing)
				}
				if got := r.took(); got != c.took {
					t.Errorf("%s: the split recorded taking %q from a, want %q", order, got, c.took)
				}
				ends[order] = r.books()
				ends[order] = swapBooks{CoreA: ends[order].CoreA, CoreB: ends[order].CoreB, EdgeCount: ends[order].EdgeCount}
			}
			if ends["words first"] != ends["read first"] {
				t.Errorf("the books end %+v with the words first and %+v with the read first, want the same",
					ends["words first"], ends["read first"])
			}
		})
	}
}
