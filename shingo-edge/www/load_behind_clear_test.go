package www

import (
	"encoding/json"
	"fmt"
	"html"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/debuglog"
	"shingo/protocol/testutil"
	"shingoedge/config"
	"shingoedge/engine"
	"shingoedge/internal/askbridge"
	"shingoedge/internal/testdb"
	"shingoedge/logship"
	"shingoedge/store"
	storemsg "shingoedge/store/messaging"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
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

// lbcActs are the kinds of press a Core of this build takes from a station's log.
var lbcActs = []string{protocol.AskBinLoad, protocol.AskBinClear, protocol.AskBinPush, protocol.AskBinCount,
	protocol.AskClearHome, protocol.AskQualityHold, protocol.AskLoaderRetrieve}

// noWait is an ask clock on which every tap's wait for Core has run out.
type noWait struct{ clock.Clock }

func (noWait) After(time.Duration) <-chan time.Time {
	ch := make(chan time.Time, 1)
	ch <- time.Time{}
	return ch
}

// lbcRig is a station with one loader's window, posted to as its page posts,
// at a Core that takes presses from its log and answers when the test does.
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
	r.eng.SetStationLogShipper(logship.New(r.db.DB, func([]byte) error { return nil }, "lbc.edge"))
	r.eng.Start()
	r.t.Cleanup(r.eng.Stop)
	testutil.MustNoErr(r.t, r.eng.SetCoreLoaders([]protocol.LoaderInfo{r.loader}), "Core's loaders")
	testutil.MustNoErr(r.t, r.eng.HandlePayloadCatalog([]protocol.CatalogPayloadInfo{{ID: 1, Name: lbcPart, Code: lbcPart, UOPCapacity: 40,
		Manifest: []protocol.ManifestItem{{PartNumber: "SYN-P", PartsPerCycle: 1}}}}), "Core's catalog")
	r.hearsBins()
	r.eng.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{}, Asks: protocol.AskKinds(), Acts: lbcActs, KeepPresses: true})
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

// posts sends the page's POST to one of the window's doors, or to a whole path.
func (r *lbcRig) posts(door string, body map[string]any) (int, map[string]any) {
	r.t.Helper()
	raw, err := json.Marshal(body)
	testutil.MustNoErr(r.t, err, "the body")
	rec := httptest.NewRecorder()
	if !strings.HasPrefix(door, "/api/") {
		door = "/api/process-nodes/" + itoa(r.node) + "/" + door
	}
	r.page.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, door, strings.NewReader(string(raw))))
	var said map[string]any
	testutil.MustNoErr(r.t, json.Unmarshal(rec.Body.Bytes(), &said), "the page's answer")
	return rec.Code, said
}

// waiting is the presses of the station's log that Core has not answered, in order.
func (r *lbcRig) waiting() []stationlog.Act {
	r.t.Helper()
	acts, err := stationlog.ReadActs(r.db.DB)
	testutil.MustNoErr(r.t, err, "the presses")
	return slices.DeleteFunc(acts, func(a stationlog.Act) bool { return a.Answer != nil })
}

// out is the one press that waits.
func (r *lbcRig) out() stationlog.Act {
	r.t.Helper()
	acts := r.waiting()
	if len(acts) != 1 {
		r.t.Fatalf("%d presses wait, want one", len(acts))
	}
	return acts[0]
}

