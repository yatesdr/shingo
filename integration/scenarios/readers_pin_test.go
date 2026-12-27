//go:build docker

package scenarios

// readers_pin_test.go — the counting build's readers pin, Core's half: from
// the release before's database where the log begins (before/), the script's
// cart moves made at Core (shared/readerspin), the Edge's half's messages
// (edge-out.json) delivered between them in Core's time, every Core reader's
// value at each checkpoint written to core.golden, and the corrections Core
// sent the Edge to core-out.json.

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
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
	"shingo/shared/readerspin"
	coreconfig "shingocore/config"
	coredomain "shingocore/domain"
	coreengine "shingocore/engine"
	"shingocore/fleet/simulator"
	coreservice "shingocore/service"
	corestore "shingocore/store"
	coreorders "shingocore/store/orders"
	"shingocore/store/sourceability"
	coreharness "shingocore/testharness"
)

var updateCoreReadersPin = flag.Bool("update-readers-pin", false,
	"rewrite shared/readerspin/core.golden from this run")

// TestReadersPin_TheCoresReaders starts Core on the release before's database
// where the log begins (releaseBefore), makes the script's cart moves, delivers
// edge-out.json's messages at their times, and holds each Core reader's value
// at each checkpoint to core.golden and the corrections Core sends to
// core-out.json (tell). It fails when a stamp, count, generation or count
// answer is not what the Edge's half was given, or a live log row went unstored
// (tookTheLog). Stamps are set to each step's time (restamp).
//
// cost: about 20 s: one Core on Postgres loads the release before's database and takes two days of cart moves and every message the Edge sent for them, and every Core reader is read at eight checkpoints over real SQL, which no cheaper tier has; 3 s is the threshold monitor's startup sweep (ThresholdMonitor.Run), on the wall clock
// serial: it sets the process clock (clock.SetDefault), which every engine's loops read
func TestReadersPin_TheCoresReaders(t *testing.T) {
	s, err := readerspin.Load()
	mustNil(t, err, "the script")
	outs, err := readerspin.EdgeOut()
	mustNil(t, err, "edge-out.json")
	r := newCorePin(t, s)
	r.run(outs)
	r.tookTheLog(outs)

	dir := filepath.Join("..", "..", "shared", "readerspin")
	path := filepath.Join(dir, readerspin.CoreGoldenFile)
	got := r.golden.String()
	told := r.toldJSON()
	if *updateCoreReadersPin {
		mustNil(t, os.WriteFile(path, []byte(got), 0o644), "write core.golden")
		mustNil(t, os.WriteFile(filepath.Join(dir, readerspin.CoreOutFile), told, 0o644), "write core-out.json")
		return
	}
	const regen = "  cd integration && go test -tags docker ./scenarios/ -run TestReadersPin_TheCoresReaders -update-readers-pin"
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v; write it:\n%s", path, err, regen)
	}
	if diff := pinFirstDiff(string(want), got); diff != "" {
		t.Errorf("a Core reader's value moved: %s\nA move a ruling names is a row of named-differences.json; "+
			"any other is a behaviour change. Once the change is named, regenerate:\n%s", diff, regen)
	}
	if !bytes.Equal(readerspin.RawCoreOut(), told) {
		t.Errorf("the corrections Core sends the Edge moved (core-out.json is stale). The halves feed each "+
			"other: regenerate this half, then the Edge's, and repeat until neither file moves:\n%s\n"+
			"  cd shingo-edge && go test ./engine/ -run TestReadersPin_TheEdgesReaders -update-readers-pin", regen)
	}
}

// tell keeps each correction Core put on its outbox for the station since
// the last step (protocol.SubjectLogCorrection: after a stored page's apply,
// and on a heartbeat Core answered), at the step's time: what the Edge's half
// takes (core-out.json).
func (r *corePin) tell(at time.Time) {
	rows, err := r.db.DB.Query(`SELECT id, payload FROM outbox WHERE id > $1 ORDER BY id`, r.outboxSeen)
	mustNil(r.t, err, "Core's outbox")
	defer rows.Close()
	for rows.Next() {
		var payload []byte
		mustNil(r.t, rows.Scan(&r.outboxSeen, &payload), "an outbox row")
		var env protocol.Envelope
		mustNil(r.t, json.Unmarshal(payload, &env), "an outbox envelope")
		if env.Type != protocol.TypeData {
			continue
		}
		var d protocol.Data
		mustNil(r.t, env.DecodePayload(&d), "an outbox data message")
		if d.Subject == protocol.SubjectLogCorrection {
			r.told = append(r.told, readerspin.Out{At: at, Subject: d.Subject, Body: d.Body})
		}
	}
	mustNil(r.t, rows.Err(), "Core's outbox")
}

