package www

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/debuglog"
	"shingo/protocol/testutil"
	"shingoedge/config"
	"shingoedge/engine"
	"shingoedge/internal/testdb"
	"shingoedge/store"
	"shingoedge/store/processes"
)

const (
	lbcWindow = "SYN-WIN-1"
	lbcPart   = "SYN-A"
)

// lbcBin is a full bin of the part as Core's bins feed sends it, and lbcLoader a
// produce loader with the window, which sends its bins on.
var (
	lbcBin = protocol.NodeBinsRow{Node: lbcWindow, State: protocol.BinsStateOccupied, Occupied: true, BinID: 77, BinLabel: "SYN-BIN",
		PayloadCode: lbcPart, ManifestConfirmed: true, Epoch: 5, Stocked: true, UOPCapacity: 40}
	lbcLoader = protocol.LoaderInfo{Name: "LBC", LoaderKey: "loader:1", Role: "produce", Layout: "shared_window", Replenishment: "operator",
		InboundSource: "SYN-EMPTIES", OutboundDest: "SYN-MARKET", Positions: []protocol.LoaderPosition{{CoreNodeName: lbcWindow}},
		Payloads: []protocol.LoaderPayloadInfo{{PayloadCode: lbcPart}, {PayloadCode: "SYN-B"}}}
)

// noWait is an ask clock on which every tap's wait for Core has run out.
type noWait struct{ clock.Clock }

func (noWait) After(time.Duration) <-chan time.Time {
	ch := make(chan time.Time, 1)
	ch <- time.Time{}
	return ch
}

// lbcRig is a station with one loader's window, posted to as its page posts,
// at a Core that keeps presses and answers when the test does.
type lbcRig struct {
	t      *testing.T
	db     *store.DB
	eng    *engine.Engine
	page   http.Handler
	node   int64
	loader protocol.LoaderInfo
	bin    protocol.NodeBinsRow
}

func newLbcRig(t *testing.T, loader protocol.LoaderInfo, bin protocol.NodeBinsRow) *lbcRig {
	t.Helper()
	r := &lbcRig{t: t, db: testdb.Open(t), loader: loader, bin: bin}
	proc, err := r.db.CreateProcess("LBC", "", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	r.node, err = r.db.CreateProcessNode(processes.NodeInput{ProcessID: proc, CoreNodeName: lbcWindow, Code: lbcWindow,
		Name: lbcWindow, Sequence: 1, Enabled: true})
	testutil.MustNoErr(t, err, "create the window")
	r.starts()
	return r
}

// starts runs the station on its database and has it hear Core: its loader, the
// part and the bin at the window, as Core last sent them.
func (r *lbcRig) starts() {
	r.t.Helper()
	if r.eng != nil {
		r.eng.Stop()
	}
	cfg := config.Defaults()
	cfg.StationUID = "lbc.edge"
	cfg.WarLink.Enabled = false
	r.eng = engine.New(engine.Config{AppConfig: cfg, DB: r.db, LogFunc: r.t.Logf, AskClock: noWait{clock.Real()}})
	r.eng.Start()
	r.t.Cleanup(r.eng.Stop)
	testutil.MustNoErr(r.t, r.eng.SetCoreLoaders([]protocol.LoaderInfo{r.loader}), "Core's loaders")
	testutil.MustNoErr(r.t, r.eng.HandlePayloadCatalog([]protocol.CatalogPayloadInfo{{ID: 1, Name: lbcPart, Code: lbcPart, UOPCapacity: 40,
		Manifest: []protocol.ManifestItem{{PartNumber: "SYN-P", PartsPerCycle: 1}}}}), "Core's catalog")
	r.hearsBins()
	r.eng.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{}, Asks: protocol.AskKinds(), KeepPresses: true})
	dbg, err := debuglog.New(64, nil)
	testutil.MustNoErr(r.t, err, "debug log")
	_, page, stop := NewRouter(r.eng, dbg, nil)
	r.t.Cleanup(stop)
	r.page = page
}

