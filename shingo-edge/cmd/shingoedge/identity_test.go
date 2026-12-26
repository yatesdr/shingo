package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"shingo/protocol"
	"shingo/protocol/debuglog"
	"shingo/protocol/testutil"
	"shingoedge/config"
	"shingoedge/engine"
	"shingoedge/internal/testdb"
	"shingoedge/messaging"
	"shingoedge/store"
	"shingoedge/www"
)

// identity_test.go — a new Edge just works: the boot mints its station uid
// when the file has none, writes it, and keeps it across restarts; Core's
// register request (a heartbeat from a uid Core has no row for) makes it
// register and reconcile under that uid. Core's half: the register handler
// introduces the row (TestHandleEdgeRegister_ANewEdgeIsIntroducedAndThenKnown).

var stationUIDShape = regexp.MustCompile(`^stn-[0-9a-f]{16}$`)

// freshEdgeConfig is the file a fresh install leaves: brokers and a database,
// no station_uid.
func freshEdgeConfig(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "shingoedge.yaml")
	body := "database_path: " + filepath.ToSlash(filepath.Join(t.TempDir(), "shingoedge.db")) + "\n" +
		"messaging:\n  kafka:\n    brokers: [\"broker.test:9092\"]\n"
	testutil.MustNoErr(t, os.WriteFile(path, []byte(body), 0o644), "write config")
	return path
}

// bootIdentity is the boot's identity step as main runs it: load the file,
// ensureIdentity, read the one value everything after it is handed.
func bootIdentity(t *testing.T, path string) (*config.Config, string) {
	t.Helper()
	cfg, err := config.Load(path)
	testutil.MustNoErr(t, err, "load config")
	ensureIdentity(cfg, path)
	return cfg, cfg.StationID()
}

// TestEnsureIdentity_AFreshEdgeMintsOnceAndKeepsIt: a file with no uid boots
// with a minted stn- uid and the file then carries it; the next boot reads it
// back and neither mints nor writes; a second fresh box draws another uid.
func TestEnsureIdentity_AFreshEdgeMintsOnceAndKeepsIt(t *testing.T) {
	t.Parallel()
	path := freshEdgeConfig(t)
	if cfg, err := config.Load(path); err != nil || cfg.StationID() != "" {
		t.Fatalf("the fresh file loads with identity %q (err %v), want none: a default would make the mint "+
			"untestable", cfg.StationID(), err)
	}

	_, uid := bootIdentity(t, path)
	if !stationUIDShape.MatchString(uid) {
		t.Fatalf("first boot runs as %q, want a minted stn- and 16 hex", uid)
	}
	saved, err := config.Load(path)
	testutil.MustNoErr(t, err, "reload config")
	if saved.StationUID != uid {
		t.Fatalf("the file carries station_uid %q after the first boot, want the minted %q: an Edge that does not "+
			"write its mint is a new station on every restart", saved.StationUID, uid)
	}

	written, err := os.ReadFile(path)
	testutil.MustNoErr(t, err, "read config")
	info, err := os.Stat(path)
	testutil.MustNoErr(t, err, "stat config")
	_, again := bootIdentity(t, path)
	if again != uid {
		t.Errorf("the restart runs as %q, want %q", again, uid)
	}
	after, err := os.ReadFile(path)
	testutil.MustNoErr(t, err, "read config")
	info2, err := os.Stat(path)
	testutil.MustNoErr(t, err, "stat config")
	if string(after) != string(written) || !info2.ModTime().Equal(info.ModTime()) {
		t.Error("the restart rewrote the config: a boot with a uid writes nothing")
	}

	if _, other := bootIdentity(t, freshEdgeConfig(t)); other == uid || !stationUIDShape.MatchString(other) {
		t.Errorf("a second fresh box runs as %q beside %q, want its own stn- uid", other, uid)
	}
}

// servedEdge is the boot's identity step from the config at from, its writes to
// the one at to, then the engine and the pages: signIn is a first login's
// cookie, asks an admin page's status with one.
type servedEdge struct {
	t       *testing.T
	cfg     *config.Config
	handler http.Handler
	stop    func()
}

func serveEdge(t *testing.T, db *store.DB, from, to string) *servedEdge {
	t.Helper()
	cfg, err := config.Load(from)
	testutil.MustNoErr(t, err, "load config")
	ensureIdentity(cfg, to)
	eng := engine.New(engine.Config{AppConfig: cfg, ConfigPath: to, DB: db, LogFunc: func(string, ...any) {}})
	eng.Start()
	dbg, err := debuglog.New(64, nil)
	testutil.MustNoErr(t, err, "debuglog")
	_, handler, stopWeb := www.NewRouter(eng, dbg, nil)
	e := &servedEdge{t: t, cfg: cfg, handler: handler, stop: sync.OnceFunc(func() { stopWeb(); eng.Stop(); dbg.Close() })}
	t.Cleanup(e.stop)
	return e
}