// toldJSON is core-out.json: the corrections tell kept, one a line.
func (r *corePin) toldJSON() []byte {
	var b bytes.Buffer
	b.WriteString("[\n")
	for i, o := range r.told {
		line, err := json.Marshal(o)
		mustNil(r.t, err, "a correction line")
		b.Write(line)
		if i < len(r.told)-1 {
			b.WriteString(",")
		}
		b.WriteString("\n")
	}
	b.WriteString("]\n")
	return b.Bytes()
}

// tookTheLog fails unless Core stored every live row of the Edge's log that
// edge-out.json carries: a page Core refuses (an era it does not hold, a gap
// below it) counts nothing, which the goldens would show only as values moved
// for some other reason.
func (r *corePin) tookTheLog(outs []readerspin.Out) {
	t := r.t
	var era, last int64
	for _, o := range outs {
		if o.Subject != protocol.SubjectLogPage {
			continue
		}
		var p protocol.LogPage
		mustNil(t, json.Unmarshal(o.Body, &p), "a log page")
		if protocol.IsLogHistoryEra(p.Era) || len(p.Rows) == 0 {
			continue
		}
		if end := p.First + int64(len(p.Rows)) - 1; p.Era > era || (p.Era == era && end > last) {
			era, last = p.Era, end
		}
	}
	if era == 0 {
		t.Fatal("edge-out.json carries no live page of the Edge's log: regenerate the Edge's half " +
			"(cd shingo-edge && go test ./engine/ -run TestReadersPin_TheEdgesReaders -update-readers-pin)")
	}
	var heldEra, held int64
	mustNil(t, r.db.DB.QueryRow(`SELECT era, applied_id FROM station_log_applied WHERE station_uid = $1`,
		r.s.Station).Scan(&heldEra, &held), "the log Core holds")
	if heldEra != era || held != last {
		t.Fatalf("Core holds %s's log in era %d to row %d; the Edge sent era %d to row %d: Core refused a page "+
			"(its log names the refusals). The Edge's half must send the heartbeat naming the log before its "+
			"pages, and the pages in order", r.s.Station, heldEra, held, era, last)
	}
}

// pinFirstDiff names the first line where two goldens differ, "" when equal.
func pinFirstDiff(want, got string) string {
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

// corePinClock is the process clock the script sets: a manual clock's
// tickers, which do not fire, and the script's time.
type corePinClock struct {
	*clock.Manual
	mu  sync.Mutex
	now time.Time
}

func (c *corePinClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *corePinClock) set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
}

// corePin is the script's plant at Core.
type corePin struct {
	t      *testing.T
	s      *readerspin.Script
	clk    *corePinClock
	eng    *coreengine.Engine
	core   *coreharness.Core
	db     *corestore.DB
	nodes  map[string]int64
	carts  []int64
	golden strings.Builder
	// fresh is the time above which a stamp is the wall clock's or the
	// database's, not yet set to its step's time: a day past the script.
	// stamps is the restamp's statements, read once.
	fresh  time.Time
	stamps string
	// told is the corrections Core sent the Edge (tell), and outboxSeen the
	// last outbox row tell read.
	told       []readerspin.Out
	outboxSeen int64
}

// newCorePin is Core at the upgrade (releaseBefore, boot) on the script's
// clock from where the log begins, holding the script's nodes and carts by
// the ids the release before gave them.
func newCorePin(t *testing.T, s *readerspin.Script) *corePin {
	t.Helper()
	r := &corePin{t: t, s: s, clk: &corePinClock{Manual: clock.NewManual(s.LogBegins), now: s.LogBegins},
		nodes: map[string]int64{}}
	r.fresh = s.Events[len(s.Events)-1].At.Add(24 * time.Hour)
	prev := clock.Default()
	clock.SetDefault(r.clk)
	t.Cleanup(func() { clock.SetDefault(prev) })
	db, cfg := coreharness.OpenDBWithConfig(t)
	r.db = r.releaseBefore(db, cfg)
	rows, err := r.db.DB.Query(`SELECT name, id FROM nodes`)
	mustNil(t, err, "the nodes")
	for rows.Next() {
		var name string
		var id int64
		mustNil(t, rows.Scan(&name, &id), "a node")
		r.nodes[name] = id
	}
	mustNil(t, rows.Close(), "the nodes")
	for _, c := range s.Carts {
		r.carts = append(r.carts, c.ID)
	}
	r.boot()
	r.restamp(s.LogBegins)
	return r
}

