// Lost and late count declarations, in four cases (a) to (d). Core states a
// count for a carrier at a line seat (a person's count, BinService.RecordCount;
// or a reset, BinManifestService.bumpEpoch's) at the row of the station's log
// it has applied (audit's appendDeclaration), and sends it as an announcement
// and as a count correction as of that row; the station loses it or takes it
// late. Real: Core against Postgres with its outbox drainer, and the Edge
// engine against SQLite behind an ingestor routing the subjects as
// cmd/shingoedge/main.go does. By hand: the broker (declBroker), when the Edge
// reads what it took, and the station's log to Core (declRig.shipLog).
//
//go:build docker

package scenarios

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"shingo/integration/harness"
	"shingo/protocol"
	"shingo/protocol/outbox"
	"shingo/protocol/router"
	"shingo/protocol/testutil"

	coremessaging "shingocore/messaging"
	"shingocore/service"
	corestore "shingocore/store"
	corepayloads "shingocore/store/payloads"
	corestationlog "shingocore/store/stationlog"
	coreharness "shingocore/testharness"

	edgedomain "shingoedge/domain"
	edgeengine "shingoedge/engine"
	"shingoedge/logship"
	edgemessaging "shingoedge/messaging"
	edgeprocesses "shingoedge/store/processes"
	"shingoedge/store/stationlog"
	edgeuop "shingoedge/uop"
)

// declRig is twoBooks with what a count declaration needs to travel: the
// station registered at Core with its claims (Core declares a count it makes
// for the seat at the row of the station's log it has applied), no order
// holding the carrier (an admin Load Payload refuses a held one), the carrier
// bound at the seat by Core's landing (so Core judges the station's draws),
// the Edge's accumulator in hand, its log's shipper, the broker Core's
// drainer publishes to, and the Edge's consumer of it.
type declRig struct {
	*twoBooks
	acc      *edgeuop.Mutator
	ship     *logship.Shipper // the station log's shipper (shipLog)
	bus      *harness.Bus     // the Edge's outbox to Core; Core's goes by broker
	broker   *declBroker
	consumer *protocol.Ingestor
	declMark int64 // the carrier's last declaration at Core before the test's
	away     int64 // Core's node a hand move takes the carrier to, off the seat
	outMark  int64 // Core's last outbox row before the test's (the bind's cart words)
	// bound is the station log's head once the seat holds the carrier from
	// Core's landing: the test's draws are the rows after it.
	bound stationlog.Ref
	mu    sync.Mutex
	read  []string // what the Edge's handlers were given for this bin, in order
}

func newDeclRig(t *testing.T, label string, count int) *declRig {
	t.Helper()
	w := &declRig{twoBooks: newTwoBooks(t, label, count),
		broker: &declBroker{refused: map[string]bool{}, offers: map[string]int{}}}
	w.acc = edgeuop.New(w.edge.DB, handoffStation, w.edge.DB, w.edge.DB)
	w.edge.Engine.SetInventoryDeltaSink(w.acc)
	if _, err := w.core.Exec(`INSERT INTO edge_registry (station_uid) VALUES ($1)`,
		handoffStation); err != nil {
		t.Fatalf("register the station: %v", err)
	}
	testutil.MustNoErr(t, w.core.ReleaseClaimForBin(w.binID, w.order.ID), "release the order's claim")
	// The Edge's consumer of what Core sends it here, as
	// cmd/shingoedge/main.go routes it.
	subjects := router.NewSubject()
	router.RegisterSubject(subjects, protocol.SubjectUOPAdjustment, func(_ *protocol.Envelope, adj *protocol.UOPAdjustment) {
		if adj.BinID == w.binID {
			w.note(protocol.SubjectUOPAdjustment)
		}
		w.edge.Engine.HandleUOPAdjustment(*adj)
	})
	router.RegisterSubject(subjects, protocol.SubjectBinEpochRefresh, func(_ *protocol.Envelope, r *protocol.BinEpochRefresh) {
		if r.BinID == w.binID {
			w.note(protocol.SubjectBinEpochRefresh)
		}
		w.edge.Engine.HandleBinEpochRefresh(*r)
	})
	router.RegisterSubject(subjects, protocol.SubjectLogCorrection, func(env *protocol.Envelope, c *protocol.LogCorrection) {
		if c.Cart == w.binID {
			w.note(protocol.SubjectLogCorrection)
		}
		w.edge.Engine.HandleLogCorrection(env, c)
	})
	router.RegisterSubject(subjects, protocol.SubjectEdgeHeartbeatAck, func(_ *protocol.Envelope, ack *protocol.EdgeHeartbeatAck) {
		w.edge.Engine.OnCoreAck(ack)
	})
	router.RegisterSubject(subjects, protocol.SubjectBinPickedUp, func(_ *protocol.Envelope, bp *protocol.BinPickedUp) {
		w.edge.Engine.HandleBinPickedUpMessage(*bp)
	})
	router.RegisterSubject(subjects, protocol.SubjectBinLanded, func(_ *protocol.Envelope, bl *protocol.BinLanded) {
		w.edge.Engine.HandleBinLanded(*bl)
	})
	types := router.New[string]()
	router.Register(types, protocol.TypeData, func(env *protocol.Envelope, p *protocol.Data) {
		subjects.Dispatch(env, p)
	})
	w.consumer = protocol.NewIngestor(func(hdr *protocol.RawHeader) bool {
		return hdr.Dst.Station == handoffStation || hdr.Dst.Station == protocol.StationBroadcast
	})
	w.consumer.Dispatch = func(env *protocol.Envelope) { types.Dispatch(env, env.Type) }

	// The station log to Core, as main.go ships it, over the bus (Core's outbox
	// reaches the Edge by its drainer and the broker alone): Core routes the
	// pages, the heartbeat that names the log and the station's claims, and
	// sends the corrections it keeps for the station's seats. One heartbeat,
	// its ack carried, names the log.
	tables := coreharness.NewTables(t, w.core, nil, coreharness.RoutesOnly(protocol.SubjectEdgeHeartbeat,
		protocol.SubjectLogPage, protocol.SubjectPlantClaims))
	tables.Data.SetLogCorrectionSender(coremessaging.NewLogCorrectionSender(w.core,
		service.EpochAnnounce{Topic: "shingo.dispatch", CoreStation: "core.test"}))
	w.bus = harness.NewBus(t, harness.EdgeSide{EdgeStore: w.edge.DB, EdgeIngestor: w.edge.Ingestor},
		harness.CoreSide{CoreStore: w.core, CoreIngestor: tables.Ingestor})
	w.ship = shipLog(t, w.edge.Engine, w.edge.DB, handoffStation)
	testutil.MustNoErr(t, edgemessaging.NewPlantClaimsPublisher(w.edge.DB, handoffStation, 0).PublishAll(), "the claims")
	testutil.MustNoErr(t, w.edge.Heartbeat(), "the heartbeat")
	w.bus.PumpEdgeOutbox()
	w.edgeReads(w.pass())
	w.shipLog()

	// The carrier's bind, as a plant's is made: a person's move at Core takes
	// it off the seat and sets it back down, and the Edge reads each cart
	// word, so the seat holds it told the landing's stamp and Core judges its
	// draws by the table of whose parts (the hand bind above carries no told
	// stamp: row 0, not judged).
	away, err := w.core.GetNodeByName(w.order.DeliveryNode)
	testutil.MustNoErr(t, err, "the node the carrier is moved to")
	w.away = away.ID
	w.moveByHand(w.away, "the move off the seat")
	w.edgeReads(w.pass())
	w.moveByHand(w.lineNode, "the move back onto the seat")
	w.edgeReads(w.pass())
	w.shipLog()
	if rt := w.edgeRuntime(); rt.ActiveBinID == nil || *rt.ActiveBinID != w.binID || rt.ToldSeq == nil || *rt.ToldSeq <= 0 {
		t.Fatalf("after Core's landing the seat holds %s told %s, want bin %d told the landing's stamp",
			pinInt64OrNil(rt.ActiveBinID), pinInt64OrNil(rt.ToldSeq), w.binID)
	}
	w.bound = w.head()
	w.readByEdge()
	testutil.MustNoErr(t, w.core.QueryRow(`SELECT COALESCE(max(id), 0) FROM outbox`).Scan(&w.outMark),
		"Core's outbox before the test")
	testutil.MustNoErr(t, w.core.QueryRow(`SELECT COALESCE(max(id), 0) FROM bin_declarations WHERE bin_id = $1`,
		w.binID).Scan(&w.declMark), "the carrier's declarations")
	return w
}

