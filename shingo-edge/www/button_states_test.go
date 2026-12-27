package www

import (
	"bufio"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/debuglog"
	"shingo/protocol/testutil"
	"shingoedge/config"
	"shingoedge/domain"
	"shingoedge/engine"
	"shingoedge/internal/askbridge"
	"shingoedge/internal/testdb"
	"shingoedge/logship"
	"shingoedge/messaging"
	"shingoedge/store"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
	"shingoedge/store/stations"
	"shingoedge/uop"
)

// button_states_test.go: the driver of the table in button_states_cells_test.go.

// buttonRow is one button's block of the table: where it is pressed and on what,
// the message its press sends Core, and what a person sees of it in each state.
type buttonRow struct {
	button string
	at     string // the node it is pressed on, whose tile the cells read
	panel  string // its words on that node's panel, "" when it is on no panel
	// The bins it is pressed among, over none at every node, and the counts the
	// station holds of them.
	bins   []protocol.NodeBinsRow
	counts map[string]int
	held   []protocol.ContainmentBin
	before func(*buttonRig) // what was pressed, and what Core said, before it

	door string // under /api/process-nodes/{node}/, or a whole path of its own
	body map[string]any
	core string                 // the message Core says yes or no to: an ask's kind, or an order message's type; "" for a button that asks nothing
	yes  any                    // the body of Core's yes, where it has one
	then []protocol.NodeBinsRow // the bins as Core's yes leaves them
	does func(*buttonRig)       // what Core does with its yes, told the station before the yes

	answering, silent, restarted, refused, refusedLate buttonCell
	// changed is left out by a button that names no bin.
	changed buttonCell
	// failed is left out by a button that asks Core nothing (inEachState).
	failed buttonCell
}

// buttonCell is what a person sees of one button in one state.
type buttonCell struct {
	offered string // the button on the panel before the tap: "", its words, or its words greyed
	answer  string // the tap's answer: its status, and its sentence as a notice or an error
	shows   string // the tile, and the containment page's row, after it
}

// buttonState is one of the states. A copy is current while Core has confirmed it since its last
// ack; a silent Core has confirmed none.
type buttonState struct {
	name    string
	current bool // Core has confirmed the station's copies
	restart bool // a second engine on the same database, which has heard nothing
	answers bool // Core answers the button's message while the tap waits
	refuses bool // Core says no to it, in the tap's wait or after it
	reload  bool // the bin's load ends between the draw and the tap
	fails   bool // Core could not read what the button's ask is about, and says so
	cell    func(*buttonRow) buttonCell
}

var buttonStates = []buttonState{
	{name: "Core answering", current: true, answers: true, cell: func(b *buttonRow) buttonCell { return b.answering }},
	{name: "Core silent", cell: func(b *buttonRow) buttonCell { return b.silent }},
	{name: "restarted with Core away", current: true, restart: true, cell: func(b *buttonRow) buttonCell { return b.restarted }},
	{name: "refused", current: true, answers: true, refuses: true, cell: func(b *buttonRow) buttonCell { return b.refused }},
	{name: "refused late", current: true, refuses: true, cell: func(b *buttonRow) buttonCell { return b.refusedLate }},
	{name: "changed since it was drawn", current: true, answers: true, reload: true, cell: func(b *buttonRow) buttonCell { return b.changed }},
	{name: "Core could not", current: true, answers: true, fails: true, cell: func(b *buttonRow) buttonCell { return b.failed }},
}

// coresNo is the sentence of every refusal Core sends in the table, but for a
// press that names a load or a hold that has ended, which is refused with
// coresChanged.
const (
	coresNo      = "Core's reason"
	coresChanged = "the bin changed since you looked"
)

// inEachState pins what a person sees of the button in the states
// (buttonStates). Each cell is a station of its own, pressed through its page's
// door and read off its page's view by the page's own code (button-states.js), so
// a cell says what the screen says and not what the engine returns.
//
// One station has every kind of place, so each button's neighbours are drawn as at
// a plant: a line that takes parts, one that makes them with a position outside it,
// a loader's window, a home, an unloader's window and a hold spot.
func (b buttonRow) inEachState(t *testing.T, run cellsRun) {
	t.Helper()
	screen := newButtonScreen(t)
	for _, s := range buttonStates {
		if s.reload && b.changed == (buttonCell{}) || s.fails && !slices.Contains(protocol.AskKinds(), b.core) {
			continue
		}
		t.Run(s.name, func(t *testing.T) {
			if run == together {
				t.Parallel()
			}
			b.pressedIn(t, screen, s)
		})
	}
}