// releaseBefore is Core as the upgrade finds it: the release before's
// database where the log begins (before/core-at-upgrade.sql, from the
// release before's run of the script up to that moment) loaded into the
// test's database at its schema version, then opened on this tree, which
// runs this tree's migrations above it as the upgrade's install does.
func (r *corePin) releaseBefore(db *corestore.DB, cfg *coreconfig.DatabaseConfig) *corestore.DB {
	t := r.t
	file := filepath.Join("..", "..", "shared", "readerspin", readerspin.BeforeDir, readerspin.CoreAtUpgradeFile)
	raw, err := os.ReadFile(file)
	mustNil(t, err, "the release before's database; make it with "+readerspin.BeforeRegen)
	version, err := readerspin.SchemaVersion(string(raw))
	mustNil(t, err, file)
	var head int
	mustNil(t, db.DB.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&head), "the schema version")
	switch {
	case head < version:
		t.Fatalf("%s is at schema v%d, above this tree's v%d", file, version, head)
	case head > version:
		mustNil(t, coreharness.MigrateDownThrough(cfg, version+1), "down to the release before's schema")
	}
	load, err := corestore.OpenWithoutMigrate(cfg)
	mustNil(t, err, "open the database at the release before's schema")
	defer load.Close()
	rows, err := load.DB.Query(`SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relkind IN ('r', 'p') AND NOT c.relispartition
		  AND c.relname NOT IN ('schema_migrations', 'admin_users') ORDER BY c.relname`)
	mustNil(t, err, "the tables")
	var tables []string
	for rows.Next() {
		var name string
		mustNil(t, rows.Scan(&name), "a table")
		tables = append(tables, `"`+name+`"`)
	}
	mustNil(t, rows.Close(), "the tables")
	tx, err := load.DB.Begin()
	mustNil(t, err, "begin the load")
	defer func() { _ = tx.Rollback() }()
	// Replica: no foreign key or trigger fires, so the rows go in table by
	// table as the dump lists them.
	_, err = tx.Exec(`SET LOCAL session_replication_role = replica`)
	mustNil(t, err, "the load's role")
	_, err = tx.Exec(`TRUNCATE ` + strings.Join(tables, ", ") + ` CASCADE`)
	mustNil(t, err, "empty the tables")
	_, err = tx.Exec(readerspin.AtWallClock(string(raw), time.Now()))
	mustNil(t, err, "load the release before's database")
	mustNil(t, tx.Commit(), "commit the load")
	up, err := corestore.Open(cfg)
	mustNil(t, err, "the upgrade's migrations")
	t.Cleanup(func() { _ = up.Close() })
	return up
}

// boot starts Core on the database as main does after the upgrade: the
// engine, then its handlers and doors (coreharness.NewCore), and waits for
// the threshold monitor's startup sweep, which runs once three seconds of
// wall time after the engine starts (ThresholdMonitor.Run): run mid-script it
// would read a total at a moment no step chose.
func (r *corePin) boot() {
	t := r.t
	cfg := coreconfig.Defaults()
	cfg.Messaging.StationID = "core"
	swept := make(chan struct{})
	var once sync.Once
	eng := coreengine.New(coreengine.Config{AppConfig: cfg, DB: r.db, Fleet: simulator.New(), LogFunc: func(f string, a ...any) {
		if strings.HasPrefix(f, "threshold_monitor: startup sweep complete") {
			once.Do(func() { close(swept) })
		}
		t.Logf(f, a...)
	}})
	eng.Start()
	t.Cleanup(eng.Stop)
	r.eng = eng
	r.core = coreharness.NewCore(t, eng)
	select {
	case <-swept:
	case <-time.After(30 * time.Second):
		t.Fatal("the threshold monitor's startup sweep did not complete")
	}
	r.settle()
}

// pinStep is one thing Core does, at Core's time for it.
type pinStep struct {
	at    time.Time
	class int // -1 the claims, 0 a cart move, 1 a message, 2 a checkpoint
	ev    *readerspin.Event
	out   *readerspin.Out
}