// moveByHand is a person's move of the carrier at Core's bins page
// (BinService.MoveByHand), which writes the cart word to the seat it leaves
// or lands at in its transaction; the word waits in Core's outbox for a pass.
func (w *declRig) moveByHand(to int64, what string) {
	w.t.Helper()
	b, err := w.core.GetBin(w.binID)
	testutil.MustNoErr(w.t, err, what+": read the carrier")
	_, err = w.bins.MoveByHand(b, to)
	testutil.MustNoErr(w.t, err, what)
}

// judged lists Core's verdicts on the station's draws after row at, in log
// order, each as "row N verdict cart parts".
func (w *declRig) judged(at stationlog.Ref) []string {
	w.t.Helper()
	rows, err := w.core.Query(`SELECT COALESCE(m6_row, -1), verdict, COALESCE(cart, 0), parts FROM station_log_verdicts
		WHERE station_uid = $1 AND kind = 'draw' AND (era, id) > ($2, $3) ORDER BY era, id`,
		handoffStation, at.Era, at.ID)
	testutil.MustNoErr(w.t, err, "Core's verdicts")
	defer rows.Close()
	var out []string
	for rows.Next() {
		var (
			row     int
			verdict string
			cart    int64
			parts   int
		)
		testutil.MustNoErr(w.t, rows.Scan(&row, &verdict, &cart, &parts), "scan a verdict")
		out = append(out, fmt.Sprintf("row %d %s %d %+d", row, verdict, cart, parts))
	}
	testutil.MustNoErr(w.t, rows.Err(), "Core's verdicts")
	return out
}

// wantJudged fails the test unless Core judged n draws of the station after
// row at, each at row 3 standing on the carrier, one part off it: the seat
// told the stamp of the carrier's stay at Core, and no placement between.
func (w *declRig) wantJudged(t *testing.T, when string, at stationlog.Ref, n int) {
	t.Helper()
	want := slices.Repeat([]string{fmt.Sprintf("row 3 %s %d -1", corestationlog.VerdictStands, w.binID)}, n)
	if got := w.judged(at); !slices.Equal(got, want) {
		t.Errorf("%s: Core judged the station's draws %v, want %v", when, got, want)
	}
}

// shipLog runs one pass of the station log's shipper and carries its pages
// to Core, which applies them: the Edge's draws reach Core's books.
func (w *declRig) shipLog() {
	w.t.Helper()
	testutil.MustNoErr(w.t, w.ship.ShipPending(), "ship the station log")
	w.bus.PumpEdgeOutbox()
}

func (w *declRig) note(subject string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.read = append(w.read, subject)
}

// readByEdge returns what the Edge's handlers were given for this bin since the
// last call.
func (w *declRig) readByEdge() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := w.read
	w.read = nil
	return out
}

// strokes is n consume strokes on the Edge, each a draw row of the station's
// log, which reaches Core when the log ships (shipLog).
func (w *declRig) strokes(n int) {
	w.t.Helper()
	for i := 0; i < n; i++ {
		w.edge.Engine.Events.Emit(edgeengine.Event{Type: edgeengine.EventCounterDelta,
			Payload: edgeengine.CounterDeltaEvent{ProcessID: w.process, StyleID: w.style, Delta: 1}})
	}
}

