package engine

// readers_pin_test.go — the counting build's readers pin, the Edge's half: the
// script (shared/readerspin) driven through a started engine on a real
// database, every Edge reader's value at each checkpoint written to
// edge.golden, and the count-bearing messages the Edge sent Core, in the order
// Core received them, to edge-out.json (for Core's half to replay).

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/testutil"
	"shingo/shared/readerspin"
	"shingoedge/config"
	"shingoedge/domain"
	"shingoedge/internal/testdb"
	"shingoedge/logship"
	"shingoedge/messaging"
	"shingoedge/plc"
	"shingoedge/store"
	"shingoedge/store/catalog"
	"shingoedge/store/counters"
	storeorders "shingoedge/store/orders"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
	"shingoedge/uop"
)

var updateReadersPin = flag.Bool("update-readers-pin", false,
	"rewrite shared/readerspin/edge.golden and edge-out.json from this run")

var readersPinDir = filepath.Join("..", "..", "shared", "readerspin")

// TestReadersPin_TheEdgesReaders drives the readers pin's script through a
// started engine from the release before's database where the log begins
// (upgrade), and holds each Edge reader's value at each checkpoint to
// shared/readerspin/edge.golden and the messages Core receives to
// edge-out.json, taking Core's corrections (core-out.json, takeTold) and acks
// (coreAck) as they come. No ticker fires on the script's clock: the only
// passes are the script's (polls, the CATID monitor's read, the slot watch,
// the pile sink's flush, the outage's link tick).
//
// serial: it sets the process clock (clock.SetDefault), which every engine's loops read
func TestReadersPin_TheEdgesReaders(t *testing.T) {
	s, err := readerspin.Load()
	testutil.MustNoErr(t, err, "the script")
	r := newPinRig(t, s)
	r.run()

	golden := r.golden.String()
	out := r.outJSON()
	goldenPath := filepath.Join(readersPinDir, readerspin.EdgeGoldenFile)
	outPath := filepath.Join(readersPinDir, readerspin.EdgeOutFile)
	if *updateReadersPin {
		testutil.MustNoErr(t, os.WriteFile(goldenPath, []byte(golden), 0o644), "write edge.golden")
		testutil.MustNoErr(t, os.WriteFile(outPath, out, 0o644), "write edge-out.json")
		return
	}
	const regen = "  cd shingo-edge && go test ./engine/ -run TestReadersPin_TheEdgesReaders -update-readers-pin\n" +
		"then the Core half, which replays edge-out.json and writes the corrections this half takes\n" +
		"(core-out.json); repeat the two until neither file moves:\n" +
		"  cd integration && go test -tags docker ./scenarios/ -run TestReadersPin_TheCoresReaders -update-readers-pin"
	want, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatalf("read %s: %v; write it:\n%s", goldenPath, err, regen)
	}
	if diff := firstDiff(string(want), golden); diff != "" {
		t.Errorf("an Edge reader's value moved: %s\nA move a ruling names is a row of named-differences.json; "+
			"any other is a behaviour change. Once the change is named, regenerate:\n%s", diff, regen)
	}
	if !bytes.Equal(readerspin.RawEdgeOut(), out) {
		t.Errorf("the messages Core receives for the script moved (edge-out.json is stale). Regenerate:\n%s", regen)
	}
}

// firstDiff names the first line where two goldens differ, "" when equal.
func firstDiff(want, got string) string {
	w, g := strings.Split(want, "\n"), strings.Split(got, "\n")
	for i := 0; i < len(w) || i < len(g); i++ {
		var a, b string
		if i < len(w) {
			a = w[i]
		}
		if i < len(g) {
			b = g[i]
		}
		if a != b {
			return fmt.Sprintf("line %d: want %q, got %q", i+1, a, b)
		}
	}
	return ""
}

// pinClock is the process clock the script sets. Its tickers and waits are a
// manual clock's that never advances, so no loop reading the process clock
// turns; Now is the script's time.
type pinClock struct {
	*clock.Manual
	mu  sync.Mutex
	now time.Time
}

func (c *pinClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *pinClock) set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
}

// pinPass is the poll loop's clock: its ticker is fired by the rig, one pass at
// a time. The loop asks C each time it waits, so a pass is over when it asks
// again.
type pinPass struct {
	clock.Clock
	mu  sync.Mutex
	cur chan time.Time
	gen int
}

func (p *pinPass) NewTicker(time.Duration) clock.Ticker { return p }
func (p *pinPass) Stop()                                {}
func (p *pinPass) Reset(time.Duration)                  {}

func (p *pinPass) C() <-chan time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cur = make(chan time.Time)
	p.gen++
	return p.cur
}

// pass fires one poll pass and returns when it is over.
func (p *pinPass) pass(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	var ch chan time.Time
	var gen int
	for {
		p.mu.Lock()
		ch, gen = p.cur, p.gen
		p.mu.Unlock()
		if ch != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the poll loop never waited on its ticker")
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case ch <- time.Now():
	case <-time.After(20 * time.Second):
		t.Fatal("the poll loop did not take the pass")
	}
	for {
		p.mu.Lock()
		done := p.gen != gen
		p.mu.Unlock()
		if done {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the poll pass did not end")
		}
		time.Sleep(100 * time.Microsecond)
	}
}

// pinPLC is one process's PLC: the MES struct's five slots and the slot the
// program counts on, and the load station's counter.
type pinPLC struct {
	structName string
	catid      [mesSlots]int64
	count      [mesSlots]int64
	counting   int
	loads      int64
	station    string
}

// pinProc is one process of the script as the Edge holds it.
type pinProc struct {
	spec   readerspin.Process
	id     int64
	styles map[string]int64
	plc    *pinPLC
}

// pinRig is the script's plant on a started engine.
type pinRig struct {
	t       *testing.T
	s       *readerspin.Script
	clk     *pinClock
	poll    *pinPass
	path    string
	db      *store.DB
	eng     *Engine
	wl      *recordingWarlink
	sink    *uop.Mutator
	logShip *logship.Shipper
	hb      *messaging.Heartbeater
	procs   map[string]*pinProc
	order   []string
	nodes   map[string]int64 // core node name -> process node id
	parts   map[string]readerspin.Part
	// down is Core unreachable: nothing is delivered (the log's publish fails
	// and the outbox stands) until it comes back.
	down bool
	// onLog is from the upgrade on (upgrade): the Edge is the release before's
	// database on this tree, the heartbeat names the log, Core answers it,
	// the log's pages go into what Core receives, and checkpoints are
	// recorded. Before it this tree stands in for the release before only to
	// make the script's orders and the PLC's counters: nothing it does is
	// recorded or reaches Core's half.
	onLog bool
	// coreEra and coreApplied are the stub Core's hold of the Edge's log: the
	// era it took and the last row of it it stored.
	coreEra, coreApplied int64
	// legs is each node's latest swap's legs (evac, supply) and Material page
	// move (material), for a move that names one; moved is the cart each leg
	// moved, by order id; uuids renames the Edge's order uuids in what Core
	// receives; asks is the uuids of the Material page's moves, whose requests
	// Core receives (countBearing).
	legs  map[string]map[string]int64
	moved map[int64]int64
	uuids map[string]string
	asks  map[string]bool
	// cells is the digest of the last cell catalog Core got.
	cells string
	// told is the corrections Core sent the station (core-out.json, the
	// Core's half's), and nextTold the first not yet taken (takeTold).
	told     []readerspin.Out
	nextTold int
	// coreURL is the stub Core's count door (serveCount).
	coreURL string
	// countMu guards the person's count at the stub Core's count door: the
	// answer it gives but the fence (reply), what the Edge asked (asked) and
	// what the door answered (answer).
	countMu sync.Mutex
	reply   protocol.BinCountResponse
	asked   *protocol.BinCountRequest
	answer  []byte
	out     []readerspin.Out
	golden  strings.Builder
}