// cellsRun is how a row's cells run: together, or one at a time for a row whose
// test no other may run beside (its serial line says why).
type cellsRun int

const (
	together cellsRun = iota
	alone
)

// pressedIn presses the button in the state s, on a station of its own, and
// compares what a person sees with the state's cell.
func (b buttonRow) pressedIn(t *testing.T, screen *buttonScreen, s buttonState) {
	t.Helper()
	r := newButtonRig(t, &b)
	r.hears(s.current)
	if b.before != nil {
		b.before(r)
	}
	if s.restart {
		r.starts()
	}
	var got buttonCell
	got.offered = r.offered(screen)
	if s.reload {
		r.reloads()
	}
	r.hearing, r.answers, r.refuses, r.fails, r.heard = s.answers || s.refuses, s.answers, s.refuses, s.fails, false
	got.answer = r.presses()
	if r.hearing {
		r.answers = true
		r.coreSays() // what no tap waited for
	}
	if want := r.hearing && b.core != ""; r.heard != want {
		t.Errorf("Core got the button's %s: %v, want %v", b.core, r.heard, want)
	}
	got.shows = r.shows(screen)
	if want := s.cell(&b); got != want {
		t.Errorf("what a person sees of %s, %s, is\n%s\nwant\n%s", b.button, s.name, got, want)
	}
}

// TestButtonStates_TheSign pins the station's sign in the three states of its
// link to Core, which every cell of the table stands under.
func TestButtonStates_TheSign(t *testing.T) {
	t.Parallel()
	screen := newButtonScreen(t)
	for _, s := range buttonStates[:3] {
		t.Run(s.name, func(t *testing.T) {
			t.Parallel()
			r := newButtonRig(t, &buttonRow{at: bsLoad})
			r.hears(s.current)
			if s.restart {
				r.starts()
			}
			if got, want := screen.reads(t, r.view(), r.nodes[bsLoad]).Sign, buttonSigns[s.name]; got != want {
				t.Errorf("the station's sign says %q, want %q", got, want)
			}
		})
	}
}

// String is the cell as the table writes it, to be read or pasted there.
func (c buttonCell) String() string {
	return fmt.Sprintf("\tbuttonCell{\n\t\toffered: %q,\n\t\tanswer:  %q,\n\t\tshows:   %q,\n\t}", c.offered, c.answer, c.shows)
}

// buttonRig is the table's station, at a Core that says what the state has it
// say: while a tap waits (After), and after it (coreSays).
type buttonRig struct {
	clock.Clock
	t        *testing.T
	b        *buttonRow
	db       *store.DB
	eng      *engine.Engine
	page     http.Handler
	line     int64 // the process
	station  int64
	nodes    map[string]int64
	styles   map[string]int64
	hearing  bool // Core takes what the station sends
	answers  bool // and the button's own message with it, or leaves that one for later
	refuses  bool // and says no to it
	fails    bool // or that it could not
	heard    bool // Core has had it
	mu       sync.Mutex
	versions map[string]int64 // Core's version of each order
}