// books reads the count and the generation each side holds for the carrier.
func (w *declRig) books() (edge int, edgeEpoch int64, core int, coreEpoch int64) {
	w.t.Helper()
	rt := w.edgeRuntime()
	if err := w.core.QueryRow(`SELECT uop_remaining, delta_epoch FROM bins WHERE id=$1`, w.binID).Scan(&core, &coreEpoch); err != nil {
		w.t.Fatalf("read core bin: %v", err)
	}
	return rt.RemainingUOPCached, rt.ActiveBinEpoch, core, coreEpoch
}

// wantBooks fails the test unless both books read n at epoch.
func (w *declRig) wantBooks(t *testing.T, when string, n int, epoch int64, why string) {
	t.Helper()
	if edge, edgeEpoch, core, coreEpoch := w.books(); edge != n || edgeEpoch != epoch || core != n || coreEpoch != epoch {
		t.Errorf("%s: Edge %d at %d, Core %d at %d; want both %d at %d: %s",
			when, edge, edgeEpoch, core, coreEpoch, n, epoch, why)
	}
}

// head is the row the station's log has reached at the Edge.
func (w *declRig) head() stationlog.Ref {
	w.t.Helper()
	at, err := stationlog.Head(w.edge.DB.DB)
	testutil.MustNoErr(w.t, err, "the station log's head")
	return at
}

// declaredAt reports whether each declaration of the carrier's count Core has
// made in the test (bin_declarations) stands at row at of the station's log,
// the last declaring n: the count Core's fold starts the cart from, the
// station's draws after the row counted on it. got lists them, oldest first.
func (w *declRig) declaredAt(n int, at stationlog.Ref) (got []string, ok bool) {
	w.t.Helper()
	rows, err := w.core.Query(`SELECT count, COALESCE(station_uid, ''), COALESCE(era, 0), COALESCE(anchor, 0)
		FROM bin_declarations WHERE bin_id = $1 AND id > $2 ORDER BY id`, w.binID, w.declMark)
	testutil.MustNoErr(w.t, err, "read the carrier's declarations")
	defer rows.Close()
	ok, last := true, -1
	for rows.Next() {
		var (
			count       int
			station     string
			era, anchor int64
		)
		testutil.MustNoErr(w.t, rows.Scan(&count, &station, &era, &anchor), "scan a declaration")
		got = append(got, fmt.Sprintf("%d at %s's row %d/%d", count, station, era, anchor))
		ok = ok && station == handoffStation && era == at.Era && anchor == at.ID
		last = count
	}
	testutil.MustNoErr(w.t, rows.Err(), "read the carrier's declarations")
	return got, ok && last == n
}

// countedAfter is what Core's verdicts placed on the carrier from the
// station's log rows after row at (stationlog.CartRowsSQL's log rows): how
// many rows, and their parts, signed as the count moves.
func (w *declRig) countedAfter(at stationlog.Ref) (rows, parts int) {
	w.t.Helper()
	testutil.MustNoErr(w.t, w.core.QueryRow(`SELECT count(*), COALESCE(SUM(r.parts), 0)
		FROM (`+corestationlog.CartRowsSQL()+`) r
		WHERE r.bin_id = $1 AND r.station_uid = $2 AND r.source = $3 AND (r.era, r.id) > ($4, $5)`,
		w.binID, handoffStation, corestationlog.LogSource, at.Era, at.ID).Scan(&rows, &parts),
		"Core's verdicts on the carrier")
	return rows, parts
}

// declRow is one of Core's outbox rows for this bin, decoded.
type declRow struct {
	id      int64
	payload []byte
	retries int
	sent    bool
	adj     protocol.UOPAdjustment // for an adjustment row
}

// coreRows lists Core's outbox rows of subject for this bin since the rig was
// built, oldest first: the bind's cart words are not the test's.
func (w *declRig) coreRows(subject string) []declRow {
	w.t.Helper()
	rows, err := w.core.Query(`SELECT id, payload, retries, sent_at IS NOT NULL FROM outbox WHERE msg_type=$1 AND id > $2
		ORDER BY id`, "data."+subject, w.outMark)
	if err != nil {
		w.t.Fatalf("read core outbox: %v", err)
	}
	defer rows.Close()
	var out []declRow
	for rows.Next() {
		var r declRow
		if err := rows.Scan(&r.id, &r.payload, &r.retries, &r.sent); err != nil {
			w.t.Fatalf("scan: %v", err)
		}
		var env protocol.Envelope
		if err := json.Unmarshal(r.payload, &env); err != nil {
			w.t.Fatalf("decode envelope: %v", err)
		}
		var data protocol.Data
		if err := env.DecodePayload(&data); err != nil {
			w.t.Fatalf("decode data: %v", err)
		}
		var bin struct {
			BinID int64 `json:"bin_id"`
		}
		if err := json.Unmarshal(data.Body, &bin); err != nil {
			w.t.Fatalf("decode body: %v", err)
		}
		if bin.BinID != w.binID {
			continue
		}
		if subject == protocol.SubjectUOPAdjustment {
			if err := json.Unmarshal(data.Body, &r.adj); err != nil {
				w.t.Fatalf("decode adjustment: %v", err)
			}
		}
		out = append(out, r)
	}
	return out
}

// declaration is Core's one adjustment row for this bin since the rig was
// built: the announcement of the count's or the reset's declaration.
func (w *declRig) declaration() declRow {
	w.t.Helper()
	rows := w.coreRows(protocol.SubjectUOPAdjustment)
	if len(rows) != 1 {
		w.t.Fatalf("Core queued %d adjustments for the bin, want 1 (the declaration)", len(rows))
	}
	return rows[0]
}

// declText is an announcement as a failure message names it: count,
// generation, actor and fence.
func declText(adj protocol.UOPAdjustment) string {
	fence := "unfenced"
	if adj.AsOfNet != nil && adj.AsOfSeq != nil {
		fence = "fenced at net " + strconv.FormatInt(*adj.AsOfNet, 10) + " seq " +
			strconv.FormatInt(*adj.AsOfSeq, 10) + " for " + adj.AsOfStation
	}
	return strconv.Itoa(adj.NewRemaining) + " at epoch " + strconv.FormatInt(adj.Epoch, 10) +
		" by " + strconv.Quote(adj.Actor) + ", " + fence
}