func newPinRig(t *testing.T, s *readerspin.Script) *pinRig {
	t.Helper()
	r := &pinRig{t: t, s: s, clk: &pinClock{Manual: clock.NewManual(s.Start), now: s.Start}, poll: &pinPass{Clock: clock.Real()},
		procs: map[string]*pinProc{}, nodes: map[string]int64{}, parts: map[string]readerspin.Part{},
		legs: map[string]map[string]int64{}, moved: map[int64]int64{}, uuids: map[string]string{}, asks: map[string]bool{}}
	prev := clock.Default()
	clock.SetDefault(r.clk)
	t.Cleanup(func() { clock.SetDefault(prev) })
	for _, p := range s.Parts {
		r.parts[p.Code] = p
	}
	told, err := readerspin.CoreOut()
	testutil.MustNoErr(t, err, "core-out.json")
	r.told = told
	r.path = testdb.Path(t)
	db, err := store.OpenMigrated(r.path)
	testutil.MustNoErr(t, err, "the Edge's database")
	t.Cleanup(func() { _ = db.Close() })
	r.db = db
	r.wl = &recordingWarlink{}
	for _, p := range s.Processes {
		for i := 1; i <= mesSlots; i++ {
			r.wl.tags = append(r.wl.tags, plc.WarlinkTagInfo{Name: p.Struct + ".Prod_Counter_" + slotSuffix(i), Type: "DINT"})
		}
		if p.StationCounter != "" {
			r.wl.tags = append(r.wl.tags, plc.WarlinkTagInfo{Name: p.StationCounter, Type: "DINT"})
		}
	}
	r.configure()
	r.serveCount()
	r.boot()
	return r
}

// boot starts the Edge on its database as cmd/shingoedge does: the engine
// (whose Start writes the run's start row), its release points and pile
// sink, the log's shipper, the bridge to the stub Core's count door, and the
// claims its boot publishes (the publisher's full snapshot), before any cart
// word: Core writes a placement row only for a move at a node a station
// claims, and the rows are what its whose-parts table reads
// (stationlog.whoseParts).
func (r *pinRig) boot() {
	t := r.t
	cfg := config.Defaults()
	cfg.StationUID = r.s.Station
	// The plant's zone, in which the production chart's days and hours read.
	cfg.Timezone = "UTC"
	idle := clock.NewManual(r.s.Start)
	r.eng = New(Config{AppConfig: cfg, DB: r.db, LogFunc: func(string, ...any) {}, Warlink: r.wl, PollClock: r.poll,
		DemandReconcileClock: idle, StrandedClock: idle, SlotWatchClock: idle})
	r.eng.SetReleasePointSource(dbPoints{db: r.db})
	// The Core link (OnCoreAck, ageFeeds) on the script's clock, so its rows
	// are stamped as the run's. The stub Core answers no order reconcile, as
	// an ack after a gap asks (reconcileAfterGap): Core moves no order of the
	// script while the Edge cannot hear it.
	r.eng.feeds.now = r.clk.Now
	r.eng.feeds.reconcile = func() error { return nil }
	r.eng.Start()
	t.Cleanup(r.eng.Stop)
	// The start row's mark is random and its at the wall clock's
	// (Engine.writeStartRow): the rig writes them as this run's, a fixed mark
	// at the script's time, so the log Core receives is the same each run.
	_, err := r.db.Exec(`UPDATE station_log SET body = json_set(body, '$.mark', ?, '$.at', ?) WHERE era > 0 AND kind = ?`,
		"readers-pin-upgrade", stationlog.Stamp(r.clk.Now()), protocol.LogKindStart)
	testutil.MustNoErr(t, err, "the start row on the script's clock")
	r.sink = uop.New(r.db, r.s.Station, r.db, r.db)
	r.eng.SetInventoryDeltaSink(r.sink)
	r.startShipper()
	bridgeCore(t, r.eng, r.coreURL)
	testutil.MustNoErr(t, messaging.NewPlantClaimsPublisher(r.db, r.s.Station, 0).PublishAll(), "the claims")
	r.deliver()
}

// configure sets the plant up on the Edge as its Settings pages do: the
// catalog, each process with its styles, claims and pins, the A/B pair's
// pulling side, the pile, and each seat empty of carts.
func (r *pinRig) configure() {
	t, db := r.t, r.db
	for i, p := range r.s.Parts {
		testutil.MustNoErr(t, db.UpsertPayloadCatalog(&catalog.CatalogEntry{ID: int64(i + 1), Name: p.Code, Code: p.Code,
			UOPCapacity: p.Capacity}), "catalog "+p.Code)
	}
	for _, spec := range r.s.Processes {
		pp := &pinProc{spec: spec, styles: map[string]int64{}, plc: &pinPLC{structName: spec.Struct, station: spec.StationCounter}}
		var err error
		pp.id, err = db.CreateProcess(spec.Name, "", "", "", false)
		testutil.MustNoErr(t, err, "process "+spec.Name)
		seq := 0
		for _, st := range spec.Styles {
			for _, c := range st.Claims {
				if _, ok := r.nodes[c.Node]; ok {
					continue
				}
				seq++
				id, err := db.CreateProcessNode(processes.NodeInput{ProcessID: pp.id, CoreNodeName: c.Node, Code: c.Node,
					Name: c.Node, Sequence: seq, Enabled: true})
				testutil.MustNoErr(t, err, "node "+c.Node)
				_, err = db.EnsureProcessNodeRuntime(id)
				testutil.MustNoErr(t, err, "runtime "+c.Node)
				r.nodes[c.Node] = id
			}
		}
		var active int64
		for _, st := range spec.Styles {
			sid, err := db.CreateStyle(st.Name, "", pp.id)
			testutil.MustNoErr(t, err, "style "+st.Name)
			pp.styles[st.Name] = sid
			testutil.MustNoErr(t, db.SetStyleExpectedCATID(sid, fmt.Sprint(st.CATID)), "pin "+st.Name)
			for _, c := range st.Claims {
				_, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
					StyleID: sid, CoreNodeName: c.Node, Role: protocol.ClaimRole(c.Role), SwapMode: protocol.SwapMode(c.Swap),
					PayloadCode: c.Part, UOPCapacity: r.parts[c.Part].Capacity, ReorderPoint: 5,
					InboundSource: "RP-MKT", OutboundDestination: pinOutbound(spec.Name), PairedCoreNode: c.Paired,
					StrictPack: c.Strict, PackTolerancePct: c.TolerancePct, HoldLimit: c.HoldLimit,
					KeepStagedNode: domain.Ptr(""), AutoReorder: domain.Ptr(false),
				})
				testutil.MustNoErr(t, err, "claim "+st.Name+" at "+c.Node)
			}
			if st.Active {
				active = sid
			}
			// The PLC has run each style's part before: the monitor boots knowing it.
			testutil.MustNoErr(t, db.RecordPLCCATIDObservation(pp.id, r.s.PLC, fmt.Sprint(st.CATID)), "observed "+st.Name)
		}
		testutil.MustNoErr(t, db.SetActiveStyle(pp.id, &active), "active style of "+spec.Name)
		testutil.MustNoErr(t, db.SetChangeoverAutoArm(pp.id, "off"), "auto-arm off")
		for _, c := range spec.Styles[0].Claims {
			claim, err := db.GetStyleNodeClaimByNode(active, c.Node)
			testutil.MustNoErr(t, err, "claim at "+c.Node)
			testutil.MustNoErr(t, seatClaimCount(db, r.nodes[c.Node], &claim.ID, 0), "seat "+c.Node)
			if spec.ActivePull != "" {
				testutil.MustNoErr(t, db.SetActivePull(r.nodes[c.Node], c.Node == spec.ActivePull), "active pull "+c.Node)
			}
		}
		if p := spec.Pile; p != nil {
			_, err := db.CaptureLinesideBucket(r.nodes[p.Node], p.Part, p.Qty)
			testutil.MustNoErr(t, err, "the pile at "+p.Node)
		}
		// The program's part on slot 1, the other slots unused (-1), the counter
		// a running total.
		for i := range pp.plc.catid {
			pp.plc.catid[i] = -1
		}
		pp.plc.catid[0] = activeCATID(spec)
		pp.plc.count[0] = spec.StartCount
		r.procs[spec.Name] = pp
		r.order = append(r.order, spec.Name)
	}
}