// newButtonRig is the station with its copies held and nothing pressed. Its
// loaders' windows, its lines and its hold spot are on one screen.
func newButtonRig(t *testing.T, b *buttonRow) *buttonRig {
	t.Helper()
	r := &buttonRig{Clock: clock.Real(), t: t, b: b, db: testdb.Open(t), nodes: map[string]int64{}, styles: map[string]int64{}, versions: map[string]int64{}}
	var err error
	r.line, err = r.db.CreateProcess("SYN-LINE", "", "", "", false)
	testutil.MustNoErr(t, err, "the process")
	r.station, err = r.db.CreateOperatorStation(stations.Input{ProcessID: r.line, Code: "SYN-ST", Name: "SYN-ST", Sequence: 1, Enabled: true})
	testutil.MustNoErr(t, err, "the station")
	for i, name := range bsNodes {
		at := &r.station
		if name == bsOutside {
			at = nil
		}
		r.nodes[name], err = r.db.CreateProcessNode(processes.NodeInput{ProcessID: r.line, OperatorStationID: at, CoreNodeName: name,
			Code: name, Name: name, Sequence: i + 1, Enabled: true})
		testutil.MustNoErr(t, err, name)
		_, err = r.db.EnsureProcessNodeRuntime(r.nodes[name])
		testutil.MustNoErr(t, err, name+"'s runtime")
	}
	for _, claim := range bsClaims {
		if r.styles[claim.style] == 0 {
			r.styles[claim.style], err = r.db.CreateStyle(claim.style, "", r.line)
			testutil.MustNoErr(t, err, claim.style)
		}
		claim.StyleID = r.styles[claim.style]
		_, err = r.db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, claim.NodeClaimInput)
		testutil.MustNoErr(t, err, claim.style+" at "+claim.CoreNodeName)
	}
	running := r.styles[bsRunning]
	testutil.MustNoErr(t, r.db.SetActiveStyle(r.line, &running), "the running style")
	r.starts()
	return r
}

// starts runs the station on its database, stopping the engine that ran on it. A
// new engine has heard nothing from Core but what the database holds.
func (r *buttonRig) starts() {
	r.t.Helper()
	if r.eng != nil {
		r.eng.Stop()
	}
	cfg := config.Defaults()
	cfg.StationUID, cfg.WarLink.Enabled = "syn.edge", false
	r.eng = engine.New(engine.Config{AppConfig: cfg, DB: r.db, LogFunc: r.t.Logf, AskClock: r})
	r.eng.SetInventoryDeltaSink(uop.New(r.db, "syn.edge", r.db, r.db))
	r.eng.SetStationLogShipper(logship.New(r.db.DB, func([]byte) error { return nil }, "syn.edge"))
	r.eng.Start()
	r.t.Cleanup(r.eng.Stop)
	dbg, err := debuglog.New(64, nil)
	testutil.MustNoErr(r.t, err, "debug log")
	_, page, stop := NewRouter(r.eng, dbg, nil)
	r.t.Cleanup(stop)
	r.page = page
}

// hears gives the station Core's copies, then an ack that confirms them, or one
// that confirms none, as when Core has said nothing since.
func (r *buttonRig) hears(current bool) {
	r.t.Helper()
	list := protocol.NodeListResponse{Nodes: bsCoreNodes, Loaders: bsLoaders, PayloadBinTypes: bsRides, PlantWide: true}
	var err error
	list.Digest, err = protocol.NodesDigest(list.Nodes, list.Loaders, list.PayloadBinTypes, nil, true)
	testutil.MustNoErr(r.t, err, "the node list's digest")
	r.eng.ApplyNodeList(&list)
	catalog := protocol.CatalogPayloadsResponse{Payloads: bsCatalog}
	catalog.Digest, err = protocol.CatalogDigest(catalog.Payloads)
	testutil.MustNoErr(r.t, err, "the catalog's digest")
	r.eng.ApplyCatalog(&catalog)
	contained := protocol.ContainmentSnapshot{Flags: []protocol.PayloadContainmentRow{}, HeldBins: []protocol.HeldBinRow{},
		Destinations: []protocol.ContainmentDestination{{Node: bsHold, Children: []string{bsHold + "." + bsSpot}, Bins: r.b.held}}}
	for _, h := range r.b.held {
		contained.HeldBins = append(contained.HeldBins, protocol.HeldBinRow{BinID: h.BinID, Label: h.Label, PayloadCode: h.PayloadCode,
			NodeName: h.Node, HoldBy: "SYN-OPERATOR", HoldAt: h.HoldAt, Epoch: h.Epoch})
	}
	contained.Digest, err = protocol.ContainmentDigest(contained)
	testutil.MustNoErr(r.t, err, "the containment copy's digest")
	testutil.MustNoErr(r.t, r.eng.ApplyContainmentSnapshot(contained), "the containment copy")
	for node, count := range r.b.counts {
		i := slices.IndexFunc(r.b.bins, func(b protocol.NodeBinsRow) bool { return b.Node == node })
		if i < 0 {
			r.t.Fatalf("a count at %s, where the row has no bin", node)
		}
		bin := r.b.bins[i]
		r.eng.HandleBinLanded(protocol.BinLanded{BinID: bin.BinID, CoreNodeName: node, Count: count, Epoch: bin.Epoch,
			PlacedSeq: 1, PayloadCode: bin.PayloadCode, PayloadKnown: true})
	}
	r.hearsBins(current)
}