// announces reports whether adj is Core's announcement of a declaration: n
// at epoch by actor. Its stream fence is not read: the station's draws reach
// Core as rows of its log, and the declaration stands at one (declaredAt),
// which the announcement names (UOPAdjustment.LogID); the Edge applies it at
// that row (countAtRow), as the owner ruled on CS41: "UOPAdjustment carries
// the declaration's log row; the Edge applies it with countAtRow (D34's
// rebase). One rule for every count."
func announces(adj protocol.UOPAdjustment, n int, epoch int64, actor string) bool {
	return adj.Epoch == epoch && adj.NewRemaining == n && adj.Actor == actor
}

func (w *declRig) coreRow(id int64) declRow {
	w.t.Helper()
	var r declRow
	if err := w.core.QueryRow(`SELECT id, payload, retries, sent_at IS NOT NULL FROM outbox WHERE id=$1`, id).
		Scan(&r.id, &r.payload, &r.retries, &r.sent); err != nil {
		w.t.Fatalf("read core outbox row %d: %v", id, err)
	}
	return r
}

// drainUntil runs Core's outbox drainer at interval until done, then stops it.
func (w *declRig) drainUntil(interval time.Duration, what string, done func() bool) {
	w.t.Helper()
	d := outbox.NewDrainer(declOutbox{w.core}, w.broker, "shingo.dispatch", interval, 50)
	d.Start()
	defer d.Stop()
	deadline := time.Now().Add(30 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			w.t.Fatalf("Core's drainer did not reach %s in 30 s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// outage holds the broker down until Core's drainer has dead-lettered row
// (its retries spent) or offered it more than outbox.MaxRetries times and
// still holds it. Reports whether it was dead-lettered.
func (w *declRig) outage(row declRow) (deadLettered bool) {
	w.t.Helper()
	w.broker.set(func(b *declBroker) { b.down = true })
	w.drainUntil(2*time.Millisecond, "the end of the outage", func() bool {
		return w.coreRow(row.id).retries >= outbox.MaxRetries || w.broker.offered(row.payload) > outbox.MaxRetries
	})
	w.broker.set(func(b *declBroker) { b.down = false })
	return w.coreRow(row.id).retries >= outbox.MaxRetries
}

// pass runs Core's drainer with the broker up (bar the rows it refuses) until
// every row pending when it starts has been offered, and returns what the
// broker took, oldest first. That is one pass; behind a refused announcement,
// which never dead-letters, it is the outbox.MaxRetries it holds the rest for.
func (w *declRig) pass() [][]byte {
	w.t.Helper()
	pending, err := w.core.ListPendingOutbox(1000)
	if err != nil {
		w.t.Fatalf("list core outbox: %v", err)
	}
	before := map[string]int{}
	for _, m := range pending {
		before[string(m.Payload)] = w.broker.offered(m.Payload)
	}
	if len(pending) > 0 {
		w.drainUntil(5*time.Millisecond, "the last row pending", func() bool {
			for _, m := range pending {
				if w.broker.offered(m.Payload) <= before[string(m.Payload)] {
					return false
				}
			}
			return true
		})
	}
	return w.broker.takeAll()
}

// edgeReads hands what the broker took to the Edge's consumer, in that order.
func (w *declRig) edgeReads(taken [][]byte) {
	for _, raw := range taken {
		w.consumer.HandleRaw(raw)
	}
}

// declBroker is the broker Core's drainer publishes to: down, or up and
// refusing the payloads in refused while the rest go, and keeps what it took,
// in order, for the Edge. That the rest do go, past a row that never
// dead-letters, is the drainer's own behaviour.
// PIN: TestDrainer_ARowTheBrokerNeverTakesIsSteppedPast
type declBroker struct {
	mu      sync.Mutex
	down    bool
	refused map[string]bool
	offers  map[string]int
	taken   [][]byte
}

func (b *declBroker) Publish(_ string, payload []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.offers[string(payload)]++
	if b.down || b.refused[string(payload)] {
		return errors.New("broker unreachable")
	}
	b.taken = append(b.taken, append([]byte(nil), payload...))
	return nil
}

func (b *declBroker) IsConnected() bool { return true }

func (b *declBroker) set(f func(*declBroker)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	f(b)
}

func (b *declBroker) offered(payload []byte) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.offers[string(payload)]
}

func (b *declBroker) takeAll() [][]byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := b.taken
	b.taken = nil
	return out
}

// declOutbox is Core's outbox table as the drainer reads it: the adapter
// shingocore/messaging's NewOutboxDrainer builds, which needs a Kafka client.
type declOutbox struct{ db *corestore.DB }

func (o declOutbox) ListPendingOutbox(limit int) ([]outbox.Message, error) {
	rows, err := o.db.ListPendingOutbox(limit)
	if err != nil {
		return nil, err
	}
	out := make([]outbox.Message, len(rows))
	for i, m := range rows {
		out[i] = outbox.Message{ID: m.ID, Topic: m.Topic, Payload: m.Payload, MsgType: m.MsgType, Retries: m.Retries}
	}
	return out, nil
}

func (o declOutbox) AckOutbox(id int64) error              { return o.db.AckOutbox(id) }
func (o declOutbox) IncrementOutboxRetries(id int64) error { return o.db.IncrementOutboxRetries(id) }
func (o declOutbox) MarkOutboxExhausted(id int64, reason string) error {
	return o.db.MarkOutboxExhausted(id, reason)
}
func (o declOutbox) PurgeOldOutbox(delivered, deadLetter time.Duration) (int, error) {
	n, err := o.db.PurgeOldOutbox(delivered, deadLetter)
	return int(n), err
}

// declResets are the two declarers of a reset, each through a real door that
// leaves the carrier at the seat with a new count and generation: a person's
// Load Payload (the bins page, BinService.LoadPayload) and a press finishing
// the carrier (produce finalize, BinManifestService.RecordProducedBin). The
// seat's role should not matter: HandleUOPAdjustment reads the declaration's
// actor and fence, not the claim's role.
var declResets = []struct {
	name  string
	actor string
	reset func(w *declRig, n int) error
}{
	{"a_persons_load", protocol.AuditActorUI, func(w *declRig, n int) error {
		return w.bins.LoadPayload(w.binID, w.payload, &n, protocol.DeclaredByPerson)
	}},
	{"a_press_finishing_it", protocol.ActorCoreLifecycle, func(w *declRig, n int) error {
		m := `{"items":[{"catid":"` + w.payload + `","qty":` + strconv.Itoa(n) + `}]}`
		return w.manifest.RecordProducedBin(w.binID, m, w.payload, n, "", nil, nil)
	}},
}

// TestScenario_CountDecl_APersonsCountOutlivesTheOutageAndIsRebased is case
// (a). The station has counted 3 (both books 97) when a person counts 50 at
// Core, which declares it at the row of the station's log it has applied and
// queues its announcement. An outage longer than the retry budget follows: the
// drainer keeps the announcement (inventory.uop_adjustment never dead-letters),
// and the station's next 5 wait in its outbox as log pages. Then the pages land
// and Core counts the 5 on the 50, and the announcement and the count's
// correction reach the Edge, late: both books 45, a stroke after counts once.
//
// Scar: the drainer dead-lettered the declaration after its retries, and each
// side kept its own number (Edge 92, Core 45).
func TestScenario_CountDecl_APersonsCountOutlivesTheOutageAndIsRebased(t *testing.T) {
	t.Parallel()
	w := newDeclRig(t, "CD-A", 100)
	w.strokes(3)
	w.shipLog()
	at := w.head()
	_, _, _, epoch := w.books()

	b, err := w.core.GetBin(w.binID)
	testutil.MustNoErr(t, err, "read bin")
	if _, err := w.bins.RecordCount(b, 50, "cycle-counter"); err != nil {
		t.Fatalf("a person's count: %v", err)
	}
	if got, ok := w.declaredAt(50, at); !ok {
		t.Errorf("Core declared %v, want 50 at %s's row %d/%d, the row its log had reached at Core",
			got, handoffStation, at.Era, at.ID)
	}
	decl := w.declaration()
	if !announces(decl.adj, 50, epoch, "cycle-counter") {
		t.Errorf("the count's announcement is %s, want 50 at epoch %d by %q", declText(decl.adj), epoch, "cycle-counter")
	}
	w.strokes(5)
	testutil.MustNoErr(t, w.ship.ShipPending(), "the 5's pages, into the outbox")
	if w.outage(decl) {
		t.Errorf("Core's drainer dead-lettered the count's announcement in the outage: it never dead-letters")
	}

	w.bus.PumpEdgeOutbox()
	if rows, parts := w.countedAfter(at); rows != 5 || parts != -5 {
		t.Errorf("Core placed %d parts in %d rows after the count's row on the carrier, want -5 in 5: "+
			"the 5 drawn since, each once", parts, rows)
	}
	w.edgeReads(w.pass())
	if got := w.readByEdge(); !slices.Equal(got, []string{protocol.SubjectUOPAdjustment, protocol.SubjectLogCorrection}) {
		t.Errorf("the Edge was given %v for the bin, want the count's announcement, late, and its correction", got)
	}
	w.wantBooks(t, "after the late count", 45, epoch, "the person's count rebased on the 5 drawn since its row")
	w.strokes(1)
	w.shipLog()
	w.wantBooks(t, "after a stroke", 44, epoch, "the stroke after the count counted once")
	w.wantJudged(t, "case (a)", w.bound, 9)
}

// TestScenario_CountDecl_AResetsDeclarationOutlivesTheOutage is case (b), for
// each declarer. The station has counted 2 (98 at E) when Core resets the
// carrier to 60 at E+1, declared at the row of the station's log it has
// applied; the announcement is kept through an outage, and the station's 4,
// drawn meanwhile, wait in its outbox as log pages. Then Core counts the 4 on
// the 60, and the announcement and the reset's correction as of its row reach
// the Edge: both books 56 at E+1, and the 3 after them count once (53).
//
// Scar: the declaration was dead-lettered, and the Edge got only the refresh
// and kept its own number (Edge 91, Core 57).
func TestScenario_CountDecl_AResetsDeclarationOutlivesTheOutage(t *testing.T) {
	t.Parallel()
	for _, tc := range declResets {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := newDeclRig(t, "CD-B-"+tc.name, 100)
			w.strokes(2)
			w.shipLog()
			at := w.head()
			_, _, _, e := w.books()

			testutil.MustNoErr(t, tc.reset(w, 60), "the reset")
			if got, ok := w.declaredAt(60, at); !ok {
				t.Errorf("Core declared %v, want 60 at %s's row %d/%d, the row its log had reached at Core",
					got, handoffStation, at.Era, at.ID)
			}
			decl := w.declaration()
			if !announces(decl.adj, 60, e+1, tc.actor) {
				t.Errorf("the reset's announcement is %s, want 60 at epoch %d by %q", declText(decl.adj), e+1, tc.actor)
			}
			w.strokes(4)
			testutil.MustNoErr(t, w.ship.ShipPending(), "the 4's pages, into the outbox")
			if w.outage(decl) {
				t.Errorf("Core's drainer dead-lettered the reset's announcement in the outage: it never dead-letters")
			}

			w.bus.PumpEdgeOutbox()
			if rows, parts := w.countedAfter(at); rows != 4 || parts != -4 {
				t.Fatalf("Core placed %d parts in %d rows after the reset's row on the carrier, want -4 in 4: "+
					"the 4 drawn since, each once", parts, rows)
			}
			w.edgeReads(w.pass())
			if got := w.readByEdge(); !slices.Equal(got, []string{protocol.SubjectUOPAdjustment, protocol.SubjectLogCorrection}) {
				t.Errorf("the Edge was given %v for the bin, want the reset's announcement and its correction", got)
			}
			w.wantBooks(t, "after the reset reached the Edge", 56, e+1, "the reset rebased on the 4 drawn since its row")

			w.strokes(3)
			w.shipLog()
			w.wantBooks(t, "after 3 more", 53, e+1, "the 3 after the reset counted once")
			w.wantJudged(t, "case (b)", w.bound, 9)
		})
	}
}