// pinOutbound is where a process's claims send a cart away (a swap's evac, a
// Material page's move): a node a process, so the two processes' moves out
// wait on no one node's single inbound. The release before's Core half makes
// each (corePin.seed, in shared/readerspin/before/port.diff); this tree's
// starts from that run's database.
func pinOutbound(process string) string { return "RP-DEST-" + process }

// activeCATID is the CATID of the process's active style.
func activeCATID(p readerspin.Process) int64 {
	for _, st := range p.Styles {
		if st.Active {
			return st.CATID
		}
	}
	return 0
}

// startShipper wires the station log's shipper as cmd/shingoedge does: the
// log's lag (logship.Shipper.Lag) on /status and every heartbeat; a publish
// while Core is unreachable fails and its rows wait. The stub Core stores
// each page as Core's apply does (storePage) and answers what it holds
// (answerLog). From the upgrade (onLog) the heartbeat names the log
// (logship.Shipper.Beat, via Engine.StationLogBeat), a new run's shipper
// starts from Core's next answer, and every page goes to Core as sent. Before
// it the stub takes the stand-in's log at each delivery (logAck), and no page
// of it reaches Core.
func (r *pinRig) startShipper() {
	r.logShip = logship.New(r.db.DB, func(data []byte) error {
		if r.down {
			return fmt.Errorf("core unreachable")
		}
		var env protocol.Envelope
		if err := json.Unmarshal(data, &env); err != nil {
			return err
		}
		var d protocol.Data
		if err := env.DecodePayload(&d); err != nil {
			return err
		}
		var page protocol.LogPage
		if err := json.Unmarshal(d.Body, &page); err != nil {
			return err
		}
		if err := r.storePage(&page); err != nil {
			return err
		}
		if r.onLog {
			r.out = append(r.out, readerspin.Out{At: r.clk.Now(), Subject: protocol.SubjectLogPage, Body: d.Body})
		}
		return nil
	}, r.s.Station)
	r.coreEra, r.coreApplied = 0, 0
	r.eng.SetProductionTickLagFunc(r.logShip.Lag)
	r.hb = messaging.NewHeartbeater(nil, r.s.Station, "pin", "pin", "")
	if r.onLog {
		r.hb.LogFn = r.logShip.Beat
		return
	}
	r.logAck()
}

// storePage is the stub Core's apply of a log page, by the outcomes of Core's
// (store ApplyLogPage): a history page is stored by key and moves nothing; a
// live page in the era Core took is stored when it starts at the row after
// the one Core holds, and is a repeat when it ends at or below it. Core
// refuses any other, which the rig should never send: an error.
func (r *pinRig) storePage(p *protocol.LogPage) error {
	last := p.First + int64(len(p.Rows)) - 1
	switch {
	case protocol.IsLogHistoryEra(p.Era) || len(p.Rows) == 0:
	case p.Era == r.coreEra && p.First == r.coreApplied+1:
		r.coreApplied = last
	case p.Era == r.coreEra && last <= r.coreApplied:
	default:
		return fmt.Errorf("core refuses the log page of era %d, rows %d to %d: it holds era %d to row %d",
			p.Era, p.First, last, r.coreEra, r.coreApplied)
	}
	return nil
}

// answerLog is Core's answer naming the log, on a heartbeat's ack: the era it
// took and the last row it stored. The shipper sends the rest.
func (r *pinRig) answerLog() {
	r.logShip.TakeAnswer(&protocol.LogAnswer{Capability: protocol.LogCapability, Era: r.coreEra, Applied: r.coreApplied})
	testutil.MustNoErr(r.t, r.logShip.ShipPending(), "ship the station log")
}

// logAck is the stub's round with the log before the upgrade, while Core is
// reachable: it takes a higher era than its own at row 0 (as Core's
// AnswerHeartbeat does) and answers what it holds, and the shipper sends the
// rest. It stands in for the release before's tick shipper, whose stream
// reached Core, so the lag reads nothing pending; no heartbeat names this log
// and no page of it goes into what Core receives.
func (r *pinRig) logAck() {
	if r.down {
		return
	}
	testutil.MustNoErr(r.t, r.logShip.ShipPending(), "the log's walk")
	if h := r.logShip.Head(); h != nil && h.Era > r.coreEra {
		r.coreEra, r.coreApplied = h.Era, 0
	}
	r.answerLog()
}

