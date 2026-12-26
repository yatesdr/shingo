//go:build shots

package www

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingo/shared/scenefixtures"
	"shingoedge/config"
	"shingoedge/domain"
	"shingoedge/engine"
	"shingoedge/internal/testdb"
	"shingoedge/orders"
	"shingoedge/store/processes"
	"shingoedge/store/stations"
)

// TestStationToastShots photographs the station's toasts on the real station
// page at the kiosk's 1280x800:
//
//	station-toast-success-1280.png  a success: green, with its ×
//	station-toast-error-1280.png    a refusal, in its words: red, with its ×
//	station-toast-three-1280.png    four raised, three up (the oldest plain one gone)
//	station-toast-exit-1280.png     a refusal with a way out: its button and ×
//	station-load-refused-1280.png   PARTIAL ON's load modal, nothing typed, refused
//
// The page, template and modules are real (scenefixtures A, Press A1); the
// harness owns the event stream (shotStream) and its part's manifest read, and
// raises each toast through the station's own modules (toastShotDriver). Run:
//
//	cd shingo-edge && TOAST_SHOTS_OUT=<dir> go test -tags shots -count=1 \
//	    -run '^TestStationToastShots$' -v ./www/
func TestStationToastShots(t *testing.T) {
	out := os.Getenv("TOAST_SHOTS_OUT")
	if out == "" {
		t.Skip("TOAST_SHOTS_OUT not set")
	}
	chrome := chromeBinary()
	if chrome == "" {
		t.Fatal("no Chrome binary: set COMPOSER_SHOTS_CHROME")
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", out, err)
	}
	db := testdb.Open(t)
	seeded := testdb.SeedPlant(t, db, scenefixtures.A(), "Press A1")
	var station int64
	for _, id := range seeded.Stations {
		if station == 0 || id < station {
			station = id
		}
	}
	if station == 0 {
		t.Fatal("the seeded plant has no station")
	}
	cfg := config.Defaults()
	cfg.StationUID = "shots.press400"
	eng := engine.New(engine.Config{AppConfig: cfg, DB: db, LogFunc: t.Logf})
	eng.SetPayloadBinTypes(nil)
	eng.Start()
	t.Cleanup(eng.Stop)
	router := shotsRouter(t, eng)

	srv := shotsServer(t, router, func(mux *http.ServeMux) {
		mux.HandleFunc("/__shots/toast-driver.js", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			fmt.Fprintf(w, toastShotDriver, r.URL.Query().Get("shot"))
		})
		refuse := func(status int, body string) http.HandlerFunc {
			return func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				_, _ = w.Write([]byte(body))
			}
		}
		mux.HandleFunc("/__shots/refuse", refuse(http.StatusConflict,
			`{"error":"No empty bin of SYN-BIN-A in storage: Core could not send one"}`))
		mux.HandleFunc("/__shots/refuse-exit", refuse(http.StatusConflict,
			`{"error":"A changeover to STYLE-B is armed on this process","exit":{"kind":"cancel_changeover","url":"/__shots/refuse","label":"Cancel changeover to STYLE-B"}}`))
		mux.HandleFunc("/__shots/pending", refuse(http.StatusAccepted,
			`{"status":"pending","pending":true,"notice":"Request sent"}`))
		// The load modal's template for the shots' part, which the view does
		// not carry: a pack of 24, as the manifest read answers it.
		mux.HandleFunc("/api/payload/SHOT-PART/manifest", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"uop_capacity":24,"items":[{"part_number":"SHOT-PART","description":"a partial cart's part"}]}`))
		})
		// The station page with the driver after its last tag: a classic
		// script, so it runs before the page's modules (which defer) and its
		// stand-in stream is the one the bus opens.
		mux.HandleFunc("/operator/station/", func(w http.ResponseWriter, r *http.Request) {
			// Asked for plain bytes, so the driver can be put into them.
			plain := r.Clone(r.Context())
			plain.Header.Del("Accept-Encoding")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, plain)
			page := rec.Body.String()
			tag := `<script src="/__shots/toast-driver.js?shot=` + r.URL.Query().Get("shot") + `"></script>`
			if !strings.Contains(page, "</body>") {
				t.Errorf("the station page has no </body> to put the driver before:\n%.400s", page)
			}
			page = strings.Replace(page, "</body>", tag+"</body>", 1)
			for k, v := range rec.Header() {
				if k != "Content-Length" && k != "Etag" {
					w.Header()[k] = v
				}
			}
			w.WriteHeader(rec.Code)
			_, _ = w.Write([]byte(page))
		})
	})

	for _, s := range []struct{ shot, file, want string }{
		{"success", "station-toast-success-1280.png", "Bin loaded"},
		{"error", "station-toast-error-1280.png", "No empty bin of SYN-BIN-A"},
		{"three", "station-toast-three-1280.png", stationLoadRefusal},
		{"exit", "station-toast-exit-1280.png", "Cancel changeover to STYLE-B"},
		{"load-refused", "station-load-refused-1280.png", stationLoadRefusal},
	} {
		u := fmt.Sprintf("%s/operator/station/%d?shot=%s", srv.URL, station, s.shot)
		target := filepath.Join(out, s.file)
		_ = os.Remove(target)
		shotChrome(t, chrome, out, u, "--screenshot="+target)
		info, err := os.Stat(target)
		if err != nil || info.Size() < 10_000 {
			t.Fatalf("%s missing or blank: %v", target, err)
		}
		dom := shotChrome(t, chrome, out, u, "--dump-dom")
		if !strings.Contains(dom, `data-shot-done="`+s.shot+`"`) {
			t.Errorf("%s: the driver did not finish (no data-shot-done)", s.shot)
		}
		if !strings.Contains(dom, s.want) {
			t.Errorf("%s: the glass does not say %q", s.shot, s.want)
		}
		t.Logf("wrote %s (%d bytes); toasts up: %s", target, info.Size(), toastsUp(dom))
	}
}

// TestStationTileCancelShots photographs, at the kiosk's 1280x800, the tile of
// a position whose inbound order has this station's cancel out and unanswered:
// its status should read "Cancel sent" (tileView in operator-tile.js).
// The page is TestStationToastShots's, stream included. The first position
// gets an order on its way at a Core version and AskCancel asks Core to cancel
// it; no Core answers, so the cancel stays sent.
//
//	edge-tile-cancel-sent-after-1280.png
//
// Run:
//
//	cd shingo-edge && TOAST_SHOTS_OUT=<dir> go test -tags shots -count=1 \
//	    -run '^TestStationTileCancelShots$' -v ./www/
func TestStationTileCancelShots(t *testing.T) {
	t.Parallel()
	out := os.Getenv("TOAST_SHOTS_OUT")
	if out == "" {
		t.Skip("TOAST_SHOTS_OUT not set")
	}
	chrome := chromeBinary()
	if chrome == "" {
		t.Fatal("no Chrome binary: set COMPOSER_SHOTS_CHROME")
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", out, err)
	}

	db := testdb.Open(t)
	seeded := testdb.SeedPlant(t, db, scenefixtures.A(), "Press A1")
	var station int64
	for _, id := range seeded.Stations {
		if station == 0 || id < station {
			station = id
		}
	}
	nodes, err := db.ListProcessNodesByStation(station)
	if err != nil || len(nodes) == 0 {
		t.Fatalf("the station's positions: %v (%d)", err, len(nodes))
	}
	pos := nodes[0]
	cfg := config.Defaults()
	cfg.StationUID = "shots.tile"
	eng := engine.New(engine.Config{AppConfig: cfg, DB: db, LogFunc: t.Logf})
	eng.SetPayloadBinTypes(nil)
	eng.Start()
	t.Cleanup(eng.Stop)

	id, err := db.CreateOrder("5a1f0c2e-0000-4000-8000-000000000021", orders.TypeRetrieve, &pos.ID, false, 1,
		pos.CoreNodeName, "", "SYN-MARKET-1", protocol.Height{}, false, "SYN-PART-A", "", "")
	testutil.MustNoErr(t, err, "create the order")
	if _, err := db.DB.Exec(`UPDATE orders SET status = ?, core_version = 1 WHERE id = ?`,
		string(protocol.StatusInTransit), id); err != nil {
		t.Fatalf("the order on its way, at Core's word: %v", err)
	}
	testutil.MustNoErr(t, eng.OrderManager().AskCancel(id, orders.CancelAsk{}), "ask Core for the cancel")
	if o, err := db.GetOrder(id); err != nil || !o.CancelSent {
		t.Fatalf("the order's cancel is not out: %v", err)
	}

	router := shotsRouter(t, eng)
	srv := shotsServer(t, router, func(mux *http.ServeMux) {
		mux.HandleFunc("/__shots/tile-driver.js", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			_, _ = w.Write([]byte(tileShotDriver))
		})
		mux.HandleFunc("/operator/station/", func(w http.ResponseWriter, r *http.Request) {
			plain := r.Clone(r.Context())
			plain.Header.Del("Accept-Encoding")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, plain)
			page := rec.Body.String()
			if !strings.Contains(page, "</body>") {
				t.Errorf("the station page has no </body> to put the driver before:\n%.400s", page)
			}
			page = strings.Replace(page, "</body>", `<script src="/__shots/tile-driver.js"></script></body>`, 1)
			for k, v := range rec.Header() {
				if k != "Content-Length" && k != "Etag" {
					w.Header()[k] = v
				}
			}
			w.WriteHeader(rec.Code)
			_, _ = w.Write([]byte(page))
		})
	})

	u := fmt.Sprintf("%s/operator/station/%d", srv.URL, station)
	target := filepath.Join(out, "edge-tile-cancel-sent-after-1280.png")
	_ = os.Remove(target)
	shotChrome(t, chrome, out, u, "--screenshot="+target)
	info, err := os.Stat(target)
	if err != nil || info.Size() < 10_000 {
		t.Fatalf("%s missing or blank: %v", target, err)
	}
	dom := shotChrome(t, chrome, out, u, "--dump-dom")
	if !strings.Contains(dom, `data-shot-done="tile"`) {
		t.Errorf("the driver did not finish (no data-shot-done)")
	}
	if !strings.Contains(dom, `os-node-say">Cancel sent<`) {
		t.Errorf("%s's tile has no \"Cancel sent\" status", pos.CoreNodeName)
	}
	t.Logf("wrote %s (%d bytes); %s's tile statuses: %d \"Cancel sent\"", target, info.Size(), pos.CoreNodeName,
		strings.Count(dom, `os-node-say">Cancel sent<`))
}

// tileShotDriver is TestStationTileCancelShots's: the stand-in stream, then
// the page marked done once the board has drawn (1.5 s of virtual time).
const tileShotDriver = shotStream + `(function () {
  setTimeout(function () { document.body.setAttribute('data-shot-done', 'tile'); }, 1500);
})();
`