// TestScenario_CountDecl_AFencedCountLateIsRebasedToCores is case (c). The
// station has counted 3 (97) when a person counts 50 at Core, declared at the
// row of the station's log it has applied. The broker takes the announcement;
// the Edge reads it late. Before it does, the station draws 4 (shipped: Core
// 46), 2 more whose pages are on the wire, and 1 not shipped. The late copy
// should be rebased on the 7 drawn since the count's row: 43, Core's number
// once the 3 land and the count's correction reaches the Edge. Both books read
// 43, and a stroke after counts once.
func TestScenario_CountDecl_AFencedCountLateIsRebasedToCores(t *testing.T) {
	t.Parallel()
	w := newDeclRig(t, "CD-C", 100)
	w.strokes(3)
	w.shipLog()
	at := w.head()
	_, _, _, epoch := w.books()

	b, err := w.core.GetBin(w.binID)
	testutil.MustNoErr(t, err, "read bin")
	if _, err := w.bins.RecordCount(b, 50, "cycle-counter"); err != nil {
		t.Fatalf("a person's count: %v", err)
	}
	if got, ok := w.declaredAt(50, at); !ok {
		t.Fatalf("Core declared %v, want 50 at %s's row %d/%d, the row its log had reached at Core",
			got, handoffStation, at.Era, at.ID)
	}
	late := w.pass()
	if len(late) == 0 {
		t.Fatal("the broker took nothing: the count's announcement was not published")
	}

	w.strokes(4)
	w.shipLog()
	w.strokes(2)
	testutil.MustNoErr(t, w.ship.ShipPending(), "the 2's pages, on the wire")
	w.strokes(1)

	w.edgeReads(late)
	if got := w.readByEdge(); len(got) != 1 || got[0] != protocol.SubjectUOPAdjustment {
		t.Fatalf("the Edge was given %v for the bin, want the count's announcement", got)
	}
	if edge, _, _, _ := w.books(); edge != 43 {
		t.Errorf("the Edge after the late count reads %d, want 43: 50 rebased on the 7 drawn since its row", edge)
	}
	w.bus.PumpEdgeOutbox()
	w.shipLog()
	w.edgeReads(w.pass())
	if got := w.readByEdge(); len(got) != 1 || got[0] != protocol.SubjectLogCorrection {
		t.Errorf("the Edge was given %v for the bin, want the count's correction", got)
	}
	w.wantBooks(t, "books", 43, epoch, "the count rebased on the 7 drawn since its row")
	w.strokes(1)
	w.shipLog()
	w.wantBooks(t, "after a stroke", 42, epoch, "the stroke after the count counted once")
	w.wantJudged(t, "case (c)", w.bound, 11)
}

