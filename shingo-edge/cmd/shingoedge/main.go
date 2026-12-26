// The ShinGo Edge's composition root: every Edge subsystem is created,
// configured and wired here, in main's startup sequence:
//
//	flags → restore check → debug log → config → DB → engine → backup service
//	→ messaging → data sender → outbox drainer → Kafka subscribers (on the
//	kafka-connect-retry goroutine, beside what follows) → HTTP server → shutdown
//
// Kafka wiring is setupKafkaSubscribers, which needs the writer Connect
// builds; Connect contacts no broker, so it fails only on an empty broker
// list, and the drainer drains when a broker answers. The interactive restore
// (--restore) and its prompts are at the bottom.

package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"shingo/protocol"
	"shingo/protocol/debuglog"
	"shingo/protocol/router"
	"shingo/protocol/types"
	"shingoedge/backup"
	"shingoedge/config"
	"shingoedge/engine"
	"shingoedge/logship"
	"shingoedge/messaging"
	"shingoedge/store"
	storemessaging "shingoedge/store/messaging"
	"shingoedge/uop"
	"shingoedge/www"
)

// Build stamp, fed by -ldflags from install-edge.sh (git describe and git
// rev-parse), as shingo-core's is. Version is what the heartbeat reports and
// Core keeps in edge_registry.version, so a literal in its place would make
// every Edge register as "dev".
var (
	Version = "dev"
	Commit  = "unknown"
)

// edgeFlags holds parsed command-line flags.
type edgeFlags struct {
	configPath  string
	port        int
	restoreMode bool
	debugFlag   bool
	fileFilter  []string // nil = no file; empty = all subsystems; populated = specific
	pprofPort   int      // 0 = profiler off (pprof.go)
}

// parseFlags handles the custom --log-debug stripping and standard flag parsing.
func parseFlags() edgeFlags {
	filteredArgs, fileFilter := debuglog.ParseDebugFlag(os.Args[1:])
	debugFlag := fileFilter != nil
	os.Args = append(os.Args[:1], filteredArgs...)

	configPath := flag.String("config", "shingoedge.yaml", "path to config file")
	port := flag.Int("port", 0, "HTTP port (overrides config)")
	restoreMode := flag.Bool("restore", false, "interactive restore from backup storage before starting")
	pprofPort := flag.Int("pprof-port", 0, "serve net/http/pprof on 127.0.0.1 at this port (0 = off)")
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), "Usage: shingoedge [flags]\n       shingoedge migrate [-config PATH] check | down N   (shingoedge migrate -help)\n\nFlags:\n")
		flag.PrintDefaults()
		fmt.Fprintf(flag.CommandLine.Output(), "  --log-debug[=FILTER]\n")
		fmt.Fprintf(flag.CommandLine.Output(), "        Enable debug log file. FILTER is optional comma-separated subsystems:\n")
		fmt.Fprintf(flag.CommandLine.Output(), "        edge_handler, engine, heartbeat, inventory_delta, kafka, orders,\n")
		fmt.Fprintf(flag.CommandLine.Output(), "        outbox, plant_claims, plc, protocol, release, station_log\n")
	}
	flag.Parse()
	// The Edge takes flags only, and flag.Parse stops at the first argument
	// that is not one. Left unread, `shingoedge -config X migrate down 61` (the
	// migrate command after a flag instead of first) would start a live Edge on
	// X's database, as it did Core (TestMain_AnArgumentAfterTheFlagsIsUsage).
	if flag.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "shingoedge: %q is not a flag, and the Edge takes flags only: a migrate command goes "+
			"first (shingoedge migrate -config PATH check), and a debug filter is one word (--log-debug=engine)\n\n", flag.Arg(0))
		flag.Usage()
		os.Exit(2)
	}

	return edgeFlags{
		configPath:  *configPath,
		port:        *port,
		restoreMode: *restoreMode,
		debugFlag:   debugFlag,
		fileFilter:  fileFilter,
		pprofPort:   *pprofPort,
	}
}

// goSafe runs fn in a new goroutine with a defer recover() that
// logs panics with stack traces instead of crashing the process.
// Use for fire-and-forget background work whose failure should be
// logged but not fatal. Sticking the name through helps grep
// targeted panics out of journald.
func goSafe(name string, fn func()) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("PANIC %s: %v\n%s", name, r, debug.Stack())
			}
		}()
		fn()
	}()
}

func mustInitDebugLog(fileFilter []string) *debuglog.Logger {
	dbg, err := debuglog.New(1000, fileFilter)
	if err != nil {
		log.Fatalf("debug log: %v", err)
	}
	return dbg
}

// applyLogGate restricts debuglog's stderr mirror (journald, under systemd) to
// logging.stderr_subsystems. Lines logged before config load reach the journal
// unconditionally: that window is where a fatal config or DB error lands.
//
// The effective list is logged because the allow-list is default-deny: a
// subsystem added later is silently absent from the journal until someone
// opts it in, and this line is where that becomes visible.
func applyLogGate(dbg *debuglog.Logger, cfg *config.Config) {
	allow := cfg.Logging.ResolveStderrSubsystems()
	dbg.SetStderrSubsystems(allow)
	switch {
	case allow == nil:
		log.Printf("shingoedge: debug log mirroring ALL subsystems to stderr (logging.stderr_subsystems: all)")
	case len(allow) == 0:
		log.Printf("shingoedge: debug log stderr mirror disabled (ring buffer, log UI and debug file unaffected)")
	default:
		log.Printf("shingoedge: debug log mirroring to stderr: %s (the rest: ring buffer, log UI and debug file only)",
			strings.Join(allow, ","))
	}
}

func mustLoadConfig(path string, portOverride int) *config.Config {
	cfg, err := config.Load(path)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	if portOverride > 0 {
		cfg.Web.Port = portOverride
	}
	return cfg
}

// ensureIdentity gives this edge an identity if nobody has given it one: a
// minted random uid (config.NewStationUID), so the edge can come up with no
// human fetching a value from Core, and Core marks the station unclaimed until
// a human says what it is (registry.Introduce, edge_registry.claimed_at). A
// drawn value cannot reach another station's row; claiming an existing
// station (replacement hardware) stays a human act, by setting its uid. The
// mint is saved at once, or every restart would introduce a new station; Save
// writes the shingo-owned file in place under root's /etc/shingo. A failed
// save leaves the edge running, saying loudly its identity will not survive.
// PIN: TestEnsureIdentity_AFreshEdgeMintsOnceAndKeepsIt
func ensureIdentity(cfg *config.Config, configPath string) {
	if cfg.StationID() != "" {
		saveSessionSecret(cfg, configPath)
		return
	}

	uid := config.NewStationUID()
	if uid == "" {
		log.Fatal("shingoedge: REFUSING TO START — this edge has no identity and could not " +
			"mint one (crypto/rand failed). There is no safe fallback: the previous default " +
			"composed plant-a.line-1 from two struct fields, which every unconfigured edge in " +
			"the fleet produced identically and which is the duplicate-station defect this " +
			"exists to end.")
	}

	cfg.Lock()
	cfg.StationUID = uid
	cfg.Unlock()

	if err := cfg.Save(configPath); err != nil {
		log.Printf("shingoedge: WARNING — minted station uid %s but could NOT write it to %s: %v\n"+
			"  This edge is running and Core will show it as an unclaimed station.\n"+
			"  IT WILL MINT A DIFFERENT UID ON THE NEXT RESTART and appear as a second station.\n"+
			"  Fix the config file's permissions, or set station_uid by hand, before restarting.",
			uid, configPath, err)
		return
	}

	log.Printf("shingoedge: no station_uid configured — MINTED %s and wrote it to %s.\n"+
		"  This edge is running now. Core lists it as UNCLAIMED until somebody says what it is:\n"+
		"    NEW station          → name it on Core's Stations page.\n"+
		"    REPLACING a station  → put THAT station's uid on this box instead, so its history\n"+
		"                           stays attached, then delete this unclaimed row.",
		uid, configPath)
}