// TestStationKeeperHoldShots photographs, at the kiosk's 1280x800, the tile of
// a position whose auto-reorder a person's cancel holds, and the RESTART in its
// panel. The line's switch is allowed on the board, so the header carries it
// beside CHANGEOVER.
//
//	station-keeper-held-1280.png     the tile, "Auto-reorder off"
//	station-keeper-restart-1280.png  the tile tapped: the panel's RESTART
//	station-keeper-line-off-1280.png the line switched off: the person's
//	                                 hold still shows, the switch reads OFF
//
// The page is TestStationToastShots's, stream included. Run:
//
//	cd shingo-edge && TOAST_SHOTS_OUT=<dir> go test -tags shots -count=1 \
//	    -run '^TestStationKeeperHoldShots$' -v ./www/
func TestStationKeeperHoldShots(t *testing.T) {
	t.Parallel()
	out := os.Getenv("TOAST_SHOTS_OUT")
	if out == "" {
		t.Skip("TOAST_SHOTS_OUT not set")
	}
	chrome := chromeBinary()
	if chrome == "" {
		t.Fatal("no Chrome binary: set COMPOSER_SHOTS_CHROME")
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", out, err)
	}

	db := testdb.Open(t)
	seeded := testdb.SeedPlant(t, db, scenefixtures.A(), "Press A1")
	var station int64
	for _, id := range seeded.Stations {
		if station == 0 || id < station {
			station = id
		}
	}
	nodes, err := db.ListProcessNodesByStation(station)
	if err != nil || len(nodes) == 0 {
		t.Fatalf("the station's positions: %v (%d)", err, len(nodes))
	}
	pos := nodes[0]
	if _, err := db.DB.Exec(`UPDATE style_node_claims SET auto_reorder = 1, reorder_point = 6 WHERE core_node_name = ?`,
		pos.CoreNodeName); err != nil {
		t.Fatalf("the position asks by itself at 6: %v", err)
	}
	testutil.MustNoErr(t, processes.SetAutoReorderSwitchHMI(db.DB, pos.ProcessID, true), "the line's switch on the board")
	rt, err := db.EnsureProcessNodeRuntime(pos.ID)
	testutil.MustNoErr(t, err, "the position's runtime row")
	// A bin with parts: a line with none reads "Tap to request", which hides the hold.
	landed, _, err := db.BindLandingAt(pos.ID, processes.LandingBind{BinID: 9001, Epoch: rt.ActiveBinEpoch, Count: 4})
	if err != nil || !landed {
		t.Fatalf("a bin on %s: landed %v, %v", pos.CoreNodeName, landed, err)
	}
	if held, err := processes.HoldKeeper(db.DB, pos.ID, processes.KeeperHoldRow{Keeper: domain.KeeperAutoReorder,
		Held: domain.HoldPerson, At: time.Now(), By: "SYN-OPERATOR", Why: "cancelled order 21"}); err != nil || !held {
		t.Fatalf("a person's hold at %s: held %v, %v", pos.CoreNodeName, held, err)
	}
	cfg := config.Defaults()
	cfg.StationUID = "shots.keeper"
	eng := engine.New(engine.Config{AppConfig: cfg, DB: db, LogFunc: t.Logf})
	eng.SetPayloadBinTypes(nil)
	eng.Start()
	t.Cleanup(eng.Stop)

	router := shotsRouter(t, eng)
	srv := shotsServer(t, router, func(mux *http.ServeMux) {
		mux.HandleFunc("/__shots/keeper-driver.js", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			_, _ = w.Write([]byte(keeperShotDriver))
		})
		mux.HandleFunc("/operator/station/", func(w http.ResponseWriter, r *http.Request) {
			plain := r.Clone(r.Context())
			plain.Header.Del("Accept-Encoding")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, plain)
			page := strings.Replace(rec.Body.String(), "</body>", `<script src="/__shots/keeper-driver.js"></script></body>`, 1)
			for k, v := range rec.Header() {
				if k != "Content-Length" && k != "Etag" {
					w.Header()[k] = v
				}
			}
			w.WriteHeader(rec.Code)
			_, _ = w.Write([]byte(page))
		})
	})

	for _, s := range []struct{ shot, file, want string }{
		{"held", "station-keeper-held-1280.png", `os-node-say--warn">Auto-reorder off<`},
		{"tap", "station-keeper-restart-1280.png", fmt.Sprintf("restart:/api/process-nodes/%d/keepers/auto_reorder/restart", pos.ID)},
		{"off", "station-keeper-line-off-1280.png", "LINE AUTO-REORDER: OFF"},
	} {
		if s.shot == "off" {
			testutil.MustNoErr(t, eng.FlipAutoReorder(pos.ProcessID, false, "SYN-OPERATOR", "station"), "the line off")
		}
		u := fmt.Sprintf("%s/operator/station/%d?shot=%s", srv.URL, station, s.shot)
		target := filepath.Join(out, s.file)
		_ = os.Remove(target)
		shotChrome(t, chrome, out, u, "--screenshot="+target)
		info, err := os.Stat(target)
		if err != nil || info.Size() < 10_000 {
			t.Fatalf("%s missing or blank: %v", target, err)
		}
		dom := shotChrome(t, chrome, out, u, "--dump-dom")
		if !strings.Contains(dom, `data-shot-done="`+s.shot+`"`) {
			t.Errorf("%s: the driver did not finish (no data-shot-done)", s.shot)
		}
		if !strings.Contains(dom, s.want) {
			t.Errorf("%s: the glass does not say %q", s.shot, s.want)
		}
		t.Logf("wrote %s (%d bytes)", target, info.Size())
	}
}

// keeperShotDriver is TestStationKeeperHoldShots's: the stand-in stream, then,
// once the board has drawn, the held tile tapped for the "tap" shot, and the
// page marked done.
const keeperShotDriver = shotStream + `(function () {
  var shot = new URLSearchParams(location.search).get('shot');
  setTimeout(function () {
    if (shot === 'tap') {
      document.querySelector('.os-node-say--warn').closest('.os-node-btn').click();
    }
    setTimeout(function () { document.body.setAttribute('data-shot-done', shot); }, 500);
  }, 1500);
})();
`

// TestOrdersCancelShots photographs the Edge's Orders page at 1280x800 with
// two orders to synthetic lines, one on its way and one delivered: what each
// row offers, then the first row's cancel dialog and its answer. The page and
// its doors are real (orders.js, the cancel door); the harness's
// /__shots/deliver writes the first order delivered, as Core's word would,
// without redrawing the page, and ordersShotDriver does the presses.
//
//	edge-orders-<tag>-1280.png          the two rows and what each offers
//	edge-orders-prompt-<tag>-1280.png   the first row's cancel pressed: its dialog
//	edge-orders-refused-<tag>-1280.png  a page drawn while the first order was
//	                                    on its way, its cancel pressed after the
//	                                    order was delivered, and what it answers
//
// <tag> is ORDERS_SHOTS_TAG ("shot" when unset). Run:
//
//	cd shingo-edge && ORDERS_SHOTS_OUT=<dir> ORDERS_SHOTS_TAG=after go test -tags shots \
//	    -count=1 -run '^TestOrdersCancelShots$' -v ./www/
func TestOrdersCancelShots(t *testing.T) {
	t.Parallel()
	out := os.Getenv("ORDERS_SHOTS_OUT")
	if out == "" {
		t.Skip("ORDERS_SHOTS_OUT not set")
	}
	tag := os.Getenv("ORDERS_SHOTS_TAG")
	if tag == "" {
		tag = "shot"
	}
	chrome := chromeBinary()
	if chrome == "" {
		t.Fatal("no Chrome binary: set COMPOSER_SHOTS_CHROME")
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", out, err)
	}

	db := testdb.Open(t)
	procID, err := db.CreateProcess("SYN-PROC-1", "synthetic process", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	order := func(uuid, line string, seq int, status protocol.Status) int64 {
		nodeID, err := db.CreateProcessNode(processes.NodeInput{ProcessID: procID, CoreNodeName: line, Code: line,
			Name: line, Sequence: seq, Enabled: true})
		if err != nil {
			t.Fatalf("create node %s: %v", line, err)
		}
		id, err := db.CreateOrder(uuid, orders.TypeRetrieve, &nodeID, false, 1, line, "", "SYN-MARKET-1",
			protocol.Height{}, false, "SYN-PART-A", "", "")
		if err != nil {
			t.Fatalf("create order to %s: %v", line, err)
		}
		if err := db.UpdateOrderStatus(id, string(status)); err != nil {
			t.Fatalf("order to %s %s: %v", line, status, err)
		}
		return id
	}
	moving := order("5a1f0c2e-0000-4000-8000-000000000001", "SYN-LINE-01", 1, protocol.StatusInTransit)
	order("9b7d3e61-0000-4000-8000-000000000002", "SYN-LINE-02", 2, protocol.StatusDelivered)

	cfg := config.Defaults()
	cfg.StationUID = "shots.orders"
	eng := engine.New(engine.Config{AppConfig: cfg, DB: db, LogFunc: t.Logf})
	eng.SetPayloadBinTypes(nil)
	eng.Start()
	t.Cleanup(eng.Stop)
	router := shotsRouter(t, eng)

	srv := shotsServer(t, router, func(mux *http.ServeMux) {
		mux.HandleFunc("/__shots/orders-driver.js", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			fmt.Fprintf(w, ordersShotDriver, r.URL.Query().Get("shot"), strconv.FormatInt(moving, 10))
		})
		mux.HandleFunc("/__shots/deliver", func(w http.ResponseWriter, _ *http.Request) {
			if err := db.UpdateOrderStatus(moving, string(protocol.StatusDelivered)); err != nil {
				t.Errorf("deliver order %d: %v", moving, err)
			}
			w.WriteHeader(http.StatusNoContent)
		})
		// The Orders page with the driver after its last tag. Each load starts
		// with the first order on its way again: every shot runs the page twice
		// (the picture, then the DOM), and the refused shot delivers it.
		mux.HandleFunc("/orders", func(w http.ResponseWriter, r *http.Request) {
			if err := db.UpdateOrderStatus(moving, string(protocol.StatusInTransit)); err != nil {
				t.Errorf("order %d back on its way: %v", moving, err)
			}
			plain := r.Clone(r.Context())
			plain.Header.Del("Accept-Encoding")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, plain)
			page := rec.Body.String()
			if !strings.Contains(page, "</body>") {
				t.Errorf("the Orders page has no </body> to put the driver before:\n%.400s", page)
			}
			page = strings.Replace(page, "</body>",
				`<script src="/__shots/orders-driver.js?shot=`+r.URL.Query().Get("shot")+`"></script></body>`, 1)
			for k, v := range rec.Header() {
				if k != "Content-Length" && k != "Etag" {
					w.Header()[k] = v
				}
			}
			w.WriteHeader(rec.Code)
			_, _ = w.Write([]byte(page))
		})
	})

	for _, s := range []struct{ shot, file string }{
		{"rows", "edge-orders-" + tag + "-1280.png"},
		{"prompt", "edge-orders-prompt-" + tag + "-1280.png"},
		{"refused", "edge-orders-refused-" + tag + "-1280.png"},
	} {
		u := fmt.Sprintf("%s/orders?shot=%s", srv.URL, s.shot)
		target := filepath.Join(out, s.file)
		_ = os.Remove(target)
		shotChrome(t, chrome, out, u, "--screenshot="+target)
		info, err := os.Stat(target)
		if err != nil || info.Size() < 10_000 {
			t.Fatalf("%s missing or blank: %v", target, err)
		}
		dom := shotChrome(t, chrome, out, u, "--dump-dom")
		if !strings.Contains(dom, `data-shot-done="`+s.shot+`"`) {
			t.Errorf("%s: the driver did not finish (no data-shot-done)", s.shot)
		}
		t.Logf("wrote %s (%d bytes); rows offer: %s; toasts up: %s", target, info.Size(), rowActions(dom), toastsUp(dom))
	}
}