// run plays Core's side from where the log begins (the release before's
// run holds what came before: newCorePin): every cart move at its At (heard
// by the Edge or not), every message at its delivery, every checkpoint from
// the log's on at its At; at one time, moves, then messages, then checkpoints.
// After each step it keeps the corrections Core sent (tell).
func (r *corePin) run(outs []readerspin.Out) {
	var steps []pinStep
	began := false
	for i := range r.s.Events {
		ev := &r.s.Events[i]
		began = began || ev.Kind == readerspin.KindLogBegins
		switch {
		case ev.IsCartWord() && !ev.At.Before(r.s.LogBegins):
			steps = append(steps, pinStep{at: ev.At, class: 0, ev: ev})
		case began && (ev.Kind == readerspin.KindCheckpoint || ev.Kind == readerspin.KindLogBegins):
			steps = append(steps, pinStep{at: ev.At, class: 2, ev: ev})
		}
	}
	for i := range outs {
		if outs[i].At.Before(r.s.LogBegins) {
			t := r.t
			t.Fatalf("edge-out.json carries a message at %s, before the log begins: the Edge's half sends "+
				"from the upgrade on; regenerate it", outs[i].At.Format(time.RFC3339))
		}
		switch outs[i].Subject {
		case "":
		case protocol.SubjectPlantClaims:
			// The Edge's claims, which its boot publishes before any cart
			// word: ahead of the moves at their time.
			steps = append(steps, pinStep{at: outs[i].At, class: -1, out: &outs[i]})
		default:
			steps = append(steps, pinStep{at: outs[i].At, class: 1, out: &outs[i]})
		}
	}
	sort.SliceStable(steps, func(i, j int) bool {
		if !steps[i].at.Equal(steps[j].at) {
			return steps[i].at.Before(steps[j].at)
		}
		return steps[i].class < steps[j].class
	})
	for _, st := range steps {
		r.clk.set(st.at)
		switch st.class {
		case 0:
			r.move(st.ev)
		case -1, 1:
			r.deliver(st.out)
		case 2:
			name := st.ev.Name
			if st.ev.Kind == readerspin.KindLogBegins {
				name = "log-begins"
			}
			r.checkpoint(name)
			continue
		}
		r.settle()
		r.restamp(st.at)
		r.tell(st.at)
	}
}

// settle waits for the engine's after-queue (the threshold checks) to drain.
func (r *corePin) settle() {
	deadline := time.Now().Add(20 * time.Second)
	for r.eng.AfterQueueDepth() > 0 {
		if time.Now().After(deadline) {
			r.t.Fatal("the after-queue did not drain")
		}
		time.Sleep(time.Millisecond)
	}
}

// pinStampTables are the tables the readers read whose rows carry a stamp
// from the database's clock or the wall clock.
var pinStampTables = []string{"bin_uop_ledger", "lineside_drain_ledger", "bins", "demand_origins", "edge_registry",
	"bin_uop_exception", "inventory_delta_dedup", "lineside_buckets", "station_log"}

// restamp sets every stamp written since the last step to the step's time:
// each timestamp column of pinStampTables holding a time past the script.
func (r *corePin) restamp(at time.Time) {
	if r.stamps == "" {
		rows, err := r.db.DB.Query(`SELECT table_name, column_name FROM information_schema.columns
			WHERE table_schema = 'public' AND table_name = ANY($1) AND data_type LIKE 'timestamp%'
			ORDER BY table_name, column_name`, pinStampTables)
		mustNil(r.t, err, "the stamp columns")
		var b strings.Builder
		for rows.Next() {
			var tbl, col string
			mustNil(r.t, rows.Scan(&tbl, &col), "a stamp column")
			fmt.Fprintf(&b, "UPDATE %s SET %s = '@AT' WHERE %s > '%s';\n", tbl, col, col,
				r.fresh.UTC().Format(time.RFC3339Nano))
		}
		mustNil(r.t, rows.Close(), "the stamp columns")
		r.stamps = b.String()
	}
	_, err := r.db.DB.Exec(strings.ReplaceAll(r.stamps, "@AT", at.UTC().Format(time.RFC3339Nano)))
	mustNil(r.t, err, "restamp")
}