// saveSessionSecret writes the config once when its file named no session
// secret, so the logins this run signs are logins after the next start; a
// fresh edge's is saved with its uid. A failed save leaves the edge running.
// PIN: TestBoot_ALoginOutlastsARestart, TestBoot_AConfigThatCannotBeWrittenStillStarts
func saveSessionSecret(cfg *config.Config, configPath string) {
	if !cfg.SecretMinted() {
		return
	}
	if err := cfg.Save(configPath); err != nil {
		log.Printf("shingoedge: WARNING — %s names no web.session_secret and the one made for it could not be written: %v\n"+
			"  Everyone signed in to this edge will have to sign in again after every restart.\n"+
			"  Fix the config file's permissions.", configPath, err)
		return
	}
	log.Printf("shingoedge: no web.session_secret configured — made one and wrote it to %s", configPath)
}

func mustOpenDatabase(path string) *store.DB {
	db, err := openDatabase(path)
	if err != nil {
		log.Fatalf("open database: %v", err)
	}
	return db
}

func startHTTPServer(addr string, handler http.Handler) *http.Server {
	// IdleTimeout reaps stale keep-alive slots so SSE goroutines don't
	// pile up on rapid tab navigation. WriteTimeout is intentionally
	// unset because SSE responses are long-lived writes by design.
	srv := &http.Server{Addr: addr, Handler: handler, IdleTimeout: 120 * time.Second}
	go func() {
		log.Printf("ShinGo Edge listening on %s", addr)
		for {
			err := srv.ListenAndServe()
			if err == http.ErrServerClosed {
				return
			}
			// Log and retry instead of log.Fatalf: a transient listener
			// error (port reuse during a quick restart, a network blip on
			// a container restart) should not kill the process; the
			// supervisor handles real fatal cases.
			log.Printf("http server: %v — retrying in 5s", err)
			time.Sleep(5 * time.Second)
		}
	}()
	return srv
}

// plantClaimsPub hands the plant-claims publisher, built in main, to the
// SubjectEdgeRegistered handler setupKafkaSubscribers registers: package-level
// rather than an eighth parameter. main stores it before the engine starts,
// ahead of the subscribers (wired once, inline when the client is connected,
// which it is not at boot, else on the kafka-connect-retry goroutine); atomic,
// so that goroutine's read needs no other ordering, and a test that builds the
// router alone reads nil.
var plantClaimsPub atomic.Pointer[messaging.PlantClaimsPublisher]

// cellCatalog is this Edge's cell catalog: the points that read a live
// process's counter, disabled ones included, grouped by PLC. The register's
// catalog and the engine's cells family (edge.cells) read it the same way.
func cellCatalog(db *store.DB) ([]protocol.CellCatalogEntry, error) {
	pts, err := db.ListCountedReportingPoints()
	if err != nil {
		return nil, err
	}
	return messaging.BuildCellCatalog(pts), nil
}