// serveCount is the stub Core's bin-count door, which each boot bridges the
// engine's count asks to (bridgeCore). It answers the count being
// made (count) as Core's door does (Doors.binCount): the fence is none for a
// count at a row of this station's log (BinService.RecordCountAtLogRow
// states it to the asking station unfenced), and net 0 at seq 0 for a count
// at none (cursorFences with no cursor: the Edge sends no bin delta). It keeps
// what the Edge asked and what it answered.
func (r *pinRig) serveCount() {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		// t.Errorf, not a Must: this runs on the server's goroutine.
		if req.URL.Path != "/api/telemetry/bin-count" {
			if err := json.NewEncoder(w).Encode([]map[string]any{}); err != nil {
				r.t.Errorf("the stub Core's answer to %s: %v", req.URL.Path, err)
			}
			return
		}
		var asked protocol.BinCountRequest
		if err := json.NewDecoder(req.Body).Decode(&asked); err != nil {
			r.t.Errorf("the count the Edge asked: %v", err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		// When it was pressed is the wall clock's, and decides nothing here:
		// nobody counts at Core.
		asked.PressedAt = nil
		r.countMu.Lock()
		reply := r.reply
		if asked.LogEra == 0 && asked.LogID == 0 {
			net, seq := int64(0), int64(0)
			reply.AsOfNet, reply.AsOfSeq, reply.AsOfStation = &net, &seq, r.s.Station
		}
		body, err := json.Marshal(reply)
		r.asked, r.answer = &asked, body
		r.countMu.Unlock()
		if err != nil {
			r.t.Errorf("the stub Core's bin-count answer: %v", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if _, err := w.Write(body); err != nil {
			r.t.Errorf("the stub Core's bin-count answer: %v", err)
		}
	}))
	r.t.Cleanup(srv.Close)
	r.coreURL = srv.URL
}

// step is one thing the Edge does: a script event at the Edge's time for it.
type step struct {
	at  time.Time
	idx int
	ev  readerspin.Event
}

// run plays the script: each event at the Edge's time for it (a cart word at
// HeardAt, never for one it never hears), what Core receives delivered as it
// goes, and Core's corrections taken after the step that made Core send them
// (takeTold). An outage adds the heartbeat's link tick (linkTickAfter) and
// its end.
func (r *pinRig) run() {
	var steps []step
	for i, ev := range r.s.Events {
		if ev.IsCartWord() && ev.Never {
			continue
		}
		at := ev.At
		if ev.IsCartWord() {
			at = ev.HeardAt()
		}
		steps = append(steps, step{at: at, idx: i, ev: ev})
		if ev.Kind == readerspin.KindOutage {
			steps = append(steps, step{at: ev.At.Add(linkTickAfter), idx: -1, ev: readerspin.Event{Kind: "link_tick"}},
				step{at: *ev.Until, idx: -1, ev: readerspin.Event{Kind: "outage_end"}})
		}
	}
	sort.SliceStable(steps, func(i, j int) bool { return steps[i].at.Before(steps[j].at) })
	for _, st := range steps {
		r.clk.set(st.at)
		r.apply(st)
		r.deliver()
		r.takeTold(st.at)
	}
	if r.nextTold < len(r.told) {
		r.t.Fatalf("core-out.json carries %d correction(s) the script never reached (the first at %s): "+
			"regenerate both halves", len(r.told)-r.nextTold, r.told[r.nextTold].At.Format(time.RFC3339))
	}
}

// takeTold takes, as the Edge's router hands it over, each correction Core
// sent by at (core-out.json), once Core is reachable: after the step whose
// messages made Core send it, as Core sends one after the page's apply. The
// correction's own row ships with the next delivery.
func (r *pinRig) takeTold(at time.Time) {
	took := false
	for ; r.nextTold < len(r.told) && !r.down && !r.told[r.nextTold].At.After(at); r.nextTold++ {
		var c protocol.LogCorrection
		testutil.MustNoErr(r.t, json.Unmarshal(r.told[r.nextTold].Body, &c), "a correction")
		r.eng.HandleLogCorrection(&protocol.Envelope{Type: protocol.TypeData}, &c)
		took = true
	}
	if took {
		r.deliver()
	}
}

func (r *pinRig) apply(st step) {
	t, ev := r.t, st.ev
	if ev.Kind == readerspin.KindLogBegins {
		r.upgrade()
	}
	if ev.Kind == readerspin.KindCheckpoint || ev.Kind == readerspin.KindLogBegins {
		r.heartbeat()
	}
	if st.idx >= 0 && r.onLog {
		i := st.idx
		r.out = append(r.out, readerspin.Out{At: st.at, Event: &i})
	}
	switch ev.Kind {
	case readerspin.KindLand:
		r.land(ev)
	case readerspin.KindLift:
		r.eng.HandleBinPickedUpMessage(protocol.BinPickedUp{OrderUUID: r.movedBy(ev), BinID: ev.Cart,
			Location: ev.Node, PickedUpAt: ev.At, Epoch: ev.Epoch, PlacedSeq: ev.Seq})
	case readerspin.KindRetire:
		r.eng.HandleUOPAdjustment(protocol.UOPAdjustment{BinID: ev.Cart, CoreNodeName: ev.Node, Released: true,
			PlacedSeq: ev.Seq, Actor: "ui"})
	case readerspin.KindPoll:
		r.pollOnce(r.procs[ev.Process], ev.Strokes)
	case readerspin.KindCATID:
		p := r.procs[ev.Process]
		var v int64
		_, err := fmt.Sscan(ev.Value, &v)
		testutil.MustNoErr(t, err, "catid value")
		p.plc.catid[p.plc.counting] = v
		r.publish(p)
		r.eng.catidMon.tick(r.clk.Now())
	case readerspin.KindMoveCount:
		p := r.procs[ev.Process]
		p.plc.catid[ev.Slot-1] = p.plc.catid[p.plc.counting]
		p.plc.counting = ev.Slot - 1
		r.publish(p)
	case readerspin.KindSlotWatch:
		for _, name := range r.order {
			r.publish(r.procs[name])
		}
		r.eng.catidMon.watchSlots(r.clk.Now())
	case readerspin.KindRepoint:
		p := r.procs[ev.Process]
		r.publish(p)
		testutil.MustNoErr(t, r.eng.EditProcessCounter(p.id, domain.ProcessCounterEdit{PLCName: r.s.PLC,
			TagName: p.plc.structName + ".Prod_Counter_" + slotSuffix(ev.Slot), Enabled: true}), "the re-point")
	case readerspin.KindCount:
		r.count(ev)
	case readerspin.KindRequest:
		r.request(ev.Node)
	case readerspin.KindStaged:
		for _, id := range r.legs[ev.Node] {
			testutil.MustNoErr(t, r.db.UpdateOrderStatus(id, string(protocol.StatusStaged)), "a leg staged at "+ev.Node)
		}
	case readerspin.KindDone:
		r.done(ev)
	case readerspin.KindRelease:
		testutil.MustNoErr(t, r.eng.ReleaseStagedOrders(r.nodes[ev.Node], ReleaseDisposition{CalledBy: "operator"}),
			"the RELEASE at "+ev.Node)
	case readerspin.KindMaterial:
		r.material(ev)
	case readerspin.KindSwitch:
		p := r.procs[ev.Process]
		sid := p.styles[ev.Value]
		testutil.MustNoErr(t, r.eng.SetProcessActiveStyle(p.id, &sid), "the switch to "+ev.Value)
	case readerspin.KindOutage:
		// The last heartbeat Core answered is the one at the outage's start.
		r.coreAck()
		r.down = true
	case "link_tick":
		// The heartbeat's tick while Core cannot be heard (Engine.ageFeeds):
		// the first past corecopy.FeedAsOfAfter writes the Core-not-heard row.
		r.eng.ageFeeds()
	case "outage_end":
		r.down = false
		r.coreAck()
	case readerspin.KindCheckpoint, readerspin.KindLogBegins:
		name := ev.Name
		if ev.Kind == readerspin.KindLogBegins {
			name = "log-begins"
		}
		r.checkpoint(name)
	default:
		t.Fatalf("event %d: kind %q", st.idx, ev.Kind)
	}
}

// upgrade is the in-place upgrade where the log begins (CS9: the Edge is
// drained and stopped, upgraded, started). This tree's run up to here stood in
// for the release before only to make the script's orders and the PLC's
// counters: the engine stops, the file becomes the release before's database
// (releaseBefore), the upgrade's migrations run on it (the history from its
// snapshots, the cutover row with its bin scopes, its holds dropped, then the
// old stream's tables dropped: v73), and a new engine starts on it (boot)
// under a Core that holds none of the log and takes it from the next heartbeat
// (onLog). From here every value is recorded (edge.golden) with what Core
// receives (edge-out.json).
func (r *pinRig) upgrade() {
	t := r.t
	r.eng.Stop()
	r.releaseBefore()
	var snapshots int
	testutil.MustNoErr(t, r.db.QueryRow(`SELECT COUNT(*) FROM counter_snapshots`).Scan(&snapshots),
		"the release before's snapshots")
	testutil.MustNoErr(t, store.Migrate(r.path), "the upgrade's migrations")
	var history int
	testutil.MustNoErr(t, r.db.QueryRow(`SELECT COUNT(*) FROM station_log WHERE era = ?`,
		protocol.LogEraReadingsHistory).Scan(&history), "the history")
	if history == 0 || history != snapshots {
		t.Fatalf("the upgrade copied %d snapshots of %d into the history", history, snapshots)
	}
	// A new engine's poll loop asks the pass clock for its own ticker.
	r.poll.mu.Lock()
	r.poll.cur = nil
	r.poll.mu.Unlock()
	r.out = nil
	r.onLog = true
	r.boot()
}

// orderNamePrefix is the name, in what Core receives, of the Nth Edge order
// uuid it names (renamed): orderNamePrefix and N in twelve digits, a uuid, as
// Core parses an order's origin id. The release before's database holds its
// run's orders under the names that run gave them.
const orderNamePrefix = "00000000-0000-4000-a000-"

// releaseBefore makes the file the release before's database where the log
// begins (before/edge-at-upgrade.sql, from that tree's run of the script up to
// this moment): down to its schema version, every table emptied, its rows
// loaded. Its orders must be the ones this tree's stand-in made, id for id,
// so the swap legs the rig holds name them; the cart each leg moved is kept
// by id, and its orders' uuids are named for Core as its run named them.
func (r *pinRig) releaseBefore() {
	t := r.t
	file := filepath.Join(readersPinDir, readerspin.BeforeDir, readerspin.EdgeAtUpgradeFile)
	raw, err := os.ReadFile(file)
	testutil.MustNoErr(t, err, "the release before's database; make it with "+readerspin.BeforeRegen)
	version, err := readerspin.SchemaVersion(string(raw))
	testutil.MustNoErr(t, err, file)
	for v := r.db.AppliedSchemaVersion(); v > version; v-- {
		testutil.MustNoErr(t, store.MigrateDown(r.path, v), "down to the release before's schema")
	}
	made := r.orderShapes()
	r.load(readerspin.AtWallClock(string(raw), time.Now()))
	if held := r.orderShapes(); held != made {
		t.Fatalf("this tree's run up to the upgrade made the orders\n%s\nand %s holds\n%s\n"+
			"the release before must have run this script: make it again with %s", made, file, held, readerspin.BeforeRegen)
	}
	named := 0
	for _, line := range strings.SplitN(string(raw), "\n", 8) {
		if _, n, ok := strings.Cut(line, " order names "); ok {
			_, err := fmt.Sscan(n, &named)
			testutil.MustNoErr(t, err, "the order names line")
		}
	}
	r.uuids = map[string]string{}
	for n := 1; n <= named; n++ {
		name := fmt.Sprintf("%s%012d", orderNamePrefix, n)
		r.uuids[name] = name
	}
}

// load empties every table but schema_migrations and runs dump's statements,
// on one connection of the pool (its pragma is the connection's), which it
// gives back before it returns.
func (r *pinRig) load(dump string) {
	t := r.t
	ctx := context.Background()
	conn, err := r.db.DB.Conn(ctx)
	testutil.MustNoErr(t, err, "a connection for the load")
	defer func() { _ = conn.Close() }()
	rows, err := conn.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table'
		AND name NOT IN ('schema_migrations') ORDER BY name`)
	testutil.MustNoErr(t, err, "the tables")
	var tables []string
	for rows.Next() {
		var name string
		testutil.MustNoErr(t, rows.Scan(&name), "a table")
		tables = append(tables, name)
	}
	testutil.MustNoErr(t, rows.Close(), "the tables")
	// Off for the load (a pragma a transaction ignores), so the rows go in
	// table by table as the dump lists them; back on after.
	_, err = conn.ExecContext(ctx, `PRAGMA foreign_keys = OFF`)
	testutil.MustNoErr(t, err, "foreign keys off for the load")
	tx, err := conn.BeginTx(ctx, nil)
	testutil.MustNoErr(t, err, "begin the load")
	for _, tbl := range tables {
		_, err = tx.ExecContext(ctx, `DELETE FROM "`+tbl+`"`)
		testutil.MustNoErr(t, err, "empty "+tbl)
	}
	_, err = tx.ExecContext(ctx, dump)
	testutil.MustNoErr(t, err, "load the release before's database")
	testutil.MustNoErr(t, tx.Commit(), "commit the load")
	_, err = conn.ExecContext(ctx, `PRAGMA foreign_keys = ON`)
	testutil.MustNoErr(t, err, "foreign keys back on")
}

// orderShapes is each order the Edge holds, by id: its type and its node.
func (r *pinRig) orderShapes() string {
	rows, err := r.db.Query(`SELECT id, order_type, COALESCE(process_node_id, 0), delivery_node FROM orders ORDER BY id`)
	testutil.MustNoErr(r.t, err, "the orders")
	var b strings.Builder
	for rows.Next() {
		var id, node int64
		var typ, delivery string
		testutil.MustNoErr(r.t, rows.Scan(&id, &typ, &node, &delivery), "an order")
		fmt.Fprintf(&b, "%d %s node=%d to=%s\n", id, typ, node, delivery)
	}
	testutil.MustNoErr(r.t, rows.Close(), "the orders")
	return b.String()
}

// land is Core's landing word, naming the swap's supply leg when the script
// says so (an order of this Edge's delivered the cart).
func (r *pinRig) land(ev readerspin.Event) {
	l := protocol.BinLanded{BinID: ev.Cart, CoreNodeName: ev.Node, Epoch: ev.Epoch, PlacedSeq: ev.Seq,
		PayloadCode: r.cart(ev.Cart).Part, PayloadKnown: true}
	if ev.Count != nil {
		l.Count = *ev.Count
	}
	l.OrderUUID = r.movedBy(ev)
	r.eng.HandleBinLanded(l)
}

// request is the operator's REQUEST at a produce node: its two legs, named by
// their steps.
func (r *pinRig) request(node string) {
	res, err := r.eng.RequestProduceSwap(r.nodes[node], 0)
	testutil.MustNoErr(r.t, err, "the REQUEST at "+node)
	evac, supply, ok := r.eng.classifySwapLegsBySteps(node, res.OrderB.ID, res.OrderA.ID)
	if !ok {
		r.t.Fatalf("the REQUEST at %s: legs %d/%d did not classify", node, res.OrderA.ID, res.OrderB.ID)
	}
	r.legs[node] = map[string]int64{"evac": evac, "supply": supply}
}

// material is a person's RELEASE at the node's Material page (door 3), as the
// release-empty route makes it (www apiReleaseNodeEmpty): a move of 1 carrying
// the count typed, by "operator"; with no count, door 3's move with the seat's
// own count (ReleaseNodePartial), which no route sends.
// Its move is the node's material leg, and Core receives its request.
func (r *pinRig) material(ev readerspin.Event) {
	id := r.nodes[ev.Node]
	var o *storeorders.Order
	var err error
	if ev.Count != nil {
		o, err = r.eng.ReleaseNodeWithRemainingUOP(id, 1, *ev.Count, "operator")
	} else {
		o, err = r.eng.ReleaseNodePartial(id, 1)
	}
	testutil.MustNoErr(r.t, err, "the Material page's RELEASE at "+ev.Node)
	r.legs[ev.Node] = map[string]int64{"material": o.ID}
	r.asks[o.UUID] = true
}

// done is Core's order.delivered for each leg of the node's swap, naming the
// cart it moved (the supply leg's at the node, the evac leg's at its
// destination), then Core's confirm of any leg the delivery left open.
func (r *pinRig) done(ev readerspin.Event) {
	for _, name := range []string{"evac", "supply"} {
		id := r.legs[ev.Node][name]
		o, err := r.db.GetOrder(id)
		testutil.MustNoErr(r.t, err, "the "+name+" leg")
		cart := r.moved[id]
		testutil.MustNoErr(r.t, r.eng.orderMgr.HandleDeliveredNotice(&protocol.OrderDelivered{OrderUUID: o.UUID,
			DeliveredAt: ev.At, BinID: &cart, DeliveryNode: o.DeliveryNode}), "the "+name+" leg delivered")
		if o, err = r.db.GetOrder(id); err == nil && !o.Status.IsTerminal() {
			testutil.MustNoErr(r.t, r.eng.orderMgr.TransitionOrder(id, protocol.StatusConfirmed, "core: confirmed"),
				"the "+name+" leg confirmed")
		}
	}
}

// leg is the uuid of the node's latest swap's leg by name, "" for none.
func (r *pinRig) leg(node, name string) string {
	if name == "" {
		return ""
	}
	o, err := r.db.GetOrder(r.legs[node][name])
	testutil.MustNoErr(r.t, err, "the "+name+" leg at "+node)
	return o.UUID
}

// movedBy notes the cart a cart word's leg moved, for its delivery.
func (r *pinRig) movedBy(ev readerspin.Event) string {
	uuid := r.leg(ev.Node, ev.Order)
	if uuid != "" {
		r.moved[r.legs[ev.Node][ev.Order]] = ev.Cart
	}
	return uuid
}

func (r *pinRig) cart(id int64) readerspin.Cart {
	for _, c := range r.s.Carts {
		if c.ID == id {
			return c
		}
	}
	r.t.Fatalf("no cart %d in the script", id)
	return readerspin.Cart{}
}

// pinCount is a person's count as edge-out.json carries it: what the Edge
// asked Core's count door and what the door answered it.
type pinCount struct {
	Asked  protocol.BinCountRequest `json:"asked"`
	Answer json.RawMessage          `json:"answer"`
}

// count is a person's count at the node, which the Edge asks Core's count door
// at its log's head (declareCount). The stub's door (serveCount) answers with
// the cart at the node and its generation as the script's moves left them,
// and the count. What the Edge asked and the answer go into edge-out.json, for
// Core's half to make the count at Core and hold Core's answer to this one; a
// count before the upgrade is the release before's, in its database, and the
// upgrade drops the stand-in's.
func (r *pinRig) count(ev readerspin.Event) {
	cart, epoch := r.coreCartAt(ev.Node, ev.At)
	r.countMu.Lock()
	r.reply = protocol.BinCountResponse{Status: "ok", BinID: cart, BinLabel: r.cart(cart).Label, DeltaEpoch: epoch,
		UOPRemaining: *ev.Count}
	r.asked, r.answer = nil, nil
	r.countMu.Unlock()
	testutil.MustNoErr(r.t, r.eng.RecordBinCount(r.nodes[ev.Node], drawn(r.eng, r.nodes[ev.Node]), *ev.Count, "operator"), "the count at "+ev.Node)
	r.countMu.Lock()
	asked, answer := r.asked, r.answer
	r.countMu.Unlock()
	if asked == nil {
		r.t.Fatalf("the count at %s never reached the stub Core's count door", ev.Node)
	}
	body, err := json.Marshal(pinCount{Asked: *asked, Answer: answer})
	testutil.MustNoErr(r.t, err, "the count as asked and answered")
	r.out = append(r.out, readerspin.Out{At: r.clk.Now(), Subject: protocol.AskBinCount, Body: body})
}

// coreCartAt is the cart Core holds at node at a time, and its generation, by
// the script's moves (each move's At, heard or not).
func (r *pinRig) coreCartAt(node string, at time.Time) (int64, int64) {
	var cart, epoch int64
	for _, ev := range r.s.Events {
		if ev.At.After(at) || !ev.IsCartWord() || ev.Node != node {
			continue
		}
		cart, epoch = 0, 0
		if ev.Kind == readerspin.KindLand {
			cart, epoch = ev.Cart, ev.Epoch
		}
	}
	if cart == 0 {
		r.t.Fatalf("a count at %s at %s: Core holds no cart there", node, at)
	}
	return cart, epoch
}

// publish writes the process's PLC into the manager's cache, as WarLink
// publishes it: each slot's CATID and counter, and the load station's counter.
func (r *pinRig) publish(p *pinProc) {
	pm := r.eng.PLCManager()
	for i := 0; i < mesSlots; i++ {
		n := slotSuffix(i + 1)
		pm.SetTagValueForTest(r.s.PLC, p.plc.structName+".CATID_"+n, float64(p.plc.catid[i]))
		pm.SetTagValueForTest(r.s.PLC, p.plc.structName+".Prod_Counter_"+n, float64(p.plc.count[i]))
	}
	if p.plc.station != "" {
		pm.SetTagValueForTest(r.s.PLC, p.plc.station, float64(p.plc.loads))
	}
}

// pollOnce is one counted poll: the program counts strokes on its slot, the
// monitor reads the part, and the poll pass reads every point.
func (r *pinRig) pollOnce(p *pinProc, strokes int) {
	if !r.counting(p) {
		testutil.MustNoErr(r.t, r.eng.EditProcessCounter(p.id, domain.ProcessCounterEdit{PLCName: r.s.PLC,
			TagName: p.plc.structName + ".Prod_Counter_01", Enabled: true}), "the counter of "+p.spec.Name)
		if p.plc.station != "" {
			_, err := r.eng.CreateStationCounter(p.id, "load station", p.plc.station, "")
			testutil.MustNoErr(r.t, err, "the station counter of "+p.spec.Name)
		}
	}
	p.plc.count[p.plc.counting] += int64(strokes)
	p.plc.loads += int64(strokes)
	r.publish(p)
	r.eng.catidMon.tick(r.clk.Now())
	r.poll.pass(r.t)
}

// counting reports whether the process's counter is set up.
func (r *pinRig) counting(p *pinProc) bool {
	proc, err := r.db.GetProcess(p.id)
	testutil.MustNoErr(r.t, err, "process")
	return proc.CounterTagName != ""
}

// deliver writes the pile levels the sink holds to the outbox (its flush,
// which the accumulator's loop makes every five seconds; the rig makes it at
// each step, and only a pile's level goes out by it), then hands Core what
// the Edge has for it while Core is reachable: the station log (every row
// after the shipper's cursor, as its ring on each row written sends them;
// before the upgrade, logAck's round), then the outbox in id order, the
// count-bearing subjects recorded (the rest acknowledged unread).
func (r *pinRig) deliver() {
	r.sink.Flush()
	if r.down {
		return
	}
	if r.onLog {
		testutil.MustNoErr(r.t, r.logShip.ShipPending(), "ship the station log")
	} else {
		r.logAck()
	}
	msgs, err := r.db.ListPendingOutbox(1000)
	testutil.MustNoErr(r.t, err, "the outbox")
	for _, m := range msgs {
		var env protocol.Envelope
		testutil.MustNoErr(r.t, json.Unmarshal(m.Payload, &env), "an outbox envelope")
		if subject, body, ok := r.countBearing(&env); ok {
			r.out = append(r.out, readerspin.Out{At: r.clk.Now(), Subject: subject, Body: body})
		}
		testutil.MustNoErr(r.t, r.db.AckOutbox(m.ID), "ack")
	}
}

// countBearing is an outbox envelope's subject and body when it carries a
// count Core applies or the claims Core judges the log's draws by: a pile
// level, a process's claims, the RELEASE's declarations (its ingest and its
// releases), and the request of a Material page's move (material), whose claim
// Core counts at, with the Edge's order uuids renamed. No other order's request
// reaches Core: Core holds no order of the script's swaps.
func (r *pinRig) countBearing(env *protocol.Envelope) (string, json.RawMessage, bool) {
	switch env.Type {
	case protocol.TypeData:
		var d protocol.Data
		testutil.MustNoErr(r.t, json.Unmarshal(env.Payload, &d), "data")
		switch d.Subject {
		case protocol.SubjectLinesideBucketLevel, protocol.SubjectPlantClaims:
			return d.Subject, d.Body, true
		}
	case protocol.TypeOrderIngest, protocol.TypeOrderRelease:
		return env.Type, r.renamed(env.Payload), true
	case protocol.TypeOrderRequest:
		var req protocol.OrderRequest
		testutil.MustNoErr(r.t, json.Unmarshal(env.Payload, &req), "an order request")
		if r.asks[req.OrderUUID] {
			return env.Type, r.renamed(env.Payload), true
		}
	}
	return "", nil, false
}

var (
	uuidShape = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	// producedAt is the ingest's produced_at, which the RELEASE stamps from the
	// wall clock (Engine.finalizeDepartingProduce's time.Now), not the process
	// clock: it is written as WallClock, for Core's half to stamp at delivery.
	producedAt = regexp.MustCompile(`"produced_at":"[^"]*"`)
)