// hearsBins gives the station the bin at the window, as Core's bins feed does.
func (r *lbcRig) hearsBins() {
	r.t.Helper()
	snap := protocol.NodeBinsSnapshot{Rows: []protocol.NodeBinsRow{r.bin}, Groups: []protocol.NodeBinsGroup{}}
	var err error
	snap.Digest, err = protocol.NodeBinsDigest(snap)
	testutil.MustNoErr(r.t, err, "the bins copy's digest")
	testutil.MustNoErr(r.t, r.eng.ApplyNodeBinsSnapshot(snap), "Core's bins copy")
}

// posts sends the page's POST to one of the window's doors.
func (r *lbcRig) posts(door string, body map[string]any) (int, map[string]any) {
	r.t.Helper()
	raw, err := json.Marshal(body)
	testutil.MustNoErr(r.t, err, "the body")
	rec := httptest.NewRecorder()
	r.page.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/process-nodes/"+itoa(r.node)+"/"+door,
		strings.NewReader(string(raw))))
	var said map[string]any
	testutil.MustNoErr(r.t, json.Unmarshal(rec.Body.Bytes(), &said), "the page's answer")
	return rec.Code, said
}

// out is the one press on the station's outbox.
func (r *lbcRig) out() (row int64, env protocol.Envelope, ask protocol.EdgeAsk) {
	r.t.Helper()
	rows, err := r.db.ListOutboxByType(protocol.OutboxPress)
	testutil.MustNoErr(r.t, err, "the outbox")
	if len(rows) != 1 {
		r.t.Fatalf("%d presses on the outbox, want one", len(rows))
	}
	var data protocol.Data
	testutil.MustNoErr(r.t, json.Unmarshal(rows[0].Payload, &env), "the press's envelope")
	testutil.MustNoErr(r.t, json.Unmarshal(env.Payload, &data), "the press's data")
	testutil.MustNoErr(r.t, json.Unmarshal(data.Body, &ask), "the press")
	return rows[0].ID, env, ask
}