// setupKafkaSubscribers wires the protocol ingestor, the heartbeater and every
// handler that needs the Kafka writer. It runs once, when Connect succeeds,
// which it does whenever a broker is configured (Connect contacts none). The
// heartbeater stops when stopping is done: main ends it as the stop begins.
func setupKafkaSubscribers(stopping context.Context, eng *engine.Engine, msgClient *messaging.Client, cfg *config.Config, dbg *debuglog.Logger, stationID, instanceID string, db *store.DB) {
	edgeHandler := messaging.NewEdgeHandler(eng.OrderManager())
	edgeHandler.DebugLog = messaging.DebugLogFunc(dbg.Func("edge_handler"))
	// A refused order redraws the nodes it was about from Core's rows first.
	edgeHandler.ApplyRows = eng.ApplyNodeBinsRows
	dataDbg := dbg.Func("edge_handler")
	ingestor := protocol.NewIngestor(func(hdr *protocol.RawHeader) bool {
		return hdr.Dst.Station == stationID || hdr.Dst.Station == protocol.StationBroadcast
	})
	ingestor.DebugLog = dbg.Func("protocol")
	if cfg.Messaging.SigningKey != "" {
		ingestor.SigningKey = []byte(cfg.Messaging.SigningKey)
	}

	// ── Heartbeater (built early so subject-router closures can capture it) ──
	hb := messaging.NewHeartbeater(msgClient, stationID, Version, instanceID, cfg.Messaging.OrdersTopic)
	hb.DebugLog = messaging.DebugLogFunc(dbg.Func("heartbeat"))
	// The PLC-grouped cell catalog on every register, so Core derives cells
	// with no manual setup (cellCatalog). A read error sends no catalog: the
	// register still goes. A Core that answers the owned map gets it on
	// edge.cells as well (engine owned.go); the register keeps it for an
	// older Core.
	hb.CatalogFn = func() []protocol.CellCatalogEntry {
		cells, err := cellCatalog(db)
		if err != nil {
			log.Printf("heartbeat: cell catalog load failed: %v", err)
			return nil
		}
		return cells
	}
	// The plant display zone on every register and heartbeat, read from the
	// live config at send time: a zone saved mid-run (or adopted from Core) is
	// reported from the next heartbeat, though this Edge's display and hourly
	// bucketing keep the boot zone until a restart. Unset sends "", which
	// Core's /edges table shows as the blank that says "go set it".
	hb.TimezoneFn = func() string {
		if cfg := eng.AppConfig(); cfg != nil {
			cfg.RLock()
			defer cfg.RUnlock()
			return cfg.Timezone
		}
		return ""
	}
	// Applied schema version on every register, so Core's /edges page can
	// show each station's migration state beside Core's own. Read at send
	// time, though it cannot change while the process lives — same shape as
	// the other Fns. A failed read reports -1, which renders as "unread",
	// not as pre-runner.
	hb.SchemaVersionFn = db.AppliedSchemaVersion

	// Quote the scene geometry the Edge already holds on every node-list
	// request, so Core sends the geometry only when the map changed.
	hb.SceneRevisionFn = eng.SceneRevision

	// The digest of every Core feed this Edge holds, on every heartbeat; Core
	// answers on the ack and sends whichever differ.
	hb.FeedsFn = eng.FeedDigests
	// The digest of every family this Edge owns (its plant claims, its bins
	// watch list, its cell catalog), from the engine's cache; Core answers on
	// the ack and the engine sends whichever differ.
	hb.OwnedFn = eng.OwnedDigests
	// The highest placement stamp a seat was told, from memory: a Core
	// restored from a backup moves its placement sequence up to it.
	hb.PlacedSeqHighFn = eng.PlacedSeqHigh
	// This Edge's clock less Core's, as it measured it: Core places by it the
	// counts made there while this Edge did not hear it.
	hb.ClockOffsetFn = eng.ClockOffsetMS
	// The station log's era, head and start rows, once its shipper has read
	// them: Core answers on the ack with the row it applied (logship).
	hb.LogFn = eng.StationLogBeat
	hb.CoreSpeaksFeedsFn = eng.CoreSpeaksFeeds
	// The bins watch list rides the boot burst, so a restarted Edge has its
	// bins one round trip after it starts.
	hb.BinWatchFn = eng.PublishBinWatchAtBoot
	// A boot whose register or reconcile the broker refused owes them: the
	// heartbeater's first heartbeat that gets out sends the burst again, then
	// this reconcile, once.
	// PIN: TestBootWiring_ABootThatMetNoBrokerOwesItsReconcile
	hb.AfterOwedBurst = eng.StartupReconcile
	// Every register and heartbeat's id, before it goes: the two inbound
	// closures take Core's answer only to one of them (Engine.TakeCoreAnswer).
	hb.SendingFn = eng.SentToCore

	protoRouter := buildInboundRouter(eng, edgeHandler, hb, dataDbg)
	protoRouter.LogRegistration(log.Printf)

	// ── The live robot feed (protocol/ephemeral.go) ────────────────────
	// The engine opens the ephemeral topic only while Core names it
	// (OfferEphemeralTopic, from the registration and ack handlers) and the
	// config names the same one. Its reader takes robot.positions addressed
	// here and drops the rest; wired before the subscribe, for the first reg.
	ephemeralRouter := router.New[string]()
	router.Register(ephemeralRouter, protocol.TypeRobotPositions, eng.HandleRobotPositions)
	eng.SetEphemeralLink(messaging.EphemeralLink{Client: msgClient, Deliver: router.ReadEphemeral(
		ingestor.SigningKey,
		func(h *protocol.RawHeader) bool { return h.Dst.Station == stationID },
		ephemeralRouter,
	)})
	// simInboundHook is this function itself in a production build
	// (sim_disabled.go); a sim build puts the receive-side rigs in front of it
	// (sim_enabled.go).
	ingestor.Dispatch = simInboundHook(cfg, func(env *protocol.Envelope) {
		protoRouter.Dispatch(env, env.Type)
	})
	if err := msgClient.Subscribe(cfg.Messaging.DispatchTopic, func(data []byte) {
		eng.Inbound(func() { ingestor.HandleRaw(data) }) // inside the engine's stop wait
	}); err != nil {
		log.Printf("protocol ingestor subscribe: %v", err)
	} else {
		log.Printf("protocol ingestor listening on %s (station=%s)", cfg.Messaging.DispatchTopic, stationID)
	}

	// A reconnect the operator triggers (saving the Messaging config) re-fires
	// the boot burst too, so the button heals a client wedged by an outage at
	// once, rather than waiting for the loop's re-send of a refused burst
	// (AfterOwedBurst above).
	eng.SetKafkaReconnectFunc(func() error {
		if err := msgClient.Reconnect(); err != nil {
			return err
		}
		log.Printf("kafka reconnect: re-firing the heartbeater's boot burst (register, node list, catalog, bins watch, heartbeat)")
		hb.SendBootBurst()
		return nil
	})

	// The two Sync buttons ask through these: one send a press, answered ok
	// only when Kafka took it (the burst and the loop keep their tries). Set
	// before Start, whose burst sends on this goroutine at three tries a
	// message, or a press during it answers ok and asks nothing.
	// PIN: TestBootWiring_TheHooksAWebHandlerCallsAreSetBeforeTheBurst
	eng.SetNodeSyncFunc(hb.RequestNodeSyncOnce)
	eng.SetCatalogSyncFunc(hb.RequestCatalogSyncOnce)

	// Stopped as the stop begins, before the engine and the client close, so
	// no heartbeat (nor its sender's retry wait) runs on into the stop; set
	// before Start, whose boot burst runs here and retries each send.
	context.AfterFunc(stopping, hb.Stop)
	hb.Start()

	// The debug page's edge.heartbeat is this heartbeater's body: Core's ack to
	// it reaches this Edge as the answer to its own digests (engine
	// HeartbeatBody).
	eng.SetHeartbeatBodyFunc(hb.HeartbeatBody)
	// Says what this build does not do: threshold replenishment is Core's, and
	// this Edge creates no loader empties from a below-threshold signal. Whoever
	// reads it is diagnosing a loader that is not fed, in the Edge-first half of
	// a deploy, and the answer they need is "look at Core".
	log.Printf("threshold replenishment is Core-owned — this Edge consumes no below-threshold signal and originates no loader empties from one (operator push and changeover paths unaffected; the threshold demand-signal route is gone entirely — an unloader U1 comes from its own auto_push gates, the startup sweep, and a produce release posting capture_lineside)")

	if err := eng.StartupReconcile(); err != nil {
		log.Printf("initial startup reconcile: %v — run again after the first heartbeat that gets out", err)
		hb.OweBoot()
	}

	// Mark subscribers wired so /status reports the operational
	// truth. Without this flag the only signal an operator has is
	// "I see order updates in the HMI" — a much later proxy.
	eng.MarkSubscribersWired()
}

// awaitShutdown waits for SIGINT or SIGTERM, stops the web side and returns
// when the signal came, for the stop's last line.
func awaitShutdown(srv *http.Server, stopWeb func()) (signalledAt time.Time) {
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	sig := <-sigCh
	signalledAt = time.Now()

	log.Printf("Shutting down... (%v)", sig)

	// Force exit on second signal
	go func() {
		<-sigCh
		log.Println("Forced shutdown")
		os.Exit(1)
	}()

	// Stop SSE event hub first so long-lived connections close
	done := stopStage("web stop (the SSE hub)")
	stopWeb()
	done()

	// Graceful HTTP shutdown with 10s deadline
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done = stopStage("HTTP shutdown (10 s limit)")
	if err := srv.Shutdown(ctx); err != nil {
		log.Printf("http server shutdown: %v", err)
	}
	done()
	return signalledAt
}

// stopStage logs one stage of the stop, by name, as it starts, and returns the
// call that logs it done with how long it took: every stage between the signal
// and the exit leaves a pair, so a stop that does not finish names the stage
// it was in.
func stopStage(name string) (done func()) {
	log.Printf("shutdown: %s: begin", name)
	start := time.Now()
	return func() {
		log.Printf("shutdown: %s: done in %s", name, time.Since(start).Round(time.Millisecond))
	}
}