// TestScenario_CountDecl_ALateResetIsRebasedToCores is case (d), for each
// declarer. The station has counted 2 (98 at E) when Core resets the carrier
// to 60 at E+1, declared at the row of the station's log it has applied. The
// station draws 4, which Core counts on the 60 (56); the broker goes on refusing
// the announcement while it takes the rest, so the reset's correction as of its
// row overtakes it: the Edge rebases it on the 4 (56) and both count 3 (53).
// Then the announcement lands, late: both books should stay 53 at E+1, and a
// stroke after it counts once.
//
// Scar: the declaration went out unfenced. A person's was written as is (the
// Edge read 60, the 3 parts counted since overwritten), and a press's named
// the generation the slot already held and was ignored as already applied
// (the Edge kept 91; Core's 60 never reached it).
func TestScenario_CountDecl_ALateResetIsRebasedToCores(t *testing.T) {
	t.Parallel()
	for _, tc := range declResets {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := newDeclRig(t, "CD-D-"+tc.name, 100)
			w.strokes(2)
			w.shipLog()
			at := w.head()
			_, _, _, e := w.books()

			testutil.MustNoErr(t, tc.reset(w, 60), "the reset")
			if got, ok := w.declaredAt(60, at); !ok {
				t.Errorf("Core declared %v, want 60 at %s's row %d/%d, the row its log had reached at Core",
					got, handoffStation, at.Era, at.ID)
			}
			decl := w.declaration()
			if !announces(decl.adj, 60, e+1, tc.actor) {
				t.Errorf("the reset's announcement is %s, want 60 at epoch %d by %q", declText(decl.adj), e+1, tc.actor)
			}
			w.strokes(4)
			w.shipLog()

			w.broker.set(func(b *declBroker) { b.refused[string(decl.payload)] = true })
			w.edgeReads(w.pass())
			if got := w.readByEdge(); len(got) != 1 || got[0] != protocol.SubjectLogCorrection {
				t.Errorf("the Edge was given %v for the bin, want only the reset's correction", got)
			}
			if r := w.coreRow(decl.id); r.sent || r.retries >= outbox.MaxRetries {
				t.Fatalf("the announcement is sent=%t retries=%d, want pending inside its retries: "+
					"the rig did not hold it back", r.sent, r.retries)
			}
			w.strokes(3)
			w.shipLog()
			if edge, _, core, _ := w.books(); edge != 53 || core != 53 {
				t.Errorf("before the late announcement: Edge %d, Core %d; want both 53: the reset's correction "+
					"rebased on the 4 drawn since its row, and the 3 after", edge, core)
			}

			w.broker.set(func(b *declBroker) { delete(b.refused, string(decl.payload)) })
			w.edgeReads(w.pass())
			if got := w.readByEdge(); len(got) != 1 || got[0] != protocol.SubjectUOPAdjustment {
				t.Errorf("the Edge was given %v for the bin, want the late announcement", got)
			}
			w.wantBooks(t, "after the late announcement by "+strconv.Quote(tc.actor), 53, e+1,
				"the late reset rebased on the 7 drawn since its row")
			w.strokes(1)
			w.shipLog()
			w.wantBooks(t, "after a stroke", 52, e+1, "the stroke after the reset counted once")
			w.wantJudged(t, "case (d)", w.bound, 10)
		})
	}
}