// TestLoadBin_BehindAClearThatWaits: a person empties the bin and presses CLEAR,
// or the button that empties a held partial; Core has not answered, so the station's
// copy still has the bin loaded. The page posts a LOAD, which is taken and waits behind
// that press, also after a restart. Before the press, once Core has answered it with
// the bin still loaded, and at another bin that stands there since, the LOAD is refused
// in the window's own words; the windows share those three endings out.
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
	another := new(protocol.EdgeAnswer) // no answer, and another bin at the window
	for _, tc := range []struct {
		name   string
		loader protocol.LoaderInfo
		bin    protocol.NodeBinsRow
		unload bool
		button string
		load   string // the part of the LOAD that is refused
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
		for name, then := range map[string]*protocol.EdgeAnswer{"behind it": nil, "after it": tc.then} {
			t.Run(tc.name+", "+name, func(t *testing.T) {
				t.Parallel()
				r := newLbcRig(t, tc.loader, tc.bin)
				loads := func(part string) (int, map[string]any) {
					return r.posts("load-bin", map[string]any{"payload_code": part, "uop_count": 40, "bin_id": r.bin.BinID, "epoch": r.bin.Epoch})
				}
				refuses := func(when string) {
					t.Helper()
					if code, said := loads(tc.load); code != http.StatusBadRequest || said["error"] != tc.today {
						t.Errorf("%s, the LOAD is answered %d %q\nwant 400 %q", when, code, said["error"], tc.today)
					}
				}
				refuses("before any press")

				code, said := r.posts("clear-bin", map[string]any{"unload": tc.unload, "bin_id": r.bin.BinID, "epoch": r.bin.Epoch})
				if waits, _ := said["notice"].(string); code != http.StatusAccepted || !strings.HasPrefix(waits, tc.button+" sent, waiting for Core since ") {
					t.Fatalf("the %s is answered %d %v, want it waiting for Core", tc.button, code, said)
				}
				press := r.out()
				switch then {
				case nil:
					r.starts()
					code, said = loads(lbcPart)
					acts := r.waiting()
					if waits, _ := said["notice"].(string); code != http.StatusAccepted || !strings.HasPrefix(waits, "LOAD sent, waiting for Core since ") ||
						len(acts) != 2 || acts[1].Kind != protocol.AskBinLoad || acts[1].Behind != press.Act {
						t.Errorf("the LOAD behind it is answered %d %v with %d waiting, want it waiting behind the %s", code, said, len(acts), tc.button)
					}
					return
				case another:
					r.bin.BinID = 78
					r.hearsBins()
				default:
					answer := *then
					answer.Kind = press.Kind
					r.eng.HandleEdgeAnswer(&protocol.Envelope{Type: protocol.TypeData, CorID: press.Act}, askbridge.OfAct(&answer, press.Act, press.Ref.Era, press.Ref.ID))
				}
				refuses("after it")
			})
		}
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
			press := r.out()
			var on struct {
				BinID int64 `json:"bin_id"`
				Epoch int64 `json:"epoch"`
			}
			testutil.MustNoErr(t, json.Unmarshal(press.Ask, &on), "the press's body")
			if on.BinID != 77 || on.Epoch != 5 {
				t.Errorf("%s goes to Core on bin %d, load %d; want bin 77, load 5, which the page drew", press.Kind, on.BinID, on.Epoch)
			}
		})
	}
}

// TestBinPress_FromAPageBeforeTheUpgrade: a page loaded before the station was
// upgraded names no load, most of its buttons no bin, and a request nothing its
// screen drew. It is told to refresh: the station never fills in the bin at the
// window, and sends nothing.
func TestBinPress_FromAPageBeforeTheUpgrade(t *testing.T) {
	t.Parallel()
	doors := maps.Clone(lbcDoors)
	doors["push-bin"] = map[string]any{"bin_id": lbcBin.BinID}
	doors["clear-loader-home"] = map[string]any{}
	doors["quality-hold"] = map[string]any{}
	doors["send-back"] = map[string]any{}
	doors["request-empty"] = map[string]any{"payload_code": lbcPart}
	doors["request-full"] = map[string]any{"payload_code": lbcPart}
	doors["/api/containment/release"] = map[string]any{"node_name": lbcWindow, "bin_id": lbcBin.BinID, "actor": "op"}
	doors["/api/containment/unhold"] = map[string]any{"bin_id": lbcBin.BinID}
	for door, body := range doors {
		t.Run(door, func(t *testing.T) {
			t.Parallel()
			r := newLbcRig(t, lbcLoader, lbcBin)
			code, said := r.posts(door, body)
			if code != http.StatusBadRequest || said["error"] != errOldPage.Error() {
				t.Errorf("answered %d %v, want 400 %q", code, said, errOldPage)
			}
			if rows, err := r.db.ListPendingOutbox(10); err != nil || slices.ContainsFunc(rows, func(m storemsg.Message) bool {
				return m.MsgType == protocol.SubjectEdgeAsk
			}) || len(r.waiting()) != 0 {
				t.Errorf("a press waits, or is among the %d messages on the outbox (%v), want none", len(rows), err)
			}
		})
	}
}