// TestLoadBin_BehindAClearThatWaits: a person empties the bin and presses CLEAR,
// or the button that empties a held partial; Core has not answered, so the
// station still holds the bin as loaded, and the page posts a LOAD. The refusal
// says that press waits and that LOAD comes after it, whether it has left the
// station or not and after a restart, and never asks for the CLEAR again or for
// a PUSH, which would take an unsent CLEAR's place and send the empty bin out as
// loaded. Before the press, once Core has answered it, and at another bin that
// stands there since, the refusal is the window's own; the windows share those
// three endings out. No LOAD goes to Core.
func TestLoadBin_BehindAClearThatWaits(t *testing.T) {
	t.Parallel()
	window, full := lbcLoader, lbcBin
	partial, none := full, full
	partial.Partial = true
	none.Stocked = false
	loader := func(edit func(*protocol.LoaderInfo)) protocol.LoaderInfo {
		l := window
		edit(&l)
		return l
	}
	home := loader(func(l *protocol.LoaderInfo) {
		l.Layout, l.OutboundDest = "dedicated_positions", ""
		l.Positions = []protocol.LoaderPosition{{CoreNodeName: lbcWindow, PayloadCode: lbcPart}}
	})
	refused := &protocol.EdgeAnswer{Status: protocol.AnswerRefused, Sentence: "the bin changed"}
	done := &protocol.EdgeAnswer{Status: protocol.AnswerOK, Body: json.RawMessage(`{"bin_id":77,"delta_epoch":6}`)}
	var another *protocol.EdgeAnswer // no answer, and another bin at the window
	for _, tc := range []struct {
		name   string
		loader protocol.LoaderInfo
		bin    protocol.NodeBinsRow
		unload bool
		button string
		load   string // the part of the LOAD
		then   *protocol.EdgeAnswer
		today  string
	}{
		{"a labelled bin at 0", window, none, false, "CLEAR", lbcPart, refused,
			"bin at node SYN-WIN-1 is labelled SYN-A but holds 0 — confirm it is empty, CLEAR it, then load"},
		{"a loaded bin", window, full, false, "CLEAR", lbcPart, another,
			"bin at node SYN-WIN-1 already loaded with SYN-A — wait for its trip out, or PUSH it if it has none"},
		{"a partial, and another part", window, partial, false, "CLEAR", "SYN-B", done,
			"bin at node SYN-WIN-1 already loaded with SYN-A — wait for its trip out, or PUSH it if it has none"},
		{"a window with no outbound", loader(func(l *protocol.LoaderInfo) { l.OutboundDest = "" }), full, false, "CLEAR", lbcPart, refused,
			"bin at node SYN-WIN-1 already loaded with SYN-A — " + protocol.NoTripNoOutbound.Say(lbcWindow)},
		{"an unloader's window", loader(func(l *protocol.LoaderInfo) { l.Role = "consume" }), full, false, "CLEAR", lbcPart, done,
			"bin at node SYN-WIN-1 already loaded with SYN-A — " + protocol.NoTripFull.Say(lbcWindow)},
		{"a stage 2's partial", loader(func(l *protocol.LoaderInfo) { l.Role, l.TakesBare = "consume", true }), partial, true,
			"PARTIAL OFF · EMPTY ON", lbcPart, refused,
			"bin at node SYN-WIN-1 already loaded with SYN-A — wait for its trip out, or PUSH it if it has none"},
		{"a home's full bin", home, full, false, "CLEAR", lbcPart, done, "SYN-WIN-1 already holds a full bin of SYN-A"},
		{"a home's held partial, and another part", home, partial, true, "UNLOAD", "SYN-B", another, "SYN-WIN-1 holds SYN-A, not SYN-B"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newLbcRig(t, tc.loader, tc.bin)
			refuses := func(when, want string) {
				t.Helper()
				code, said := r.posts("load-bin", map[string]any{"payload_code": tc.load, "uop_count": 40, "bin_id": r.bin.BinID, "epoch": r.bin.Epoch})
				// A notice where there is only Core to wait for, else a refusal.
				notice, _ := said["notice"].(bool)
				if code != http.StatusBadRequest || said["error"] != want || notice != (want != tc.today) {
					t.Errorf("%s, the LOAD is answered %d %q (notice %v)\nwant 400 %q", when, code, said["error"], notice, want)
				}
			}
			refuses("before any press", tc.today)

			code, said := r.posts("clear-bin", map[string]any{"unload": tc.unload, "bin_id": r.bin.BinID, "epoch": r.bin.Epoch})
			waits, _ := said["notice"].(string)
			if code != http.StatusAccepted || !strings.HasPrefix(waits, tc.button+" sent, waiting for Core since ") {
				t.Fatalf("the %s is answered %d %v, want it waiting for Core", tc.button, code, said)
			}
			want := waits + ": LOAD once Core has it"
			refuses("behind the "+tc.button, want)
			row, env, press := r.out()
			r.starts()
			refuses("after a restart", want)
			testutil.MustNoErr(t, r.db.AckOutbox(row), "the press leaves the station")
			refuses("the "+tc.button+" sent", want)

			if tc.then == another {
				r.bin.BinID = 78
				r.hearsBins()
				refuses("at another bin", tc.today)
				r.out()
				return
			}
			answer := *tc.then
			answer.Kind = press.Kind
			r.eng.HandleEdgeAnswer(&protocol.Envelope{Type: protocol.TypeData, CorID: env.ID}, &answer)
			refuses("once Core has answered it", tc.today)
			if left, err := r.db.ListOutboxByType(protocol.OutboxPress); err != nil || len(left) != 0 {
				t.Errorf("%d presses on the outbox (%v), want none: no LOAD goes to Core", len(left), err)
			}
		})
	}
}