// renamed is a body with each Edge order uuid named by its first appearance
// in what Core receives (orderNamePrefix), and the wall-clock produced_at
// written as readerspin.WallClock.
func (r *pinRig) renamed(body json.RawMessage) json.RawMessage {
	s := uuidShape.ReplaceAllStringFunc(string(body), func(u string) string {
		if _, ok := r.uuids[u]; !ok {
			r.uuids[u] = fmt.Sprintf("%s%012d", orderNamePrefix, len(r.uuids)+1)
		}
		return r.uuids[u]
	})
	s = producedAt.ReplaceAllString(s, `"produced_at":"`+readerspin.WallClock+`"`)
	return json.RawMessage(s)
}

// outJSON is what Core receives, one entry a line.
func (r *pinRig) outJSON() []byte {
	var b bytes.Buffer
	b.WriteString("[\n")
	for i, o := range r.out {
		line, err := json.Marshal(o)
		testutil.MustNoErr(r.t, err, "an out line")
		b.Write(line)
		if i < len(r.out)-1 {
			b.WriteString(",")
		}
		b.WriteString("\n")
	}
	b.WriteString("]\n")
	return b.Bytes()
}

// value writes one reader's value under the checkpoint.
func (r *pinRig) value(cp, key string, v any) {
	var s string
	switch x := v.(type) {
	case string:
		s = x
	case int, int64, bool:
		s = fmt.Sprint(x)
	default:
		raw, err := json.Marshal(x)
		testutil.MustNoErr(r.t, err, "a value")
		s = string(raw)
	}
	fmt.Fprintf(&r.golden, "edge/%s/%s = %s\n", cp, key, s)
}