// reloads is the button's bin emptied and loaded again elsewhere, and the station
// told: the bin that was drawn, on its next load, and on a later hold where it is
// held.
func (r *buttonRig) reloads() {
	r.t.Helper()
	r.b.bins, r.b.held = slices.Clone(r.b.bins), slices.Clone(r.b.held)
	pressed := func(bin int64) bool { return fmt.Sprint(bin) == fmt.Sprint(r.b.body["bin_id"]) }
	for i := range r.b.bins {
		if pressed(r.b.bins[i].BinID) {
			r.b.bins[i].Epoch++
		}
	}
	for i := range r.b.held {
		if h := &r.b.held[i]; pressed(h.BinID) {
			later := h.HoldAt.Add(time.Hour)
			h.Epoch, h.HoldAt = h.Epoch+1, &later
		}
	}
	r.hears(true)
}

// ended is whether a message names a load of the button's bin that has ended, or a
// hold on it that has.
func (r *buttonRig) ended(m coreMail) bool {
	var named struct {
		BinID  int64      `json:"bin_id"`
		Epoch  int64      `json:"epoch"`
		HoldAt *time.Time `json:"hold_at"`
	}
	if err := json.Unmarshal(m.body, &named); err != nil {
		r.t.Errorf("the bin a message names: %v", err)
	}
	load := slices.ContainsFunc(r.b.bins, func(b protocol.NodeBinsRow) bool { return b.BinID == named.BinID && b.Epoch == named.Epoch })
	hold := named.HoldAt == nil || slices.ContainsFunc(r.b.held, func(h protocol.ContainmentBin) bool {
		return h.BinID == named.BinID && h.HoldAt.Equal(*named.HoldAt)
	})
	return named.Epoch != 0 && !(load && hold)
}

// hearsBins is the bins copy, for the list of nodes the station watches, and the
// ack behind it. A started engine may rebuild that list between the two, and a
// copy for a list that moved is not current: it is sent again until it is.
func (r *buttonRig) hearsBins(current bool) {
	r.t.Helper()
	why := ""
	for range 50 {
		snap := protocol.NodeBinsSnapshot{Groups: []protocol.NodeBinsGroup{}}
		watched := r.eng.StationService().WatchedBinNodes()
		var err error
		snap.ListDigest, err = protocol.BinWatchDigest(watched)
		testutil.MustNoErr(r.t, err, "the watch list's digest")
		for _, node := range watched {
			row := protocol.NodeBinsRow{Node: node, State: protocol.BinsStateEmpty}
			for _, bin := range r.b.bins {
				if bin.Node == node {
					row = bin
					row.State, row.Occupied = protocol.BinsStateOccupied, true
				}
			}
			snap.Rows = append(snap.Rows, row)
		}
		snap.Digest, err = protocol.NodeBinsDigest(snap)
		testutil.MustNoErr(r.t, err, "the bins copy's digest")
		testutil.MustNoErr(r.t, r.eng.ApplyNodeBinsSnapshot(snap), "the bins copy")
		confirms := map[string]string{}
		if current {
			confirms = r.eng.FeedDigests()
		}
		r.eng.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: confirms, Asks: protocol.AskKinds(), Acts: lbcActs, KeepPresses: true})
		var ok bool
		if ok, why = r.eng.BinsActable(); ok == current {
			return
		}
	}
	r.t.Fatalf("the bins copy does not become current=%v: %s", current, why)
}

