// main.go — ShinGo Edge composition root.
//
// This is the single place where all edge subsystems are created,
// configured, and wired together. Nothing runs until main() stitches
// the pieces.
//
// Startup sequence (main):
//   flags → restore check → debug log → config → DB → engine →
//   backup service → messaging → data sender → outbox drainer →
//   Kafka subscribers (on the kafka-connect-retry goroutine, beside
//   what follows) → HTTP server → shutdown
//
// Kafka wiring lives in setupKafkaSubscribers(), which needs the Kafka
// writer Connect builds. Connect contacts no broker, so it fails only
// on an empty broker list; the outbox drainer runs regardless and
// drains when a broker answers.
//
// The file also contains the interactive restore flow (--restore flag)
// and its prompt helpers at the bottom.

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
	"shingoedge/backup"
	"shingoedge/config"
	"shingoedge/engine"
	"shingoedge/messaging"
	"shingoedge/store"
	"shingoedge/store/counters"
	storemessaging "shingoedge/store/messaging"
	"shingoedge/uop"
	"shingoedge/www"
)

// Build stamp, fed by -ldflags from install-edge.sh (git describe /
// git rev-parse), mirroring shingo-core.
//
// This one is not just a log line: Version is what the heartbeat reports and
// what Core persists in edge_registry.version, so until 2026-07-25 — when the
// value was the hardcoded literal "dev" at the NewHeartbeater call below —
// every edge in every plant registered as "dev" and the column answered
// nothing.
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
		fmt.Fprintf(flag.CommandLine.Output(), "        outbox, plant_claims, plc, production_ticks, protocol, release\n")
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

// ensureIdentity gives this edge an identity if nobody has given it one.
//
// THIS REPLACES A REFUSAL, AND THE REFUSAL WAS RIGHT ABOUT THE WRONG THING.
//
// What it refused was `plant-a.line-1` — Namespace + "." + LineID, composed
// from two struct defaults. Nobody ever typed it, every unconfigured edge in
// the fleet produced the identical string, and two of them did not collide:
// they took turns owning one registry row while the clause that let them do it
// erased the evidence there had been two. Downstream, one of the pair received
// no dispatch traffic at all — a single-partition consumer group keyed on that
// same string — while heartbeating and registering normally.
//
// Refusing to boot closed that. It also closed something that was never the
// defect: an edge being able to come up AT ALL without a human first fetching a
// value out of Core. That property is what let whoever was holding the SD card
// deploy an edge, and taking it away moved a distributed-identity concept onto
// the shop floor, where the job is to make the line run.
//
// THE DISTINCTION IS COLLISION versus CREATION. The hazard was never that a box
// could bring a station into existence; it was that it could bring the SAME one
// into existence as another box, because the value was DERIVED rather than
// DRAWN. Sixty-four random bits cannot reach another station's row. So an edge
// may introduce itself — and Core marks the row unclaimed until a human says
// what it is (registry.Introduce, edge_registry.claimed_at).
//
// WHAT THIS STILL CANNOT DO, and must not: claim to be an EXISTING station.
// Replacement hardware takes the dead box's uid — read off Core, or restored
// from its backup — and that is a human act by construction, because a minted
// value is new by definition. That case is the entire reason the uid is
// re-issuable, and self-introduction does not touch it.
//
// THE MINT IS PERSISTED IMMEDIATELY, which is the part that is easy to get
// wrong. An edge that minted on every boot would introduce a new station on
// every restart and fill Core with abandoned rows, each holding a shift of
// work. Save() writes the whole struct in place over the existing file — the
// same call the config pages make — so it works despite /etc/shingo being
// root-owned, because the file itself is shingo-owned. If that write fails the
// edge still runs, and says loudly that its identity will not survive a
// restart; refusing there would re-create the outage this function removes.
func ensureIdentity(cfg *config.Config, configPath string) {
	if cfg.StationID() != "" {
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
			// Log and retry instead of log.Fatalf — a transient listener
			// error shouldn't kill the whole process. The supervisor
			// (Phase 1) handles real fatal cases; the retry handles
			// transient binds (port reuse during quick restart, brief
			// network blip on docker container restart).
			log.Printf("http server: %v — retrying in 5s", err)
			time.Sleep(5 * time.Second)
		}
	}()
	return srv
}

// setupKafkaSubscribers wires protocol ingestor, heartbeater, and all handler
// callbacks that need the Kafka writer. Called only when Connect succeeds, which
// it does whenever a broker is configured (Connect contacts none).
// plantClaimsPub hands the plant-claims publisher to the SubjectEdgeRegistered
// handler, which lives in setupKafkaSubscribers while the publisher is built in
// main().
//
// Package-level rather than a parameter because setupKafkaSubscribers already
// takes seven. main stores it before the engine starts, ahead of the
// subscribers (wired once: inline when the client is already connected, which
// it is not at boot, else from the kafka-connect-retry goroutine); atomic so
// that goroutine's read needs no other ordering, and a test that builds the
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