// heartbeat is the heartbeat the Edge sends at a checkpoint, which reaches Core
// when Core is reachable: its tick lag is what a Core through v0.21 reads on
// its tick-feed panel, and no Core reader of this tree. Before it goes
// the cell catalog (edge.cells, read as cmd/shingoedge's cellCatalog reads
// it) when it moved since the last one Core got: what Core's cells pages read.
// From the upgrade on it names the log, after the shipper's walk (before it
// the beat names none), and Core answers it as AnswerHeartbeat does on every
// path the script takes: an era above its own it takes at row 0; a head
// below the row it holds, which would close the era, the rig never sends.
// Then the Edge takes Core's ack (coreAck).
func (r *pinRig) heartbeat() {
	if r.down {
		return
	}
	pts, err := r.db.ListCountedReportingPoints()
	testutil.MustNoErr(r.t, err, "the counted points")
	cells := messaging.BuildCellCatalog(pts)
	digest, err := protocol.CellCatalogDigest(cells)
	testutil.MustNoErr(r.t, err, "the catalog's digest")
	if digest != r.cells {
		catalog, err := json.Marshal(&protocol.CellCatalog{Digest: digest, Cells: cells})
		testutil.MustNoErr(r.t, err, "the catalog")
		r.out = append(r.out, readerspin.Out{At: r.clk.Now(), Subject: protocol.SubjectEdgeCells, Body: catalog})
		r.cells = digest
	}
	if r.onLog {
		testutil.MustNoErr(r.t, r.logShip.ShipPending(), "the log's walk")
	}
	beat := r.hb.HeartbeatBody()
	body, err := json.Marshal(beat)
	testutil.MustNoErr(r.t, err, "the heartbeat")
	r.out = append(r.out, readerspin.Out{At: r.clk.Now(), Subject: protocol.SubjectEdgeHeartbeat, Body: body})
	if beat.Log == nil {
		return
	}
	switch l := beat.Log; {
	case l.Era > r.coreEra:
		r.coreEra, r.coreApplied = l.Era, 0
	case l.Era < r.coreEra || l.Head < r.coreApplied:
		r.t.Fatalf("the heartbeat names era %d to row %d, and Core holds era %d to row %d: Core would close the era",
			l.Era, l.Head, r.coreEra, r.coreApplied)
	}
	r.answerLog()
	r.coreAck()
}

