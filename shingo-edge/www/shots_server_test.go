//go:build shots

package www

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/debuglog"
	"shingo/protocol/testutil"
	"shingoedge/engine"
)

// shots_server_test.go — what the shots-tagged harnesses share: the real
// router served on a loopback port as a logged-in admin, the Chrome binary,
// and the scan of Chrome's log for a renderer that died.

// shotsRouter is the engine's real router, stopped when the test ends.
func shotsRouter(t *testing.T, eng *engine.Engine) http.Handler {
	t.Helper()
	dbg, err := debuglog.New(64, nil)
	testutil.MustNoErr(t, err, "debuglog")
	_, router, stop := NewRouter(eng, dbg, nil)
	t.Cleanup(stop)
	return router
}

// shotsServer serves router on a loopback port, with the harness's own pages
// (mount, may be nil) beside it, and logs in once so every request carries an
// admin's session. Closed when the test ends.
func shotsServer(t *testing.T, router http.Handler, mount func(mux *http.ServeMux)) *httptest.Server {
	t.Helper()
	// /events answers 204 here: an EventSource that is left open is a pending
	// network request, and headless Chrome's virtual-time budget waits on
	// pending requests forever, so the screenshot never fires. A 204 closes
	// the EventSource without a retry; the picture is drawn from the view
	// fetch and never needed the stream.
	mux := http.NewServeMux()
	mux.HandleFunc("/events", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	// The frame driver (real_cells_shots_test.go): any real page, measured by
	// the overlap check. Every shots test may measure what it photographs.
	mux.HandleFunc("/__shots/frame", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(shotFrameDriver(r.URL.Query())))
	})
	if mount != nil {
		mount(mux)
	}
	mux.Handle("/", router)

	// The desktop page is admin-gated and headless Chrome has no flag for a
	// cookie or a header. This shim adds the session cookie from a real /login
	// round trip against this router, so the real handler renders the page
	// behind the real middleware; only the browser's missing cookie jar is
	// worked around.
	var adminCookie *http.Cookie
	authed := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if adminCookie != nil && r.URL.Path != "/login" {
			r.AddCookie(adminCookie)
		}
		mux.ServeHTTP(w, r)
	})
	srv := httptest.NewServer(authed)
	t.Cleanup(srv.Close)

	// The first login creates the admin user (handleLogin). The client does not
	// follow redirects: handleLogin sets the session on its 303, and a followed
	// redirect lands, cookieless, back on /login, so resp.Cookies() would read
	// that last hop and come back empty.
	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	if resp, err := noFollow.PostForm(srv.URL+"/login", url.Values{
		"username": {"shots"}, "password": {"shots"},
	}); err == nil {
		for _, c := range resp.Cookies() {
			adminCookie = c
		}
		resp.Body.Close()
	}
	if adminCookie == nil {
		t.Fatal("no session cookie from /login — the desktop shots would photograph the login page")
	}
	return srv
}

// coreHeard is a shots harness's Core heard since the Edge started: a bins copy
// held, with no bin in it, and an ack. Until then the station's sign reads
// "Bins not known yet" and START is grey.
func coreHeard(t *testing.T, eng *engine.Engine) {
	t.Helper()
	snap := protocol.NodeBinsSnapshot{Rows: []protocol.NodeBinsRow{}, Groups: []protocol.NodeBinsGroup{}}
	var err error
	if snap.Digest, err = protocol.NodeBinsDigest(snap); err != nil {
		t.Fatalf("the bins copy's digest: %v", err)
	}
	testutil.MustNoErr(t, eng.ApplyNodeBinsSnapshot(snap), "Core's bins copy")
	eng.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{}, Asks: protocol.AskKinds()})
}

// shotsCore is a shots harness's Core for a changeover's two asks
// (protocol.AskChangeoverLook, AskChangeoverAct): its ack names every ask
// kind, and each such ask on eng's outbox is put to answer until the test
// ends. A nil answer leaves the ask out, as a Core whose answer is still to
// come, and it is put to answer again at the next poll.
func shotsCore(t *testing.T, eng *engine.Engine, answer func(kind string, ask protocol.ChangeoverAsk) *protocol.EdgeAnswer) {
	t.Helper()
	eng.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{}, Asks: protocol.AskKinds()})
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			case <-time.After(10 * time.Millisecond):
			}
			msgs, err := eng.DB().ListPendingOutbox(100)
			if err != nil {
				continue
			}
			for _, m := range msgs {
				var env protocol.Envelope
				var data protocol.Data
				var ask protocol.EdgeAsk
				var body protocol.ChangeoverAsk
				if m.MsgType != protocol.SubjectEdgeAsk || json.Unmarshal(m.Payload, &env) != nil ||
					json.Unmarshal(env.Payload, &data) != nil || json.Unmarshal(data.Body, &ask) != nil ||
					(ask.Kind != protocol.AskChangeoverLook && ask.Kind != protocol.AskChangeoverAct) ||
					json.Unmarshal(ask.Body, &body) != nil {
					continue
				}
				a := answer(ask.Kind, body)
				if a == nil || eng.DB().AckOutbox(m.ID) != nil {
					continue
				}
				eng.HandleEdgeAnswer(&protocol.Envelope{Type: protocol.TypeData, CorID: env.ID}, a)
			}
		}
	}()
	t.Cleanup(func() { close(stop); <-done })
}