func (e *servedEdge) signIn() *http.Cookie {
	e.t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader("username=lead&password=synthetic-word"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res := httptest.NewRecorder()
	e.handler.ServeHTTP(res, req)
	cookies := res.Result().Cookies()
	if len(cookies) != 1 {
		e.t.Fatalf("the login set %d cookies (status %d), want one", len(cookies), res.Code)
	}
	return cookies[0]
}

func (e *servedEdge) asks(c *http.Cookie) int {
	req := httptest.NewRequest(http.MethodGet, "/config", nil)
	req.AddCookie(c)
	res := httptest.NewRecorder()
	e.handler.ServeHTTP(res, req)
	return res.Code
}

// TestBoot_ALoginOutlastsARestart: a login signed on one run is a login on the
// next, on a station whose file names its uid and no session secret (a box
// replaced for a station Core knows), names a blank one, or names neither. The
// file is written once, at the first start, and keeps what it said.
func TestBoot_ALoginOutlastsARestart(t *testing.T) {
	t.Parallel()
	for name, says := range map[string]string{
		"a uid and no secret":  "station_uid: stn-00000000000000aa\nweb:\n  port: 8099\n",
		"a uid, a blank one":   "station_uid: stn-00000000000000aa\nweb:\n  port: 8099\n  session_secret: \"\"\n",
		"neither, a fresh box": "web:\n  port: 8099\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := freshEdgeConfig(t)
			body, err := os.ReadFile(path)
			testutil.MustNoErr(t, err, "read config")
			testutil.MustNoErr(t, os.WriteFile(path, append(body, says...), 0o644), "write config")
			db := testdb.Open(t)
			first := serveEdge(t, db, path, path)
			login := first.signIn()
			if got := first.asks(login); got != http.StatusOK {
				t.Fatalf("the login opens an admin page with %d on its own run, want 200", got)
			}
			first.stop()
			written, err := os.ReadFile(path)
			testutil.MustNoErr(t, err, "read config")

			second := serveEdge(t, db, path, path)
			if got := second.asks(login); got != http.StatusOK {
				t.Errorf("after a restart the login opens an admin page with %d, want 200", got)
			}
			if second.cfg.Web.Port != 8099 || second.cfg.StationID() != first.cfg.StationID() || len(second.cfg.Messaging.Kafka.Brokers) != 1 {
				t.Errorf("the restart reads port %d, uid %q and brokers %q, want what the file said", second.cfg.Web.Port,
					second.cfg.StationID(), second.cfg.Messaging.Kafka.Brokers)
			}
			if after, err := os.ReadFile(path); err != nil || string(after) != string(written) {
				t.Errorf("the restart rewrote the config (%v): a boot with a uid and a secret writes nothing", err)
			}
		})
	}
}

// TestBoot_AConfigThatCannotBeWrittenStillStarts: a station whose file cannot
// be written runs, and its logins work, until it stops.
func TestBoot_AConfigThatCannotBeWrittenStillStarts(t *testing.T) {
	t.Parallel()
	path := freshEdgeConfig(t)
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	testutil.MustNoErr(t, os.WriteFile(blocker, []byte("x"), 0o644), "blocker")
	e := serveEdge(t, testdb.Open(t), path, filepath.Join(blocker, "shingoedge.yaml"))
	if got := e.asks(e.signIn()); got != http.StatusOK {
		t.Errorf("the login opens an admin page with %d, want 200", got)
	}
}

// inboundRecorder is the heartbeater the inbound router drives, counting what
// it is asked to send.
type inboundRecorder struct{ registers, nodeSyncs, catalogSyncs int }

func (r *inboundRecorder) SendRegister()       { r.registers++ }
func (r *inboundRecorder) RequestNodeSync()    { r.nodeSyncs++ }
func (r *inboundRecorder) RequestCatalogSync() { r.catalogSyncs++ }

// TestInbound_ARegisterRequestRegistersAndReconcilesAsTheMintedUID: Core's
// edge.register_request (what a heartbeat from a uid it has no row for draws)
// reaches the router main builds, and the Edge sends one register and then its
// order reconcile, from the uid it minted at boot.
func TestInbound_ARegisterRequestRegistersAndReconcilesAsTheMintedUID(t *testing.T) {
	t.Parallel()
	cfg, uid := bootIdentity(t, freshEdgeConfig(t))
	if !stationUIDShape.MatchString(uid) {
		t.Fatalf("boot runs as %q, want a minted uid", uid)
	}
	eng := engine.New(engine.Config{AppConfig: cfg, DB: testdb.Open(t), LogFunc: func(string, ...any) {}})
	var sent []*protocol.Envelope
	eng.SetSendFunc(func(env *protocol.Envelope) error {
		sent = append(sent, env)
		return nil
	})
	hb := &inboundRecorder{}
	inbound := buildInboundRouter(eng, messaging.NewEdgeHandler(eng.OrderManager()), hb, func(string, ...any) {})

	env, err := protocol.NewDataEnvelope(protocol.SubjectEdgeRegisterRequest,
		protocol.Address{Role: protocol.RoleCore, Station: "core"},
		protocol.Address{Role: protocol.RoleEdge, Station: uid},
		&protocol.EdgeRegisterRequest{Reason: "station not enrolled"})
	testutil.MustNoErr(t, err, "build register request")
	inbound.Dispatch(env, env.Type)

	if hb.registers != 1 {
		t.Errorf("registers sent = %d, want 1", hb.registers)
	}
	var reconciles int
	for _, e := range sent {
		if e.Src.Station != uid {
			t.Errorf("%s left as %q, want the minted %q", e.Type, e.Src.Station, uid)
		}
		var d protocol.Data
		if err := e.DecodePayload(&d); err == nil && d.Subject == protocol.SubjectOrderStatusRequest {
			reconciles++
		}
	}
	if reconciles != 1 {
		t.Errorf("order reconciles sent = %d of %d envelopes, want 1", reconciles, len(sent))
	}
}