// TestCancelAskShots photographs the Orders page at 1280x800 as a cancel asks
// Core. No Core answers unless the harness answers as Core would. With
// ORDERS_SHOTS_TAG=before the orders carry no versioned word of Core's, so the
// cancel ends the row at the tap (AskCancel's unversioned body); any other tag
// gives them Core's word at a version, so the cancel asks.
//
//	edge-cancel-sent-<tag>-1280.png        the in-transit row's Cancel pressed
//	                                       and OK'd, Core silent: the tap's
//	                                       answer and the row
//	edge-cancel-refused-after-1280.png     the same, Core answering that the
//	                                       cart is set down (its delivered, then
//	                                       its refusal): the tap's answer and
//	                                       the row with Core's sentence
//	edge-cancel-changeover-<tag>-1280.png  the page after a changeover's CANCEL
//	                                       (the station's route), Core's act
//	                                       naming none of its orders
//	                                       (nothingComing): what its leg reads
//
// Synthetic names only. Run:
//
//	cd shingo-edge && ORDERS_SHOTS_OUT=<dir> ORDERS_SHOTS_TAG=after go test -tags shots \
//	    -count=1 -run '^TestCancelAskShots$' -v ./www/
func TestCancelAskShots(t *testing.T) {
	t.Parallel()
	out := os.Getenv("ORDERS_SHOTS_OUT")
	if out == "" {
		t.Skip("ORDERS_SHOTS_OUT not set")
	}
	tag := os.Getenv("ORDERS_SHOTS_TAG")
	if tag == "" {
		tag = "shot"
	}
	asks := tag != "before"
	chrome := chromeBinary()
	if chrome == "" {
		t.Fatal("no Chrome binary: set COMPOSER_SHOTS_CHROME")
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", out, err)
	}

	db := testdb.Open(t)
	version := func(id int64) {
		v := 0
		if asks {
			v = 1
		}
		if _, err := db.DB.Exec(`UPDATE orders SET core_version = ? WHERE id = ?`, v, id); err != nil {
			t.Fatalf("Core's word on order %d: %v", id, err)
		}
	}
	procID, err := db.CreateProcess("SYN-PROC-1", "synthetic process", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	nodeID, err := db.CreateProcessNode(processes.NodeInput{ProcessID: procID, CoreNodeName: "SYN-LINE-01",
		Code: "SYN-LINE-01", Name: "SYN-LINE-01", Sequence: 1, Enabled: true})
	testutil.MustNoErr(t, err, "create node")
	moving, err := db.CreateOrder("5a1f0c2e-0000-4000-8000-000000000011", orders.TypeRetrieve, &nodeID, false, 1,
		"SYN-LINE-01", "", "SYN-MARKET-1", protocol.Height{}, false, "SYN-PART-A", "", "")
	testutil.MustNoErr(t, err, "create the order")

	// The changeover: a line on its own process, two styles, a single-robot
	// claim each; START makes its leg, and the station's CANCEL ends it below.
	coProc, err := db.CreateProcess("SYN-PROC-2", "synthetic changeover", "", "", false)
	testutil.MustNoErr(t, err, "create the changeover's process")
	coNode, err := db.CreateProcessNode(processes.NodeInput{ProcessID: coProc, CoreNodeName: "SYN-LINE-02",
		Code: "SYN-LINE-02", Name: "SYN-LINE-02", Sequence: 1, Enabled: true})
	testutil.MustNoErr(t, err, "create the changeover's node")
	var styles []int64
	for _, s := range []struct{ name, part string }{{"SYN-STYLE-A", "SYN-PART-A"}, {"SYN-STYLE-B", "SYN-PART-B"}} {
		sid, err := db.CreateStyle(s.name, "", coProc)
		if err != nil {
			t.Fatalf("create style %s: %v", s.name, err)
		}
		if _, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
			StyleID: sid, CoreNodeName: "SYN-LINE-02", Role: protocol.ClaimRoleConsume,
			SwapMode: protocol.SwapModeSingleRobot, PayloadCode: s.part, UOPCapacity: 40,
			InboundSource: "SYN-MARKET-1", OutboundDestination: "SYN-MARKET-1",
			InboundStaging: "SYN-STAGE-01", OutboundStaging: "SYN-STAGE-02",
		}); err != nil {
			t.Fatalf("claim for %s: %v", s.name, err)
		}
		styles = append(styles, sid)
	}
	testutil.MustNoErr(t, db.SetActiveStyle(coProc, &styles[0]), "active style")
	if _, err := db.EnsureProcessNodeRuntime(coNode); err != nil {
		t.Fatalf("runtime: %v", err)
	}

	cfg := config.Defaults()
	cfg.StationUID = "shots.cancel"
	eng := engine.New(engine.Config{AppConfig: cfg, DB: db, LogFunc: t.Logf})
	eng.SetPayloadBinTypes(nil)
	eng.Start()
	t.Cleanup(eng.Stop)
	router := shotsRouter(t, eng)
	const refusal = "Not cancelled: its bin was set down at SYN-LINE-01 on Nov 25 at 12:00 UTC. Confirm it at the station."
	var refusing atomic.Bool
	// answerAsCore waits for the tap's cancel to be on the row, then answers
	// as Core does for a cart set down: its delivered tell, then its refusal.
	answerAsCore := func() {
		for deadline := time.Now().Add(engine.AskWait); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			o, err := db.GetOrder(moving)
			if err != nil || !o.CancelSent {
				continue
			}
			in, err := domain.DecodeCancelIntent(o.CancelIntent)
			if err != nil || in == nil {
				continue
			}
			mgr := eng.OrderManager()
			if err := mgr.ApplyCoreWord(o.UUID, orders.CoreWord{Status: protocol.StatusDelivered, Version: 2}); err != nil {
				t.Errorf("Core's delivered: %v", err)
			}
			mgr.RefuseCancel(in.Env, o.UUID, refusal)
			return
		}
		t.Errorf("the tap's cancel never reached the row")
	}

	srv := shotsServer(t, router, func(mux *http.ServeMux) {
		mux.HandleFunc("/__shots/cancel-driver.js", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			fmt.Fprintf(w, cancelShotDriver, r.URL.Query().Get("shot"), strconv.FormatInt(moving, 10))
		})
		// Core's answer to the cancel, on the refused shot, while the tap waits:
		// the cart set down (its delivered tell), then its refusal of the
		// cancel's envelope, as Core sends them. The page's timers do not run
		// while the tap's request is out, so the harness answers from here.
		mux.HandleFunc("/api/orders/", func(w http.ResponseWriter, r *http.Request) {
			if refusing.Load() && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/cancel") {
				go answerAsCore()
			}
			router.ServeHTTP(w, r)
		})
		// The Orders page with the driver after its last tag. Each load starts
		// with the first order on its way, its cancel unasked: every shot runs
		// the page twice (the picture, then the DOM).
		mux.HandleFunc("/orders", func(w http.ResponseWriter, r *http.Request) {
			if _, err := db.DB.Exec(`UPDATE orders SET status = ?, cancel_intent = '' WHERE id = ?`,
				string(protocol.StatusInTransit), moving); err != nil {
				t.Errorf("order %d back on its way: %v", moving, err)
			}
			version(moving)
			refusing.Store(r.URL.Query().Get("shot") == "refused")
			plain := r.Clone(r.Context())
			plain.Header.Del("Accept-Encoding")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, plain)
			page := rec.Body.String()
			if !strings.Contains(page, "</body>") {
				t.Errorf("the Orders page has no </body> to put the driver before:\n%.400s", page)
			}
			page = strings.Replace(page, "</body>",
				`<script src="/__shots/cancel-driver.js?shot=`+r.URL.Query().Get("shot")+`"></script></body>`, 1)
			for k, v := range rec.Header() {
				if k != "Content-Length" && k != "Etag" {
					w.Header()[k] = v
				}
			}
			w.WriteHeader(rec.Code)
			_, _ = w.Write([]byte(page))
		})
	})

	shoot := func(shot, file string) {
		u := fmt.Sprintf("%s/orders?shot=%s", srv.URL, shot)
		target := filepath.Join(out, file)
		_ = os.Remove(target)
		shotChrome(t, chrome, out, u, "--screenshot="+target)
		info, err := os.Stat(target)
		if err != nil || info.Size() < 10_000 {
			t.Fatalf("%s missing or blank: %v", target, err)
		}
		dom := shotChrome(t, chrome, out, u, "--dump-dom")
		if !strings.Contains(dom, `data-shot-done="`+shot+`"`) {
			t.Errorf("%s: the driver did not finish (no data-shot-done)", shot)
		}
		// Core's refusal is an answer, not an error: its toast is Core's
		// sentence alone.
		if up := toastsUp(dom); shot == "refused" && (!strings.Contains(up, refusal) || strings.Contains(up, "Error:")) {
			t.Errorf("refused: the toasts read %s, want Core's sentence with no \"Error:\"", up)
		}
		t.Logf("wrote %s (%d bytes); rows offer: %s; toasts up: %s; cancel sent rows: %d", target, info.Size(),
			rowActions(dom), toastsUp(dom), strings.Count(dom, "Cancel sent"))
	}
	shoot("sent", "edge-cancel-sent-"+tag+"-1280.png")
	if asks {
		shoot("refused", "edge-cancel-refused-"+tag+"-1280.png")
	}

	// The changeover, started and then cancelled at the station's route; Core
	// answers both asks naming nothing coming.
	shotsCore(t, eng, nothingComing(t))
	if _, err := eng.StartProcessChangeover(coProc, styles[1], "shots", ""); err != nil {
		t.Fatalf("START: %v", err)
	}
	legs, err := db.ListActiveOrdersByProcess(coProc)
	if err != nil || len(legs) == 0 {
		t.Fatalf("the changeover's legs: %v (%d)", err, len(legs))
	}
	for _, l := range legs {
		version(l.ID)
	}
	resp, err := http.Post(fmt.Sprintf("%s/api/processes/%d/changeover/cancel", srv.URL, coProc), "application/json",
		strings.NewReader("{}"))
	testutil.MustNoErr(t, err, "the station's CANCEL")
	_ = resp.Body.Close()
	// 202: the changeover ends when its own leg, still live here, is clear.
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("the station's CANCEL answered %d, want 202", resp.StatusCode)
	}
	for _, l := range legs {
		o, err := db.GetOrder(l.ID)
		if err != nil {
			t.Fatalf("read leg %d: %v", l.ID, err)
		}
		t.Logf("after the CANCEL, leg %d reads %s, cancel sent %v", o.ID, o.Status, o.CancelSent)
	}
	shoot("changeover", "edge-cancel-changeover-"+tag+"-1280.png")
}

// cancelShotDriver is TestCancelAskShots's page driver (after the stand-in
// stream), with the shot's name at %[1]q and the first order's id at %[2]q.
// It waits for the page's modules (1.5 s of virtual time); the changeover shot
// then only marks the page done. The others press the row's Cancel and the
// dialog's OK (on the refused shot the harness answers as Core while the tap
// waits); each marks the page done once the answer and the redraw are in.
const cancelShotDriver = shotStream + `(function () {
  var still = document.createElement('style');
  still.textContent = '.notice-toast { animation: none !important; }';
  document.head.appendChild(still);
  var shot = %[1]q, id = %[2]q;
  var done = function () { document.body.setAttribute('data-shot-done', shot); };
  if (shot === 'changeover') { setTimeout(done, 1500); return; }
  setTimeout(function () {
    var btn = document.querySelector('[data-action="cancelOrder:' + id + '"]');
    if (!btn) { document.body.setAttribute('data-shot-done', 'no-cancel-button'); return; }
    btn.click();
    setTimeout(function () {
      var ok = document.querySelector('[data-layer-ok]');
      if (ok) ok.click();
      setTimeout(done, 3500);
    }, 300);
  }, 1500);
})();
`

// rowActions is each Orders row's buttons in a dumped DOM: the row's order id
// and the words on its buttons.
func rowActions(dom string) string {
	var out []string
	for _, part := range strings.Split(dom, `<tr data-order-id="`)[1:] {
		row := part
		if i := strings.Index(row, "</tr>"); i >= 0 {
			row = row[:i]
		}
		id := row[:strings.Index(row, `"`)]
		var words []string
		for _, b := range strings.Split(row, "<button ")[1:] {
			if i, j := strings.Index(b, ">"), strings.Index(b, "</button>"); i >= 0 && j > i {
				words = append(words, strings.TrimSpace(b[i+1:j]))
			}
		}
		out = append(out, id+": "+strings.Join(words, ", "))
	}
	return "[" + strings.Join(out, " | ") + "]"
}

// shotStream is the stand-in event stream a driver puts in a page before its
// modules run: it says connected once and then nothing. An open EventSource
// keeps headless Chrome's virtual time from ever running out, and a closed one
// puts the lost-connection banner up. Each stream opened is kept on
// window.__shotStreams, for a driver to emit the events Core's updates would.
// It holds no %: the drivers it starts are format strings.
const shotStream = `(function () {
  function Stream(url) { this.url = url; this.l = {}; var s = this;
    (window.__shotStreams = window.__shotStreams || []).push(s);
    setTimeout(function () { s.emit('connected', { build: '' }); }, 50); }
  Stream.prototype.addEventListener = function (t, fn) { (this.l[t] = this.l[t] || []).push(fn); };
  Stream.prototype.removeEventListener = function () {};
  Stream.prototype.close = function () {};
  Stream.prototype.emit = function (t, d) {
    (this.l[t] || []).forEach(function (fn) { fn({ type: t, data: JSON.stringify(d), lastEventId: '' }); });
  };
  window.EventSource = Stream;
})();
`

// ordersShotDriver is the Orders page's shot (after the stand-in stream), with
// the shot's name at %[1]q and the first order's id at %[2]q. Each waits for the
// page's modules (1.5 s of virtual time). The rows shot only marks the page
// done; the prompt shot presses the first row's cancel and leaves its dialog
// open; the refused shot has the harness deliver the first order, presses that
// row's cancel and then the dialog's OK, and marks the page done once the
// answer is in.
const ordersShotDriver = shotStream + `(function () {
  var still = document.createElement('style');
  still.textContent = '.notice-toast { animation: none !important; }';
  document.head.appendChild(still);
  var shot = %[1]q, id = %[2]q;
  var done = function () { document.body.setAttribute('data-shot-done', shot); };
  if (shot === 'rows') { setTimeout(done, 1500); return; }
  setTimeout(async function () {
    if (shot === 'refused') await fetch('/__shots/deliver', { method: 'POST' });
    var btn = document.querySelector('[data-action="cancelOrder:' + id + '"]');
    if (!btn) { document.body.setAttribute('data-shot-done', 'no-cancel-button'); return; }
    btn.click();
    setTimeout(function () {
      if (shot === 'prompt') { done(); return; }
      var ok = document.querySelector('[data-layer-ok]');
      if (ok) ok.click();
      setTimeout(done, 1500);
    }, 300);
  }, 1500);
})();
`

// shotChrome runs headless Chrome at the kiosk's size on u and returns its
// stdout (the DOM, for --dump-dom). It is incognito: a browser extension a
// machine's policy installs can hold virtual time open, and the run then
// never ends.
func shotChrome(t *testing.T, chrome, dir, u string, flags ...string) string {
	t.Helper()
	args := append([]string{
		"--headless=new", "--incognito", "--disable-gpu", "--hide-scrollbars", "--no-first-run",
		"--no-default-browser-check", "--user-data-dir=" + t.TempDir(), "--window-size=1280,800",
		"--blink-settings=preferredColorScheme=0", "--virtual-time-budget=6000",
	}, flags...)
	cmd := exec.Command(chrome, append(args, u)...)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("chrome %v: %v\n%s", flags, err, stderr.String())
	}
	for _, line := range strings.Split(stderr.String(), "\n") {
		if rendererFailure(line) {
			t.Errorf("chrome %v: %s", flags, line)
		}
	}
	return stdout.String()
}

// toastsUp is the words of each toast in a dumped DOM, oldest first.
func toastsUp(dom string) string {
	var out []string
	for _, part := range strings.Split(dom, `class="notice-text">`)[1:] {
		if i := strings.Index(part, "<"); i >= 0 {
			out = append(out, part[:i])
		}
	}
	return "[" + strings.Join(out, " | ") + "]"
}

// stationLoadRefusal is what the station's CONFIRM LOAD says on a count of 0
// (operator-load-bin.js submitLoadBin), which the "three" and "load-refused"
// shots raise by pressing it.
const stationLoadRefusal = "Type the count first: a LOAD needs 1 or more"