// After is a tap's wait for Core: over at once, with Core's word before it when
// Core is there. In a late refusal that is its word on every message but the
// button's own.
func (r *buttonRig) After(time.Duration) <-chan time.Time {
	if r.hearing {
		r.coreSays()
	}
	over := make(chan time.Time, 1)
	over <- time.Time{}
	return over
}

// coreSays takes the presses that wait in the station's log and what is on its outbox,
// and says yes to all of it, and no to the button's own message where the state is a
// refusal, until nothing is left that it answers.
func (r *buttonRig) coreSays() {
	for {
		var took []coreMail
		r.mu.Lock()
		acts, err := stationlog.ReadActs(r.db.DB)
		for _, act := range acts {
			mail := coreMail{reply: &protocol.Envelope{Type: protocol.TypeData, CorID: act.Act}, kind: act.Kind,
				ask: &protocol.EdgeAsk{Kind: act.Kind, Body: act.Ask}, act: &act, body: act.Ask, own: act.Kind == r.b.core}
			if act.Answer != nil || (mail.own && !r.answers) {
				continue
			}
			r.heard = r.heard || mail.own
			took = append(took, mail)
		}
		rows, unread := r.db.ListPendingOutbox(100)
		err = cmp.Or(err, unread)
		for _, row := range rows {
			mail := r.reads(row.Payload)
			if mail.own && !r.answers {
				continue
			}
			err = cmp.Or(err, r.db.AckOutbox(row.ID))
			r.heard = r.heard || mail.own
			took = append(took, mail)
		}
		r.mu.Unlock()
		if err != nil {
			r.t.Errorf("Core reads the outbox: %v", err)
		}
		if err != nil || len(took) == 0 {
			return
		}
		for _, mail := range took {
			if mail.ask != nil {
				r.coreAnswers(mail)
			} else if mail.order != "" {
				r.coreAnswersOrder(mail)
			}
		}
	}
}

// coreMail is one message as Core reads it: an ask, a press of the station's log (act)
// as the ask that says the same, or an order's, and whether it is the one the row's
// button sends.
type coreMail struct {
	reply *protocol.Envelope
	kind  string
	ask   *protocol.EdgeAsk
	act   *stationlog.Act
	order string
	body  json.RawMessage // the ask's or the order's
	own   bool
}

func (r *buttonRig) reads(raw []byte) coreMail {
	var env protocol.Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		r.t.Errorf("an envelope Core cannot read: %v", err)
	}
	m := coreMail{reply: &protocol.Envelope{Type: protocol.TypeData, CorID: env.ID}, kind: env.Type, body: env.Payload}
	if env.Type == protocol.TypeData {
		var data protocol.Data
		var ask protocol.EdgeAsk
		if json.Unmarshal(env.Payload, &data) == nil && data.Subject == protocol.SubjectEdgeAsk && json.Unmarshal(data.Body, &ask) == nil {
			m.ask, m.kind, m.body = &ask, ask.Kind, ask.Body
		}
	} else {
		var order struct {
			UUID string `json:"order_uuid"`
		}
		if json.Unmarshal(env.Payload, &order) == nil {
			m.order = order.UUID
		}
	}
	m.own = m.kind == r.b.core
	return m
}