// TestScenario_CountDecl_ALatePersonsLoadRecordsItsPart is case (d) with a
// person's load naming another part. The station has counted 2 (98 at E) when
// a person loads the carrier at Core's bins page, 60 at E+1 of a part the
// station's claim does not take, declared PayloadKnown at the row of the
// station's log Core has applied. The station's next 4 count on the 60 (56);
// the broker goes on refusing the announcement, and the load's correction goes
// past it. Then it lands: the station records the carrier as that part, known,
// by the operator, both books stay 56, and its next stroke, of the claim's part
// on another part's cart, is logged, not charged.
//
// Scar: the fenced arm recorded no part, so the stroke was charged to the cart
// as the claim's part and Core refused it as a payload mismatch.
func TestScenario_CountDecl_ALatePersonsLoadRecordsItsPart(t *testing.T) {
	t.Parallel()
	w := newDeclRig(t, "CD-D-PART", 100)
	const other = "PART-CD-OTHER"
	testutil.MustNoErr(t, w.core.CreatePayload(&corepayloads.Payload{Code: other, UOPCapacity: 100}), "the other part")
	w.strokes(2)
	w.shipLog()
	at := w.head()
	_, _, _, e := w.books()

	n := 60
	if err := w.bins.LoadPayload(w.binID, other, &n, protocol.DeclaredByPerson); err != nil {
		t.Fatalf("a person's Load Payload of %s: %v", other, err)
	}
	if got, ok := w.declaredAt(60, at); !ok {
		t.Errorf("Core declared %v, want 60 at %s's row %d/%d, the row its log had reached at Core",
			got, handoffStation, at.Era, at.ID)
	}
	decl := w.declaration()
	if !announces(decl.adj, 60, e+1, protocol.AuditActorUI) || !decl.adj.PayloadKnown || decl.adj.PayloadCode != other {
		t.Errorf("the load's announcement is %s naming %q (known %t), want 60 at epoch %d by %q naming %s",
			declText(decl.adj), decl.adj.PayloadCode, decl.adj.PayloadKnown, e+1, protocol.AuditActorUI, other)
	}
	w.strokes(4)
	w.shipLog()
	w.broker.set(func(b *declBroker) { b.refused[string(decl.payload)] = true })
	w.edgeReads(w.pass())
	if got := w.readByEdge(); len(got) != 1 || got[0] != protocol.SubjectLogCorrection {
		t.Fatalf("the Edge was given %v for the bin, want only the load's correction", got)
	}
	if edge, _, core, _ := w.books(); edge != 56 || core != 56 {
		t.Errorf("before the late load: Edge %d, Core %d; want both 56: the load's correction rebased on the 4 "+
			"drawn since its row", edge, core)
	}

	w.broker.set(func(b *declBroker) { delete(b.refused, string(decl.payload)) })
	w.edgeReads(w.pass())
	if got := w.readByEdge(); len(got) != 1 || got[0] != protocol.SubjectUOPAdjustment {
		t.Fatalf("the Edge was given %v for the bin, want the late announcement", got)
	}
	rt := w.edgeRuntime()
	if string(rt.LinesidePayloadCode) != other || !rt.LinesidePayloadKnown || rt.LinesideSource != string(edgedomain.CarrierFromOperator) {
		t.Errorf("after the late load the slot records the carrier as %q (known %t, from %q), want %s, known, from %q: "+
			"the person's load names what the carrier holds", rt.LinesidePayloadCode, rt.LinesidePayloadKnown,
			rt.LinesideSource, other, edgedomain.CarrierFromOperator)
	}
	w.wantBooks(t, "after the late load", 56, e+1, "the load rebased on the 4 drawn since its row")

	w.strokes(1)
	w.shipLog()
	if edge, _, core, _ := w.books(); edge != 56 || core != 56 {
		t.Errorf("after a stroke of the claim's part: Edge %d, Core %d; want both 56: the cart is %s's, "+
			"so the stroke is logged and not charged to it", edge, core, other)
	}
	want := append(slices.Repeat([]string{fmt.Sprintf("row 3 %s %d -1", corestationlog.VerdictStands, w.binID)}, 6),
		"row 3 "+corestationlog.VerdictStands+" 0 +0")
	if got := w.judged(w.bound); !slices.Equal(got, want) {
		t.Errorf("Core judged the station's draws %v, want %v: the stroke of the claim's part on %s's cart "+
			"stands on no cart", got, want, other)
	}
}