// TestBinPress_AnOldProductionPagesClearBin: the Production page has its rows
// drawn again and keeps its script, so after an upgrade the old script stands
// behind buttons the new station drew. Its Clear Bin posts as the old one did,
// and is told to refresh; a page of this station's names the bin its row drew.
func TestBinPress_AnOldProductionPagesClearBin(t *testing.T) {
	t.Parallel()
	bin := bsBin(bsUnload, 74, "SYN-M")
	r := newButtonRig(t, &buttonRow{at: bsUnload, bins: []protocol.NodeBinsRow{bin}, counts: map[string]int{bsUnload: 12}})
	r.hears(true)
	answer := func(method, path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		r.page.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
		return rec
	}
	button := func(path string) (page, clear string) {
		rec := answer(http.MethodGet, path)
		page = rec.Body.String()
		clear, _, ok := strings.Cut(page, ">Clear Bin</button>")
		if rec.Code != http.StatusOK || !ok {
			t.Fatalf("GET %s = %d, and it draws a Clear Bin: %t", path, rec.Code, ok)
		}
		return page, clear[strings.LastIndex(clear, "<button"):]
	}
	door := "/api/process-nodes/" + itoa(r.nodes[bsUnload]) + "/clear-bin"
	posts := `hx-post="` + door + `"`
	names := fmt.Sprintf(`data-action="clearBin" data-node-id="%d" data-bin-id="%d" data-bin-epoch="%d"`, r.nodes[bsUnload], bin.BinID, bin.Epoch)

	page, drawn := button("/production?process=all")
	_, again, _ := strings.Cut(page, `hx-get="`)
	again, _, _ = strings.Cut(again, `"`)
	_, redrawn := button(html.UnescapeString(again))
	for when, b := range map[string]string{"with its page": drawn, "again, from " + again: redrawn} {
		if !strings.Contains(b, names) || strings.Contains(b, "hx-post") {
			t.Errorf("Clear Bin drawn %s is %s>, want it to carry %s and no hx-post", when, b, names)
		}
	}

	if _, old := button("/production/partial?process=all"); !strings.Contains(old, posts) || strings.Contains(old, "data-action") {
		t.Errorf("Clear Bin drawn again for an old page is %s>, want %s and no data-action, which its script does not know", old, posts)
	}
	if rec := answer(http.MethodPost, door); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), errOldPage.Error()) {
		t.Errorf("an old page's Clear Bin is answered %d %s, want 400 %q", rec.Code, rec.Body, errOldPage)
	}
}

// TestLoaderRequest_NamesWhatTheScreenDrew: an order to the window, and then its
// bin, come between the draw and the tap. The request goes to Core as one made
// where the screen drew neither, or drew the order alone, so that Core can find
// what the person did not see.
func TestLoaderRequest_NamesWhatTheScreenDrew(t *testing.T) {
	t.Parallel()
	bare := protocol.NodeBinsRow{Node: lbcWindow, State: protocol.BinsStateEmpty}
	for door, c := range map[string]struct {
		role  string
		order protocol.OrderType
	}{
		"request-empty": {"produce", protocol.OrderTypeRetrieveEmpty},
		"request-full":  {"consume", protocol.OrderTypeRetrieve},
	} {
		for name, drewOrder := range map[string]bool{"drew nothing coming": false, "drew the order": true} {
			t.Run(door+", "+name, func(t *testing.T) {
				t.Parallel()
				loader := lbcLoader
				loader.Role = c.role
				r := newLbcRig(t, loader, bare)
				comes := protocol.OrderProjection{OrderUUID: "syn-order-1", OrderType: c.order, DeliveryNode: lbcWindow,
					PayloadCode: lbcPart, Status: string(protocol.StatusInTransit), Version: 1}
				_, err := r.eng.ApplyOrderProjection(comes)
				testutil.MustNoErr(t, err, "the order Core made")
				order, err := r.db.GetOrderByUUID(comes.OrderUUID)
				testutil.MustNoErr(t, err, "the order")
				tile := map[string]any{"node_id": r.node, "node": lbcWindow, "bin_id": 0, "orders": []int64{}}
				want := protocol.LoaderSeen{Bins: map[string]int64{lbcWindow: 0}}
				if drewOrder {
					tile["orders"], want.Orders = []int64{order.ID}, []string{comes.OrderUUID}
					comes.Status, comes.Version = string(protocol.StatusConfirmed), 2
					_, err = r.eng.ApplyOrderProjection(comes)
					testutil.MustNoErr(t, err, "its bin is set down")
					r.bin = lbcBin
					r.hearsBins()
				}

				code, said := r.posts(door, map[string]any{"payload_code": lbcPart, "seen": []any{tile}})
				if code != http.StatusAccepted {
					t.Errorf("the request is answered %d %v, want it sent and waiting", code, said)
				}
				press := r.out()
				var req protocol.LoaderRetrieveRequest
				testutil.MustNoErr(t, json.Unmarshal(press.Ask, &req), "the request")
				if req.Seen == nil || !reflect.DeepEqual(*req.Seen, want) {
					t.Errorf("it tells Core the screen drew %+v, want %+v", req.Seen, want)
				}
			})
		}
	}
}