// coreAnswers is Core's answer to an ask: its no, or its yes with the button's
// body, the order it made and the bins as it leaves them. A question a button
// asks on its way (a release's points, a changeover's look) is answered so that
// it goes on.
func (r *buttonRig) coreAnswers(m coreMail) {
	a := &protocol.EdgeAnswer{Kind: m.kind, Status: protocol.AnswerOK, Body: json.RawMessage(`{}`)}
	switch {
	case m.own && r.refuses:
		a = &protocol.EdgeAnswer{Kind: m.kind, Status: protocol.AnswerRefused, Sentence: coresNo}
	case m.own && r.fails:
		a = &protocol.EdgeAnswer{Kind: m.kind, Status: protocol.AnswerFailed, Sentence: r.couldNot(m.kind)}
	case m.own && r.b.changed != (buttonCell{}) && r.ended(m):
		a = &protocol.EdgeAnswer{Kind: m.kind, Status: protocol.AnswerRefused, Sentence: coresChanged}
	case m.own:
		if r.b.does != nil {
			r.b.does(r)
		}
		if r.b.yes != nil {
			a.Body = r.body(r.b.yes)
		}
		for _, row := range r.b.then {
			row.State, row.Occupied = protocol.BinsStateOccupied, true
			a.Rows = append(a.Rows, row)
		}
	case m.kind == protocol.AskReleasePoints:
		var asked protocol.ReleasePointsRequest
		points := protocol.ReleasePointsResponse{}
		if err := json.Unmarshal(m.ask.Body, &asked); err != nil {
			r.t.Errorf("the release points asked for: %v", err)
		}
		for _, uuid := range asked.OrderUUIDs {
			points.Points = append(points.Points, protocol.ReleasePoint{OrderUUID: uuid, Found: true})
		}
		a.Body = r.body(points)
	}
	if m.act != nil {
		askbridge.OfAct(a, m.act.Act, m.act.Ref.Era, m.act.Ref.ID)
	}
	r.eng.HandleEdgeAnswer(m.reply, a)
}

// couldNot is what Core's door for the ask kind says where its first read fails,
// as shared/testdata/door-faults.json has it: Core's doors are held to the same.
func (r *buttonRig) couldNot(kind string) string {
	const file = "shared/testdata/door-faults.json"
	raw, err := os.ReadFile(filepath.Join("..", "..", filepath.FromSlash(file)))
	says := map[string]string{}
	if err = cmp.Or(err, json.Unmarshal(raw, &says)); err != nil || says[kind] == "" {
		r.t.Errorf("%s has no sentence for %s: %v", file, kind, err)
	}
	return strings.ReplaceAll(says[kind], "{node}", r.b.at)
}

// body is what Core puts in an answer, encoded.
func (r *buttonRig) body(of any) json.RawMessage {
	raw, err := json.Marshal(of)
	if err != nil {
		r.t.Errorf("the body of Core's answer: %v", err)
	}
	return raw
}

// coreAnswersOrder is Core's word on an order's message, by the handlers its
// reply arrives at.
func (r *buttonRig) coreAnswersOrder(m coreMail) {
	core := messaging.NewEdgeHandler(r.eng.OrderManager())
	core.ApplyRows = r.eng.ApplyNodeBinsRows
	switch {
	case m.own && r.refuses:
		code := map[string]string{protocol.TypeOrderRelease: "invalid_state", protocol.TypeOrderCancel: protocol.CancelRefusedSetDown}[m.kind]
		core.HandleOrderError(m.reply, &protocol.OrderError{OrderUUID: m.order, ErrorCode: cmp.Or(code, "refused"), Detail: coresNo})
	case m.own && r.b.changed != (buttonCell{}) && r.ended(m):
		core.HandleOrderError(m.reply, &protocol.OrderError{OrderUUID: m.order, ErrorCode: "refused", Detail: coresChanged})
	case m.kind == protocol.TypeOrderRequest || m.kind == protocol.TypeComplexOrderRequest:
		core.HandleOrderAck(m.reply, &protocol.OrderAck{OrderUUID: m.order, ShingoOrderID: 1})
		r.coreMoves(m.order, protocol.StatusQueued)
	case m.kind == protocol.TypeOrderRelease:
		r.coreMoves(m.order, protocol.StatusInTransit)
	case m.kind == protocol.TypeOrderCancel:
		r.coreMoves(m.order, protocol.StatusCancelled)
	}
}

// coreEnds is Core cancelling every order it has of the station's.
func (r *buttonRig) coreEnds() {
	live, err := r.db.ListActiveOrders()
	if err != nil {
		r.t.Errorf("the orders Core cancels: %v", err)
	}
	for _, o := range live {
		r.coreMoves(o.UUID, protocol.StatusCancelled)
	}
}

// coreMoves is Core's next word on an order: its status.
func (r *buttonRig) coreMoves(uuid string, status protocol.Status) {
	r.mu.Lock()
	r.versions[uuid]++
	version := r.versions[uuid]
	r.mu.Unlock()
	messaging.NewEdgeHandler(r.eng.OrderManager()).HandleOrderUpdate(&protocol.Envelope{},
		&protocol.OrderUpdate{OrderUUID: uuid, Status: string(status), Version: version})
}