// move is Core's move of a cart: a landing brings it from where it is (its
// market slot, lifted there by a robot, or the transit node), a lift takes it
// off the seat, a retire ends it. Each move's stamp, each landing's count and
// generation and each lift's generation are checked against the script.
func (r *corePin) move(ev *readerspin.Event) {
	t, bs := r.t, r.eng.BinService()
	switch ev.Kind {
	case readerspin.KindLand:
		b, err := r.db.GetBin(ev.Cart)
		mustNil(t, err, "the cart")
		if b.NodeName != "_TRANSIT" {
			_, err = bs.Lift(ev.Cart, coreservice.PickupNotice{Location: b.NodeName})
			mustNil(t, err, "the lift from "+b.NodeName)
		}
		_, err = bs.ApplyMultiBinArrival(0, []coreorders.BinArrivalInstruction{{BinID: ev.Cart, ToNodeID: r.nodes[ev.Node]}})
		mustNil(t, err, "the landing at "+ev.Node)
		b, err = r.db.GetBin(ev.Cart)
		mustNil(t, err, "the cart")
		if ev.Count == nil || b.UOPRemaining != *ev.Count || b.DeltaEpoch != ev.Epoch {
			t.Fatalf("the landing of %d at %s at %s: Core's count %d generation %d; the script says %v and %d: "+
				"set the script's to Core's", ev.Cart, ev.Node, ev.At.Format(time.RFC3339), b.UOPRemaining, b.DeltaEpoch,
				pinIntOrNil(ev.Count), ev.Epoch)
		}
	case readerspin.KindLift:
		l, err := bs.Lift(ev.Cart, coreservice.PickupNotice{Station: r.s.Station, Location: ev.Node})
		mustNil(t, err, "the lift at "+ev.Node)
		if l.Epoch != ev.Epoch {
			t.Fatalf("the lift of %d at %s at %s: Core's generation %d; the script says %d: set the script's to Core's",
				ev.Cart, ev.Node, ev.At.Format(time.RFC3339), l.Epoch, ev.Epoch)
		}
	case readerspin.KindRetire:
		_, err := bs.Retire(ev.Cart)
		mustNil(t, err, "the retire")
	}
	// The stamp the move drew, which the Edge's seat is told (the script's
	// Seq): the cart's latest placement row, which a move at a node the
	// station claims writes and the lift off a market slot does not.
	var seq int64
	mustNil(t, r.db.DB.QueryRow(`SELECT COALESCE(max(seq), 0) FROM bin_placements WHERE bin_id = $1`,
		ev.Cart).Scan(&seq), "the move's stamp")
	if seq != ev.Seq {
		t.Fatalf("the %s of %d at %s at %s: Core's stamp %d; the script says %d: set the script's to Core's",
			ev.Kind, ev.Cart, ev.Node, ev.At.Format(time.RFC3339), seq, ev.Seq)
	}
}