// toastShotDriver is the page's stand-in stream and the shot's taps, with
// the shot's name at %[1]q. The stream says connected once and then nothing.
// Once the board has drawn (1.5 s of virtual time), the shot's toasts are
// raised through the station's own module instances, which a dynamic import
// from the page reaches, and the page is marked done. refuseLoad opens the
// load modal as PARTIAL ON does (the count to be typed, so 0) and presses
// CONFIRM LOAD with nothing typed.
const toastShotDriver = shotStream + `(function () {
  // A toast's fade-in is a CSS animation, which headless Chrome's virtual
  // time does not run: without this the picture catches it at its start.
  var still = document.createElement('style');
  still.textContent = '.notice-toast { animation: none !important; }';
  document.head.appendChild(still);
  var shot = %[1]q;
  setTimeout(async function () {
    var util = await import('/static/operator-station/operator-util.js');
    var notice = await import('/static/shared/notice.js');
    var say = function (m, l) { notice.toast(m, l, util.STATION_TOASTS); };
    var refuseLoad = async function () {
      // CONFIRM LOAD waits on Core while the bins are not known, and this
      // station has no Core: its view is told it knows them, so the press
      // reaches the count's refusal.
      var state = await import('/static/operator-station/operator-state.js');
      if (state.getView()) state.getView().bins = { known: true };
      var load = await import('/static/operator-station/operator-load-bin.js');
      load.openLoadBin(0, ['SHOT-PART'], 0, { typedCount: true });
      for (var i = 0; i < 50 && !document.getElementById('os-load-uop-display'); i++) {
        await new Promise(function (r) { setTimeout(r, 20); });
      }
      document.getElementById('load-bin-submit').click();
    };
    if (shot === 'success') say('Bin loaded', 'success');
    if (shot === 'error') await util.postAction('/__shots/refuse', {}, null);
    if (shot === 'three') {
      await util.postAction('/__shots/refuse', {}, null);
      say('Bin loaded', 'success');
      await util.postAction('/__shots/pending', {}, null);
      await refuseLoad();
      document.getElementById('load-bin-cancel').click();
    }
    if (shot === 'exit') await util.postAction('/__shots/refuse-exit', {}, null);
    if (shot === 'load-refused') await refuseLoad();
    document.body.setAttribute('data-shot-done', shot);
  }, 1500);
})();
`

// TestLoaderHomeStagedShots photographs at 1280x800 a dedicated loader home's
// card with a line's robot staged under its cart, and what its CLEAR BIN says:
//
//	h3-loader-home-card-staged-1280.png    the home's card: LOADED (40 UoP), No
//	                                       active orders, CLEAR BIN; nothing on
//	                                       it says a robot stands under the cart
//	h3-loader-home-clear-refused-1280.png  CLEAR BIN pressed: Core's refusal, as
//	                                       the Edge's door answers it
//	i1-loader-home-clear-refused-on-its-way-1280.png
//	                                       the supply in transit, CLEAR BIN
//	                                       pressed: Core's on-its-way refusal
//
// The router, the loader's screen (CreateLoaderBoard), Core's bins copy, the
// home's count at 40 and the line's staged complex supply are real. No Core
// answers, so the harness answers CLEAR BIN as the Edge's door does on Core's
// refusal; TestScenario_TwoRobotLine_ThroughItsHome_LoaderCardWhileStaged and
// Core's TestBinClearDoor_Arms hold the real answers. Run:
//
//	cd shingo-edge && TOAST_SHOTS_OUT=<dir> go test -tags shots -count=1 \
//	    -run '^TestLoaderHomeStagedShots$' -v ./www/
func TestLoaderHomeStagedShots(t *testing.T) {
	t.Parallel()
	out := os.Getenv("TOAST_SHOTS_OUT")
	if out == "" {
		t.Skip("TOAST_SHOTS_OUT not set")
	}
	chrome := chromeBinary()
	if chrome == "" {
		t.Fatal("no Chrome binary: set COMPOSER_SHOTS_CHROME")
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", out, err)
	}
	const home, buffer, line, cart, part = "SYN-HOME-01", "SYN-BUF-01", "SYN-LINE-01", "SYN-CART-01", "SYN-PART-A"

	db := testdb.Open(t)
	cfg := config.Defaults()
	cfg.StationUID = "shots.loader"
	eng := engine.New(engine.Config{AppConfig: cfg, DB: db, LogFunc: t.Logf})
	eng.SetPayloadBinTypes(nil)
	eng.Start()
	t.Cleanup(eng.Stop)
	eng.ApplyNodeList(&protocol.NodeListResponse{
		Nodes: []protocol.NodeInfo{{Name: line}, {Name: home}, {Name: buffer}},
		Loaders: []protocol.LoaderInfo{{Name: "SYN Loader", LoaderKey: "loader:1", Role: "produce",
			Layout: protocol.LoaderLayoutDedicatedPositions, Replenishment: protocol.LoaderReplenishmentOperator,
			Positions: []protocol.LoaderPosition{
				{CoreNodeName: home, PayloadCode: part, HomeKind: protocol.LoaderHomeKindHome, Ordinal: 1},
				{CoreNodeName: buffer, HomeKind: protocol.LoaderHomeKindBuffer, Ordinal: 2},
			}}},
	})
	loadProc, err := db.CreateProcess("SYN-LOAD-OPS", "the loader's screen", "", "", false)
	testutil.MustNoErr(t, err, "the loader's process")
	station, err := eng.StationService().CreateLoaderBoard("loader:1", loadProc)
	testutil.MustNoErr(t, err, "the loader's screen")
	windows, err := db.ListProcessNodesByStation(station)
	testutil.MustNoErr(t, err, "the screen's windows")
	var homeID int64
	for _, n := range windows {
		if n.CoreNodeName == home {
			homeID = n.ID
		}
	}
	if homeID == 0 {
		t.Fatalf("the loader's screen has no window at %s (%d windows)", home, len(windows))
	}
	if _, err := db.EnsureProcessNodeRuntime(homeID); err != nil {
		t.Fatalf("the home's runtime: %v", err)
	}
	testutil.MustNoErr(t, db.SetProcessNodeRuntime(homeID, nil, 40), "the home's count after its LOAD")
	lineProc, err := db.CreateProcess("SYN-LINE", "the line", "", "", false)
	testutil.MustNoErr(t, err, "the line's process")
	lineNode, err := db.CreateProcessNode(processes.NodeInput{ProcessID: lineProc, CoreNodeName: line, Code: line,
		Name: line, Sequence: 1, Enabled: true})
	testutil.MustNoErr(t, err, "the line's position")
	supply, err := db.CreateOrder("5a1f0c2e-0000-4000-8000-000000000031", orders.TypeComplex, &lineNode, false, 1, line,
		"", "", protocol.Height{}, false, part, "", "")
	testutil.MustNoErr(t, err, "the line's supply")
	testutil.MustNoErr(t, db.UpdateOrderStatus(supply, string(protocol.StatusStaged)), "the supply staged")
	var rows []protocol.NodeBinsRow
	for _, n := range eng.StationService().WatchedBinNodes() {
		row := protocol.NodeBinsRow{Node: n, State: protocol.BinsStateEmpty}
		if n == home {
			row = protocol.NodeBinsRow{Node: n, State: protocol.BinsStateOccupied, Occupied: true, BinID: 1,
				BinLabel: cart, BinTypeCode: "SYN-CARRIER", PayloadCode: part, ManifestConfirmed: true, Stocked: true,
				UOPCapacity: 40}
		}
		rows = append(rows, row)
	}
	snap := protocol.NodeBinsSnapshot{Rows: rows, Groups: []protocol.NodeBinsGroup{}}
	if snap.Digest, err = protocol.NodeBinsDigest(snap); err != nil {
		t.Fatalf("the bins copy's digest: %v", err)
	}
	testutil.MustNoErr(t, eng.ApplyNodeBinsSnapshot(snap), "Core's bins copy")

	const staged = "clear bin: Not cleared: a robot is staged at " + home + " to take " + cart + " to " + line + "."
	const onItsWay = "clear bin: Not cleared: a robot is on its way to take " + cart + " to " + line + "."
	var refusal atomic.Value // the shot's answer, read by the stand-in door below
	refusal.Store(staged)
	router := shotsRouter(t, eng)
	srv := shotsServer(t, router, func(mux *http.ServeMux) {
		mux.HandleFunc("/__shots/loader-driver.js", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			fmt.Fprintf(w, loaderShotDriver, r.URL.Query().Get("shot"), homeID)
		})
		mux.HandleFunc(fmt.Sprintf("/api/process-nodes/%d/clear-bin", homeID), func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintf(w, "{\"error\":%q}\n", refusal.Load().(string))
		})
		mux.HandleFunc("/operator/station/", func(w http.ResponseWriter, r *http.Request) {
			plain := r.Clone(r.Context())
			plain.Header.Del("Accept-Encoding")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, plain)
			page := rec.Body.String()
			if !strings.Contains(page, "</body>") {
				t.Errorf("the station page has no </body> to put the driver before:\n%.400s", page)
			}
			page = strings.Replace(page, "</body>",
				`<script src="/__shots/loader-driver.js?shot=`+r.URL.Query().Get("shot")+`"></script></body>`, 1)
			for k, v := range rec.Header() {
				if k != "Content-Length" && k != "Etag" {
					w.Header()[k] = v
				}
			}
			w.WriteHeader(rec.Code)
			_, _ = w.Write([]byte(page))
		})
	})

	for _, s := range []struct {
		shot, file string
		supply     protocol.Status
		refusal    string
	}{
		{"card", "h3-loader-home-card-staged-1280.png", protocol.StatusStaged, staged},
		{"refused", "h3-loader-home-clear-refused-1280.png", protocol.StatusStaged, staged},
		{"refused", "i1-loader-home-clear-refused-on-its-way-1280.png", protocol.StatusInTransit, onItsWay},
	} {
		if err := db.UpdateOrderStatus(supply, string(s.supply)); err != nil {
			t.Fatalf("the supply %s: %v", s.supply, err)
		}
		refusal.Store(s.refusal)
		u := fmt.Sprintf("%s/operator/station/%d?shot=%s", srv.URL, station, s.shot)
		target := filepath.Join(out, s.file)
		_ = os.Remove(target)
		shotChrome(t, chrome, out, u, "--screenshot="+target)
		info, err := os.Stat(target)
		if err != nil || info.Size() < 10_000 {
			t.Fatalf("%s missing or blank: %v", target, err)
		}
		dom := shotChrome(t, chrome, out, u, "--dump-dom")
		if !strings.Contains(dom, `data-shot-done="`+s.shot+`"`) {
			t.Errorf("%s: the driver did not finish (no data-shot-done)", s.shot)
		}
		for _, want := range []string{"LOADED (40 UoP)", "No active orders", ">CLEAR BIN<"} {
			if !strings.Contains(dom, want) {
				t.Errorf("%s: the card does not say %q", s.shot, want)
			}
		}
		if up := toastsUp(dom); s.shot == "refused" && !strings.Contains(up, s.refusal) {
			t.Errorf("refused: the toasts read %s, want the door's refusal", up)
		}
		t.Logf("wrote %s (%d bytes); toasts up: %s", target, info.Size(), toastsUp(dom))
	}
}

// loaderShotDriver is TestLoaderHomeStagedShots's page driver (after the
// stand-in stream), with the shot's name at %[1]q and the home's process node
// at %[2]d. Once the board has drawn (1.5 s of virtual time) it opens the
// home's card through the board's own module; the refused shot then presses
// the card's CLEAR BIN and waits for the answer's toast.
const loaderShotDriver = shotStream + `(function () {
  var still = document.createElement('style');
  still.textContent = '.notice-toast { animation: none !important; }';
  document.head.appendChild(still);
  var shot = %[1]q, node = %[2]d;
  var done = function () { document.body.setAttribute('data-shot-done', shot); };
  setTimeout(async function () {
    var modal = await import('/static/operator-station/operator-modal.js');
    modal.openModal(node);
    setTimeout(function () {
      if (shot === 'card') { done(); return; }
      var btn = document.querySelector('[data-action="/api/process-nodes/' + node + '/clear-bin"]');
      if (!btn) { document.body.setAttribute('data-shot-done', 'no-clear-button'); return; }
      btn.click();
      setTimeout(done, 1500);
    }, 500);
  }, 1500);
})();
`