func main() {
	// Before flags, the restore check and the debug log: migrate check writes
	// nothing, and migrate down writes only its own step.
	if len(os.Args) > 1 && os.Args[1] == "migrate" {
		os.Exit(runMigrate(os.Args[2:], os.Stdout, os.Stderr))
	}
	defer func() {
		if r := recover(); r != nil {
			stack := debug.Stack()
			log.Printf("PANIC main: %v\n%s", r, stack)
			// Persistent crash file (when SHINGO_PANIC_LOG is set by systemd unit)
			if path := os.Getenv("SHINGO_PANIC_LOG"); path != "" {
				if f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644); err == nil {
					fmt.Fprintf(f, "%s component=main panic: %v\n%s\n---\n",
						time.Now().UTC().Format(time.RFC3339Nano),
						r, stack)
					f.Close()
				}
			}
			os.Exit(1)
		}
	}()
	// This recover catches panics on the main goroutine alone (composition
	// root, awaitShutdown, signal handling); another goroutine's panic is the
	// Go runtime's, the systemd supervisor's and journald's. The systemd unit
	// sets SHINGO_PANIC_LOG.

	// The stop's last line, once every deferred stop below has run: set when
	// the signal is taken, so a boot that ends otherwise does not print it.
	var signalledAt time.Time
	defer func() {
		if !signalledAt.IsZero() {
			log.Printf("shutdown: exiting, %s after the signal", time.Since(signalledAt).Round(time.Millisecond))
		}
	}()

	// ── Flags & restore ─────────────────────────────────────────────────
	flags := parseFlags()

	// Build stamp first, before anything that can fatal — same reasoning as
	// shingo-core: a boot that dies during config or DB open is exactly the
	// boot worth attributing to a commit.
	log.Printf("shingoedge: starting version=%s commit=%s config=%s", Version, Commit, flags.configPath)
	// Before config and DB open, so a boot that hangs can be profiled too.
	startPprof(pprofAddr(flags.pprofPort))

	if flags.debugFlag {
		log.SetFlags(log.LstdFlags | log.Lshortfile)
	}

	if flags.restoreMode {
		if err := runInteractiveRestore(flags.configPath); err != nil {
			log.Fatalf("interactive restore: %v", err)
		}
	}
	if err := backup.ApplyPendingRestore(flags.configPath, log.Printf); err != nil {
		log.Fatalf("apply pending restore: %v", err)
	}

	// ── Debug log & config ─────────────────────────────────────────────
	dbg := mustInitDebugLog(flags.fileFilter)
	defer dbg.Close()

	cfg := mustLoadConfig(flags.configPath, flags.port)
	applyLogGate(dbg, cfg)
	if cfg.Sim.Enabled {
		simGuard() // sim_enabled.go (sim build) / sim_disabled.go (!sim build)
	}

	// ── Identity ────────────────────────────────────────────────────────
	// Resolved once, ahead of its consumers: the Kafka consumer group, the
	// ingest filter, the envelope source address and the backup manifest are
	// all this one value. instanceID identifies this run, drawn once for its
	// one reader, setupKafkaSubscribers (the heartbeater).
	instanceID := config.NewInstanceID()
	ensureIdentity(cfg, flags.configPath)
	stationID := cfg.StationID()

	// ── Database ────────────────────────────────────────────────────────
	db := mustOpenDatabase(cfg.DatabasePath)
	defer func() { done := stopStage("database close"); db.Close(); done() }()

	// ── Engine ──────────────────────────────────────────────────────────
	eng := engine.New(engine.Config{
		AppConfig:   cfg,
		ConfigPath:  flags.configPath,
		DB:          db,
		LogFunc:     log.Printf,
		DebugLogger: dbg,
		Build:       Version + " " + Commit,
		// Sim mode injects the fake WarLink client (nil otherwise: the real
		// HTTP client), sim_enabled.go and sim_disabled.go.
		Warlink: simWarlinkClient(cfg),
	})
	// ── Plant-claims publisher (sourceability feed, Edge → Core) ───────
	// Built before the engine starts: the engine's owned map reads and sends
	// the claims through it (ClaimsSource), and every report it reads is
	// handed back to the engine's cache (Reported). Its Start, below, sends a
	// full snapshot, then one each snapshot_interval while Core quotes none.
	plantClaims := messaging.NewPlantClaimsPublisher(db, stationID, cfg.PlantClaims.SnapshotInterval)
	plantClaims.DebugLog = messaging.DebugLogFunc(dbg.Func("plant_claims"))
	plantClaims.CoreSpeaksFeeds = eng.CoreSpeaksFeeds
	plantClaims.Reported = eng.ClaimsReported
	plantClaims.ReportedAll = eng.ClaimsReportedAll
	// Each report it enqueues lets the seats a claim write made ask behind it.
	plantClaims.Sent = eng.ClaimsSent
	// Publish it for the SubjectEdgeRegistered handler, registered in
	// setupKafkaSubscribers, which cannot take it as a parameter.
	plantClaimsPub.Store(plantClaims)
	eng.SetClaimsSource(plantClaims)
	// The cell catalog the engine sends on edge.cells to a Core that answers
	// the owned map: on a counter save, and when the ack's digest differs.
	eng.SetCellCatalogFunc(func() ([]protocol.CellCatalogEntry, error) { return cellCatalog(db) })
	eng.Start()
	// A second Stop returns when the first has: main stops the engine after
	// awaitShutdown, so this one finds it stopped.
	defer func() { done := stopStage("engine stop (deferred)"); eng.Stop(); done() }()

	// Sim-only startup (poller, readiness gate, sim operator). engine.Start
	// left the WarLink poller stopped (the dev config sets warlink.enabled
	// false); sim mode starts it against the injected fake, and wires the
	// readiness gate with it.
	if cfg.Sim.Enabled {
		wlClient := eng.WarlinkClient()        // returns the injected fake
		startSimSubsystems(eng, cfg, wlClient) // sim_enabled.go / sim_disabled.go (no-op)
	}

	// ── Backup service ─────────────────────────────────────────────────
	backupSvc := backup.NewService(db, cfg, flags.configPath, "dev", log.Printf)
	simBackupStorage(backupSvc, cfg) // sim_enabled.go: backups to a directory; sim_disabled.go: nothing
	backupSvc.Start()
	defer func() { done := stopStage("backup service stop"); backupSvc.Stop(); done() }()

	// ── Messaging (Kafka) ───────────────────────────────────────────────
	// Unconditional: the group is always the uid's, and this is the one
	// write of the runtime-only field (KafkaConfig.GroupID).
	// PIN: TestKafkaGroupID_IsDerivedAndNeverSaved
	cfg.Messaging.Kafka.GroupID = cfg.KafkaGroupID()
	log.Printf("shingoedge: kafka consumer group=%s (derived from station identity)", cfg.Messaging.Kafka.GroupID)
	msgClient := messaging.NewClient(cfg.MessagingSettings)
	// The partition key is this edge's identity (messaging.Client.PartitionKey
	// says what it decides).
	msgClient.PartitionKey = stationID
	msgClient.DebugLog = messaging.DebugLogFunc(dbg.Func("kafka"))
	if cfg.Messaging.SigningKey != "" {
		msgClient.SigningKey = []byte(cfg.Messaging.SigningKey)
		log.Printf("shingoedge: envelope signing enabled")
	}
	defer func() { done := stopStage("kafka client close"); msgClient.Close(); done() }()
	// stopping is done once the stop begins (beginStop, after awaitShutdown):
	// what sends to Core on its own goroutine ends on it, and a send's retry
	// wait is cut.
	stopping, beginStop := context.WithCancel(context.Background())
	defer beginStop()

	// Inject the Kafka IsConnected closure so /status can report
	// kafka_connected without a hard engine→messaging dep.
	eng.SetKafkaConnFunc(msgClient.IsConnected)
	// And the last-publish outcome, which is the one that actually reports
	// broker reachability — IsConnected only says a writer exists.
	eng.SetKafkaLastPublishFunc(msgClient.LastPublish)

	// ── Data sender & outbox drainer ────────────────────────────────────
	dataSender := messaging.NewDataSender(msgClient, cfg.Messaging.OrdersTopic, stopping.Done())
	eng.SetSendFunc(func(env *protocol.Envelope) error {
		return dataSender.PublishEnvelope(env, "core data sync")
	})
	// The Kafka reconnect wiring is in setupKafkaSubscribers, where the
	// Heartbeater is in scope: it re-fires the boot burst after Reconnect.

	// Outbox drainer — runs unconditionally, drains when connected
	drainer := messaging.NewOutboxDrainer(db, msgClient, &cfg.Messaging)
	drainer.DebugLog = messaging.DebugLogFunc(dbg.Func("outbox"))
	// Ring the drainer on enqueue so a message does not wait out the tick for
	// its first send attempt. The interval keeps its other job — the retry and
	// purge cadence — unchanged.
	storemessaging.SetEnqueueNotifier(drainer.Notify)
	defer storemessaging.SetEnqueueNotifier(nil)
	drainer.Start()
	defer func() { done := stopStage("outbox drainer stop"); drainer.Stop(); done() }()

	// ── Station log shipper ────────────────────────────────────────────
	// The station log (store/stationlog) to Core, rung by every row written,
	// from the row Core names on each heartbeat ack (logship): the strokes, the
	// dashboards' ticks and the counts reach Core as its rows. Before an ack
	// naming the log it sends nothing.
	logShipper := logship.New(db.DB, func(b []byte) error {
		return msgClient.Publish(cfg.Messaging.OrdersTopic, b)
	}, stationID)
	logShipper.DebugLog = types.DebugLogFunc(dbg.Func("station_log"))
	logShipper.Start()
	defer func() { done := stopStage("station log shipper stop"); logShipper.Stop(); done() }()
	eng.SetStationLogShipper(logShipper)
	eng.SetProductionTickLagFunc(logShipper.Lag)

	// ── UOP mutator ────────────────────────────────────────────────────
	// Accumulates the dirty lineside pile levels from the tick, release and
	// pile paths, and flushes through the outbox every 5 s and at a release, a
	// loader confirm or an A/B flip; Core mirrors each pile level. A cart's
	// count reaches Core as the station log's rows, not from here.
	uopMutator := uop.New(db, stationID, db, db)
	uopMutator.SetDebugLog(uop.DebugLogFunc(dbg.Func("inventory_delta")))
	eng.SetInventoryDeltaSink(uopMutator)
	uopMutator.Start()
	defer func() { done := stopStage("UOP mutator stop"); uopMutator.Stop(); done() }()
	// Boot: re-send every pile row's level, unconditionally. Core applies
	// each under its seq guard, so a Core that already has them changes
	// nothing and one that lost them (or never had them) is re-seeded.
	if _, err := uopMutator.ResendLevels(); err != nil {
		log.Printf("uop: boot resend of lineside pile levels: %v", err)
	}

	// ── Kafka connect & subscribe ───────────────────────────────────────
	// Connect builds the writer and contacts no broker, so it fails only on
	// an empty broker list, which this loop retries (a broker down at boot is
	// the reader's and senders' to wait out). The wiring runs on the retry
	// goroutine; /status shows deaf-but-running, and the boot log says it once.
	// PIN: TestBootWiring_TheWarningPrintsOnlyWhenConnectFails
	if msgClient.IsConnected() {
		setupKafkaSubscribers(stopping, eng, msgClient, cfg, dbg, stationID, instanceID, db)
	} else {
		goSafe("kafka-connect-retry", func() {
			backoff := 5 * time.Second
			warned := false
			for {
				if err := msgClient.Connect(); err != nil {
					if !warned {
						warned = true
						log.Printf("WARNING messaging not connected at boot: %v — Edge will run deaf to inbound (orders, demand, stale) until it connects. Outbox drainer is active and will flush when connected.", err)
					}
					log.Printf("kafka connect failed: %v — retrying in %s; edge still DEAF to inbound messages", err, backoff)
					select {
					case <-stopping.Done():
						return
					case <-time.After(backoff):
					}
					if backoff < 60*time.Second {
						backoff *= 2
						if backoff > 60*time.Second {
							backoff = 60 * time.Second
						}
					}
					continue
				}
				log.Printf("kafka writer built — wiring subscribers (Connect contacts no broker)")
				setupKafkaSubscribers(stopping, eng, msgClient, cfg, dbg, stationID, instanceID, db)
				return
			}
		})
	}

	// ── WAL checkpoint ticker ──────────────────────────────────────────
	// PRAGMA wal_checkpoint(TRUNCATE) once an hour keeps the WAL file from
	// growing without bound under sustained writes on SD-card storage.
	walStop := make(chan struct{})
	defer close(walStop)
	goSafe("store-wal-checkpoint", func() {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-walStop:
				return
			case <-ticker.C:
				if err := db.CheckpointWAL(); err != nil {
					log.Printf("WAL checkpoint: %v", err)
				}
			}
		}
	})

	// ── Retention ticker ───────────────────────────────────────────────
	// The station log ages out (logship.Shipper.Purge), then
	// VacuumIfFragmented reclaims the pages (store.VacuumFreeFraction);
	// each step logs and continues. Its own ticker, not the drainer's cycle,
	// so a drain interval does not set it; it fires on the tick, not at boot.
	retentionStop := make(chan struct{})
	defer close(retentionStop)
	goSafe("store-retention", func() {
		// Six hours: four passes a day against a 14-day window. auto_vacuum
		// stays NONE: INCREMENTAL needs the same full VACUUM once, then
		// charges every SD write for pointer-map upkeep, and never defragments.
		ticker := time.NewTicker(6 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-retentionStop:
				return
			case <-ticker.C:
				if n, err := logShipper.Purge(time.Now()); err != nil {
					log.Printf("retention: purge the station log: %v", err)
				} else if n > 0 {
					log.Printf("retention: purged %d station log rows older than %s", n, logship.Keep)
				}

				vacuumed, err := db.VacuumIfFragmented(store.VacuumFreeFraction)
				if err != nil {
					log.Printf("retention: vacuum: %v", err)
				} else if vacuumed {
					log.Printf("retention: vacuumed the database (free pages exceeded %.0f%% of the file)", store.VacuumFreeFraction*100)
				}
			}
		}
	})

	// ── HTTP server & shutdown ──────────────────────────────────────────
	h, router, stopWeb := www.NewRouter(eng, dbg, backupSvc, www.WithBuild(Version, Commit))

	// ── Plant-claims publisher's hooks (built above, before the engine) ──
	// The spec-change hook re-publishes on every style/claim edit via the
	// coalesced spec-change signal.
	h.SetPlantSpecChangeHook(
		func(processID int64) {
			if err := plantClaims.PublishChanged(processID); err != nil {
				log.Printf("plant_claims: spec-change publish: %v", err)
			}
		},
		func() {
			if err := plantClaims.PublishAll(); err != nil {
				log.Printf("plant_claims: spec-change publish (all): %v", err)
			}
		},
	)

	// Style flips publish the changed process's plant.claims, so Core's
	// is_active follows within one message. The engine's flip verb
	// (Engine.flipActiveStyle) rings this on every real flip, through both
	// doors (admin and cutover).
	eng.SetPlantClaimsFunc(func(processID int64) {
		if err := plantClaims.PublishChanged(processID); err != nil {
			log.Printf("plant_claims: style-flip publish: %v", err)
		}
	})
	plantClaims.Start()
	defer func() { done := stopStage("plant-claims publisher stop"); plantClaims.Stop(); done() }()

	addr := fmt.Sprintf("%s:%d", cfg.Web.Host, cfg.Web.Port)
	srv := startHTTPServer(addr, router)

	signalledAt = awaitShutdown(srv, stopWeb)

	// The stop begins: the heartbeater ends, and so do the data sender's
	// retry waits and the connect retry.
	done := stopStage("heartbeater and send retries stop")
	beginStop()
	done()

	// Stop the engine before the deferred stops run (defers run last in,
	// first out, so the deferred eng.Stop would follow uopMutator.Stop, whose
	// final flush would race the poll). Stop joins the poll goroutine, so no
	// read is counted after it returns.
	// PIN: TestStop_NoTickAfterReturn
	done = stopStage("engine stop")
	eng.Stop()
	done()
}