// TestLoadBin_AReplaceBehindAClearIsTaken: the bin is a partial and the LOAD is
// of its part, so it replaces the partial whether the CLEAR reached Core or not:
// it takes the place of one that has not left the station.
func TestLoadBin_AReplaceBehindAClearIsTaken(t *testing.T) {
	t.Parallel()
	partial := lbcBin
	partial.Partial = true
	r := newLbcRig(t, lbcLoader, partial)
	r.posts("clear-bin", map[string]any{"bin_id": r.bin.BinID, "epoch": r.bin.Epoch})
	code, said := r.posts("load-bin", map[string]any{"payload_code": lbcPart, "uop_count": 40, "bin_id": r.bin.BinID, "epoch": r.bin.Epoch})
	if waits, _ := said["notice"].(string); code != http.StatusAccepted || !strings.HasPrefix(waits, "LOAD sent, waiting for Core since ") {
		t.Errorf("the LOAD is answered %d %v, want it sent and waiting", code, said)
	}
	if _, _, press := r.out(); press.Kind != protocol.AskBinLoad {
		t.Errorf("the outbox holds a %s, want the LOAD alone", press.Kind)
	}
}

// lbcDoors is what the page posts to each door that acts on a window's bin,
// less the bin and the load its tile drew.
var lbcDoors = map[string]map[string]any{
	"load-bin":     {"payload_code": lbcPart, "uop_count": 40},
	"clear-bin":    {"unload": false},
	"push-bin":     {},
	"record-count": {"actual_uop": 12, "actor": "op"},
}

// TestBinPress_NamesTheBinThePageDrew: the bin at the window changes between the
// draw and the tap. The press goes to Core as one on the bin and the load the
// person saw, which Core refuses, and not as one on the bin that stands there now.
func TestBinPress_NamesTheBinThePageDrew(t *testing.T) {
	t.Parallel()
	for door, body := range lbcDoors {
		t.Run(door, func(t *testing.T) {
			t.Parallel()
			empty := lbcBin
			empty.PayloadCode, empty.Stocked, empty.ManifestConfirmed = "", false, false
			r := newLbcRig(t, lbcLoader, empty)
			post := maps.Clone(body)
			post["bin_id"], post["epoch"] = r.bin.BinID, r.bin.Epoch
			r.bin.BinID, r.bin.Epoch = 78, 2
			r.hearsBins()

			if code, said := r.posts(door, post); code != http.StatusAccepted {
				t.Errorf("the press is answered %d %v, want it sent and waiting", code, said)
			}
			_, _, press := r.out()
			var on struct {
				BinID int64 `json:"bin_id"`
				Epoch int64 `json:"epoch"`
			}
			testutil.MustNoErr(t, json.Unmarshal(press.Body, &on), "the press's body")
			if on.BinID != 77 || on.Epoch != 5 {
				t.Errorf("%s goes to Core on bin %d, load %d; want bin 77, load 5, which the page drew", press.Kind, on.BinID, on.Epoch)
			}
		})
	}
}

// TestBinPress_FromAPageBeforeTheUpgrade: a page loaded before the station was
// upgraded names no load, and all but its PUSH no bin. It is told to refresh:
// the station never fills in the bin at the window, and sends nothing.
func TestBinPress_FromAPageBeforeTheUpgrade(t *testing.T) {
	t.Parallel()
	doors := maps.Clone(lbcDoors)
	doors["push-bin"] = map[string]any{"bin_id": lbcBin.BinID}
	doors["clear-loader-home"] = map[string]any{}
	for door, body := range doors {
		t.Run(door, func(t *testing.T) {
			t.Parallel()
			r := newLbcRig(t, lbcLoader, lbcBin)
			code, said := r.posts(door, body)
			if code != http.StatusBadRequest || said["error"] != errOldPage.Error() {
				t.Errorf("answered %d %v, want 400 %q", code, said, errOldPage)
			}
			if rows, err := r.db.ListOutboxByType(protocol.OutboxPress); err != nil || len(rows) != 0 {
				t.Errorf("%d presses on the outbox (%v), want none", len(rows), err)
			}
		})
	}
}