// TestChangeoverButtonsShots photographs a changeover in progress on a line of
// three positions at one station:
//
//	j2-<tag>-changeover-rows-1280.png    the desktop Changeover page: a
//	                                     2-Robot Swap row whose legs are out,
//	                                     a tool-change row, and a drop
//	j2-<tag>-toolchange-card-1280.png    the station's card of the tool-change
//	                                     position
//
// <tag> is CO_SHOTS_TAG ("shot" when unset). The claims, the changeover and
// both pages are the real Edge's; Core answers START's asks naming nothing
// coming (nothingComing) and nothing else, so START's legs stay in the outbox.
// No row is in error: START refuses a position it cannot plan
// (Engine.refuseUnplannable). changeoverShotDriver opens the card. Run:
//
//	cd shingo-edge && TOAST_SHOTS_OUT=<dir> CO_SHOTS_TAG=before go test -tags shots -count=1 \
//	    -run '^TestChangeoverButtonsShots$' -v ./www/
func TestChangeoverButtonsShots(t *testing.T) {
	t.Parallel()
	out := os.Getenv("TOAST_SHOTS_OUT")
	if out == "" {
		t.Skip("TOAST_SHOTS_OUT not set")
	}
	tag := os.Getenv("CO_SHOTS_TAG")
	if tag == "" {
		tag = "shot"
	}
	chrome := chromeBinary()
	if chrome == "" {
		t.Fatal("no Chrome binary: set COMPOSER_SHOTS_CHROME")
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", out, err)
	}

	db := testdb.Open(t)
	cfg := config.Defaults()
	cfg.StationUID = "shots.changeover"
	eng := engine.New(engine.Config{AppConfig: cfg, DB: db, LogFunc: t.Logf})
	eng.SetPayloadBinTypes(nil)
	eng.Start()
	t.Cleanup(eng.Stop)
	shotsCore(t, eng, nothingComing(t))

	proc, err := db.CreateProcess("SYN-CO-LINE", "a line changing over", "", "", false)
	testutil.MustNoErr(t, err, "the process")
	station, err := db.CreateOperatorStation(stations.Input{ProcessID: proc, Code: "SYN-ST-1", Name: "SYN Station 1",
		Sequence: 1, Enabled: true})
	testutil.MustNoErr(t, err, "the station")
	const swap, tool, drop = "SYN-POS-01", "SYN-POS-02", "SYN-POS-03"
	nodeIDs := map[string]int64{}
	for i, n := range []string{swap, tool, drop} {
		id, err := db.CreateProcessNode(processes.NodeInput{ProcessID: proc, CoreNodeName: n, Code: n, Name: n,
			Sequence: i + 1, Enabled: true, OperatorStationID: &station})
		if err != nil {
			t.Fatalf("position %s: %v", n, err)
		}
		nodeIDs[n] = id
	}
	from, err := db.CreateStyle("SYN-STYLE-A", "running", proc)
	testutil.MustNoErr(t, err, "style A")
	to, err := db.CreateStyle("SYN-STYLE-B", "next", proc)
	testutil.MustNoErr(t, err, "style B")
	testutil.MustNoErr(t, db.SetActiveStyle(proc, &from), "style A running")
	marked := []string{tool}
	claim := func(style int64, node, part string, marks *[]string) int64 {
		t.Helper()
		n := node[len(node)-2:]
		id, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, domain.NodeClaimInput{StyleID: style,
			CoreNodeName: node, Role: protocol.ClaimRoleConsume, SwapMode: protocol.SwapModeTwoRobot,
			PayloadCode: part, UOPCapacity: 40, InboundSource: "SYN-SRC-" + n, InboundStaging: "SYN-STG-" + n,
			OutboundDestination: "SYN-OUT-" + n, ChangeoverEvacNodes: marks})
		if err != nil {
			t.Fatalf("claim %s on style %d: %v", node, style, err)
		}
		return id
	}
	claim(from, swap, "SYN-PART-A1", nil)
	claim(to, swap, "SYN-PART-B1", nil)
	claim(from, tool, "SYN-PART-A2", &marked)
	claim(to, tool, "SYN-PART-B2", nil)
	claim(from, drop, "SYN-PART-A3", nil)
	if _, err := eng.StartProcessChangeover(proc, to, "shots", ""); err != nil {
		t.Fatalf("START: %v", err)
	}

	router := shotsRouter(t, eng)
	// Each page with the driver after its last tag: the stand-in stream, then
	// the shot (driverFor).
	withDriver := func(w http.ResponseWriter, r *http.Request, shot string) {
		plain := r.Clone(r.Context())
		plain.Header.Del("Accept-Encoding")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, plain)
		page := rec.Body.String()
		if !strings.Contains(page, "</body>") {
			t.Errorf("%s has no </body> to put the driver before:\n%.400s", r.URL.Path, page)
		}
		page = strings.Replace(page, "</body>", `<script src="/__shots/co-driver.js?shot=`+shot+`"></script></body>`, 1)
		for k, v := range rec.Header() {
			if k != "Content-Length" && k != "Etag" {
				w.Header()[k] = v
			}
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write([]byte(page))
	}
	srv := shotsServer(t, router, func(mux *http.ServeMux) {
		mux.HandleFunc("/__shots/co-driver.js", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			fmt.Fprintf(w, changeoverShotDriver, r.URL.Query().Get("shot"), nodeIDs[tool])
		})
		mux.HandleFunc("/changeover", func(w http.ResponseWriter, r *http.Request) { withDriver(w, r, "rows") })
		mux.HandleFunc("/operator/station/", func(w http.ResponseWriter, r *http.Request) { withDriver(w, r, "card") })
	})

	for _, s := range []struct{ file, url string }{
		{"j2-" + tag + "-changeover-rows-1280.png", fmt.Sprintf("%s/changeover?process=%d", srv.URL, proc)},
		{"j2-" + tag + "-toolchange-card-1280.png", fmt.Sprintf("%s/operator/station/%d", srv.URL, station)},
	} {
		target := filepath.Join(out, s.file)
		_ = os.Remove(target)
		shotChrome(t, chrome, out, s.url, "--screenshot="+target)
		info, err := os.Stat(target)
		if err != nil || info.Size() < 10_000 {
			t.Fatalf("%s missing or blank: %v", target, err)
		}
		dom := shotChrome(t, chrome, out, s.url, "--dump-dom")
		if err := os.WriteFile(strings.TrimSuffix(target, ".png")+".dom.html", []byte(dom), 0o644); err != nil {
			t.Errorf("keep the DOM: %v", err)
		}
		t.Logf("wrote %s (%d bytes)", target, info.Size())
	}
	tasks, err := db.ListChangeoverNodeTasksByStation(mustActiveChangeover(t, db, proc), station)
	testutil.MustNoErr(t, err, "the tasks")
	for _, task := range tasks {
		t.Logf("task %s: situation %s state %s note %q", task.NodeName, task.Situation, task.State, task.SkipNote)
	}
}

// TestCutoverRefusalShots photographs, at the kiosk's 1280x800, the station's
// CUTOVER pressed on a stale screen: the board shows a changeover open,
// another door cancels it, and the operator presses CUTOVER and CONFIRM
// CUTOVER. The toast is the door's answer.
//
//	cutover-stale-1280.png    the board after the cancel: CUTOVER still drawn
//	cutover-refused-1280.png  CONFIRM CUTOVER pressed: the door's answer
//
// The page is real (a synthetic line), with the stand-in stream, so the page
// does not hear of the cancel. Each Chrome run cancels the changeover, so each
// run opens one first. Run:
//
//	cd shingo-edge && TOAST_SHOTS_OUT=<dir> go test -tags shots -count=1 \
//	    -run '^TestCutoverRefusalShots$' -v ./www/
func TestCutoverRefusalShots(t *testing.T) {
	t.Parallel()
	out := os.Getenv("TOAST_SHOTS_OUT")
	if out == "" {
		t.Skip("TOAST_SHOTS_OUT not set")
	}
	chrome := chromeBinary()
	if chrome == "" {
		t.Fatal("no Chrome binary: set COMPOSER_SHOTS_CHROME")
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", out, err)
	}
	db := testdb.Open(t)
	cfg := config.Defaults()
	cfg.StationUID = "shots.cutover"
	eng := engine.New(engine.Config{AppConfig: cfg, DB: db, LogFunc: t.Logf})
	eng.SetPayloadBinTypes(nil)
	eng.Start()
	t.Cleanup(eng.Stop)
	shotsCore(t, eng, nothingComing(t))

	proc, err := db.CreateProcess("SYN-CUT-LINE", "a line changing over", "", "", false)
	testutil.MustNoErr(t, err, "the process")
	station, err := db.CreateOperatorStation(stations.Input{ProcessID: proc, Code: "SYN-CUT-ST", Name: "SYN Cut Station",
		Sequence: 1, Enabled: true})
	testutil.MustNoErr(t, err, "the station")
	if _, err := db.CreateProcessNode(processes.NodeInput{ProcessID: proc, CoreNodeName: "SYN-CUT-01", Code: "SYN-CUT-01",
		Name: "SYN-CUT-01", Sequence: 1, Enabled: true, OperatorStationID: &station}); err != nil {
		t.Fatalf("the position: %v", err)
	}
	from, err := db.CreateStyle("SYN-CUT-A", "running", proc)
	testutil.MustNoErr(t, err, "style A")
	to, err := db.CreateStyle("SYN-CUT-B", "next", proc)
	testutil.MustNoErr(t, err, "style B")
	testutil.MustNoErr(t, db.SetActiveStyle(proc, &from), "style A running")
	for _, c := range []struct {
		style int64
		part  string
	}{{from, "SYN-CUT-PA"}, {to, "SYN-CUT-PB"}} {
		if _, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, domain.NodeClaimInput{StyleID: c.style,
			CoreNodeName: "SYN-CUT-01", Role: protocol.ClaimRoleConsume, SwapMode: protocol.SwapModeTwoRobot,
			PayloadCode: c.part, UOPCapacity: 40, InboundSource: "SYN-CUT-SRC", InboundStaging: "SYN-CUT-STG",
			OutboundDestination: "SYN-CUT-OUT"}); err != nil {
			t.Fatalf("claim on style %d: %v", c.style, err)
		}
	}
	// open is the changeover each Chrome run cancels: started again when none
	// is open.
	open := func() {
		t.Helper()
		if co, err := db.GetActiveProcessChangeover(proc); err == nil && co != nil {
			return
		}
		if _, err := eng.StartProcessChangeover(proc, to, "shots", ""); err != nil {
			t.Fatalf("START: %v", err)
		}
	}

	router := shotsRouter(t, eng)
	srv := shotsServer(t, router, func(mux *http.ServeMux) {
		mux.HandleFunc("/__shots/cut-driver.js", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			fmt.Fprintf(w, cutoverShotDriver, r.URL.Query().Get("shot"), proc)
		})
		mux.HandleFunc("/operator/station/", func(w http.ResponseWriter, r *http.Request) {
			plain := r.Clone(r.Context())
			plain.Header.Del("Accept-Encoding")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, plain)
			page := rec.Body.String()
			if !strings.Contains(page, "</body>") {
				t.Errorf("the station page has no </body> to put the driver before:\n%.400s", page)
			}
			page = strings.Replace(page, "</body>", `<script src="/__shots/cut-driver.js?shot=`+r.URL.Query().Get("shot")+`"></script></body>`, 1)
			for k, v := range rec.Header() {
				if k != "Content-Length" && k != "Etag" {
					w.Header()[k] = v
				}
			}
			w.WriteHeader(rec.Code)
			_, _ = w.Write([]byte(page))
		})
	})

	for _, s := range []struct{ shot, file string }{
		{"stale", "cutover-stale-1280.png"},
		{"refused", "cutover-refused-1280.png"},
	} {
		u := fmt.Sprintf("%s/operator/station/%d?shot=%s", srv.URL, station, s.shot)
		target := filepath.Join(out, s.file)
		_ = os.Remove(target)
		open()
		shotChrome(t, chrome, out, u, "--screenshot="+target)
		info, err := os.Stat(target)
		if err != nil || info.Size() < 10_000 {
			t.Fatalf("%s missing or blank: %v", target, err)
		}
		open()
		dom := shotChrome(t, chrome, out, u, "--dump-dom")
		if !strings.Contains(dom, `data-shot-done="`+s.shot+`"`) {
			t.Errorf("%s: the driver did not finish (no data-shot-done)", s.shot)
		}
		t.Logf("wrote %s (%d bytes); toasts up: %s", target, info.Size(), toastsUp(dom))
	}
}

// cutoverShotDriver is TestCutoverRefusalShots's page driver (after the
// stand-in stream), with the shot's name at %[1]q and the process at %[2]d.
// Once the board has drawn (2.5 s of virtual time) it cancels the changeover
// through the cancel door, as another screen would; the refused shot then
// presses CUTOVER and CONFIRM CUTOVER and waits for the answer.
const cutoverShotDriver = shotStream + `(function () {
  var still = document.createElement('style');
  still.textContent = '*, *::before, *::after { animation: none !important; transition: none !important; }';
  document.head.appendChild(still);
  var shot = %[1]q, pid = %[2]d;
  var done = function () { document.body.setAttribute('data-shot-done', shot); };
  var wait = function (ms) { return new Promise(function (r) { setTimeout(r, ms); }); };
  setTimeout(async function () {
    await fetch('/api/processes/' + pid + '/changeover/cancel', { method: 'POST',
      headers: { 'Content-Type': 'application/json' }, body: '{}' });
    if (shot !== 'refused') { done(); return; }
    var cut = document.querySelector('.os-header-btn.cutover');
    if (!cut) { document.body.setAttribute('data-shot-error', 'no CUTOVER drawn'); done(); return; }
    cut.click();
    await wait(400);
    var ok = document.querySelector('.os-co-picker-btn:not(.cancel)');
    if (ok) ok.click();
    await wait(1500);
    done();
  }, 2500);
})();
`