// linkTickAfter is when, after the last ack, the heartbeat's tick first finds
// Core not heard: its first 60 s tick past corecopy.FeedAsOfAfter (150 s).
const linkTickAfter = 3 * time.Minute

// coreAck is Core's answer to a heartbeat as the Edge takes it (OnCoreAck),
// from the upgrade on and while Core is reachable: its first after a start,
// or after Core went unheard, writes the Core-heard row
// (corelink.Link.Ack). It names the ask kinds the stub answers (bridgedKinds,
// sorted), as Core's names the kinds it answers: the Edge sends an ask only
// while the last ack named its kind (corelink.Link.Takes). The stub answers nothing
// else: no feed, owned family, topic or name.
func (r *pinRig) coreAck() {
	if r.down || !r.onLog {
		return
	}
	asks := make([]string, 0, len(bridgedKinds))
	for k := range bridgedKinds {
		asks = append(asks, k)
	}
	sort.Strings(asks)
	r.eng.OnCoreAck(&protocol.EdgeHeartbeatAck{ServerTS: r.clk.Now(), Asks: asks})
}

// checkpoint records every Edge reader's value, from the upgrade on: before
// it the release before's run holds them (before/edge.golden).
func (r *pinRig) checkpoint(cp string) {
	t := r.t
	if !r.onLog {
		return
	}
	fmt.Fprintf(&r.golden, "# %s at %s\n", cp, r.clk.Now().Format(time.RFC3339))
	// The monitor reads every half second and the slot watch passes every
	// minute: at the checkpoint each has just run.
	for _, name := range r.order {
		r.publish(r.procs[name])
	}
	r.eng.catidMon.tick(r.clk.Now())
	r.eng.catidMon.watchSlots(r.clk.Now())
	for _, name := range r.order {
		p := r.procs[name]
		r.seats(cp, p)
		r.hourly(cp, p)
		r.health(cp, p)
		r.slots(cp, p)
		r.points(cp, p)
		r.impact(cp, p)
		cards, err := r.eng.ListStationCounters(p.id)
		testutil.MustNoErr(t, err, "station counters")
		for _, c := range cards {
			r.value(cp, "station-counter/"+name+"/"+c.Label, stationCounterValue(r.t, c))
		}
	}
	pending, age, err := r.eng.ProductionTickLag()
	testutil.MustNoErr(t, err, "the tick lag")
	r.value(cp, "status/production_ticks_pending", pending)
	r.value(cp, "status/production_ticks_oldest_unsent_age_ms", age)
	depth, err := r.db.CountPendingOutbox()
	testutil.MustNoErr(t, err, "the outbox depth")
	r.value(cp, "status/outbox_depth", depth)
}