// tapped is an earlier button's press at node, for a row's before: Core has it,
// or with core false has not heard of it yet.
func (r *buttonRig) tapped(node, door string, body map[string]any, core bool) {
	r.t.Helper()
	r.hearing, r.answers = core, core
	code, said := r.posts(r.url(node, door), body)
	if code != http.StatusOK {
		r.t.Fatalf("%s at %s is answered %d %v, before the button of the row", door, node, code, said)
	}
	if core {
		r.coreSays()
	}
	r.hearing, r.answers = false, false
}

// takesOne is Core taking the first order on the outbox, and no other.
func (r *buttonRig) takesOne() {
	r.t.Helper()
	rows, err := r.db.ListPendingOutbox(100)
	testutil.MustNoErr(r.t, err, "the outbox")
	for _, row := range rows {
		if m := r.reads(row.Payload); m.order != "" {
			testutil.MustNoErr(r.t, r.db.AckOutbox(row.ID), "the order leaves the station")
			r.coreAnswersOrder(m)
			return
		}
	}
	r.t.Fatal("no order is on the outbox")
}

// robotsWait is every order of the station with its robot at the station's wait.
func (r *buttonRig) robotsWait() {
	r.t.Helper()
	live, err := r.db.ListActiveOrders()
	testutil.MustNoErr(r.t, err, "the orders")
	first := 0
	for _, o := range live {
		r.coreMoves(o.UUID, protocol.StatusStaged)
		messaging.NewEdgeHandler(r.eng.OrderManager()).HandleOrderStaged(&protocol.Envelope{},
			&protocol.OrderStaged{OrderUUID: o.UUID, StationWait: &first, WaitKind: protocol.WaitKindStation})
	}
}

// robotsBring is every order of the station delivered.
func (r *buttonRig) robotsBring() {
	r.t.Helper()
	live, err := r.db.ListActiveOrders()
	testutil.MustNoErr(r.t, err, "the orders")
	for _, o := range live {
		r.coreMoves(o.UUID, protocol.StatusDelivered)
	}
}

// url is a door's path: its own, or the node's.
func (r *buttonRig) url(node, door string) string {
	if !strings.HasPrefix(door, "/api/") {
		door = "/api/process-nodes/{node}/" + door
	}
	return strings.NewReplacer("{node}", itoa(r.nodes[node]), "{process}", itoa(r.line)).Replace(door)
}

// posts sends the page's POST, and returns the answer. A style is named, and sent
// by its id.
func (r *buttonRig) posts(url string, body map[string]any) (int, map[string]any) {
	r.t.Helper()
	sent := maps.Clone(body)
	if to, ok := sent["to_style_id"].(string); ok {
		sent["to_style_id"] = r.styles[to]
	}
	raw, err := json.Marshal(sent)
	testutil.MustNoErr(r.t, err, "the body")
	rec := httptest.NewRecorder()
	r.page.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, url, strings.NewReader(string(raw))))
	said := map[string]any{}
	testutil.MustNoErr(r.t, json.Unmarshal(rec.Body.Bytes(), &said), "the answer "+rec.Body.String())
	return rec.Code, said
}

// clockTime is a time of day in a sentence.
var clockTime = regexp.MustCompile(`\b\d\d:\d\d\b`)

// presses taps the button and says the answer as the page does: its status, the
// notice or the error, and the note a yes brings.
func (r *buttonRig) presses() string {
	r.t.Helper()
	code, said := r.posts(r.url(r.b.at, r.b.door), r.b.body)
	words := []string{itoa(int64(code))}
	if notice, _ := said["notice"].(bool); notice { // a refusal the page shows as a notice
		said["notice"] = said["error"]
		delete(said, "error")
	}
	for _, key := range []string{"notice", "error", "message", "warn", "created", "refusals"} {
		if v := said[key]; v != nil {
			words = append(words, fmt.Sprintf("%s: %v", key, v))
		}
	}
	return clockTime.ReplaceAllString(strings.Join(words, " "), "HH:MM")
}