// mustActiveChangeover is the process's open changeover's id.
func mustActiveChangeover(t *testing.T, db interface {
	GetActiveProcessChangeover(int64) (*processes.Changeover, error)
}, processID int64) int64 {
	t.Helper()
	co, err := db.GetActiveProcessChangeover(processID)
	if err != nil || co == nil {
		t.Fatalf("no active changeover on process %d: %v", processID, err)
	}
	return co.ID
}

// changeoverShotDriver is TestChangeoverButtonsShots's page driver (after the
// stand-in stream), with the shot's name at %[1]q and the tool-change
// position's process node at %[2]d. Animations and transitions are held still
// (headless Chrome's virtual time does not run them, so a fading card is
// caught at its start). Once the page has drawn (2.5 s of virtual time) the
// card shot opens the position's card through the station's own module.
const changeoverShotDriver = shotStream + `(function () {
  var still = document.createElement('style');
  still.textContent = '*, *::before, *::after { animation: none !important; transition: none !important; }';
  document.head.appendChild(still);
  var shot = %[1]q, node = %[2]d;
  var done = function () { document.body.setAttribute('data-shot-done', shot); };
  setTimeout(async function () {
    if (shot !== 'card') { done(); return; }
    var modal = await import('/static/operator-station/operator-modal.js');
    modal.openModal(node);
    setTimeout(done, 800);
  }, 2500);
})();
`