// ── Interactive restore flow (--restore flag) ───────────────────────

func runInteractiveRestore(configPath string) error {
	reader := bufio.NewReader(os.Stdin)
	fmt.Println("ShinGo Edge interactive restore")
	fmt.Println("Provide minimal backup storage settings to restore this machine before startup.")

	stationID, s3cfg, err := promptS3Settings(reader)
	if err != nil {
		return err
	}
	storage, err := backup.NewS3Storage(s3cfg)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := storage.Test(ctx, stationID); err != nil {
		return fmt.Errorf("storage test failed: %w", err)
	}
	fmt.Println("Connection test succeeded.")

	backups, err := backup.ListBackupsWithConfig(ctx, s3cfg, stationID)
	if err != nil {
		return err
	}
	if len(backups) == 0 {
		return fmt.Errorf("no backups found for station %q", stationID)
	}
	if len(backups) > 20 {
		backups = backups[:20]
	}
	fmt.Println("Available backups:")
	for i, item := range backups {
		created := item.CreatedAt
		if created == nil {
			created = item.LastModified
		}
		when := "unknown"
		if created != nil {
			when = created.UTC().Format(time.RFC3339)
		}
		fmt.Printf("  %d. %s  %s  %s\n", i+1, when, humanBytes(item.Size), item.Key)
	}
	selectionText, err := promptNonEmpty(reader, "Select backup number")
	if err != nil {
		return err
	}
	selection, err := strconv.Atoi(selectionText)
	if err != nil || selection < 1 || selection > len(backups) {
		return fmt.Errorf("invalid selection")
	}
	selected := backups[selection-1]

	confirm, err := promptNonEmpty(reader, "Type the station ID to confirm restore")
	if err != nil {
		return err
	}
	if confirm != stationID {
		return fmt.Errorf("confirmation station ID did not match")
	}

	restoreCtx, restoreCancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer restoreCancel()
	if err := backup.RestoreNow(restoreCtx, configPath, s3cfg, stationID, selected.Key); err != nil {
		return err
	}
	fmt.Println("Restore completed successfully. Launching ShinGo Edge...")
	return nil
}