// view is the station's page data at a poll that is not the first since a process
// node was written: the lists of its nodes are read again before it.
func (r *buttonRig) view() json.RawMessage {
	r.t.Helper()
	r.eng.StationService().BinNodes(r.station)
	return r.gets("/api/operator-stations/" + itoa(r.station) + "/view")
}

func (r *buttonRig) gets(url string) json.RawMessage {
	r.t.Helper()
	rec := httptest.NewRecorder()
	r.page.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, url, nil))
	if rec.Code != http.StatusOK {
		r.t.Fatalf("GET %s: %d %s", url, rec.Code, rec.Body)
	}
	return rec.Body.Bytes()
}

// offered is the button as its node's panel has it, "" where it has none.
func (r *buttonRig) offered(screen *buttonScreen) string {
	r.t.Helper()
	if r.b.panel == "" {
		return ""
	}
	for _, o := range screen.reads(r.t, r.view(), r.nodes[r.b.at]).Offers {
		if o == r.b.panel || strings.HasPrefix(o, r.b.panel+" (grey") {
			return o
		}
	}
	return ""
}

// shows is the tile of the button's node with what a tap on it now opens, and
// after it the containment page's rows that say something of a press.
func (r *buttonRig) shows(screen *buttonScreen) string {
	r.t.Helper()
	tile := screen.reads(r.t, r.view(), r.nodes[r.b.at])
	words := []string{tile.Says}
	if len(tile.Offers) > 0 {
		words = append(words, "offers "+strings.Join(tile.Offers, ", "))
	}
	type said struct {
		Button, Label string
		Press         *domain.TilePress
	}
	var page struct {
		Notice   string
		Sections []struct{ Bins []said }
		HeldBins []said `json:"held_bins"`
		Moves    []said
	}
	testutil.MustNoErr(r.t, json.Unmarshal(r.gets("/api/containment/state"), &page), "the containment page")
	rows := func(what string, of []said) {
		for _, s := range of {
			if s.Press != nil {
				words = append(words, fmt.Sprintf("containment page, %s %s: %s", what, s.Label, s.Press.Text))
			}
		}
	}
	for _, section := range page.Sections {
		rows("the spot's", section.Bins)
	}
	rows("the held list's", page.HeldBins)
	rows("moves", page.Moves)
	return clockTime.ReplaceAllString(strings.Join(words, " | "), "HH:MM")
}

// buttonScreen is the station's page code, in one node process that reads a view
// at a time (button-states.js).
type buttonScreen struct {
	mu  sync.Mutex
	in  io.Writer
	out *bufio.Reader
}

// screenReads is what the page draws at one node of a view.
type screenReads struct {
	Sign, Says string
	Offers     []string
}

func newButtonScreen(t *testing.T) *buttonScreen {
	t.Helper()
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("node not on PATH; a cell says what the page draws, and the page's code runs in node")
	}
	run := exec.Command(nodePath, filepath.Join("testdata", "static", "operator-station", "button-states.js"))
	var said strings.Builder
	run.Stderr = &said
	in, err := run.StdinPipe()
	testutil.MustNoErr(t, err, "the page's input")
	out, err := run.StdoutPipe()
	testutil.MustNoErr(t, err, "the page's output")
	testutil.MustNoErr(t, run.Start(), "the page's code")
	t.Cleanup(func() {
		_ = in.Close()
		if err := run.Wait(); err != nil {
			t.Errorf("button-states.js: %v\n%s", err, said.String())
		}
	})
	return &buttonScreen{in: in, out: bufio.NewReader(out)}
}

// reads is one view as the page draws it at node.
func (s *buttonScreen) reads(t *testing.T, view json.RawMessage, node int64) (got screenReads) {
	t.Helper()
	line, err := json.Marshal(map[string]any{"view": view, "node": node})
	testutil.MustNoErr(t, err, "the view")
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err = s.in.Write(append(line, '\n'))
	testutil.MustNoErr(t, err, "hand the page a view")
	answer, err := s.out.ReadBytes('\n')
	testutil.MustNoErr(t, err, "the page's words")
	testutil.MustNoErr(t, json.Unmarshal(answer, &got), "the page's words")
	return got
}