func pinIntOrNil(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

// deliver hands Core one of the Edge's messages as the Edge sent it; a
// person's count is made at Core, and Core's answer is checked against the
// one the Edge's half was given. A Material page's move's request is
// dispatched as Core dispatches any (its claim counts at the request's row);
// its fleet is the simulator, which no driver moves: the script's lift moves
// the cart.
func (r *corePin) deliver(o *readerspin.Out) {
	t := r.t
	src := protocol.Address{Role: protocol.RoleEdge, Station: r.s.Station}
	dst := protocol.Address{Role: protocol.RoleCore}
	var env *protocol.Envelope
	var err error
	switch o.Subject {
	case protocol.AskBinCount:
		r.count(o)
		return
	case protocol.TypeOrderIngest, protocol.TypeOrderRelease, protocol.TypeOrderRequest:
		body := strings.ReplaceAll(string(o.Body), readerspin.WallClock, o.At.UTC().Format(time.RFC3339))
		env, err = protocol.NewEnvelope(o.Subject, src, dst, json.RawMessage(body))
	default:
		env, err = protocol.NewDataEnvelope(o.Subject, src, dst, o.Body)
	}
	mustNil(t, err, "the envelope")
	raw, err := env.Encode()
	mustNil(t, err, "encode")
	r.core.Ingestor.HandleRaw(raw)
}

// pinCount is a person's count as edge-out.json carries it (the Edge's half's
// pinCount): what the Edge asked Core's count door and what the stub's door
// answered it.
type pinCount struct {
	Asked  protocol.BinCountRequest  `json:"asked"`
	Answer protocol.BinCountResponse `json:"answer"`
}

// count is the person's count at Core, made as Core's count door makes it
// (www Doors.binCount): the cart the door answered for, which Core must hold
// at the node the Edge named in the generation the Edge asserted, counted at
// the row of this station's log the Edge asked at
// (BinService.RecordCountAtLogRow; at none, a count made at Core), with
// Core's answer, as the door answers it, held to the one the Edge was given
// (cart, generation, count and the fence it states to this station).
func (r *corePin) count(o *readerspin.Out) {
	t := r.t
	var c pinCount
	mustNil(t, json.Unmarshal(o.Body, &c), "the count as asked and answered")
	asked, answered := c.Asked, c.Answer
	b, err := r.db.GetBin(answered.BinID)
	mustNil(t, err, "the counted cart")
	if b.NodeName != asked.NodeName || (asked.BinID != 0 && asked.BinID != b.ID) ||
		(asked.Epoch != 0 && asked.Epoch != b.DeltaEpoch) {
		t.Fatalf("Core's count door refuses the count the Edge asked (%+v): Core holds cart %d at %s in generation %d",
			asked, b.ID, b.NodeName, b.DeltaEpoch)
	}
	var at *coreservice.LogAnchor
	if asked.LogEra != 0 || asked.LogID != 0 {
		at = &coreservice.LogAnchor{Station: r.s.Station, Era: asked.LogEra, ID: asked.LogID}
	}
	actor := asked.Actor
	if actor == "" {
		actor = "edge-operator"
	}
	res, err := r.eng.BinService().RecordCountAtLogRow(b, asked.ActualUOP, actor, at, nil)
	mustNil(t, err, "the count")
	net, seq, station := res.FenceFor(r.s.Station)
	got := fmt.Sprintf("bin %d generation %d count %d fence %s/%s/%q", b.ID, res.Epoch, res.Actual,
		pinInt64OrNil(net), pinInt64OrNil(seq), station)
	want := fmt.Sprintf("bin %d generation %d count %d fence %s/%s/%q", answered.BinID, answered.DeltaEpoch,
		answered.UOPRemaining, pinInt64OrNil(answered.AsOfNet), pinInt64OrNil(answered.AsOfSeq), answered.AsOfStation)
	if got != want {
		t.Fatalf("Core answers the person's count with %s; the Edge's half was answered %s: "+
			"make the Edge's stub answer as Core does (readers_pin_test.go, pinRig.serveCount)", got, want)
	}
	r.value("count/"+fmt.Sprint(b.ID), fmt.Sprintf("expected=%d actual=%d discrepancy=%t warning=%q",
		res.Expected, res.Actual, res.Discrepancy, res.Warning))
}

func pinInt64OrNil(p *int64) string {
	if p == nil {
		return "none"
	}
	return fmt.Sprint(*p)
}

// value writes one reader's value: its JSON, or Go's rendering of a value
// JSON cannot carry (an infinite cycle-time spread), with every time in UTC
// (a time read back from Postgres is in the session's zone).
func (r *corePin) value(key string, v any) {
	var s string
	switch x := v.(type) {
	case string:
		s = x
	case int, int64, bool, float64:
		s = fmt.Sprint(x)
	default:
		raw, err := json.Marshal(x)
		if err != nil {
			raw = []byte(fmt.Sprintf("%+v", x))
		}
		s = string(raw)
	}
	fmt.Fprintf(&r.golden, "core/%s = %s\n", key, inUTC(s))
}

var (
	rfc3339Zoned = regexp.MustCompile(`\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?([+-]\d\d:\d\d|Z)`)
	goZoned      = regexp.MustCompile(`\d{4}-\d\d-\d\d \d\d:\d\d:\d\d(\.\d+)? [+-]\d{4} [A-Z]+`)
)

// inUTC rewrites each time in s, RFC 3339 or Go's default rendering, in UTC.
func inUTC(s string) string {
	s = rfc3339Zoned.ReplaceAllStringFunc(s, func(m string) string {
		t, err := time.Parse(time.RFC3339Nano, m)
		if err != nil {
			return m
		}
		return t.UTC().Format(time.RFC3339Nano)
	})
	return goZoned.ReplaceAllStringFunc(s, func(m string) string {
		t, err := time.Parse("2006-01-02 15:04:05.999999999 -0700 MST", m)
		if err != nil {
			return m
		}
		return t.UTC().Format(time.RFC3339Nano)
	})
}

// checkpoint records every Core reader's value under the checkpoint's name.
func (r *corePin) checkpoint(cp string) {
	t, now := r.t, r.clk.Now()
	fmt.Fprintf(&r.golden, "# %s at %s\n", cp, now.Format(time.RFC3339))
	v := func(key string, x any) { r.value(cp+"/"+key, x) }
	for _, id := range r.carts {
		b, err := r.db.GetBin(id)
		mustNil(t, err, "a cart")
		// One key per fact, so a change that moves one (a count, a
		// generation, a stale drop's mark) names that one.
		bin := fmt.Sprintf("bin/%d/", id)
		v(bin+"place", fmt.Sprintf("node=%s status=%s part=%s", b.NodeName, b.Status, b.PayloadCode))
		v(bin+"count", b.UOPRemaining)
		v(bin+"generation", b.DeltaEpoch)
		v(bin+"anomaly", pinTime(b.AnomalyAt))
	}
	r.thresholds(v)
	r.ledgerAndFootprint(v)
	r.cycleTime(v, now)
	r.rates(v, now)
	r.cells(v, now)
	r.timeline(v, cp)
	r.flagged(v)
}

// flagged is each script cart's strokes Core placed on no cart (M6 rows 7
// and 8, M14: flagged verdicts that charged the cart on the Edge) since its
// latest declared count, as /inventory's doubt line reads them (store's
// LoopFolds, stationlog.Folded.Flagged): one number a cart, recorded for a
// cart with any. The line lists such a cart among the loop's bins
// (LoopBins); this reads every script cart's, wherever it stands.
func (r *corePin) flagged(v func(string, any)) {
	folds, _, err := r.db.LoopFolds()
	mustNil(r.t, err, "the carts' folds")
	for _, id := range r.carts {
		if n := folds[id].Flagged; n > 0 {
			v(fmt.Sprintf("flagged/%d", id), n)
		}
	}
}

func pinTime(t *time.Time) string {
	if t == nil {
		return "none"
	}
	return t.UTC().Format(time.RFC3339)
}

// thresholds is each threshold episode Core opened, by its place and part.
func (r *corePin) thresholds(v func(string, any)) {
	eps, _, err := r.db.ListDemandEpisodes(r.s.Start.Add(-24*time.Hour), 100)
	mustNil(r.t, err, "the episodes")
	for _, e := range eps {
		v("threshold/"+e.EpisodeKey+"@"+e.OpenedAt.UTC().Format(time.RFC3339), fmt.Sprintf(
			"kind=%s opened_total=%d threshold=%d closed=%s reason=%q children=%d",
			e.Kind, e.OpenedTotal, e.Threshold, pinTime(e.ClosedAt), e.CloseReason, e.Children))
	}
	open, err := r.db.ListOpenThresholdEpisodes()
	mustNil(r.t, err, "the open episodes")
	v("threshold/open", len(open))
	total, err := r.eng.InventoryService().SystemUOPForPayload(context.Background(), []string{"PART-1"})
	if err == nil {
		v("threshold/total/PART-1", total)
	}
}

// ledgerAndFootprint is the ledger's discrepancies list and the footprint.
func (r *corePin) ledgerAndFootprint(v func(string, any)) {
	t, e := r.t, r.eng
	disc, err := e.AuditService().ListBinUOPDiscrepancies(200, 0)
	mustNil(t, err, "discrepancies")
	v("discrepancies", len(disc))
	for i, d := range disc {
		v(fmt.Sprintf("discrepancy/%03d", i), fmt.Sprintf("bin=%d %s %s at=%s", d.BinID, d.Op,
			pinRow(d.BeforeUOP, d.AfterUOP, d.StationUID), d.AppliedAt))
	}
	fp, err := e.FootprintService().Get(time.UTC)
	mustNil(t, err, "footprint")
	v("footprint", fmt.Sprintf("cells=%d processes=%d bins=%d full=%d empty=%d cells_spark=%v bins_spark=%v",
		fp.CellsManaged, fp.ProcessesManaged, fp.BinsManaged, fp.BinsFull, fp.BinsEmpty, fp.CellsSpark, fp.BinsSpark))
}

func pinRow(before, after *int, station string) string {
	b, a := "none", "none"
	if before != nil {
		b = fmt.Sprint(*before)
	}
	if after != nil {
		a = fmt.Sprint(*after)
	}
	return fmt.Sprintf("%s->%s station=%q", b, a, station)
}

// cycleTime is the cycle-time page at the checkpoint: its window's events,
// the series and each series' summary under the plant's display constants.
func (r *corePin) cycleTime(v func(string, any), now time.Time) {
	events, truncated, err := r.eng.AuditService().ListCycleEvents(now.Add(-24*time.Hour), 20000)
	mustNil(r.t, err, "cycle events")
	series, unattributable := coredomain.BuildCycleSeries(events)
	c := r.eng.AppConfig().DisplayConstants()
	v("cycle-time/events", fmt.Sprintf("n=%d truncated=%t unattributable=%d", len(events), truncated, unattributable))
	for _, s := range series {
		st := coredomain.SummarizeCycles(s, c.CycleMinSamples, c.CycleSpreadMultiple, c.CycleBandWidth, c.CycleFlushInterval)
		v(fmt.Sprintf("cycle-time/%s/%s/%s", s.Key.Station, s.Key.Payload, s.Key.Direction), st)
	}
}

// rates is the consumption and production rate per place and part over the
// plant's rate window, read with the checkpoint as the database's now.
func (r *corePin) rates(v func(string, any), now time.Time) {
	window := r.eng.AppConfig().Sourceability.RateWindow
	r.atNow(now, func() {
		nr, err := sourceability.ReadNodeRates(r.db.DB, window)
		mustNil(r.t, err, "rates")
		for _, np := range [][2]string{{"C-A", "PART-1"}, {"C-B", "PART-1"}, {"C-A", "PART-2"}, {"C-B", "PART-2"}, {"P-1", "PART-P"}} {
			v(fmt.Sprintf("rate/%s/%s", np[0], np[1]), fmt.Sprintf("consume=%.6f produce=%.6f",
				nr.Consume(np[0], np[1]), nr.Produce(np[0], np[1])))
		}
	})
}

// atNow runs read with the rate readers' stamps moved so the checkpoint is
// a second past the database's now, then moves them back. The second covers
// the reader's own NOW(), its statement's start, which falls after the clock
// read here: a stamp at the window's start (the checkpoint less the window)
// is in it, as the reader's applied_at >= NOW() - window holds it.
func (r *corePin) atNow(cp time.Time, read func()) {
	var dbNow time.Time
	mustNil(r.t, r.db.DB.QueryRow(`SELECT clock_timestamp()`).Scan(&dbNow), "the database's now")
	shift := dbNow.Sub(cp) + time.Second
	move := func(d time.Duration) {
		for _, tbl := range []string{"bin_uop_ledger", "lineside_drain_ledger", "station_log"} {
			_, err := r.db.DB.Exec(`UPDATE `+tbl+` SET applied_at = applied_at + make_interval(secs => $1)`, d.Seconds())
			mustNil(r.t, err, "move "+tbl)
		}
	}
	move(shift)
	defer move(-shift)
	read()
}

// cells is the cells pages' and the heartbeat dashboard's reads: the cells
// Core holds from the Edge's catalog (ListCells; DashboardCells for a board
// of the whole plant), and for each of them and for the bare station (the
// pages' station-grain fallback) the heartbeat and stops over the page's
// default window (parseCellWindow: eight hours to now) and the state now.
func (r *corePin) cells(v func(string, any), now time.Time) {
	hs := r.eng.HeartbeatService()
	cells, err := hs.ListCells()
	mustNil(r.t, err, "the cells")
	v("cells/list", cells)
	board, err := hs.DashboardCells(nil, nil)
	mustNil(r.t, err, "the dashboard's cells")
	v("cells/dashboard", board)
	ids := []string{r.s.Station}
	for _, c := range cells {
		ids = append(ids, c.CellLabel)
	}
	or := func(x any, err error) any {
		if err != nil {
			return "error: " + err.Error()
		}
		return x
	}
	for _, id := range ids {
		hb, err := hs.ResolveCellHeartbeat(id, now.Add(-8*time.Hour), now)
		// An event's row id and the Edge's snapshot id are storage keys (a
		// serial at Core, a serial at the Edge), which K10's copy re-keys; the
		// pin holds what the page draws from them.
		for i := range hb.Processes {
			for j := range hb.Processes[i].Events {
				hb.Processes[i].Events[j].ID, hb.Processes[i].Events[j].EdgeSnapshotID = 0, 0
			}
		}
		v("cells/"+id+"/heartbeat", or(hb, err))
		stops, err := hs.StopsForCell(id, now.Add(-8*time.Hour), now)
		v("cells/"+id+"/stops", or(stops, err))
		state, err := hs.ResolveCellState(id, now)
		v("cells/"+id+"/state", or(state, err))
	}
}

// timeline is each cart's ledger rows, at the last checkpoint only (each
// earlier one is a prefix of it): op, count before and after, the reason a
// delta carries, and when.
func (r *corePin) timeline(v func(string, any), cp string) {
	if cp != r.s.Events[len(r.s.Events)-1].Name {
		return
	}
	for _, id := range r.carts {
		rows, err := r.eng.AuditService().ListBinUOPByBin(id, 500, 0)
		mustNil(r.t, err, "a cart's timeline")
		for i := len(rows) - 1; i >= 0; i-- {
			row := rows[i]
			reason := ""
			if row.Metadata != nil {
				var m struct {
					Reason string `json:"reason"`
				}
				if json.Unmarshal([]byte(*row.Metadata), &m) == nil {
					reason = m.Reason
				}
			}
			v(fmt.Sprintf("timeline/%d/%03d", id, len(rows)-1-i), fmt.Sprintf("%s %s reason=%q at=%s",
				row.Op, pinRow(row.BeforeUOP, row.AfterUOP, row.StationUID), reason, row.AppliedAt))
		}
	}
}