// stationCounterValue is a station counter card's numbers.
func stationCounterValue(t *testing.T, c StationCounterCard) map[string]any {
	raw, err := json.Marshal(c)
	testutil.MustNoErr(t, err, "the station counter card")
	var m map[string]any
	testutil.MustNoErr(t, json.Unmarshal(raw, &m), "the station counter card")
	out := map[string]any{}
	for _, k := range []string{"last_count", "count", "clicks", "tag_name"} {
		if v, ok := m[k]; ok {
			out[k] = v
		}
	}
	return out
}

// seats is each seat's cart, count and hold, and the pile at it: what the
// board shows and what Core's count is compared with.
func (r *pinRig) seats(cp string, p *pinProc) {
	nodes, err := r.db.ListProcessNodesByProcess(p.id)
	testutil.MustNoErr(r.t, err, "nodes")
	for _, n := range nodes {
		rt, err := r.db.GetProcessNodeRuntime(n.ID)
		testutil.MustNoErr(r.t, err, "runtime "+n.CoreNodeName)
		bin := "none"
		if rt.ActiveBinID != nil {
			bin = fmt.Sprint(*rt.ActiveBinID)
		}
		r.value(cp, "seat/"+n.CoreNodeName, fmt.Sprintf("bin=%s count=%d epoch=%d held=%d held_part=%q active_pull=%t",
			bin, rt.RemainingUOPCached, rt.ActiveBinEpoch, rt.PendingUOPDelta, rt.PendingUOPPayload, rt.ActivePull))
		piles, err := r.db.ListLinesideBuckets(n.ID)
		testutil.MustNoErr(r.t, err, "piles")
		for _, b := range piles {
			r.value(cp, "pile/"+n.CoreNodeName+"/"+b.PayloadCode+"/"+b.State, b.Qty)
		}
	}
}

// hourly is production as its pages read it: hourly_counts summed per style
// over every bucket, then the production chart's hours
// (CounterService.HourlyTotals, the production page's and the hourly API's
// reader) per day of the script to the checkpoint's. The tracker buckets a
// stroke by the process clock (HourlyTracker.HandleDelta), so its hour is the
// script's; the rig's plant zone is UTC (newPinRig), so a day is UTC's.
func (r *pinRig) hourly(cp string, p *pinProc) {
	totals, err := r.db.HourlyCountTotals(p.id, 0, 1<<62)
	testutil.MustNoErr(r.t, err, "hourly totals")
	var sum int64
	for _, v := range totals {
		sum += v
	}
	r.value(cp, "production/"+p.spec.Name+"/total", sum)
	for _, st := range p.spec.Styles {
		rows, err := r.db.ListHourlyCounts(p.id, p.styles[st.Name], 0, 1<<62)
		testutil.MustNoErr(r.t, err, "hourly rows")
		var n int64
		for _, row := range rows {
			n += row.Delta
		}
		r.value(cp, "production/"+p.spec.Name+"/"+st.Name, n)
	}
	now := r.clk.Now().UTC()
	for d := r.s.Start.UTC().Truncate(24 * time.Hour); !d.After(now); d = d.AddDate(0, 0, 1) {
		day := d.Format(counters.DateLayout)
		chart, err := r.eng.CounterService().HourlyTotals(p.id, day)
		testutil.MustNoErr(r.t, err, "the production chart for "+day)
		hours := make([]int, 0, len(chart))
		for h := range chart {
			hours = append(hours, h)
		}
		sort.Ints(hours)
		for _, h := range hours {
			r.value(cp, fmt.Sprintf("production/%s/%s/%02d", p.spec.Name, day, h), chart[h])
		}
	}
}

// health is the process's CATID health items: kind, severity, headline, the
// parts counted on a wrong part, and since when.
func (r *pinRig) health(cp string, p *pinProc) {
	items, err := r.eng.CatidHealth(p.id)
	testutil.MustNoErr(r.t, err, "CATID health")
	seen := map[string]int{}
	for _, it := range items {
		// An item's key is its kind and since, so a change to one item names
		// that item's key and no other.
		key := fmt.Sprintf("catid-health/%s/%s@%s", p.spec.Name, it.Kind, timeOrNone(it.Since))
		if seen[key]++; seen[key] > 1 {
			key = fmt.Sprintf("%s#%d", key, seen[key])
		}
		r.value(cp, key, fmt.Sprintf("%s %q parts=%v", it.Severity, it.Headline, it.Data["parts"]))
	}
	r.value(cp, "catid-health/"+p.spec.Name+"/items", len(items))
}

// slots is the Counting block's MES slots as the watch last read them.
func (r *pinRig) slots(cp string, p *pinProc) {
	slots, err := r.eng.CountingSlots(p.id)
	testutil.MustNoErr(r.t, err, "slots")
	for _, s := range slots {
		r.value(cp, fmt.Sprintf("slot-watch/%s/%d", p.spec.Name, s.Slot), fmt.Sprintf("catid=%s count=%d counted=%t rising=%t rose=%s not_recorded_since=%s",
			s.CATID, s.Count, s.Counted, s.Rising, timeOrNone(s.RoseAt), timeOrNone(s.NotRecordedSince)))
	}
}

func timeOrNone(t *time.Time) string {
	if t == nil {
		return "none"
	}
	return t.UTC().Format(time.RFC3339)
}

// points is each reporting point's last count, the record's last counted
// time, and the point readings the log holds (the snapshots' rows and
// strokes before the log, its history after): the repoint catch-up's reads.
func (r *pinRig) points(cp string, p *pinProc) {
	last, err := r.db.LastCountedAt(p.id)
	testutil.MustNoErr(r.t, err, "last counted")
	r.value(cp, "record/"+p.spec.Name+"/last_counted", timeOrNone(&last))
	var n, sum int64
	testutil.MustNoErr(r.t, r.db.DB.QueryRow(`SELECT COUNT(*), COALESCE(SUM(json_extract(body, '$.delta')), 0) FROM station_log
		WHERE kind = 'reading' AND json_extract(body, '$.point') IS NOT NULL AND json_extract(body, '$.process') = ?`,
		p.id).Scan(&n, &sum), "the point readings")
	r.value(cp, "record/"+p.spec.Name+"/snapshots", fmt.Sprintf("rows=%d strokes=%d", n, sum))
	rows, err := r.db.DB.Query(`SELECT tag_name, last_count FROM reporting_points WHERE plc_name = ? ORDER BY tag_name`, r.s.PLC)
	testutil.MustNoErr(r.t, err, "points")
	defer rows.Close()
	for rows.Next() {
		var tag string
		var last int64
		testutil.MustNoErr(r.t, rows.Scan(&tag, &last), "point")
		if strings.HasPrefix(tag, p.plc.structName+".") {
			r.value(cp, "point/"+tag, last)
		}
	}
}

// impact is the style delete's impact counts, its count of hourly rows (one
// per hour of the script the style counted in, see hourly) under a key of its
// own.
func (r *pinRig) impact(cp string, p *pinProc) {
	for _, st := range p.spec.Styles {
		imp, err := r.db.StyleDeleteImpact(p.styles[st.Name])
		testutil.MustNoErr(r.t, err, "impact")
		r.value(cp, "style-impact/"+st.Name, fmt.Sprintf("claims=%d points=%d snapshots=%d parts=%d changeovers_to=%d changeovers_from=%d",
			imp.Claims, imp.ReportingPoints, imp.Snapshots, imp.PartsCounted, imp.ChangeoversTo, imp.ChangeoversFrom))
		r.value(cp, "style-impact/"+st.Name+"/hourly_counts", imp.HourlyCounts)
	}
}