// nothingComing is shotsCore's answer for a line no robot is bringing a bin
// to: each look and act answered at once, naming no orders.
func nothingComing(t *testing.T) func(kind string, ask protocol.ChangeoverAsk) *protocol.EdgeAnswer {
	return func(kind string, ask protocol.ChangeoverAsk) *protocol.EdgeAnswer {
		raw, err := json.Marshal(protocol.ChangeoverOrders{Process: ask.Process, Changeover: ask.Changeover,
			OnlyOrigin: ask.OnlyOrigin})
		if err != nil {
			t.Errorf("encode Core's answer: %v", err)
			return nil
		}
		return &protocol.EdgeAnswer{Kind: kind, Status: protocol.AnswerOK, Body: raw}
	}
}

func chromeBinary() string {
	if p := os.Getenv("COMPOSER_SHOTS_CHROME"); p != "" {
		return p
	}
	candidates := []string{
		`C:\Program Files\Google\Chrome\Application\chrome.exe`,
		`C:\Program Files (x86)\Google\Chrome\Application\chrome.exe`,
	}
	if runtime.GOOS != "windows" {
		candidates = []string{"google-chrome", "chromium", "chromium-browser"}
	}
	for _, c := range candidates {
		if strings.Contains(c, string(os.PathSeparator)) {
			if _, err := os.Stat(c); err == nil {
				return c
			}
			continue
		}
		if p, err := exec.LookPath(c); err == nil {
			return p
		}
	}
	return ""
}

// rendererFailure says whether a line of --enable-logging=stderr means the
// page failed, as opposed to Chrome talking about itself. It is an allow-list
// of a renderer that threw, crashed or died (a crashed tab's screenshot is
// still a PNG and passes the size check). The log is the browser process's:
// --headless=new does not put the renderer's console on stderr, so the page's
// own errors are read from the DOM (data-pd-error), and Chrome's background
// features log errors here that a deny-list would chase forever.
// PIN: TestRendererFailure_ReadsACrashNotChromesOwnErrors
func rendererFailure(line string) bool {
	for _, fatal := range []string{
		"Uncaught",                 // a page script threw during load
		"Renderer process",         // "Renderer process crashed", "...not responding"
		"renderer process crashed", //
		"STATUS_ACCESS_VIOLATION",  // a renderer segfault on Windows
		"Check failed:",            // a Blink CHECK, which takes the renderer with it
		"Fatal error",
	} {
		if strings.Contains(line, fatal) {
			return true
		}
	}
	return false
}

// TestRendererFailure_ReadsACrashNotChromesOwnErrors pins rendererFailure as an
// allow-list: a line from Chrome's own background features is not a page
// failure, however it is labelled, and a renderer that threw or crashed is.
//
// Scar: two shots runs in a row went red on Chrome's own errors, reported as
// "the page logged" against a good screenshot: GCM push registration failing
// with PHONE_REGISTRATION_ERROR when the box could not reach Google, then the
// default web-app installer failing. The scan had read any "ERROR:" line.
func TestRendererFailure_ReadsACrashNotChromesOwnErrors(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		line string
		want bool
	}{
		{"[1:2:0101/000000.001:ERROR:registration_request.cc(291)] Registration response error message: PHONE_REGISTRATION_ERROR", false},
		{"[1:2:0101/000000.002:ERROR:web_app_install_task.cc(120)] Default web app install failed", false},
		{"[1:2:0101/000000.003:ERROR:chrome_browser_cloud_management_controller.cc(162)] Cloud management controller initialization aborted", false},
		{"[1:2:0101/000000.004:ERROR:render_process_host_impl.cc(5123)] Renderer process crashed", true},
		{"Uncaught TypeError: x is not a function", true},
	} {
		if got := rendererFailure(c.line); got != c.want {
			t.Errorf("rendererFailure(%q) = %v, want %v", c.line, got, c.want)
		}
	}
}