// TestChangeoverConfirmShots photographs what a changeover's START and CANCEL
// ask of a person, and what the station and the Changeover page show while
// Core acts: the station at the kiosk's 1280x800, the Changeover page at a
// desktop's 1440x900, each file named in the table below. The lines are
// synthetic; the pages, templates, modules and engine are the real Edge's;
// Core is shotsCore, answering each line's asks as its coPlay says. Each
// picture is one Chrome run: coShotDriver taps, then posts the text on the
// glass to /__shots/seen, which the table's want and never are read against.
// Run:
//
//	cd shingo-edge && TOAST_SHOTS_OUT=<dir> go test -tags shots -count=1 \
//	    -run '^TestChangeoverConfirmShots$' -v ./www/
func TestChangeoverConfirmShots(t *testing.T) {
	t.Parallel()
	out := os.Getenv("TOAST_SHOTS_OUT")
	if out == "" {
		t.Skip("TOAST_SHOTS_OUT not set")
	}
	chrome := chromeBinary()
	if chrome == "" {
		t.Fatal("no Chrome binary: set COMPOSER_SHOTS_CHROME")
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", out, err)
	}
	db := testdb.Open(t)
	cfg := config.Defaults()
	cfg.StationUID = "shots.confirm"
	eng := engine.New(engine.Config{AppConfig: cfg, DB: db, LogFunc: t.Logf})
	eng.SetPayloadBinTypes(nil)
	eng.Start()
	t.Cleanup(eng.Stop)

	// coPlay is how Core answers one line's asks: the orders its look names
	// for START and for CANCEL, and each act's answer: "" leaves it out, "ok"
	// does it (ending nothing, sending actOrders home), any other words refuse
	// it with that sentence.
	type coPlay struct {
		look, cancelLook []protocol.ChangeoverOrder
		act, cancelAct   string
		actOrders        []protocol.ChangeoverOrder
	}
	var mu sync.Mutex
	plays := map[string]*coPlay{}
	play := func(process string, set func(p *coPlay)) {
		mu.Lock()
		defer mu.Unlock()
		if plays[process] == nil {
			plays[process] = &coPlay{}
		}
		set(plays[process])
	}
	coreHeard(t, eng)
	shotsCore(t, eng, func(kind string, ask protocol.ChangeoverAsk) *protocol.EdgeAnswer {
		mu.Lock()
		var p coPlay
		if plays[ask.Process] != nil {
			p = *plays[ask.Process]
		}
		mu.Unlock()
		got := protocol.ChangeoverOrders{Process: ask.Process, Changeover: ask.Changeover, OnlyOrigin: ask.OnlyOrigin}
		act := p.act
		if ask.OnlyOrigin {
			act = p.cancelAct
		}
		switch {
		case kind == protocol.AskChangeoverLook && ask.OnlyOrigin:
			got.Orders = p.cancelLook
		case kind == protocol.AskChangeoverLook:
			got.Orders = p.look
		case act == "":
			return nil
		case act == "ok":
			got.Orders = p.actOrders
		default:
			return &protocol.EdgeAnswer{Kind: kind, Status: protocol.AnswerRefused, Sentence: act}
		}
		raw, err := json.Marshal(got)
		if err != nil {
			t.Errorf("encode Core's answer: %v", err)
			return nil
		}
		return &protocol.EdgeAnswer{Kind: kind, Status: protocol.AnswerOK, Body: raw}
	})

	// A line: its process, stations and positions, styles A (running) and B,
	// a two-robot swap claim on each, and a staged order with its robot at
	// each position that names one.
	type coPos struct {
		node, from, to string
		station        int
		robot          string
	}
	type coLine struct {
		name     string
		proc, to int64
		stations []int64
		nodes    map[string]int64
		uuids    map[string]string // a robot's order
	}
	seq := 0
	seedLine := func(name string, stationCount int, positions ...coPos) *coLine {
		t.Helper()
		l := &coLine{name: name, nodes: map[string]int64{}, uuids: map[string]string{}}
		var err error
		l.proc, err = db.CreateProcess(name, "a line changing over", "", "", false)
		testutil.MustNoErr(t, err, name)
		for i := 1; i <= stationCount; i++ {
			st, err := db.CreateOperatorStation(stations.Input{ProcessID: l.proc, Code: fmt.Sprintf("%s-ST%d", name, i),
				Name: fmt.Sprintf("%s Station %d", name, i), Sequence: i, Enabled: true})
			testutil.MustNoErr(t, err, name+"'s station")
			l.stations = append(l.stations, st)
		}
		from, err := db.CreateStyle(name+"-A", "running", l.proc)
		testutil.MustNoErr(t, err, name+"'s style A")
		l.to, err = db.CreateStyle(name+"-B", "next", l.proc)
		testutil.MustNoErr(t, err, name+"'s style B")
		testutil.MustNoErr(t, db.SetActiveStyle(l.proc, &from), name+" runs A")
		for i, p := range positions {
			id, err := db.CreateProcessNode(processes.NodeInput{ProcessID: l.proc, CoreNodeName: p.node, Code: p.node,
				Name: p.node, Sequence: i + 1, Enabled: true, OperatorStationID: &l.stations[p.station]})
			testutil.MustNoErr(t, err, p.node)
			l.nodes[p.node] = id
			for _, c := range []struct {
				style int64
				part  string
			}{{from, p.from}, {l.to, p.to}} {
				if _, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, domain.NodeClaimInput{StyleID: c.style,
					CoreNodeName: p.node, Role: protocol.ClaimRoleConsume, SwapMode: protocol.SwapModeTwoRobot,
					PayloadCode: c.part, UOPCapacity: 40, InboundSource: "SYN-SRC", InboundStaging: p.node + "-STG",
					OutboundDestination: "SYN-OUT"}); err != nil {
					t.Fatalf("claim %s on style %d: %v", p.node, c.style, err)
				}
			}
			if p.robot == "" {
				continue
			}
			seq++
			uuid := fmt.Sprintf("5a1f0c2e-0000-4000-8000-%012d", 100+seq)
			oid, err := db.CreateOrder(uuid, orders.TypeRetrieve, &id, false, 1, p.node, "", "SYN-MARKET",
				protocol.Height{}, false, p.from, "", "")
			testutil.MustNoErr(t, err, p.node+"'s order")
			if _, err := db.DB.Exec(`UPDATE orders SET status = ?, core_version = 1, robot_id = ? WHERE id = ?`,
				string(protocol.StatusStaged), p.robot, oid); err != nil {
				t.Fatalf("%s's order staged with %s: %v", p.node, p.robot, err)
			}
			l.uuids[p.robot] = uuid
		}
		return l
	}
	home := func(l *coLine, robot, node, verdict string) protocol.ChangeoverOrder {
		uuid := l.uuids[robot]
		if uuid == "" {
			uuid = "5a1f0c2e-0000-4000-8000-0000000000ff" // a leg of the changeover's own
		}
		return protocol.ChangeoverOrder{OrderUUID: uuid, Node: node, Robot: robot, Verdict: verdict}
	}
	// startedTasks is START (confirmed) on l, and its node tasks by position.
	startedTasks := func(l *coLine) map[string]processes.NodeTask {
		t.Helper()
		co, err := eng.StartProcessChangeover(l.proc, l.to, "shots", "")
		testutil.MustNoErr(t, err, l.name+"'s START")
		tasks, err := db.ListChangeoverNodeTasks(co.ID)
		testutil.MustNoErr(t, err, l.name+"'s tasks")
		out := map[string]processes.NodeTask{}
		for _, task := range tasks {
			out[task.NodeName] = task
		}
		return out
	}
	sqlExec := func(what, q string, args ...any) {
		t.Helper()
		if _, err := db.DB.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}

	// ownLeg is a leg of l's open changeover's own (its episode's origin)
	// staged at node with robot: a CANCEL is not finished while it is in
	// process, so Core's refusal and the pending notice are what the glass
	// shows.
	ownLeg := func(l *coLine, node, robot string) {
		t.Helper()
		co, err := db.GetActiveProcessChangeover(l.proc)
		testutil.MustNoErr(t, err, l.name+"'s changeover")
		origin, err := db.GetChangeoverOriginID(co.ID)
		testutil.MustNoErr(t, err, l.name+"'s episode")
		seq++
		uuid := fmt.Sprintf("5a1f0c2e-0000-4000-8000-%012d", 100+seq)
		id := l.nodes[node]
		oid, err := db.CreateOrder(uuid, orders.TypeComplex, &id, false, 1, node, "", "SYN-MARKET",
			protocol.Height{}, true, "", origin, protocol.OriginClassAttached)
		testutil.MustNoErr(t, err, node+"'s leg of the changeover's own")
		sqlExec(node+"'s own leg staged", `UPDATE orders SET status = ?, core_version = 1, robot_id = ? WHERE id = ?`,
			string(protocol.StatusStaged), robot, oid)
		l.uuids[robot] = uuid
	}

	l1 := seedLine("SYN-L1", 1, coPos{"SYN-L1-01", "SYN-PA1", "SYN-PB1", 0, "AMR-11"},
		coPos{"SYN-L1-02", "SYN-PA2", "SYN-PB2", 0, "AMR-12"})
	l2 := seedLine("SYN-L2", 3, coPos{"SYN-L2-01", "SYN-PA1", "SYN-PB1", 0, "AMR-21"},
		coPos{"SYN-L2-02", "SYN-PA2", "SYN-PB2", 1, "AMR-22"}, coPos{"SYN-L2-03", "SYN-PA3", "SYN-PA3", 1, ""},
		coPos{"SYN-L2-04", "SYN-PA4", "SYN-PA4", 2, ""})
	l3 := seedLine("SYN-L3", 1, coPos{"SYN-L3-01", "SYN-PA1", "SYN-PB1", 0, "AMR-31"},
		coPos{"SYN-L3-02", "SYN-PA2", "SYN-PB2", 0, "AMR-32"})
	l4 := seedLine("SYN-L4", 1, coPos{"SYN-L4-01", "SYN-PA1", "SYN-PB1", 0, ""},
		coPos{"SYN-L4-02", "SYN-PA2", "SYN-PB2", 0, ""}, coPos{"SYN-L4-03", "SYN-PA3", "SYN-PA3", 0, ""})
	l5 := seedLine("SYN-L5", 1, coPos{"SYN-L5-01", "SYN-PA1", "SYN-PB1", 0, ""})
	l6 := seedLine("SYN-L6", 1, coPos{"SYN-L6-01", "SYN-PA1", "SYN-PB1", 0, "AMR-61"})
	l7 := seedLine("SYN-L7", 1, coPos{"SYN-L7-01", "SYN-PA1", "SYN-PB1", 0, ""}, coPos{"SYN-L7-02", "SYN-PA2", "SYN-PB2", 0, ""})
	l8 := seedLine("SYN-L8", 1, coPos{"SYN-L8-01", "SYN-PA1", "SYN-PB1", 0, ""}, coPos{"SYN-L8-02", "SYN-PA1", "SYN-PB1", 0, ""})
	const refusal = "the robot system did not take the cancel"
	const waitWhy = "SYN-L6-01: style SYN-L6-B has no Outbound destination"
	const noSource = "the entering style's Inbound source"
	// Core's reason for a set-down bin's hold, as Core words it (holdSetDownBin).
	heldWhy := "set down at SYN-L4-02-STG; its robot AMR-42 did not read idle within the " +
		protocol.FormatDuration(2*time.Hour) + " window"

	var seenMu sync.Mutex
	seen := map[string]string{}
	router := shotsRouter(t, eng)
	withDriver := func(w http.ResponseWriter, r *http.Request) {
		plain := r.Clone(r.Context())
		plain.Header.Del("Accept-Encoding")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, plain)
		page := rec.Body.String()
		if !strings.Contains(page, "</body>") {
			t.Errorf("%s has no </body> to put the driver before:\n%.400s", r.URL.Path, page)
		}
		page = strings.Replace(page, "</body>", `<script src="/__shots/start-driver.js?`+
			html.EscapeString(r.URL.RawQuery)+`"></script></body>`, 1)
		for k, v := range rec.Header() {
			if k != "Content-Length" && k != "Etag" {
				w.Header()[k] = v
			}
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write([]byte(page))
	}
	srv := shotsServer(t, router, func(mux *http.ServeMux) {
		mux.HandleFunc("/__shots/start-driver.js", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			q := r.URL.Query()
			fmt.Fprintf(w, coShotDriver, q.Get("shot"), q.Get("cfg"), q.Get("file"))
		})
		mux.HandleFunc("/__shots/seen", func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("the driver's text: %v", err)
			}
			seenMu.Lock()
			seen[r.URL.Query().Get("file")] = string(body)
			seenMu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		})
		mux.HandleFunc("/changeover", withDriver)
		mux.HandleFunc("/operator/station/", withDriver)
	})

	shots := []struct {
		file        string
		line        *coLine
		desk        bool   // the Changeover page at 1440x900, else the station at 1280x800
		shot, hash  string // coShotDriver's steps; the station's #compose=
		node, robot string // the card the steps open; the robot Core's update takes off its wait
		before      func()
		want, never []string
	}{
		{file: "co-station-card-before-1280.png", line: l1, shot: "card", node: "SYN-L1-01",
			want: []string{"SYN-L1-01", "ROBOT WAITING"}},
		{file: "co-station-start-confirm-1280.png", line: l1, shot: "start", hash: "compose=confirm;style=%d",
			before: func() {
				play(l1.name, func(p *coPlay) {
					p.look = []protocol.ChangeoverOrder{home(l1, "AMR-11", "SYN-L1-01", protocol.ChangeoverRedirect),
						home(l1, "AMR-12", "SYN-L1-02", protocol.ChangeoverRedirect)}
				})
			},
			want: []string{"Confirm the changeover", "2 robots in process. Both will be sent home with their bins.",
				"CONFIRM", "CANCEL"}},
		{file: "co-station-start-confirm-faulted-1280.png", line: l1, shot: "start", hash: "compose=confirm;style=%d",
			before: func() {
				play(l1.name, func(p *coPlay) {
					p.look = []protocol.ChangeoverOrder{home(l1, "AMR-11", "SYN-L1-01", protocol.ChangeoverRedirect),
						home(l1, "AMR-12", "SYN-L1-02", protocol.ChangeoverFaulted)}
				})
			},
			want: []string{"2 robots in process. One will be sent home with its bin. Robot AMR-12 has faulted: " +
				"its job is cancelled and recovery is tried. Get the team lead."}},
		{file: "co-station-start-held-1280.png", line: l1, shot: "held", hash: "compose=confirm;style=%d", robot: "AMR-11",
			before: func() {
				play(l1.name, func(p *coPlay) {
					p.look = []protocol.ChangeoverOrder{home(l1, "AMR-11", "SYN-L1-01", protocol.ChangeoverRedirect),
						home(l1, "AMR-12", "SYN-L1-02", protocol.ChangeoverRedirect)}
				})
			},
			want: []string{"Changeover started", "Robot AMR-11 at SYN-L1-01: fleet accepted",
				"Robot AMR-12 at SYN-L1-02: awaiting fleet"}, never: []string{"SYN-L1-B."}},
		{file: "co-station-window-board-1280.png", line: l1, shot: "board", want: []string{"CANCEL", "CUTOVER"},
			never: []string{"RELEASE"}},
		{file: "co-station-window-card-1280.png", line: l1, shot: "card", node: "SYN-L1-01", never: []string{"RELEASE"}},
		{file: "co-station-going-home-1280.png", line: l1, shot: "board",
			before: func() {
				play(l1.name, func(p *coPlay) {
					p.act = "ok"
					p.actOrders = []protocol.ChangeoverOrder{home(l1, "AMR-11", "SYN-L1-01", protocol.ChangeoverRedirect),
						home(l1, "AMR-12", "SYN-L1-02", protocol.ChangeoverRedirect)}
				})
				for i := 0; i < 200; i++ {
					if o, err := db.GetOrderByUUID(l1.uuids["AMR-11"]); err == nil && o.SentHome {
						return
					}
					time.Sleep(10 * time.Millisecond)
				}
				t.Errorf("Core's act never sent AMR-11 home")
			},
			want: []string{"Robot going home"}},
		{file: "co-station-cancel-ask-1280.png", line: l1, shot: "cancel",
			want: []string{"Cancel changeover to SYN-L1-B?", "Only this changeover's robots are called off. A robot with " +
				"a bin is sent home with it. Other robots keep their jobs.", "CANCEL CHANGEOVER", "KEEP CHANGEOVER"}},
		{file: "co-station-cancel-confirm-1280.png", line: l1, shot: "cancel-confirm",
			before: func() {
				ownLeg(l1, "SYN-L1-01", "AMR-13")
				play(l1.name, func(p *coPlay) {
					p.cancelLook = []protocol.ChangeoverOrder{home(l1, "AMR-13", "SYN-L1-01", protocol.ChangeoverRedirect)}
				})
			},
			want: []string{"Confirm the cancel", "1 robot in process. It will be sent home with its bin.", "CONFIRM",
				"KEEP CHANGEOVER"}},
		{file: "co-station-cancel-refused-1280.png", line: l1, shot: "cancel-sent",
			before: func() { play(l1.name, func(p *coPlay) { p.cancelAct = refusal }) },
			want:   []string{"cannot cancel changeover — Core refused it (" + refusal + "); nothing was changed"},
			never:  []string{"press CANCEL"}},
		{file: "co-station-cancel-pending-1280.png", line: l1, shot: "cancel-sent",
			before: func() { play(l1.name, func(p *coPlay) { p.cancelAct = "" }) },
			want:   []string{"Cancel sent — the changeover is cancelled once its robots in process are clear"},
			never:  []string{"CANCEL sent"}},

		{file: "co-page-start-confirm-1440.png", line: l2, desk: true, shot: "desk-start",
			before: func() {
				play(l2.name, func(p *coPlay) {
					p.look = []protocol.ChangeoverOrder{home(l2, "AMR-21", "SYN-L2-01", protocol.ChangeoverRedirect),
						home(l2, "AMR-22", "SYN-L2-02", protocol.ChangeoverFaulted)}
				})
			},
			want: []string{"Robot AMR-22 has faulted", "CONFIRM", "CANCEL"}},
		{file: "co-page-held-1440.png", line: l2, desk: true, shot: "desk-held",
			want: []string{"Changeover started", "Robot AMR-21 at SYN-L2-01: awaiting fleet",
				"Robot AMR-22 at SYN-L2-02: awaiting fleet (faulted: get the team lead)"}},
		{file: "co-page-waiting-1440.png", line: l2, desk: true, shot: "board",
			want: []string{"Ordered once Core has answered and the robots already in process here are clear", "Skip",
				"SYN-L2 Station 1 0 of 1 position done", "SYN-L2 Station 2 1 of 2 positions done",
				"SYN-L2 Station 3 1 of 1 position done"},
			never: []string{"in_progress", "switched", "Retry"}},
		{file: "co-page-cancel-confirm-1440.png", line: l2, desk: true, shot: "desk-cancel",
			before: func() {
				ownLeg(l2, "SYN-L2-01", "AMR-23")
				play(l2.name, func(p *coPlay) {
					p.cancelLook = []protocol.ChangeoverOrder{home(l2, "AMR-23", "SYN-L2-01", protocol.ChangeoverRedirect)}
				})
			},
			want: []string{"1 robot in process. It will be sent home with its bin.", "CONFIRM", "KEEP CHANGEOVER"}},
		{file: "co-page-cancel-refused-1440.png", line: l2, desk: true, shot: "desk-cancel-sent",
			before: func() { play(l2.name, func(p *coPlay) { p.cancelAct = refusal }) },
			want:   []string{"cannot cancel changeover — Core refused it (" + refusal + "); nothing was changed"},
			never:  []string{"press CANCEL"}},
		{file: "co-page-held-accepted-1440.png", line: l3, desk: true, shot: "desk-held", robot: "AMR-31",
			before: func() {
				play(l3.name, func(p *coPlay) {
					p.look = []protocol.ChangeoverOrder{home(l3, "AMR-31", "SYN-L3-01", protocol.ChangeoverRedirect),
						home(l3, "AMR-32", "SYN-L3-02", protocol.ChangeoverRedirect)}
					p.cancelLook = []protocol.ChangeoverOrder{home(l3, "AMR-33", "SYN-L3-01", protocol.ChangeoverRedirect)}
				})
			},
			want: []string{"Robot AMR-31 at SYN-L3-01: fleet accepted", "Robot AMR-32 at SYN-L3-02: awaiting fleet"}},
		{file: "co-page-cancel-pending-1440.png", line: l3, desk: true, shot: "desk-cancel-sent",
			before: func() { ownLeg(l3, "SYN-L3-01", "AMR-33") },
			want: []string{"Cancel sent — the changeover is cancelled once its robots in process are clear", "cancelling",
				"Being cancelled: it ends once its own robots in process are clear"},
			never: []string{"CANCEL sent", "Setup Done", "Complete Station", "Skip", "Ordered once"}},

		{file: "co-station-footer-1280.png", line: l4, shot: "board",
			before: func() {
				play(l4.name, func(p *coPlay) { p.act = "ok" })
				tasks := startedTasks(l4)
				sqlExec("SYN-L4-01 released", `UPDATE changeover_node_tasks SET state = 'released' WHERE id = ?`,
					tasks["SYN-L4-01"].ID)
				leg := tasks["SYN-L4-02"].NextMaterialOrderID
				if leg == nil {
					t.Fatalf("SYN-L4-02 has no supply leg after Core's act: %+v", tasks["SYN-L4-02"])
				}
				sqlExec("SYN-L4-02's leg failed", `UPDATE orders SET status = 'failed', robot_id = 'AMR-42' WHERE id = ?`, *leg)
				sqlExec("SYN-L4-02 in error", `UPDATE changeover_node_tasks SET state = 'error' WHERE id = ?`,
					tasks["SYN-L4-02"].ID)
				o, err := db.GetOrder(*leg)
				testutil.MustNoErr(t, err, "SYN-L4-02's leg")
				eng.HandleBinReturn(protocol.BinReturn{OrderUUID: o.UUID, BinLabel: "SYN-CART-42",
					PayloadCode: "SYN-PB2", State: protocol.BinReturnHeld, Reason: heldWhy, At: time.Now()})
			},
			want: []string{"SYN-L4-A \u2192 SYN-L4-B [2/3 nodes]"}},
		{file: "co-page-held-notice-1440.png", line: l4, desk: true, shot: "board",
			want:  []string{"Bin SYN-CART-42 held: " + heldWhy, "SYN-L4 Station 1 2 of 3 positions done"},
			never: []string{"held on the robot", "in_progress"}},
		{file: "co-page-history-forced-1440.png", line: l4, desk: true, shot: "board",
			before: func() {
				testutil.MustNoErr(t, eng.SetProcessActiveStyle(l4.proc, &l4.to), "SYN-L4 marked running on B")
			},
			want: []string{"Changeover History", "forced past:"}},

		// A START Core refused is taken back, and the position says so.
		{file: "co-station-start-refused-1280.png", line: l5, shot: "card", node: "SYN-L5-01",
			before: func() {
				play(l5.name, func(p *coPlay) { p.act = refusal })
				if _, err := eng.StartProcessChangeover(l5.proc, l5.to, "shots", ""); err == nil {
					t.Fatal("SYN-L5's START was accepted, want Core's refusal")
				}
			},
			want: []string{"Changeover not started",
				"Cannot start changeover — Core refused it (" + refusal + "); nothing was changed"},
			never: []string{"CUTOVER"}},

		// A waiting position whose plan failed carries the planner's reason
		// (Engine.noteWaiting, through this writer): the reason, never a skip.
		{file: "co-station-waiting-reason-1280.png", line: l6, shot: "card", node: "SYN-L6-01",
			before: func() {
				play(l6.name, func(p *coPlay) {
					p.look = []protocol.ChangeoverOrder{home(l6, "AMR-61", "SYN-L6-01", protocol.ChangeoverRedirect)}
				})
				task := startedTasks(l6)["SYN-L6-01"]
				if task.State != "waiting" {
					t.Fatalf("SYN-L6-01 is %s with Core's act unanswered, want waiting", task.State)
				}
				testutil.MustNoErr(t, db.SetChangeoverNodeTaskSkipNote(task.ID, waitWhy), "SYN-L6-01's reason")
			},
			never: []string{"Auto-skipped"}},
		{file: "co-page-waiting-reason-1440.png", line: l6, desk: true, shot: "board",
			want: []string{waitWhy, "Ordered once Core has answered and the robots already in process here are clear"}},
		// Taken by the changeover and never ordered: its reason, Retry and Skip.
		{file: "co-page-not-ordered-1440.png", line: l6, desk: true, shot: "board",
			before: func() {
				co, err := db.GetActiveProcessChangeover(l6.proc)
				testutil.MustNoErr(t, err, "SYN-L6's changeover")
				task, err := db.GetChangeoverNodeTaskByNode(co.ID, l6.nodes["SYN-L6-01"])
				testutil.MustNoErr(t, err, "SYN-L6-01's task")
				ok, err := db.ClaimWaitingNodeTask(task.ID, domain.NodeTaskSwapRequired)
				testutil.MustNoErr(t, err, "take SYN-L6-01")
				if !ok {
					t.Fatalf("SYN-L6-01 is %s, want it waiting to be taken", task.State)
				}
				testutil.MustNoErr(t, db.SetChangeoverNodeTaskSkipNote(task.ID, waitWhy), "SYN-L6-01's reason")
			},
			want: []string{waitWhy, "Not ordered yet", "Retry", "Skip"}},
		// The entering style's row was stored with no source: START goes on and
		// orders for the other position alone.
		{file: "co-page-no-source-1440.png", line: l7, desk: true, shot: "board",
			before: func() {
				sqlExec("SYN-L7-01's source blanked", `UPDATE style_node_claims SET inbound_source = ''
					WHERE style_id = ? AND core_node_name = 'SYN-L7-01'`, l7.to)
				play(l7.name, func(p *coPlay) { p.act = "ok" })
				if task := startedTasks(l7)["SYN-L7-01"]; task.State != domain.NodeTaskError {
					t.Fatalf("SYN-L7-01 is %s with no source to fetch from, want error", task.State)
				}
			},
			want: []string{noSource, "Retry", "Skip", "Robots ordered: in progress"}},
		{file: "co-station-no-source-1280.png", line: l7, shot: "card", node: "SYN-L7-01",
			want:  []string{"Changeover: swap - error", "Changeover stopped here", noSource, "Retry or Skip it on the Changeover page."},
			never: []string{"Step skipped"}},
		// The side of a Sequential pair the line runs on: no order until the
		// partner has its new bin, and no Retry, which would be refused.
		{file: "co-page-held-side-1440.png", line: l8, desk: true, shot: "board",
			before: func() {
				for own, partner := range map[string]string{"SYN-L8-01": "SYN-L8-02", "SYN-L8-02": "SYN-L8-01"} {
					sqlExec(own+"'s claims made Sequential", `UPDATE style_node_claims SET swap_mode = 'sequential',
						inbound_staging = '', paired_core_node = ? WHERE core_node_name = ?`, partner, own)
					_, err := db.EnsureProcessNodeRuntime(l8.nodes[own])
					testutil.MustNoErr(t, err, own+"'s runtime")
					testutil.MustNoErr(t, db.SetActivePull(l8.nodes[own], own == "SYN-L8-01"), own+"'s pull")
				}
				play(l8.name, func(p *coPlay) { p.act = "ok" })
				if task := startedTasks(l8)["SYN-L8-01"]; task.State != domain.NodeTaskSwapRequired {
					t.Fatalf("SYN-L8-01 is %s, want it held for SYN-L8-02", task.State)
				}
			},
			want:  []string{"Ordered once SYN-L8-02 has its new bin", "Skip"},
			never: []string{"Not ordered yet", "Retry"}},
		{file: "co-page-held-side-error-1440.png", line: l8, desk: true, shot: "board",
			before: func() {
				co, err := db.GetActiveProcessChangeover(l8.proc)
				testutil.MustNoErr(t, err, "SYN-L8's changeover")
				task, err := db.GetChangeoverNodeTaskByNode(co.ID, l8.nodes["SYN-L8-01"])
				testutil.MustNoErr(t, err, "SYN-L8-01's task")
				testutil.MustNoErr(t, db.UpdateChangeoverNodeTaskState(task.ID, domain.NodeTaskError), "SYN-L8-01 in error")
				testutil.MustNoErr(t, db.SetChangeoverNodeTaskSkipNote(task.ID, noSource), "SYN-L8-01's reason")
			},
			want:  []string{noSource, "Retry once SYN-L8-02 has its new bin", "Skip"},
			never: []string{"Ordered once"}},
	}
	for _, s := range shots {
		if s.before != nil {
			s.before()
		}
		cfgJSON, err := json.Marshal(map[string]any{"style": s.line.to, "node": s.line.nodes[s.node],
			"accept": s.line.uuids[s.robot]})
		testutil.MustNoErr(t, err, "the driver's config")
		q := url.Values{"shot": {s.shot}, "file": {s.file}, "cfg": {string(cfgJSON)}}.Encode()
		u, size := fmt.Sprintf("%s/operator/station/%d?%s", srv.URL, s.line.stations[0], q), [2]int{1280, 800}
		if s.desk {
			u, size = fmt.Sprintf("%s/changeover?process=%d&%s", srv.URL, s.line.proc, q), [2]int{1440, 900}
		}
		if s.hash != "" {
			u += "#" + fmt.Sprintf(s.hash, s.line.to)
		}
		target := filepath.Join(out, s.file)
		_ = os.Remove(target)
		shotChrome(t, chrome, out, u, fmt.Sprintf("--window-size=%d,%d", size[0], size[1]),
			"--screenshot="+target)
		raw, err := os.ReadFile(target)
		if err != nil || len(raw) < 10_000 {
			t.Fatalf("%s missing or blank: %v", target, err)
		}
		if c, err := png.DecodeConfig(bytes.NewReader(raw)); err != nil || c.Width != size[0] || c.Height != size[1] {
			t.Errorf("%s: %dx%d (%v), want %dx%d", s.file, c.Width, c.Height, err, size[0], size[1])
		}
		seenMu.Lock()
		glass, ok := seen[s.file]
		seenMu.Unlock()
		if !ok {
			t.Errorf("%s: the driver never finished", s.file)
			continue
		}
		for _, line := range strings.Split(glass, "\n") {
			if strings.HasPrefix(line, "DRIVER: ") {
				t.Errorf("%s: %s", s.file, line)
			}
		}
		for _, w := range s.want {
			if !strings.Contains(glass, w) {
				t.Errorf("%s: the glass does not say %q", s.file, w)
			}
		}
		for _, n := range s.never {
			if strings.Contains(glass, n) {
				t.Errorf("%s: the glass says %q", s.file, n)
			}
		}
		if err := os.WriteFile(strings.TrimSuffix(target, ".png")+".txt", []byte(glass), 0o644); err != nil {
			t.Errorf("keep the glass's text: %v", err)
		}
		t.Logf("wrote %s (%d bytes)", target, len(raw))
	}
}