func setupKafkaSubscribers(eng *engine.Engine, msgClient *messaging.Client, cfg *config.Config, dbg *debuglog.Logger, stationID, instanceID string, db *store.DB) {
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
	// Q-034: attach the PLC-grouped cell catalog to every register so Core can
	// auto-derive cells (no manual cell setup). The points that read a live
	// process's counter, disabled ones included. Read errors degrade to no
	// catalog — registration must still succeed. A Core that answers the owned
	// map is sent the catalog on edge.cells as well (engine owned.go); the
	// register still carries it for an older Core.
	hb.CatalogFn = func() []protocol.CellCatalogEntry {
		cells, err := cellCatalog(db)
		if err != nil {
			log.Printf("heartbeat: cell catalog load failed: %v", err)
			return nil
		}
		return cells
	}
	// Plant display zone on every register/heartbeat, so Core's /edges table
	// shows what this edge is set to. Read from the LIVE config at send time,
	// not a boot snapshot: a zone saved mid-run (or adopted from Core) is
	// reported from the next heartbeat on, although this Edge's own display
	// and hourly bucketing keep the boot zone until a restart. Unset config
	// sends "" and Core's table shows the blank, which is the "go set it"
	// signal.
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

	// The production tick shipper's lag on every heartbeat, so Core's Inventory
	// page can flag a station whose tick feed has stalled — no message of its
	// own. A failed read (or no shipper) leaves the fields off.
	hb.TickLagFn = func() (int64, int64, bool) {
		pending, age, err := eng.ProductionTickLag()
		return pending, age, err == nil
	}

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
	hb.CoreSpeaksFeedsFn = eng.CoreSpeaksFeeds
	// The bins watch list rides the boot burst, so a restarted Edge has its
	// bins one round trip after it starts.
	hb.BinWatchFn = eng.PublishBinWatchAtBoot
	// A boot whose register or reconcile the broker refused owes them: the
	// heartbeater's first heartbeat that gets out sends the burst again, then
	// this reconcile, once (docket B14). PIN:
	// TestBootWiring_ABootThatMetNoBrokerOwesItsReconcile.
	hb.AfterOwedBurst = eng.StartupReconcile

	protoRouter := buildInboundRouter(eng, edgeHandler, hb, dataDbg)
	protoRouter.LogRegistration(log.Printf)

	// ── The live robot feed (protocol/ephemeral.go) ────────────────────
	// The engine opens the ephemeral topic only while Core names it (the
	// registration and ack handlers above call OfferEphemeralTopic) and this
	// Edge's config names the same one. Its reader holds one type, the
	// robot.positions addressed to this station; everything else on the topic
	// is dropped without a word. Wired before the subscribe, so the first
	// registration's topic finds the link.
	ephemeralRouter := router.New[string]()
	router.Register(ephemeralRouter, protocol.TypeRobotPositions, eng.HandleRobotPositions)
	eng.SetEphemeralLink(messaging.EphemeralLink{Client: msgClient, Deliver: router.ReadEphemeral(
		ingestor.SigningKey,
		func(h *protocol.RawHeader) bool { return h.Dst.Station == stationID },
		ephemeralRouter,
	)})
	ingestor.Dispatch = func(env *protocol.Envelope) {
		protoRouter.Dispatch(env, env.Type)
	}
	if err := msgClient.Subscribe(cfg.Messaging.DispatchTopic, func(data []byte) {
		eng.Inbound(func() { ingestor.HandleRaw(data) }) // inside the engine's stop wait
	}); err != nil {
		log.Printf("protocol ingestor subscribe: %v", err)
	} else {
		log.Printf("protocol ingestor listening on %s (station=%s)", cfg.Messaging.DispatchTopic, stationID)
	}

	// Wrap msgClient.Reconnect so a UI-triggered reconnect (operator saves
	// Messaging config) also re-fires the Heartbeater's boot burst.
	// Heartbeater.Start() sends it (register, node list and catalog requests,
	// bins watch, one heartbeat) once at process start; if Kafka was
	// unreachable then (or the client got wedged during a long outage), those
	// one-shots failed. The periodic loop sends a heartbeat every minute, and
	// re-asks the node list and catalog every two minutes only while Core does
	// not answer feeds (messaging Heartbeater loop); since docket B14 it also
	// re-sends a burst whose register was refused, once, with its first
	// heartbeat that gets out (AfterOwedBurst above). Before that, a failed
	// burst left an Edge unregistered until a manual restart at Shelbyville,
	// 2026-05-21. This makes the "Save Messaging" button a self-heal action
	// that does not wait for the next heartbeat.
	eng.SetKafkaReconnectFunc(func() error {
		if err := msgClient.Reconnect(); err != nil {
			return err
		}
		log.Printf("kafka reconnect: re-firing the heartbeater's boot burst (register, node list, catalog, bins watch, heartbeat)")
		hb.SendBootBurst()
		return nil
	})

	// The two Sync buttons ask through these: one send a press, answered ok
	// only when Kafka took it (docket R72; the burst and the loop keep their
	// tries). Set before Start, whose boot burst sends on this goroutine at
	// three tries a message: set after it, both answered ok and asked nothing
	// for the whole burst, 70 s and more with the broker down (docket D31). PIN:
	// TestBootWiring_TheHooksAWebHandlerCallsAreSetBeforeTheBurst.
	eng.SetNodeSyncFunc(hb.RequestNodeSyncOnce)
	eng.SetCatalogSyncFunc(hb.RequestCatalogSyncOnce)

	hb.Start()
	// Note: hb.Stop() is not deferred here — it lives for the process lifetime
	// and is cleaned up by the Kafka client close.

	// The debug page's edge.heartbeat is this heartbeater's body: Core's ack to
	// it reaches this Edge as the answer to its own digests (engine
	// HeartbeatBody).
	eng.SetHeartbeatBodyFunc(hb.HeartbeatBody)
	// Says what this build does NOT do, on purpose. Threshold replenishment moved
	// to Core; this Edge has no receiver for it and creates no loader empties from
	// one. The window where somebody reads this line is the Edge-first half of a
	// deploy, diagnosing a loader that is not being fed — and the answer they need
	// is "look at Core", which the line this replaced actively argued against.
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

func awaitShutdown(srv *http.Server, stopWeb func()) {
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh

	log.Println("Shutting down...")

	// Force exit on second signal
	go func() {
		<-sigCh
		log.Println("Forced shutdown")
		os.Exit(1)
	}()

	// Stop SSE event hub first so long-lived connections close
	stopWeb()

	// Graceful HTTP shutdown with 10s deadline
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		log.Printf("http server shutdown: %v", err)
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
	// IMPORTANT: this recover only catches panics on the main goroutine
	// — composition root, awaitShutdown, signal handling. Panics in
	// other goroutines bypass this and are caught by the Go runtime +
	// systemd supervisor + journald capture. SHINGO_PANIC_LOG path is
	// set by the systemd unit.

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
	// Resolved here, once, ahead of everything that consumes it — the Kafka
	// consumer group, the ingest filter, the envelope source address and the
	// backup manifest are all this one value, and the previous arrangement
	// derived it in four places at three points in the startup sequence.
	//
	// instanceID identifies this RUN. Drawn once, here, for the run: its one
	// reader is setupKafkaSubscribers (the heartbeater), which runs once,
	// inline or on the Kafka-retry goroutine below.
	instanceID := config.NewInstanceID()
	ensureIdentity(cfg, flags.configPath)
	stationID := cfg.StationID()

	// ── Database ────────────────────────────────────────────────────────
	db := mustOpenDatabase(cfg.DatabasePath)
	defer db.Close()

	// ── Engine ──────────────────────────────────────────────────────────
	eng := engine.New(engine.Config{
		AppConfig:   cfg,
		ConfigPath:  flags.configPath,
		DB:          db,
		LogFunc:     log.Printf,
		DebugLogger: dbg,
		// Sim mode injects the fake WarLink client (nil otherwise → real HTTP
		// client). sim_enabled.go / sim_disabled.go (T3.1).
		Warlink: simWarlinkClient(cfg),
	})
	// ── Plant-claims publisher (sourceability feed, Edge → Core) ───────
	// Publishes the plant-spec claim set so Core can mirror what every
	// process can source. Built before the engine starts: the engine's owned
	// map reads and sends the claims through it (ClaimsSource), and Start
	// reads every family it owns once before the first heartbeat quotes it.
	// Every report the publisher reads for an edit or a full publish is
	// handed to the engine, so its cached claims follow the spec. Start (below)
	// publishes one full snapshot, then one every plant_claims.snapshot_interval
	// (default 60m; late-joiner rebuild) while Core does not quote digests back.
	plantClaims := messaging.NewPlantClaimsPublisher(db, stationID, cfg.PlantClaims.SnapshotInterval)
	plantClaims.DebugLog = messaging.DebugLogFunc(dbg.Func("plant_claims"))
	plantClaims.CoreSpeaksFeeds = eng.CoreSpeaksFeeds
	plantClaims.Reported = eng.ClaimsReported
	plantClaims.ReportedAll = eng.ClaimsReportedAll
	// Publish it for the SubjectEdgeRegistered handler, registered in
	// setupKafkaSubscribers, which cannot take it as a parameter.
	plantClaimsPub.Store(plantClaims)
	eng.SetClaimsSource(plantClaims)
	// The cell catalog the engine sends on edge.cells to a Core that answers
	// the owned map: on a counter save, and when the ack's digest differs.
	eng.SetCellCatalogFunc(func() ([]protocol.CellCatalogEntry, error) { return cellCatalog(db) })
	eng.Start()
	defer eng.Stop()

	// Sim-only startup (poller + readiness gate + sim operator). engine.Start()
	// left the WarLink poller stopped because the dev config sets
	// warlink.enabled=false; sim mode starts it explicitly against the
	// injected fake (blocker S1). The wlClient is passed to wire the
	// readiness gate (G3).
	if cfg.Sim.Enabled {
		wlClient := eng.WarlinkClient()        // returns the injected fake
		startSimSubsystems(eng, cfg, wlClient) // sim_enabled.go / sim_disabled.go (no-op)
	}

	// ── Backup service ─────────────────────────────────────────────────
	backupSvc := backup.NewService(db, cfg, flags.configPath, "dev", log.Printf)
	backupSvc.Start()
	defer backupSvc.Stop()

	// ── Messaging (Kafka) ───────────────────────────────────────────────
	// UNCONDITIONAL. The old `if GroupID == ""` guard read a field that could
	// be non-empty only because a previous run of this very line had written a
	// derived value into the yaml (KafkaConfig.GroupID carried a yaml tag and
	// Config.Save marshals everything). Both live plants have that persisted
	// pin on line 22 of their Edge config. The field is runtime-only now, so
	// this assignment is the only thing that ever sets it.
	cfg.Messaging.Kafka.GroupID = cfg.KafkaGroupID()
	log.Printf("shingoedge: kafka consumer group=%s (derived from station identity)", cfg.Messaging.Kafka.GroupID)
	msgClient := messaging.NewClient(cfg.MessagingSettings)
	// Partition key = this edge's identity. Inert today (topics are created
	// with NumPartitions=1) and inert under the writer's default balancer,
	// which is why the balancer moved to Hash alongside it — see
	// messaging.Client.PartitionKey.
	msgClient.PartitionKey = stationID
	msgClient.DebugLog = messaging.DebugLogFunc(dbg.Func("kafka"))
	if cfg.Messaging.SigningKey != "" {
		msgClient.SigningKey = []byte(cfg.Messaging.SigningKey)
		log.Printf("shingoedge: envelope signing enabled")
	}
	defer msgClient.Close()

	// Inject the Kafka IsConnected closure so /status can report
	// kafka_connected without a hard engine→messaging dep.
	eng.SetKafkaConnFunc(msgClient.IsConnected)
	// And the last-publish outcome, which is the one that actually reports
	// broker reachability — IsConnected only says a writer exists.
	eng.SetKafkaLastPublishFunc(msgClient.LastPublish)

	// ── Data sender & outbox drainer ────────────────────────────────────
	dataSender := messaging.NewDataSender(msgClient, cfg.Messaging.OrdersTopic, nil)
	eng.SetSendFunc(func(env *protocol.Envelope) error {
		return dataSender.PublishEnvelope(env, "core data sync")
	})
	// Kafka reconnect wiring lives in setupKafkaSubscribers where the
	// Heartbeater is in scope — the wrapper re-fires register/node-sync/
	// catalog-sync after Reconnect, self-healing the "Kafka-unreachable-
	// at-startup wedges Edge silently" case.

	// Outbox drainer — runs unconditionally, drains when connected
	drainer := messaging.NewOutboxDrainer(db, msgClient, &cfg.Messaging)
	drainer.DebugLog = messaging.DebugLogFunc(dbg.Func("outbox"))
	// Ring the drainer on enqueue so a message does not wait out the tick for
	// its first send attempt. The interval keeps its other job — the retry and
	// purge cadence — unchanged.
	storemessaging.SetEnqueueNotifier(drainer.Notify)
	defer storemessaging.SetEnqueueNotifier(nil)
	drainer.Start()
	defer drainer.Stop()

	// ── Production tick shipper ────────────────────────────────────────
	// The heartbeat dashboards' feed ships from counter_snapshots: the poll
	// pass writes each tick's row and rings the shipper, which publishes one
	// production.ticks message per pass straight to Kafka — no outbox row. Its
	// cursor persists at most once a minute. A shipper that cannot start (its
	// cursor unreadable) leaves the feed off and says so on /status rather
	// than stopping the Edge over a dashboard feed.
	if tickShipper, err := messaging.NewTickShipper(db, func(b []byte) error {
		return msgClient.Publish(cfg.Messaging.OrdersTopic, b)
	}, stationID); err != nil {
		log.Printf("WARNING production tick shipper not started: %v — the heartbeat dashboards get no ticks from this edge", err)
	} else {
		tickShipper.DebugLog = messaging.DebugLogFunc(dbg.Func("production_ticks"))
		tickShipper.Start()
		defer tickShipper.Stop()
		eng.SetProductionTickNotifier(tickShipper.Notify)
		eng.SetProductionTickLagFunc(tickShipper.Lag)
	}

	// ── UOP mutator ────────────────────────────────────────────────────
	// Accumulates per-bin UOP deltas and dirty lineside pile levels from
	// the PLC tick path, the operator release path and the pile writes;
	// flushes through the same outbox on a 5s
	// cadence plus the release-click / loader-confirm / A/B-flip flush
	// triggers. Core applies bin deltas to bins.uop_remaining and sets its
	// lineside_buckets mirror to each pile level.
	uopMutator := uop.New(db, stationID, db, db)
	uopMutator.SetDebugLog(uop.DebugLogFunc(dbg.Func("inventory_delta")))
	eng.SetInventoryDeltaSink(uopMutator)
	uopMutator.Start()
	defer uopMutator.Stop()
	// Boot: re-send every pile row's level, unconditionally. Core applies
	// each under its seq guard, so a Core that already has them changes
	// nothing and one that lost them (or never had them) is re-seeded.
	if _, err := uopMutator.ResendLevels(); err != nil {
		log.Printf("uop: boot resend of lineside pile levels: %v", err)
	}

	// ── Kafka connect & subscribe ───────────────────────────────────────
	//
	// Background retry-with-backoff. Connect builds the Kafka writer and
	// contacts no broker (messaging Client.Connect), so it fails only on an
	// empty broker list, and this loop retries until one is configured; a
	// broker down at boot is waited out by the reader's backoff and the
	// senders' tries, not here. IsConnected should read false here (no
	// Connect has run), so the wiring runs on the retry goroutine.
	//
	// /status exposes kafka_connected and subscribers_wired so operators can
	// see the deaf-but-running state. The boot log says so loudly, once, when
	// Connect fails. PIN: TestBootWiring_TheWarningPrintsOnlyWhenConnectFails.
	if msgClient.IsConnected() {
		setupKafkaSubscribers(eng, msgClient, cfg, dbg, stationID, instanceID, db)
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
					time.Sleep(backoff)
					if backoff < 60*time.Second {
						backoff *= 2
						if backoff > 60*time.Second {
							backoff = 60 * time.Second
						}
					}
					continue
				}
				log.Printf("kafka writer built — wiring subscribers (Connect contacts no broker)")
				setupKafkaSubscribers(eng, msgClient, cfg, dbg, stationID, instanceID, db)
				return
			}
		})
	}

	// ── WAL checkpoint ticker ──────────────────────────────────────────
	// PRAGMA wal_checkpoint(TRUNCATE) once per hour keeps the WAL file
	// from growing unbounded under sustained writes on SD-card storage.
	// Cheap operation, well-understood SQLite primitive.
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
	// ONE RUNG LEFT. The counting ladder used to have three:
	//
	//   counter_snapshots  raw poll rows           14 days     purged here
	//   hourly_counts      per process/style/hour  permanent   (was 90 days)
	//   daily_counts       per process/style/day   FROZEN, nothing writes it
	//
	// The hourly purge went when the hours became the counting record: a row
	// exists only for an hour that produced, so the growth it bounded is
	// hundreds of rows a year. The daily roll-up went with it, because a stored
	// day total has to be keyed by a plant-local date and that puts a timezone
	// back into stored data. Day totals are derived from the UTC buckets if and
	// when something asks; nothing does today.
	//
	// So snapshots are all that ages out, and they are raw and genuinely
	// unbounded.
	// The VACUUM still wants to be last, so it sees every page the purge
	// freed. The step logs and continues rather than aborting the pass.
	//
	// counter_snapshots is the table with a real growth driver: roughly one
	// row per part produced, 472 per counter per calendar day, and no purge
	// until now. Every row ages out, jumps included: a jump is counted at
	// the poll, so there is no operator's popover left to keep.
	//
	// A DEDICATED TICKER, NOT A SECOND COUNTER ON THE OUTBOX DRAINER.
	// PurgeOldOutbox rides Drainer.run() every hundredth cycle, and bolting
	// this on there is the cheaper edit — but it would put a counters
	// concern inside the messaging drainer, where the next person changing
	// the drain interval silently changes the retention cadence too. Six
	// hours is four passes a day against a 14-day window: the exact cutoff
	// moment does not matter, only that the backlog is bounded.
	//
	// The VACUUM is the other half. auto_vacuum is NONE, so the first
	// purge's ~147k deleted rows go to the freelist and the file does not
	// shrink until something rebuilds it; VacuumIfFragmented does that once
	// and then stops firing on its own (see the constant's comment).
	//
	// THE FIRST PASS ON AN EXISTING PLANT IS IRREVERSIBLE AND NEEDS AN EXPORT
	// FIRST. Everything else in this change deletes only rows Core already
	// holds — but Core's cell_part_events archive starts 2026-06-08 and
	// one plant's counter_snapshots start 2026-04-22, so 34.8% of the rows
	// on that Pi exist in exactly one place. The first purge after this
	// deploys removes them. Take a copy before the first tick: the Edge is
	// stopped during install-edge.sh, so a plain file copy of
	// /var/lib/shingo-edge/shingoedge.db alongside the install is enough, and
	// it must happen on the deploy, not afterwards.
	//
	// THE HOURLY PURGE IS INSIDE THAT SENTENCE, WITH ONE QUALIFIER. It deletes
	// only rows daily_counts already holds the total for, so no production
	// disappears in aggregate — but the HOUR-LEVEL resolution does, and for
	// dates before Core's 2026-06-08 archive start there is no second copy of
	// it anywhere. That plant's first pass takes 78 such rows, all from
	// 2026-04-22..27. The same one file copy covers it; no separate step.
	//
	// Nothing here enforces that, deliberately — a switch to disable a purge
	// is a switch someone leaves off. What the schedule does give is room: the
	// ticker fires on the tick and not at boot, so the first pass is six hours
	// after the edge comes back up.
	//
	// One thing this ticker is NOT accounting for: deploy/db-migration.sh's
	// per-table count(*) diff. That gate compares a stopped database against
	// its own copy — Step 1 refuses to run while a shingoedge process is
	// alive, and install-edge.sh stops the unit before calling it — so this
	// purge cannot run inside the gate's window and cannot fail it.
	//
	// NO NEW VACUUM, AND THAT IS A DECISION. VacuumIfFragmented's 20% freelist
	// threshold already covers both new cases. The hourly purge is far too
	// small to move it — 78 rows, ~6 KB, measured on that plant's restored
	// database — so it correctly never fires on that account. Another plant's
	// standing 14.83 MB freelist (70.2% of a 21.13 MB file, measured 2026-07-30)
	// is over the threshold and will be reclaimed on its first tick after this
	// deploys, without anything new being written. Incremental vacuum was the
	// alternative and is rejected: switching auto_vacuum NONE -> INCREMENTAL on
	// an existing file needs a full VACUUM anyway to build the pointer-map
	// pages, so it costs the same one-time rebuild AND then charges every
	// future write on the SD card for ptrmap maintenance — a recurring cost to
	// avoid a rebuild that the threshold already makes a once-ever event. It
	// also never defragments, which is the half that matters on flash.
	// No reporting zone is resolved here any more: with day totals derived at
	// read time, nothing on this timer needs one. The engine still resolves it
	// once for CounterService, and that call is what logs the zone and its
	// source at boot.
	retentionStop := make(chan struct{})
	defer close(retentionStop)
	goSafe("store-retention", func() {
		ticker := time.NewTicker(6 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-retentionStop:
				return
			case <-ticker.C:
				if n, err := counters.PurgeOldSnapshots(db.DB, counters.SnapshotRetention); err != nil {
					log.Printf("retention: purge counter snapshots: %v", err)
				} else if n > 0 {
					log.Printf("retention: purged %d counter snapshots older than %s", n, counters.SnapshotRetention)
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

	// Style flips publish the changed process's plant.claims so Core's
	// is_active follows within one message instead of up to the next
	// snapshot. The engine verb (lineside_strand.go flipActiveStyle) rings
	// this on every real flip, through both doors (admin + cutover).
	eng.SetPlantClaimsFunc(func(processID int64) {
		if err := plantClaims.PublishChanged(processID); err != nil {
			log.Printf("plant_claims: style-flip publish: %v", err)
		}
	})
	plantClaims.Start()
	defer plantClaims.Stop()

	addr := fmt.Sprintf("%s:%d", cfg.Web.Host, cfg.Web.Port)
	srv := startHTTPServer(addr, router)

	awaitShutdown(srv, stopWeb)

	// Stop the engine before the deferred stops run. Defers run last in,
	// first out, so the deferred eng.Stop above would run after
	// uopMutator.Stop: its final flush would happen
	// while the PLC poll was still recording ticks, and a tick recorded
	// after it never reached Core. Stop joins the poll goroutine, and a tick
	// is handled synchronously inside the poll pass, so once it returns the
	// accumulators are quiet and its final flush carries every tick. The
	// deferred call is then a no-op.
	eng.Stop()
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
// restore needs before anything else can run.
//
// Split out for the reason the rest of this function cannot be tested: it takes
// the reader rather than reaching for os.Stdin, so the prompt sequence, the
// us-east-1 region default and the two yes/no defaults are drivable from a
// strings.Reader.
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

// adoptPlantTimezone takes the plant clock Core offers on a heartbeat ack, so
// a site is configured in ONE place instead of once per box. It is the whole
// point of protocol.EdgeHeartbeatAck.Timezone.
//
// IT FILLS A BLANK AND NOTHING ELSE. A zone already in this edge's config —
// typed into the yaml, or saved through /system-config — always wins. Config
// arriving over a network must never overwrite a local decision: the wire is
// how a site distributes a default, not how it overrides a deliberate one.
//
// Core sends its EXPLICITLY configured zone, so an empty offer means "Core was
// not told either" rather than "Core says UTC". Nothing to adopt, nothing
// logged, and every box stays visibly unset — which is the honest state and the
// signal that somebody still has to say what the plant clock is.
//
// The value is validated before it is written: a zone that does not parse would
// otherwise sit in the yaml and only surface at the next boot, as a logged
// fallback on a headless box.
//
// Applies at RESTART, matching the same contract /system-config's timezone
// field states out loud — plantLocation and the reporting zone are both
// captured once at startup.
func adoptPlantTimezone(cfg *config.Config, configPath, offered string) {
	if offered == "" || cfg == nil {
		return
	}
	// The one save path's mutex, held across the read, the write, the save
	// and the rollback below, so a config-page save cannot interleave and
	// write the old (blank) zone back. Taken before cfg.Lock, as everywhere.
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
	// Every protocol.Subject* constant is registered against the closure that
	// drives the corresponding Edge subsystem (engine method, heartbeater
	// resync trigger, node structure changes, etc). Pre-router this was done
	// via nine EdgeHandler.Set*Handler setters (since removed); the router is now the
	// registration surface and EdgeHandler holds only order-channel
	// state.
	subjectRouter := router.NewSubject()

	router.RegisterSubject(subjectRouter, protocol.SubjectEdgeRegistered, func(_ *protocol.Envelope, reg *protocol.EdgeRegistered) {
		log.Printf("edge_handler: registration acknowledged: station=%s msg=%s", eng.StationID(), reg.Message)
		// Core's verified ephemeral topic, or none: the live robot feed's
		// link opens and closes on what each registration and ack say.
		eng.OfferEphemeralTopic(reg.EphemeralTopic)
		// Republish the full claim set on every registration, not just at boot.
		// This is the path that covers CORE restarting: Core sends
		// EdgeRegisterRequest to an edge it does not recognise, the edge
		// re-registers, and the ack lands here. Without it, a restarted Core
		// waits out the (now hourly) safety snapshot with an empty mirror.
		if pub := plantClaimsPub.Load(); pub != nil {
			goSafe("plant-claims-on-register", func() {
				if err := pub.PublishAll(); err != nil {
					log.Printf("plant_claims: publish on register: %v", err)
				}
			})
		}
		// A re-register (past this Edge's first 30 s: Core restarted, asked
		// for it, or marked this Edge stale) asks for the node list and the
		// catalog only of a Core that does not answer feeds: one that does
		// sends either when the next heartbeat quotes a digest it does not
		// hold. Both conditions, not one: at boot this reply lands before the
		// first ack, while CoreSpeaksFeeds is still false, so the uptime
		// check is what keeps a boot to the burst's asks. PIN:
		// TestBootAsks_TheRegisteredReplyAsksOnlyPastThirtySeconds.
		if eng.Uptime() > 30 && !eng.CoreSpeaksFeeds() {
			hb.RequestNodeSync()
			hb.RequestCatalogSync()
		}
		// Sync manual_swap claims to Core's demand registry. Pre-side-cycle
		// this also called StartupSweepManualSwap to seed empty-in orders
		// at every loader — unnecessary now that empty-ins are driven by
		// Core deciding the replenishment itself and pushing down a whole order, or by
		// operator staging.
		// Unloaders: catch any window that became free (or supply that
		// arrived) while Edge was offline. The sweep asks Core for a full at every
		// consume loader with an inbound source and a window on this Edge,
		// AutoPush or not (pushUnloaders reads no AutoPush); after it,
		// only an AutoPush unloader's own gates pull again. Mirrors the
		// loader-side reasoning that demand triggers fire while we were
		// unreachable, so a startup pass keeps the queue current.
		goSafe("engine-SweepPushUnloaders", func() { eng.SweepPushUnloaders() })
		goSafe("engine-SweepPushLoaders", func() { eng.SweepPushLoaders() })
	})
	router.RegisterSubject(subjectRouter, protocol.SubjectEdgeHeartbeatAck, func(_ *protocol.Envelope, ack *protocol.EdgeHeartbeatAck) {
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
	router.RegisterSubject(subjectRouter, protocol.SubjectOrderStatusResponse, func(_ *protocol.Envelope, resp *protocol.OrderStatusResponse) {
		eng.HandleOrderStatusSnapshots(resp.Orders)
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
	// Item 11: SEND PARTIAL BACK pickup notification. Fires when Core's
	// rds.Poller observes the robot finished the pickup block — Edge
	// flushes the released bin's accumulator and clears the runtime's
	// active order so subsequent ticks attribute cleanly.
	router.RegisterSubject(subjectRouter, protocol.SubjectBinPickedUp, func(_ *protocol.Envelope, bp *protocol.BinPickedUp) {
		log.Printf("edge_handler: bin_picked_up: order=%s bin=%d at=%s",
			bp.OrderUUID, bp.BinID, bp.Location)
		eng.HandleBinPickedUpMessage(*bp)
	})
	// The landing (Lane H, H.1): Core set a carrier down at a node, written in
	// the transaction that moved it and addressed to this station. The one
	// door that binds a carrier Core placed; order.delivered binds nothing
	// (H.5). Registered here in the same place the subject joins
	// EdgeInboundSubjects, so the boot coverage assertion holds.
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
	// discarded for carrying a generation that had ended, so Core is telling it
	// the current one. Epoch only — no count rides this message; see
	// protocol.BinEpochRefresh for why that is not negotiable. Registered here
	// in the same place the subject joins EdgeInboundSubjects, so the boot
	// coverage assertion holds.
	router.RegisterSubject(subjectRouter, protocol.SubjectBinEpochRefresh, func(_ *protocol.Envelope, r *protocol.BinEpochRefresh) {
		log.Printf("edge_handler: bin_epoch_refresh: node=%s bin=%d epoch=%d",
			r.CoreNodeName, r.BinID, r.Epoch)
		eng.HandleBinEpochRefresh(*r)
	})
	// Sourceability feed from Core: the verdict per (process, style) — what each
	// process can change over to. Edge persists it to SQLite so the changeover
	// picker reads it with no Core round-trip. Registered here in the same place
	// the subject joins EdgeInboundSubjects, so the boot coverage assertion holds.
	router.RegisterSubject(subjectRouter, protocol.SubjectSourcingState, func(_ *protocol.Envelope, r *protocol.SourcingStateReport) {
		eng.HandleSourcingState(*r)
	})
	// Supply refusals, broadcast by Core to every edge. Registered here in the
	// same place the subject joins EdgeInboundSubjects, so the boot coverage
	// assertion holds. Each edge stores the whole set and filters locally — a
	// loader card shows its own, a cell shows the ones it has an outstanding
	// call for.
	router.RegisterSubject(subjectRouter, protocol.SubjectSupplyRefusalState, func(_ *protocol.Envelope, st *protocol.SupplyRefusalState) {
		eng.HandleSupplyRefusalState(*st)
	})
	// Core's containment state, broadcast after a containment write and sent
	// to this Edge alone when its held digest differs. The containment page
	// reads the copy held here instead of calling Core. Registered here in the
	// same place the subject joins EdgeInboundSubjects.
	router.RegisterSubject(subjectRouter, protocol.SubjectContainmentSnapshot, func(_ *protocol.Envelope, snap *protocol.ContainmentSnapshot) {
		if err := eng.ApplyContainmentSnapshot(*snap); err != nil {
			log.Printf("edge_handler: containment snapshot: %v", err)
		}
	})
	// Core's node-bins feed: the bins at the nodes this Edge's stations draw,
	// sent to this Edge alone after it publishes its watch list, after a change
	// at a watched node, and when its held digest differs. The station view
	// reads the copy held here. Registered here in the same place the subject
	// joins EdgeInboundSubjects.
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
	// create. Without it a Core-authored order is invisible here: nothing on the
	// board, and the delivery handler falls back to binding the bin alone.
	// Registered here in the same place the subject joins EdgeInboundSubjects, so
	// the boot coverage assertion holds.
	router.RegisterSubject(subjectRouter, protocol.SubjectOrderProjected, func(_ *protocol.Envelope, p *protocol.OrderProjection) {
		if _, err := eng.ApplyOrderProjection(*p); err != nil {
			log.Printf("edge_handler: order projection %s: %v", p.OrderUUID, err)
		}
	})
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
	// Edge sends these order-channel types to Core but never receives
	// them. Register as inline no-ops so the Phase 3.5 startup assertion
	// (every type in protocol.AllTypes() has a handler) is satisfied
	// without a junk MessageHandler implementation. The "no handler
	// registered" router log makes accidental inbound order-channel
	// traffic visible if it ever shows up.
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