// ── Prompt helpers ──────────────────────────────────────────────────

func promptNonEmpty(reader *bufio.Reader, label string) (string, error) {
	for {
		fmt.Printf("%s: ", label)
		text, err := reader.ReadString('\n')
		if err != nil {
			return "", err
		}
		text = strings.TrimSpace(text)
		if text != "" {
			return text, nil
		}
	}
}

func promptWithDefault(reader *bufio.Reader, label, def string) (string, error) {
	fmt.Printf("%s [%s]: ", label, def)
	text, err := reader.ReadString('\n')
	if err != nil {
		return "", err
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return def, nil
	}
	return text, nil
}

func promptYesNo(reader *bufio.Reader, label string, def bool) (bool, error) {
	defText := "y/N"
	if def {
		defText = "Y/n"
	}
	for {
		fmt.Printf("%s [%s]: ", label, defText)
		text, err := reader.ReadString('\n')
		if err != nil {
			return false, err
		}
		text = strings.ToLower(strings.TrimSpace(text))
		if text == "" {
			return def, nil
		}
		if text == "y" || text == "yes" {
			return true, nil
		}
		if text == "n" || text == "no" {
			return false, nil
		}
	}
}

func humanBytes(v int64) string {
	units := []string{"B", "KB", "MB", "GB", "TB"}
	size := float64(v)
	idx := 0
	for size >= 1024 && idx < len(units)-1 {
		size /= 1024
		idx++
	}
	if idx == 0 {
		return fmt.Sprintf("%d %s", v, units[idx])
	}
	return fmt.Sprintf("%.1f %s", size, units[idx])
}

// promptS3Settings collects the station id and the backup-storage settings the
// restore needs before anything else can run. It takes the reader rather than
// os.Stdin, so the prompt sequence, the us-east-1 region default and the two
// yes/no defaults are drivable from a strings.Reader.
func promptS3Settings(reader *bufio.Reader) (string, config.BackupS3Config, error) {
	stationID, err := promptNonEmpty(reader, "Station ID")
	if err != nil {
		return "", config.BackupS3Config{}, err
	}
	endpoint, err := promptNonEmpty(reader, "S3 Endpoint URL")
	if err != nil {
		return "", config.BackupS3Config{}, err
	}
	bucket, err := promptNonEmpty(reader, "Bucket")
	if err != nil {
		return "", config.BackupS3Config{}, err
	}
	region, err := promptWithDefault(reader, "Region", "us-east-1")
	if err != nil {
		return "", config.BackupS3Config{}, err
	}
	accessKey, err := promptNonEmpty(reader, "Access Key")
	if err != nil {
		return "", config.BackupS3Config{}, err
	}
	secretKey, err := promptNonEmpty(reader, "Secret Key")
	if err != nil {
		return "", config.BackupS3Config{}, err
	}
	usePathStyle, err := promptYesNo(reader, "Use path-style S3", true)
	if err != nil {
		return "", config.BackupS3Config{}, err
	}
	insecureSkip, err := promptYesNo(reader, "Skip TLS verification", false)
	if err != nil {
		return "", config.BackupS3Config{}, err
	}

	s3cfg := config.BackupS3Config{
		Endpoint:              endpoint,
		Bucket:                bucket,
		Region:                region,
		AccessKey:             accessKey,
		SecretKey:             secretKey,
		UsePathStyle:          usePathStyle,
		InsecureSkipTLSVerify: insecureSkip,
	}
	return stationID, s3cfg, nil
}

// adoptPlantTimezone takes the plant clock Core offers on a heartbeat ack
// (protocol.EdgeHeartbeatAck.Timezone), so a site sets it in one place. It
// fills a blank and nothing else: a zone in this edge's config (the yaml, or
// /system-config) wins, since the wire distributes a default, not an override.
// An empty offer means Core was not told either: nothing adopted or logged.
// The zone is validated before it is written, or a bad one would surface only
// at the next boot; it applies at restart, as /system-config's field says.
// PIN: TestAdoptPlantTimezone_NeverOverridesALocalValue, TestAdoptPlantTimezone_RejectsAZoneThatDoesNotParse
func adoptPlantTimezone(cfg *config.Config, configPath, offered string) {
	if offered == "" || cfg == nil {
		return
	}
	// The save path's mutex, held across the read, the write, the save and
	// the rollback below, so a config-page save cannot interleave and write
	// the old (blank) zone back. Taken before cfg.Lock, as everywhere.
	cfg.LockSave()
	defer cfg.UnlockSave()
	cfg.Lock()
	existing := cfg.Timezone
	cfg.Unlock()
	if existing != "" {
		return
	}

	loc, err := time.LoadLocation(offered)
	if err != nil {
		log.Printf("edge_handler: Core offered plant timezone %q, which is not an IANA zone (%v) — ignoring", offered, err)
		return
	}

	cfg.Lock()
	cfg.Timezone = loc.String()
	cfg.Unlock()

	if err := cfg.Save(configPath); err != nil {
		// Put it back rather than run on a zone that is not on disk: the next
		// heartbeat then offers it again, instead of this process reporting a
		// setting that would vanish on restart.
		cfg.Lock()
		cfg.Timezone = ""
		cfg.Unlock()
		log.Printf("edge_handler: could not persist plant timezone %s from Core (%v) — will retry on the next heartbeat", loc, err)
		return
	}
	log.Printf("edge_handler: plant timezone %s adopted from Core and written to config — "+
		"RESTART shingoedge for display to pick it up", loc)
}

// inboundHeartbeater is what the inbound handlers ask of the Heartbeater: a
// re-registration and the two resyncs. *messaging.Heartbeater is the one in
// production; the door walk (door_walk_test.go) passes one that does nothing.
type inboundHeartbeater interface {
	SendRegister()
	RequestNodeSync()
	RequestCatalogSync()
}