// TestScenario_CountDecl_CoresEchoOfTheStationsLoadKeepsItsTicks runs Core's
// real echo of the station's own LOAD at the line (BinManifestService.LoadAtLine),
// which resets the carrier to 60 at E+1, declared at the row of the station's
// log Core has applied. The station seats Core's answer as the LOAD's
// follow-up does (Mutator.ManualLoad), then draws 2, one shipped and one not,
// before Core's announcement of the act and the LOAD's correction reach it:
// the Edge should keep the two parts (58), not write 60 over them; both books
// read 58, and a stroke after counts once. The Edge's
// TestPinF7_LocalLoadThenTickThenUnfencedEchoKeepsTheTick holds an older
// Core's unfenced echo, which the handler's "already holds" guard ignores.
func TestScenario_CountDecl_CoresEchoOfTheStationsLoadKeepsItsTicks(t *testing.T) {
	t.Parallel()
	w := newDeclRig(t, "CD-F7-LOAD", 100)
	w.strokes(2)
	w.shipLog()
	at := w.head()
	_, _, _, e := w.books()

	n := int64(60)
	m := `{"items":[{"catid":"` + w.payload + `","qty":60}]}`
	epoch, count, err := w.manifest.LoadAtLine(w.binID, m, w.payload, &n, service.Beside{})
	testutil.MustNoErr(t, err, "the station's LOAD at Core")
	if epoch != e+1 || count != 60 {
		t.Fatalf("Core's answer to the LOAD is %d at epoch %d, want 60 at %d", count, epoch, e+1)
	}
	if got, ok := w.declaredAt(60, at); !ok {
		t.Errorf("Core declared %v, want 60 at %s's row %d/%d, the row its log had reached at Core",
			got, handoffStation, at.Era, at.ID)
	}
	decl := w.declaration()
	if !announces(decl.adj, 60, e+1, protocol.ActorCoreLifecycle) {
		t.Errorf("the LOAD's announcement is %s, want 60 at epoch %d by %q",
			declText(decl.adj), e+1, protocol.ActorCoreLifecycle)
	}
	bin := w.binID
	read := w.edgeRuntime()
	_, err = w.acc.ManualLoad(w.edge.DB.DB, edgeprocesses.CarrierOf(read), read.ActiveClaimID, &bin, epoch, count)
	testutil.MustNoErr(t, err, "the station seats Core's answer")

	w.strokes(1)
	w.shipLog()
	w.strokes(1)

	w.edgeReads(w.pass())
	if got := w.readByEdge(); !slices.Equal(got, []string{protocol.SubjectUOPAdjustment, protocol.SubjectLogCorrection}) {
		t.Fatalf("the Edge was given %v for the bin, want the LOAD's announcement and its correction", got)
	}
	if edge, edgeEpoch, _, _ := w.books(); edge != 58 || edgeEpoch != e+1 {
		t.Errorf("after the echo the Edge reads %d at %d, want 58 at %d: the two parts drawn since the LOAD kept",
			edge, edgeEpoch, e+1)
	}
	w.shipLog()
	w.wantBooks(t, "books", 58, e+1, "the two parts drawn since the LOAD counted once")
	w.strokes(1)
	w.shipLog()
	w.wantBooks(t, "after a stroke", 57, e+1, "the stroke after the echo counted once")
	w.wantJudged(t, "the station's LOAD", w.bound, 5)
}

// TestScenario_CountDecl_ACartWordReadAfterTheDrawsIsJudgedByItsRows: the seat
// holds the carrier from Core's landing (newDeclRig), and a person's move at
// Core reaches the Edge only after the station drew 2:
//   - the landing: the carrier, declared by a person's count of 100, was
//     moved off the seat (the Edge read it, the seat empty) and is set back
//     down; the 2 are logged against the position. Core charges them to the
//     arriving carrier (row 5): 98, and the landing and the count's
//     correction bring the Edge to 98 when it reads them.
//   - the lift: the carrier is moved off the seat while the 2 draw on it. Core
//     holds them until the seat's next cart row (row 7), the move's own retire
//     word, then stands them on the carrier: 98.
func TestScenario_CountDecl_ACartWordReadAfterTheDrawsIsJudgedByItsRows(t *testing.T) {
	t.Parallel()
	t.Run("the landing", func(t *testing.T) {
		t.Parallel()
		w := newDeclRig(t, "CD-ROW5", 100)
		w.countedByAPerson(100)
		w.moveByHand(w.away, "the move off the seat")
		w.edgeReads(w.pass())
		w.shipLog()
		if rt := w.edgeRuntime(); rt.ActiveBinID != nil {
			t.Fatalf("after the move off the seat the seat holds bin %d, want none: the draws would charge it",
				*rt.ActiveBinID)
		}
		at := w.head()
		w.moveByHand(w.lineNode, "the move back onto the seat")
		w.strokes(2)
		w.shipLog()
		want := slices.Repeat([]string{fmt.Sprintf("row 5 %s %d -1", corestationlog.VerdictChargedTo, w.binID)}, 2)
		if got := w.judged(at); !slices.Equal(got, want) {
			t.Errorf("Core judged the 2 drawn before the Edge read the landing %v, want %v: charged to the "+
				"arriving carrier", got, want)
		}
		w.edgeReads(w.pass())
		w.shipLog()
		w.edgeReads(w.pass())
		w.wantBooks(t, "after the Edge read the landing", 98, w.epochAtCore(), "the 2 charged to the arriving carrier")
	})
	t.Run("the lift", func(t *testing.T) {
		t.Parallel()
		w := newDeclRig(t, "CD-ROW7", 100)
		at := w.head()
		w.moveByHand(w.away, "the move off the seat")
		w.strokes(2)
		w.shipLog()
		want := slices.Repeat([]string{fmt.Sprintf("row 7 %s %d -1", corestationlog.VerdictWaits, w.binID)}, 2)
		if got := w.judged(at); !slices.Equal(got, want) {
			t.Errorf("Core judged the 2 drawn before the Edge read the lift %v, want %v: waiting on the seat's "+
				"next cart row", got, want)
		}
		w.edgeReads(w.pass())
		w.shipLog()
		want = slices.Repeat([]string{fmt.Sprintf("row 7 %s %d -1", corestationlog.VerdictStands, w.binID)}, 2)
		if got := w.judged(at); !slices.Equal(got, want) {
			t.Errorf("after the Edge read the lift Core judged the 2 %v, want %v: the move's retire word "+
				"settled them on the carrier", got, want)
		}
		if core, _ := w.coreBin(); core != 98 {
			t.Errorf("Core holds %d for the carrier after the lift, want 98: the 2 drawn on it before the lift", core)
		}
	})
}

// countedByAPerson is a person's count of n at Core (BinService.RecordCount),
// which declares the carrier at the station's row Core holds, and the Edge
// reading its announcement and correction: a cart Core counts from its
// declaration (Fold), as every count door leaves one.
func (w *declRig) countedByAPerson(n int) {
	w.t.Helper()
	b, err := w.core.GetBin(w.binID)
	testutil.MustNoErr(w.t, err, "read the carrier")
	_, err = w.bins.RecordCount(b, n, "cycle-counter")
	testutil.MustNoErr(w.t, err, "a person's count")
	w.edgeReads(w.pass())
	w.shipLog()
}

// epochAtCore is the carrier's generation at Core.
func (w *declRig) epochAtCore() int64 {
	w.t.Helper()
	_, _, _, e := w.books()
	return e
}