// coShotDriver is TestChangeoverConfirmShots's page driver (after the
// stand-in stream), with the steps' name at %[1]q, their config (the target
// style, the card's process node, the order Core's update takes off its wait)
// at %[2]s and the picture's file at %[3]q. Animations and transitions are
// held still. Once the page has drawn (1.5 s of virtual time) it runs the
// steps through the page's own buttons, then posts the text on the glass (a
// step that failed, or a screen past its edge or with a name broken across
// lines, says so first) and marks the page done.
const coShotDriver = shotStream + `(function () {
  var still = document.createElement('style');
  still.textContent = '*, *::before, *::after { animation: none !important; transition: none !important; }';
  document.head.appendChild(still);
  var shot = %[1]q, cfg = %[2]s, file = %[3]q;
  var wait = function (ms) { return new Promise(function (r) { setTimeout(r, ms); }); };
  var find = function (sel, text) {
    return Array.prototype.find.call(document.querySelectorAll(sel), function (b) {
      return text === undefined || b.textContent.trim() === text;
    });
  };
  var until = async function (what, fn) {
    for (var i = 0; i < 40; i++) { var v = fn(); if (v) return v; await wait(50); }
    throw new Error('never saw ' + what);
  };
  var says = function (text) { return function () { return document.body.innerText.indexOf(text) >= 0; }; };
  var tap = async function (sel, text) {
    (await until(sel + (text ? ' ' + text : ''), function () { return find(sel, text); })).click();
  };
  var accept = function () {
    if (!cfg.accept) return;
    (window.__shotStreams || []).forEach(function (s) {
      s.emit('order-update', { order_uuid: cfg.accept, new_status: 'in_transit' });
    });
  };
  var steps = {
    board: async function () {},
    card: async function () {
      (await import('/static/operator-station/operator-modal.js')).openModal(cfg.node);
      await wait(500);
    },
    start: async function () {
      await tap('[data-act="start"]');
      await until('the confirm', function () { return find('[data-act="coconfirm"]'); });
    },
    held: async function () {
      await steps.start();
      await tap('[data-act="coconfirm"]');
      await until('the held robots', function () { return find('#os-comp-held li'); });
      accept();
    },
    cancel: async function () {
      await tap('.os-header-btn.cancel-changeover');
      await until('the question', says('KEEP CHANGEOVER'));
    },
    'cancel-confirm': async function () {
      await steps.cancel();
      await tap('.os-co-picker-btn', 'CANCEL CHANGEOVER');
      await until('the confirm', says('Confirm the cancel'));
    },
    'cancel-sent': async function () {
      await steps['cancel-confirm']();
      await tap('.os-co-picker-btn', 'CONFIRM');
      await until('the outcome', function () { return find('.notice-text'); });
    },
    'desk-start': async function () {
      var sel = await until('the style picker', function () { return find('#co-to-style'); });
      sel.value = String(cfg.style);
      await tap('[data-action="startProcessChangeover"]');
      await until('the confirm', function () { return find('[data-layer-ok]', 'CONFIRM'); });
    },
    'desk-held': async function () {
      await steps['desk-start']();
      await tap('[data-layer-ok]', 'CONFIRM');
      await until('the held robots', function () { return find('ul.co-held li'); });
      accept();
    },
    'desk-cancel': async function () {
      await tap('[data-action="cancelProcessChangeover"]');
      await tap('[data-layer-ok]');
      await until('the confirm', function () { return find('[data-layer-ok]', 'CONFIRM'); });
    },
    'desk-cancel-sent': async function () {
      await steps['desk-cancel']();
      await tap('[data-layer-ok]', 'CONFIRM');
      await until('the outcome', function () { return find('.notice-text'); });
    },
  };
  // What a screen must not do at its size: run past the screen's right edge,
  // put a station dialog's button below its bottom edge, show the station's
  // CONFIRM without Core's sentence above it at 20 px (read at arm's length),
  // or break a one-word cell (a style's or a node's name) across lines.
  var unfit = function () {
    var out = [], w = window.innerWidth, h = window.innerHeight;
    document.querySelectorAll('#os-header *, #os-footer *, .os-node-btn, main *, .card *').forEach(function (n) {
      var r = n.getBoundingClientRect();
      if (r.width > 0 && r.right > w + 1) out.push('past the right edge: ' + JSON.stringify(n.textContent.trim().slice(0, 30)));
    });
    document.querySelectorAll('.os-co-picker button, .os-comp-card button').forEach(function (n) {
      var r = n.getBoundingClientRect();
      if (r.width > 0 && (r.bottom > h + 1 || r.right > w + 1)) {
        out.push('a dialog button off the screen: ' + JSON.stringify(n.textContent.trim().slice(0, 30)));
      }
    });
    if (find('.os-co-picker-btn, .os-comp-acts button', 'CONFIRM')) {
      var big = Array.prototype.some.call(document.querySelectorAll('.os-confirm-sentence'), function (n) {
        return n.textContent.trim() && parseFloat(getComputedStyle(n).fontSize) >= 20;
      });
      if (!big) out.push('a CONFIRM with no confirm sentence at 20 px or more');
    }
    document.querySelectorAll('td').forEach(function (td) {
      var t = td.textContent.trim(), walk = document.createTreeWalker(td, NodeFilter.SHOW_TEXT), tn;
      if (!t || /\s/.test(t)) return;
      while ((tn = walk.nextNode())) {
        var tops = {}, rg = document.createRange();
        rg.selectNodeContents(tn);
        Array.prototype.forEach.call(rg.getClientRects(), function (r) { if (r.width > 0) tops[Math.round(r.top)] = 1; });
        if (Object.keys(tops).length > 1) out.push('broken across lines: ' + JSON.stringify(t));
      }
    });
    return out.slice(0, 3).map(function (s) { return 'DRIVER: ' + s + '\n'; }).join('');
  };
  setTimeout(async function () {
    var err = '';
    try { await steps[shot](); } catch (e) { err = 'DRIVER: ' + ((e && e.message) || e) + '\n'; }
    await wait(400);
    err += unfit();
    await fetch('/__shots/seen?file=' + encodeURIComponent(file), { method: 'POST', body: err + document.body.innerText });
    document.body.setAttribute('data-shot-done', shot);
  }, 1500);
})();
`