// buildInboundRouter is the Edge's inbound dispatch table: every envelope type
// and every Data subject Core sends, each against the handler that applies it.
// One table, built here for setupKafkaSubscribers and for the door walk, which
// drives every entry of it against a recording stream.
func buildInboundRouter(eng *engine.Engine, edgeHandler *messaging.EdgeHandler, hb inboundHeartbeater, dataDbg func(string, ...any)) *router.Router[string] {
	// ── Subject router (Data sub-dispatch) ─────────────────────────────
	// Every subject Core sends is registered against the closure that drives
	// its Edge subsystem (an engine method, a heartbeater resync); EdgeHandler
	// holds the order channel alone.
	subjectRouter := router.NewSubject()

	router.RegisterSubject(subjectRouter, protocol.SubjectEdgeRegistered, func(env *protocol.Envelope, reg *protocol.EdgeRegistered) {
		// Only Core's reply to a register this process sent, whole: one the
		// last process left on the topic moves nothing here.
		// PIN: TestInboundGate_OnlyAnAnswerToThisProcessMovesAnything
		if !eng.TakeCoreAnswer(protocol.SubjectEdgeRegistered, env.CorID) {
			return
		}
		log.Printf("edge_handler: registration acknowledged: station=%s msg=%s", eng.StationID(), reg.Message)
		// Core's verified ephemeral topic, or none: the live robot feed's
		// link opens and closes on what each registration and ack say.
		eng.OfferEphemeralTopic(reg.EphemeralTopic)
		// The full claim set again on every registration: a restarted Core
		// asks an edge it does not know to re-register (EdgeRegisterRequest),
		// and the ack lands here, so it does not wait out the hourly snapshot
		// with an empty mirror.
		// PIN: TestFeedsPin_PublishOnRegister
		if pub := plantClaimsPub.Load(); pub != nil {
			goSafe("plant-claims-on-register", func() {
				if err := pub.PublishAll(); err != nil {
					log.Printf("plant_claims: publish on register: %v", err)
				}
			})
		}
		// The node list and the catalog are asked only of a Core this process
		// has heard and that does not answer feeds (one that does sends what a
		// heartbeat's digests miss). Before this process's first ack the reply
		// answers a burst's register, which asked for both, and no ack yet says
		// which Core this is: only an ack this process took moves LastCoreAck.
		// PIN: TestBootAsks_TheRegisteredReplyAsksOnlyACoreKnownNotToAnswerFeeds
		if acked, _ := eng.LastCoreAck(); !acked.IsZero() && !eng.CoreSpeaksFeeds() {
			hb.RequestNodeSync()
			hb.RequestCatalogSync()
		}
		// The loaders and unloaders that freed (or got supply) while the Edge
		// was away: the unloader sweep asks Core for a full at every consume
		// loader with an inbound source and a window here, AutoPush or not;
		// after it only an AutoPush unloader's own gates pull. The loader
		// sweep asks for an empty at every operator-staged produce loader.
		goSafe("engine-SweepPushUnloaders", func() { eng.SweepPushUnloaders() })
		goSafe("engine-SweepPushLoaders", func() { eng.SweepPushLoaders() })
	})
	router.RegisterSubject(subjectRouter, protocol.SubjectEdgeHeartbeatAck, func(env *protocol.Envelope, ack *protocol.EdgeHeartbeatAck) {
		// Only Core's ack to this process's own recent heartbeat, whole: a
		// leftover, or one of ours read too late, adopts no zone, moves no
		// feed, ack time or answer, and logs nothing (it is counted).
		// PIN: TestInboundGate_OnlyAnAnswerToThisProcessMovesAnything
		if !eng.TakeCoreAnswer(protocol.SubjectEdgeHeartbeatAck, env.CorID) {
			return
		}
		log.Printf("edge_handler: heartbeat ack: station=%s server_ts=%s", eng.StationID(), ack.ServerTS)
		adoptPlantTimezone(eng.AppConfig(), eng.ConfigPath(), ack.Timezone)
		eng.OnCoreAck(ack)
	})
	router.RegisterSubject(subjectRouter, protocol.SubjectNodeListResponse, func(_ *protocol.Envelope, resp *protocol.NodeListResponse) {
		log.Printf("edge_handler: received node list (%d nodes, %d loaders, %d payload-bin-types, %d scene points, %d scene edges)",
			len(resp.Nodes), len(resp.Loaders), len(resp.PayloadBinTypes), len(resp.ScenePoints), len(resp.SceneEdges))
		eng.ApplyNodeList(resp)
	})
	router.RegisterSubject(subjectRouter, protocol.SubjectCatalogPayloadsResponse, func(_ *protocol.Envelope, resp *protocol.CatalogPayloadsResponse) {
		log.Printf("edge_handler: received payload catalog (%d entries)", len(resp.Payloads))
		eng.ApplyCatalog(resp)
	})
	router.RegisterSubject(subjectRouter, protocol.SubjectOrderStatusResponse, func(env *protocol.Envelope, resp *protocol.OrderStatusResponse) {
		eng.HandleOrderStatusSnapshots(resp.Orders)
		eng.EndOrdersCoreDoesNotHold(env.CorID, resp.Orders)
		// The healing half: orders Core holds for this station that we did not
		// ask about, because we have no row for them. A dropped projection is
		// repaired here and nowhere else.
		eng.HandleUnlistedOrders(resp.Unlisted)
	})
	router.RegisterSubject(subjectRouter, protocol.SubjectEdgeRegisterRequest, func(_ *protocol.Envelope, req *protocol.EdgeRegisterRequest) {
		log.Printf("edge_handler: core requested re-registration: %s", req.Reason)
		hb.SendRegister()
		if err := eng.StartupReconcile(); err != nil {
			log.Printf("startup reconcile after register request: %v", err)
		}
	})
	router.RegisterSubject(subjectRouter, protocol.SubjectEdgeStale, func(_ *protocol.Envelope, stale *protocol.EdgeStale) {
		log.Printf("edge_handler: WARNING: core marked this edge as stale: %s — re-registering", stale.Message)
		hb.SendRegister()
		if err := eng.StartupReconcile(); err != nil {
			log.Printf("startup reconcile after stale notification: %v", err)
		}
	})
	router.RegisterSubject(subjectRouter, protocol.SubjectNodeStructureChanged, func(_ *protocol.Envelope, changed *protocol.NodeStructureChanged) {
		log.Printf("edge_handler: node structure changed: node=%s action=%s — refreshing node cache",
			changed.NodeName, changed.Action)
		hb.RequestNodeSync()
	})
	// The pickup notice: Core sends it in the transaction that records a lift
	// at a node this station models (service.BinService), and the Edge
	// flushes the released bin's accumulator and clears the runtime's active
	// order so later ticks attribute cleanly.
	router.RegisterSubject(subjectRouter, protocol.SubjectBinPickedUp, func(_ *protocol.Envelope, bp *protocol.BinPickedUp) {
		log.Printf("edge_handler: bin_picked_up: order=%s bin=%d at=%s",
			bp.OrderUUID, bp.BinID, bp.Location)
		eng.HandleBinPickedUpMessage(*bp)
	})
	// The landing: Core set a carrier down at a node, written in the
	// transaction that moved it and addressed to this station. It is the
	// door that binds a carrier Core placed; order.delivered binds nothing.
	router.RegisterSubject(subjectRouter, protocol.SubjectBinLanded, func(_ *protocol.Envelope, bl *protocol.BinLanded) {
		log.Printf("edge_handler: bin_landed: bin=%d at=%s epoch=%d seq=%d order=%s",
			bl.BinID, bl.CoreNodeName, bl.Epoch, bl.PlacedSeq, bl.OrderUUID)
		eng.HandleBinLanded(*bl)
	})
	// What became of the bin a cancelled order left on a robot's deck.
	// Notice only: stored for display, no order status or count moves.
	router.RegisterSubject(subjectRouter, protocol.SubjectBinReturn, func(_ *protocol.Envelope, br *protocol.BinReturn) {
		log.Printf("edge_handler: bin_return: order=%s bin=%s state=%s dest=%s",
			br.OrderUUID, br.BinLabel, br.State, br.Destination)
		eng.HandleBinReturn(*br)
	})
	// UOP adjustment from Core Bins record-count action. Admin sets
	// the absolute UOP value; Edge writes it directly to the runtime
	// cache and emits EventUOPAdjusted for SSE operator screen refresh.
	router.RegisterSubject(subjectRouter, protocol.SubjectUOPAdjustment, func(_ *protocol.Envelope, adj *protocol.UOPAdjustment) {
		log.Printf("edge_handler: uop_adjustment: node=%s bin=%d new=%d actor=%s",
			adj.CoreNodeName, adj.BinID, adj.NewRemaining, adj.Actor)
		eng.HandleUOPAdjustment(*adj)
	})
	// The version-stamp repair from Core: a count this node reported was
	// discarded for carrying a generation that had ended, so Core tells it the
	// current one. Epoch only, no count (protocol.BinEpochRefresh says why).
	router.RegisterSubject(subjectRouter, protocol.SubjectBinEpochRefresh, func(_ *protocol.Envelope, r *protocol.BinEpochRefresh) {
		log.Printf("edge_handler: bin_epoch_refresh: node=%s bin=%d epoch=%d",
			r.CoreNodeName, r.BinID, r.Epoch)
		eng.HandleBinEpochRefresh(*r)
	})
	// Sourceability feed from Core: the verdict per (process, style), what each
	// process can change over to, kept in SQLite so the changeover picker reads
	// it with no Core round trip.
	router.RegisterSubject(subjectRouter, protocol.SubjectSourcingState, func(_ *protocol.Envelope, r *protocol.SourcingStateReport) {
		eng.HandleSourcingState(*r)
	})
	// Supply refusals, broadcast by Core to every edge. Each edge stores the
	// whole set and filters locally: a loader card shows its own, a cell the
	// ones it has an outstanding call for.
	router.RegisterSubject(subjectRouter, protocol.SubjectSupplyRefusalState, func(_ *protocol.Envelope, st *protocol.SupplyRefusalState) {
		eng.HandleSupplyRefusalState(*st)
	})
	// Core's containment state, broadcast after a containment write and sent
	// to this Edge alone when its held digest differs. The containment page
	// reads the copy held here instead of calling Core.
	router.RegisterSubject(subjectRouter, protocol.SubjectContainmentSnapshot, func(_ *protocol.Envelope, snap *protocol.ContainmentSnapshot) {
		if err := eng.ApplyContainmentSnapshot(*snap); err != nil {
			log.Printf("edge_handler: containment snapshot: %v", err)
		}
	})
	// Core's node-bins feed: the bins at the nodes this Edge's stations draw,
	// sent to it after it publishes its watch list, after a change at a
	// watched node, and when its held digest differs. The station view reads
	// the copy held here.
	router.RegisterSubject(subjectRouter, protocol.SubjectBinsSnapshot, func(_ *protocol.Envelope, snap *protocol.NodeBinsSnapshot) {
		if err := eng.ApplyNodeBinsSnapshot(*snap); err != nil {
			log.Printf("edge_handler: node-bins snapshot: %v", err)
		}
	})
	// Core's answer to an ask (engine/ask.go): applied by its kind, then handed
	// to the waiting tap, if one is still waiting.
	router.RegisterSubject(subjectRouter, protocol.SubjectEdgeAnswer, eng.HandleEdgeAnswer)
	// Core's whole open refusal set, sent to this Edge when its refusals digest
	// differs from Core's. Merged per field, not copied; a failed apply is
	// logged by the engine and the next heartbeat's digest asks again.
	router.RegisterSubject(subjectRouter, protocol.SubjectSupplyRefusalSnapshot, func(_ *protocol.Envelope, snap *protocol.SupplyRefusalSnapshot) {
		_ = eng.ApplySupplyRefusalSnapshot(*snap)
	})
	// A whole order row pushed down by Core, for an order this Edge did not
	// create. Without it a Core-authored order is invisible here: nothing on
	// the board, and the delivery handler binds the bin alone.
	router.RegisterSubject(subjectRouter, protocol.SubjectOrderProjected, func(_ *protocol.Envelope, p *protocol.OrderProjection) {
		if _, err := eng.ApplyOrderProjection(*p); err != nil {
			log.Printf("edge_handler: order projection %s: %v", p.OrderUUID, err)
		}
	})
	// Core's correction of a seat (design M8): written as a row of the log,
	// a count set as of its row, a seat correction asking the seat repair.
	router.RegisterSubject(subjectRouter, protocol.SubjectLogCorrection, eng.HandleLogCorrection)
	for _, s := range protocol.EdgeInboundSubjects() {
		if !subjectRouter.Has(s) {
			log.Fatalf("shingoedge: subject router missing handler for %s — composition root is incomplete", s)
		}
	}

	// ── Protocol router (envelope Type dispatch) ───────────────────────
	// Every envelope Type is registered against either the EdgeHandler
	// order-channel method or, for TypeData, a closure that delegates to
	// the SubjectRouter built above.
	protoRouter := router.New[string]()
	router.Register(protoRouter, protocol.TypeData, func(env *protocol.Envelope, p *protocol.Data) {
		dataDbg("data subject=%s from=%s", p.Subject, env.Src.Station)
		subjectRouter.Dispatch(env, p)
	})
	// The order-channel types the Edge sends but does not receive, registered
	// as no-ops so every type in protocol.AllTypes() has a handler (the door
	// walk drives each); an unregistered one would surface on the router's
	// "no handler registered" log.
	router.Register(protoRouter, protocol.TypeOrderRequest, func(*protocol.Envelope, *protocol.OrderRequest) {})
	router.Register(protoRouter, protocol.TypeOrderCancel, func(*protocol.Envelope, *protocol.OrderCancel) {})
	router.Register(protoRouter, protocol.TypeOrderReceipt, func(*protocol.Envelope, *protocol.OrderReceipt) {})
	router.Register(protoRouter, protocol.TypeOrderRedirect, func(*protocol.Envelope, *protocol.OrderRedirect) {})
	router.Register(protoRouter, protocol.TypeComplexOrderRequest, func(*protocol.Envelope, *protocol.ComplexOrderRequest) {})
	router.Register(protoRouter, protocol.TypeOrderRelease, func(*protocol.Envelope, *protocol.OrderRelease) {})
	router.Register(protoRouter, protocol.TypeOrderIngest, func(*protocol.Envelope, *protocol.OrderIngestRequest) {})
	router.Register(protoRouter, protocol.TypeOrderAck, edgeHandler.HandleOrderAck)
	router.Register(protoRouter, protocol.TypeOrderWaybill, edgeHandler.HandleOrderWaybill)
	router.Register(protoRouter, protocol.TypeOrderUpdate, edgeHandler.HandleOrderUpdate)
	router.Register(protoRouter, protocol.TypeOrderDelivered, edgeHandler.HandleOrderDelivered)
	router.Register(protoRouter, protocol.TypeOrderError, edgeHandler.HandleOrderError)
	router.Register(protoRouter, protocol.TypeOrderCancelled, edgeHandler.HandleOrderCancelled)
	router.Register(protoRouter, protocol.TypeOrderStaged, edgeHandler.HandleOrderStaged)
	router.Register(protoRouter, protocol.TypeOrderSkipped, edgeHandler.HandleOrderSkipped)
	for _, t := range protocol.AllTypes() {
		if !protoRouter.Has(t) {
			log.Fatalf("shingoedge: protocol router missing handler for envelope type %s — composition root is incomplete", t)
		}
	}
	return protoRouter
}
