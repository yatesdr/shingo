// main.go is ShinGo Core's composition root: where every subsystem is
// created, configured and wired together. The startup sequence (main):
//
//	flags → debug log → config → DB → fleet adapter → messaging →
//	engine → protocol ingestor → outbox drainer → web server → shutdown
//
// The helpers follow that order; a must* helper exits the process when it
// fails. To find where a subsystem is created, search for its constructor
// (engine.New, protocol.NewIngestor, messaging.NewOutboxDrainer).

package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // embed the IANA tz database so PLANT_TIMEZONE (Q-004)
	// resolves on any host regardless of OS tzdata — air-gapped single-binary
	// deploys (Proxmox VMs) can't rely on system zoneinfo being present.

	"shingo/protocol"
	"shingo/protocol/debuglog"
	"shingo/protocol/liveness"
	"shingocore/acts"
	"shingocore/config"
	"shingocore/dispatch"
	"shingocore/engine"
	"shingocore/fleet"
	"shingocore/fleet/seerrds"
	"shingocore/messaging"
	"shingocore/messaging/middleware"
	"shingocore/service"
	"shingocore/store"
	storemessaging "shingocore/store/messaging"
	"shingocore/store/robotconfidence"
	"shingocore/www"
)

// Build stamp, fed by -ldflags at build time from the shingo-core Makefile
// and install-core.sh (git describe / git rev-parse). Left at these defaults
// a binary cannot say which commit it is, and its boots cannot be tied to a
// deploy.
var (
	Version = "dev"
	Commit  = "unknown"
)

// coreFlags holds parsed command-line flags.
type coreFlags struct {
	configPath string
	resetDB    bool
	fileFilter []string // nil = no file; empty = all subsystems; populated = specific
	pprofPort  int      // 0 = profiler off (pprof.go)
}

// parseFlags handles the custom --log-debug stripping and standard flag parsing.
// Exits on --help or --version.
func parseFlags() coreFlags {
	filteredArgs, fileFilter := debuglog.ParseDebugFlag(os.Args[1:])
	os.Args = append(os.Args[:1], filteredArgs...)

	showVersion := flag.Bool("version", false, "print version and exit")
	configPath := flag.String("config", "shingocore.yaml", "path to config file")
	resetDB := flag.Bool("reset-db", false, "wipe database before starting (requires confirmation)")
	showHelp := flag.Bool("help", false, "show help")
	pprofPort := flag.Int("pprof-port", 0, "serve net/http/pprof on 127.0.0.1 at this port (0 = off)")
	flag.Parse()

	if *showHelp {
		printUsage(os.Stdout)
		os.Exit(0)
	}
	if *showVersion {
		fmt.Println("shingocore", Version, "("+Commit+")")
		os.Exit(0)
	}
	// Core takes flags only, and flag.Parse stops at the first argument that
	// is not one: left unread, `shingocore -config X migrate down 185` (the
	// command after a flag) would start a live Core.
	// PIN: TestMain_AnArgumentAfterTheFlagsIsUsage
	if flag.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "shingocore: %q is not a flag, and Core takes flags only: a migrate command goes "+
			"first (shingocore migrate -config PATH check), and a debug filter is one word (--log-debug=rds)\n\n", flag.Arg(0))
		printUsage(os.Stderr)
		os.Exit(2)
	}

	return coreFlags{configPath: *configPath, resetDB: *resetDB, fileFilter: fileFilter, pprofPort: *pprofPort}
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: shingocore [options]")
	fmt.Fprintln(w, "       shingocore migrate [-config PATH] check | down N   (shingocore migrate -help)")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Options:")
	fmt.Fprintln(w, "  --config PATH         config file path (default: shingocore.yaml)")
	fmt.Fprintln(w, "  --reset-db            wipe database before starting (requires confirmation)")
	fmt.Fprintln(w, "  --version             show version")
	fmt.Fprintln(w, "  --log-debug[=FILTER]  enable debug log to shingo-debug.log")
	fmt.Fprintln(w, "                        FILTER: comma-separated subsystems (default: all)")
	fmt.Fprintln(w, "  --pprof-port PORT     serve net/http/pprof on 127.0.0.1:PORT (default 0: off)")
	fmt.Fprintln(w, "  --help                show this help")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Debug subsystems:")
	fmt.Fprintln(w, "  rds           Fleet manager (Seer RDS) HTTP requests/responses")
	fmt.Fprintln(w, "  kafka         Kafka connect, publish, subscribe, receive")
	fmt.Fprintln(w, "  dispatch      Order lifecycle: request routing, fleet dispatch")
	fmt.Fprintln(w, "  protocol      Protocol envelope decode/encode")
	fmt.Fprintln(w, "  outbox        Outbox drain cycles and delivery")
	fmt.Fprintln(w, "  core_handler  Inbound message handler dispatch")
	fmt.Fprintln(w, "  inbox_dedup   Inbound duplicate-message gate (inbox_messages)")
	fmt.Fprintln(w, "  engine        Engine wiring, vendor status changes")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "--log-debug gates the FILE only. What reaches stderr (journald under")
	fmt.Fprintln(w, "systemd) is logging.stderr_subsystems in the YAML; the browser log UI")
	fmt.Fprintln(w, "shows every subsystem regardless.")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Examples:")
	fmt.Fprintln(w, "  shingocore --log-debug              # all subsystems to file")
	fmt.Fprintln(w, "  shingocore --log-debug=rds           # only RDS to file")
	fmt.Fprintln(w, "  shingocore --log-debug=rds,dispatch  # RDS + dispatch to file")
}

func mustInitDebugLog(fileFilter []string) *debuglog.Logger {
	dbg, err := debuglog.New(1000, fileFilter)
	if err != nil {
		log.Fatalf("debug log: %v", err)
	}
	if dbg.FileEnabled() {
		if len(fileFilter) > 0 {
			log.Printf("shingocore: debug log enabled (file: shingo-debug.log, subsystems: %s)", strings.Join(fileFilter, ","))
		} else {
			log.Printf("shingocore: debug log enabled (file: shingo-debug.log, all subsystems)")
		}
	}
	return dbg
}

// applyLogGate narrows debuglog's stderr mirror to the configured allow-list.
//
// Runs after config load, so the handful of lines emitted during early boot
// still reach the journal unconditionally — that window is where a fatal
// config or DB error lands, and it is a few lines, not a firehose.
//
// The effective list is logged because the allow-list is default-deny: a
// subsystem added later is silently absent from the journal until someone
// opts it in, and this line is where that becomes visible.
func applyLogGate(dbg *debuglog.Logger, cfg *config.Config) {
	allow := cfg.Logging.ResolveStderrSubsystems()
	dbg.SetStderrSubsystems(allow)
	if allow == nil {
		log.Printf("shingocore: debug log mirroring ALL subsystems to stderr (logging.stderr_subsystems: all)")
		return
	}
	if len(allow) == 0 {
		log.Printf("shingocore: debug log stderr mirror disabled (ring buffer and log UI unaffected)")
		return
	}
	log.Printf("shingocore: debug log mirroring to stderr: %s", strings.Join(allow, ","))
}

func mustLoadConfig(path string) *config.Config {
	cfg, err := config.Load(path)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	return cfg
}

func maybeResetDB(resetDB bool, cfg *config.Config) {
	if !resetDB {
		return
	}
	fmt.Fprintf(os.Stderr, "WARNING: This will permanently delete all data in the database.\n")
	fmt.Fprintf(os.Stderr, "Type 'yes' to confirm: ")
	var answer string
	fmt.Scanln(&answer)
	if answer != "yes" {
		fmt.Fprintln(os.Stderr, "Aborted.")
		os.Exit(1)
	}
	if err := store.ResetDatabase(&cfg.Database); err != nil {
		log.Fatalf("reset database: %v", err)
	}
	log.Printf("shingocore: database reset complete")
}

func mustOpenDatabase(cfg *config.Config) *store.DB {
	db, err := store.Open(&cfg.Database)
	if err != nil {
		log.Fatalf("open database: %v", err)
	}
	log.Printf("shingocore: database open (postgres)")
	refuseUnmarkedLanes(db)
	logGateCensus(db)
	catchUpPlacementSeq(db)
	return db
}

// catchUpPlacementSeq moves the placement sequence above the highest stamp any
// station's heartbeat has named (store.DB.CatchUpPlacementSeqToStations),
// before the engine starts, so a move after it draws above every told stamp
// this database has stored; a stamp told after the backup a restore came
// from is not among them. A failure is logged, not fatal: each station's
// next heartbeat moves it too.
func catchUpPlacementSeq(db *store.DB) {
	high, from, moved, err := db.CatchUpPlacementSeqToStations()
	switch {
	case err != nil:
		log.Printf("shingocore: could not move the placement sequence above the stations' told stamps: %v", err)
	case moved:
		log.Printf("shingocore: the stations were told placement stamp %d, past this Core's sequence at %d — "+
			"moved the sequence up to it (a Core restored from a backup?)", high, from)
	}
}

// refuseUnmarkedLanes stops the boot on a database with a lane that has no
// waiting spot. Every lane entry goes through the splice and the lane oracle,
// which need a mark to hold a robot at; the store refuses an unmarked lane from
// now on, and a database written before that rule is refused here, naming each
// lane, so it is marked (its group's wait_points) before Core runs on it.
func refuseUnmarkedLanes(db *store.DB) {
	lanes, err := db.UnmarkedLanes()
	if err != nil {
		log.Fatalf("shingocore: could not check every lane has a waiting spot: %v", err)
	}
	if len(lanes) > 0 {
		log.Fatalf("shingocore: %d lane(s) have no waiting spot — give each group its wait points "+
			"(group_wait_points) before starting: %s", len(lanes), strings.Join(lanes, ", "))
	}
}

// logGateCensus logs the gate census at boot, on a clean scene too: an
// enablement fact that appears only when something is wrong cannot be
// checked. dispatch.CensusGateConfig says what the line does. Not fatal.
func logGateCensus(db *store.DB) {
	census, err := dispatch.CensusGateConfig(db)
	if err != nil {
		log.Printf("shingocore: gate census failed: %v", err)
		return
	}
	for _, l := range census {
		log.Printf("shingocore: gate census: %s", l)
	}
}

func startHTTPServer(addr string, handler http.Handler) *http.Server {
	srv := &http.Server{
		Addr:        addr,
		Handler:     handler,
		IdleTimeout: 120 * time.Second,
	}
	go func() {
		log.Printf("shingocore: web server listening on %s", addr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("web server: %v", err)
		}
	}()
	return srv
}

// awaitShutdown waits for SIGINT or SIGTERM, stops the web side and returns
// when the signal came. The deferred stops in main run after it returns;
// "shingocore: stopped" is main's last line, once they have.
func awaitShutdown(srv *http.Server, stopWeb func()) (signalledAt time.Time) {
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	sig := <-sigCh
	signalledAt = time.Now()

	log.Printf("shingocore: shutting down... (%v)", sig)
	done := stopStage("web stop (the SSE hub)")
	stopWeb()
	done()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done = stopStage("HTTP shutdown (5 s limit)")
	srv.Shutdown(ctx)
	done()
	return signalledAt
}

// stopStage logs one stage of the stop, by name, as it starts, and returns the
// call that logs it done with how long it took: every stage between the signal
// and the exit leaves a pair, so a stop that does not finish names the stage
// it was in.
func stopStage(name string) (done func()) {
	log.Printf("shingocore: shutdown: %s: begin", name)
	start := time.Now()
	return func() {
		log.Printf("shingocore: shutdown: %s: done in %s", name, time.Since(start).Round(time.Millisecond))
	}
}

func main() {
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

	// The stop's last line, once every deferred stop below has run: set when
	// the signal is taken, so a boot that ends otherwise does not print it.
	var signalledAt time.Time
	defer func() {
		if !signalledAt.IsZero() {
			log.Printf("shingocore: stopped, %s after the signal", time.Since(signalledAt).Round(time.Millisecond))
		}
	}()

	// ── Flags & config ──────────────────────────────────────────────────
	if len(os.Args) > 1 && os.Args[1] == "migrate" {
		os.Exit(runMigrate(os.Args[2:], os.Stdout, os.Stderr))
	}
	flags := parseFlags()

	// Build stamp first, before anything that can fatal, not beside the
	// "ready" line: a boot that dies during config or DB open never reaches
	// ready, and those are the boots worth attributing to a commit.
	log.Printf("shingocore: starting version=%s commit=%s config=%s", Version, Commit, flags.configPath)
	// Before config and DB open, so a boot that hangs can be profiled too.
	startPprof(pprofAddr(flags.pprofPort))
	// Hand the stamp to the web layer so the Core Health strip can show it
	// beside uptime — "0d 00h 14m" next to a red verdict reads as "it broke
	// right after a restart" with no correlation work.
	www.SetBuildInfo(Version, Commit, time.Now())

	dbg := mustInitDebugLog(flags.fileFilter)
	defer dbg.Close()

	cfg := mustLoadConfig(flags.configPath)
	applyLogGate(dbg, cfg)
	if cfg.Sim.Enabled {
		simGuard() // sim_enabled.go (sim build) / sim_disabled.go (!sim build)
	}
	maybeResetDB(flags.resetDB, cfg)

	// ── Database ────────────────────────────────────────────────────────
	db := mustOpenDatabase(cfg)
	defer func() { done := stopStage("database close"); db.Close(); done() }()

	// ── Fleet backend ───────────────────────────────────────────────────
	// Sim mode swaps the SEER RDS adapter for the in-memory simulator
	// (newSimBackend, sim_enabled.go). The !sim build's newSimBackend returns
	// an error and is not reached: simGuard has already exited.
	var fleetAdapter fleet.TrackingBackend
	if cfg.Sim.Enabled {
		sb, err := newSimBackend(context.Background(), cfg)
		if err != nil {
			log.Fatalf("shingocore: sim fleet backend: %v", err)
		}
		fleetAdapter = sb
	} else {
		fleetAdapter = seerrds.New(seerrds.Config{
			BaseURL:      cfg.RDS.BaseURL,
			Timeout:      cfg.RDS.Timeout,
			PollInterval: cfg.RDS.PollInterval,
			FaultGrace:   cfg.RDS.FaultGrace,
			DebugLog:     dbg.Func("rds"),
		})
	}
	if err := fleetAdapter.Ping(); err == nil {
		log.Printf("shingocore: fleet backend connected (%s)", fleetAdapter.Name())
	} else {
		log.Printf("shingocore: fleet backend not available (%v)", err)
	}

	// ── Messaging (Kafka) ───────────────────────────────────────────────
	// The freeze alarm, alarm only: the inbound consumer, the scan lock and the
	// after-emit queue mark their turns; a turn past liveness.Limit logs the
	// goroutine dump and shows on the Core Health strip, as does a stopped or long
	// scan (Engine.WatchScanWorker) or a long press (acts.Runner.Watch).
	// PIN: TestFreezeWatch_RunsOnceEverythingIsOnIt
	watch := liveness.New(log.Printf)
	watchStop := make(chan struct{})
	defer close(watchStop)
	www.SetLiveness(watch)

	msgClient := messaging.NewClient(&cfg.Messaging)
	msgClient.DebugLog = dbg.Func("kafka")
	msgClient.Turnover = watch.Loop("the inbound consumer")
	if cfg.Messaging.SigningKey != "" {
		msgClient.SigningKey = []byte(cfg.Messaging.SigningKey)
	}
	if err := msgClient.Connect(); err != nil {
		// Not fatal, and not the end of it: EnsureConnected (wired after the
		// ingestor subscribe below) keeps retrying in the background so a boot
		// where Kafka is not yet ready — a box reboot where the co-located broker
		// is slower to come up than core — recovers on its own instead of running
		// Kafka-dead until a manual restart.
		log.Printf("shingocore: messaging connect failed (%v); will retry in the background", err)
	} else {
		log.Printf("shingocore: messaging connected (kafka)")
	}

	// ── Engine ──────────────────────────────────────────────────────────
	eng := engine.New(engine.Config{
		AppConfig:  cfg,
		ConfigPath: flags.configPath,
		DB:         db,
		Fleet:      fleetAdapter,
		MsgClient:  msgClient,
		DebugLog:   dbg.Func("engine"),
	})

	msgClient.ExpectBacklog() // before anything can send a robot
	eng.Start()
	// The consumer closes before the engine stops: Close waits for the
	// message in hand, so it finishes with the engine and database up and
	// commits its offset. Deferred here, it runs after the defers below and
	// before db.Close above.
	// PIN: TestShutdown_TheConsumerClosesBeforeTheEngineStops
	defer func() {
		done := stopStage("kafka client close")
		msgClient.Close()
		done()
		done = stopStage("engine stop")
		eng.Stop()
		done()
	}()
	eng.StartScanProbe(watch.Loop("the scan lock"))
	eng.WatchAfterQueue(watch.Loop("the after-emit queue"))
	eng.WatchScanWorker(watch)
	if cfg.Sim.Enabled {
		simWatch(eng) // sim_watch_*.go (sim build) / sim_disabled.go (!sim build)
	}

	eng.Dispatcher().DebugLog = dbg.Func("dispatch")

	// The futility detector, observe-only, installed unconditionally: it
	// records and does not brake, so nothing it does is worth a switch. It
	// logs through the default logger, not debuglog, whose stream is gated by
	// logging.stderr_subsystems: when it fires it should be the loudest thing
	// in the journal.
	fd := cfg.Dispatch.Futility
	eng.Dispatcher().InstallFutilityDetector(dispatch.FutilityConfig{
		Threshold:     fd.Threshold,
		Window:        fd.Window,
		AlertThrottle: fd.AlertThrottle,
	}, log.Printf)
	log.Printf("shingocore: futility detector recording (observe-only) — %d futile terminals per tuple in %s, repeats suppressed for %s",
		fd.Threshold, fd.Window, fd.AlertThrottle)

	// ── Protocol ingestor (inbound from ShinGo Edge) ───────────────────
	coreHandler := messaging.NewCoreHandler(db, msgClient, cfg.Messaging.StationID, cfg.Messaging.DispatchTopic, eng.Dispatcher())
	coreHandler.DebugLog = dbg.Func("core_handler")
	coreHandler.StaleEdgeThreshold = cfg.Messaging.StaleEdgeThreshold
	// No threshold-monitor wire here, and that is deliberate: the stale-edge
	// pass detects and announces, and it changes no demand config, so there is
	// nothing for the monitor to hear from it. The monitor's wire to the
	// messaging layer is coreDataService's below, which carries the re-derive
	// that happens when an Edge actually registers.
	coreHandler.Start()
	defer func() { done := stopStage("core handler stop"); coreHandler.Stop(); done() }()

	// ── Subject router (Data sub-dispatch) ─────────────────────────────
	// The dispatch table itself lives in routers.go so a test can build it;
	// see the header there. CoreDataService is constructed at this composition
	// root rather than buried inside NewCoreHandler so the wiring is grep-able
	// from one place.
	coreDataService := messaging.NewCoreDataService(db, coreHandler, service.EpochAnnounce{
		Topic:       cfg.Messaging.DispatchTopic,
		CoreStation: cfg.Messaging.StationID,
	})
	// The corrections Core keeps for a station's seats as it judges the
	// station's log go to the station on Core's outbox, addressed as the data
	// service's own Core→Edge messages: after a stored page, and on each
	// heartbeat whose log Core answered.
	coreDataService.SetLogCorrectionSender(messaging.NewLogCorrectionSender(db, service.EpochAnnounce{
		Topic:       cfg.Messaging.DispatchTopic,
		CoreStation: cfg.Messaging.StationID,
	}))
	// Wire the UOP-threshold monitor so loader-config threshold changes
	// reset debounce timers and bucket-applied events drive re-evaluation.
	// engine.New built the monitor, and Engine.Start already runs it,
	// startup sweep first.
	coreDataService.SetThresholdMonitor(eng.ThresholdMonitor())
	// The log page rig's fault in a sim build (sim_enabled.go); nil, so none,
	// in a production build (sim_disabled.go).
	if fault := simLogPageFault(cfg); fault != nil {
		coreDataService.SetLogPageFault(fault)
	}
	if sm := eng.SourceabilityMonitor(); sm != nil {
		coreDataService.SetSourcingReport(sm.StationReport)
		sm.SetSentFunc(coreDataService.SourcingSent)
	}
	// The plant clock every Edge inherits: the zone Core was told
	// (PLANT_TIMEZONE, else the yaml), never its default, so an unconfigured
	// Core offers nothing rather than its default as an answer. Read once at
	// boot; a change reaches Edges after a restart.
	coreDataService.SetPlantTimezone(www.OfferedPlantTimezone(cfg.Timezone))
	// So a reconciling Edge can render a faulted order's sentence and clock
	// instead of a badge with nothing under it. Read once at boot: a live
	// config edit drifts an in-flight countdown, which is acceptable for a
	// countdown and is the same trade the live push makes.
	coreDataService.SetFaultWindow(cfg.RDS.FaultGrace, cfg.RDS.FaultNoticeAfter)
	// The Edges page shows each station's feed flags (a feed that will not
	// converge); the send records behind them live in the data service.
	eng.SetEdgeFeedFlagsFunc(coreDataService.EdgeFeedFlags)
	// A removed station's feeds state is in the data service's memory.
	eng.SetStationRemovedFunc(coreDataService.StationRemoved)
	// A known containment write (a flag, a bin hold, a diverted bin stamped on
	// arrival) pushes the containment snapshot to every Edge at once.
	eng.SetContainmentChangedFunc(coreDataService.ContainmentChanged)
	// A known write to what the node list, the scene or the catalog is built
	// from (a payload, from the desktop or the floor) goes through a change
	// door: the memos it made stale go at once, and each Edge Core has sent a
	// feed to is pushed its new copies a moment later.
	eng.SetFeedsChangedFunc(coreDataService.FeedsChanged)
	// A part made at the floor is answered with its catalog row and carrier
	// rows, built by the builders the catalog feed and the node list use.
	eng.SetCatalogRowFunc(coreDataService.CatalogRow)
	// A change at a node an Edge watches pushes that Edge its bins snapshot:
	// the station doors (LOAD, count, CLEAR) through the engine's hook, bin
	// and order events from the bus. The hook's writes emit no EventBinUpdated,
	// so it also tells the screens that bin's row changed (EventBinRowChanged).
	eng.SetBinChangedFunc(func(binID int64) {
		coreDataService.BinsChanged(binID)
		eng.EmitBinRowChanged(binID)
	})
	// A write door's refusal carries Core's current rows for the nodes it
	// touched, read by the snapshot's own row code.
	eng.SetBinsRowsFunc(coreDataService.NodeBinsRows)
	// A levelled group's line rides the same snapshot: the engine answers it,
	// and a level save pushes it.
	coreDataService.SetGroupLinesFunc(eng.UnloaderGroupLines)
	eng.SetLevelChangedFunc(coreDataService.BinsLevelChanged)
	eng.SubscribeBinsFeed(engine.BinsFeedHooks{
		Changed: coreDataService.BinsChanged,
		Started: coreDataService.BinsOrderStarted,
		Ended:   coreDataService.BinsOrderEnded,
	})

	// The ask pair (protocol/ask.go): Core answers an Edge's asks through the
	// outbox, advertises the kinds it answers on every heartbeat ack, and
	// answers an expired ask instead of dropping it. Each kind is answered by
	// its door body (www.Doors.AskDoors); the same Doors goes to the router.
	doors := www.NewDoors(eng)
	askServer, err := buildAskServer(db, coreHandler.ReplyAnswer, doors)
	if err != nil {
		// Second line of defence: TestCensus_AskKinds fails the build first.
		log.Fatalf("shingocore: %v — composition root is incomplete", err)
	}
	coreDataService.SetAskKinds(askServer.Kinds)

	// The acts of the stations' logs (protocol/acts.go): a press that came as a
	// row of its station's log is run off the message reader, at its row, and
	// answered on the outbox. While Core reads what waited for it, none runs; then
	// each that waited is tried, before the robots go (messaging/backlog.go).
	actRunner := acts.NewRunner(db, coreHandler.ReplyAct, coreDataService.NodeBinsRows)
	actRunner.Register(doors.ActDoors())
	actRunner.HoldWhile(msgClient.Reading)
	msgClient.PressesFirst(actRunner.CaughtUp)
	msgClient.Watch(watch)
	actRunner.Watch(watch)
	go watch.Run(watchStop) // everything it watches is on it
	coreDataService.SetActs(actRunner)
	// Deferred here, it runs while the engine and the database are up; a list
	// the consumer still reads after it is kept, and starts nothing.
	// PIN: TestShutdown_TheConsumerClosesBeforeTheEngineStops
	defer func() { done := stopStage("acts stop"); actRunner.Stop(); done() }()

	subjectRouter, err := buildSubjectRouter(coreDataService, askServer)
	if err != nil {
		// Second line of defence: TestSubjectRouter_CoversEveryInboundSubject
		// fails the build first. Reaching this means a binary was shipped
		// without the suite, and at boot it is still fatal.
		log.Fatalf("shingocore: %v — composition root is incomplete", err)
	}
	// Fan a log page's stored ticks out to the engine event bus so the SSE
	// layer can rebroadcast them as cell-heartbeat. Set before the ingestor
	// subscribes, so every handler call reads it race-free.
	coreDataService.SetCellTickEmitter(eng.EmitCellTick)
	// A station's count tick moves a bin's count with no EventBinUpdated, so the
	// screens hear it as EventBinRowChanged (the Bins page's live UoP).
	coreDataService.SetBinCountEmitter(eng.EmitBinRowChanged)
	// The daily retention passes.
	retentionStop := make(chan struct{})
	defer close(retentionStop)
	coreDataService.StartHeartbeatMaintenance(retentionStop)

	ingestor := protocol.NewIngestor(func(_ *protocol.RawHeader) bool { return true })
	ingestor.DebugLog = dbg.Func("protocol")
	ingestor.OnExpired = askServer.AnswerExpired
	if cfg.Messaging.SigningKey != "" {
		ingestor.SigningKey = []byte(cfg.Messaging.SigningKey)
		log.Printf("shingocore: envelope signing enabled")
	}

	// ── The live robot feed (protocol/ephemeral.go) ────────────────────
	// The registration and heartbeat acks name the ephemeral topic once
	// Connect has verified it; the robot poll answers each live watch onto
	// it, and watches arrive on its own reader (no group, last offset). An
	// unverified topic starts no reader, so the poll does no feed work.
	coreDataService.SetEphemeralTopic(msgClient.EphemeralTopic)
	eng.SetRobotPositionsPublisher(msgClient.PublishEphemeral)
	msgClient.SubscribeEphemeral(buildEphemeralReader(ingestor.SigningKey, eng))

	// ── Protocol router (envelope Type dispatch) ───────────────────────
	// The dispatch table lives in routers.go; see the header there.
	protoRouter, err := buildProtocolRouter(
		coreHandler,
		subjectRouter,
		middleware.NewInboxDedup(db, msgClient.Hold, dbg.Func("inbox_dedup")),
		dbg.Func("core_handler"),
	)
	if err != nil {
		// Second line of defence, as above:
		// TestProtocolRouter_CoversEveryEnvelopeType fails the build first.
		log.Fatalf("shingocore: %v — composition root is incomplete", err)
	}
	protoRouter.LogRegistration(log.Printf)
	ingestor.Dispatch = func(env *protocol.Envelope) {
		protoRouter.Dispatch(env, env.Type)
	}
	if err := msgClient.Subscribe(cfg.Messaging.OrdersTopic, func(_ string, data []byte) {
		ingestor.HandleRaw(data)
	}); err != nil {
		log.Printf("shingocore: protocol ingestor subscribe failed: %v", err)
	} else {
		log.Printf("shingocore: protocol ingestor listening on %s", cfg.Messaging.OrdersTopic)
	}
	// If the broker was not reachable at boot, the Connect above failed and this
	// Subscribe only recorded the handler without starting a reader. EnsureConnected
	// keeps retrying and, once the broker is up, starts the reader (and the writer)
	// and restores this subscription — so core never sits Kafka-dead after a reboot.
	// No-op when already connected.
	msgClient.EnsureConnected()

	// ── Outbox drainer (outbound to ShinGo Edge) ───────────────────────
	drainer := messaging.NewOutboxDrainer(db, msgClient, cfg.Messaging.OutboxDrainInterval)
	drainer.DebugLog = dbg.Func("outbox")
	// Ring the drainer on enqueue so a message does not wait out the tick for
	// its first send attempt. The interval keeps its other job — the retry and
	// purge cadence — unchanged.
	storemessaging.SetEnqueueNotifier(drainer.Notify)
	defer storemessaging.SetEnqueueNotifier(nil)
	drainer.Start()
	defer func() { done := stopStage("outbox drainer stop"); drainer.Stop(); done() }()

	// ── Inbox retention ────────────────────────────────────────────────
	// The outbox's purge rides its drainer (outbox.PurgeCycleInterval); the
	// inbox's rides this daily loop. The inbox grows by a few megabytes a
	// year, so this is symmetry, not capacity.
	inboxStop := make(chan struct{})
	defer close(inboxStop)
	go func() {
		t := time.NewTicker(24 * time.Hour)
		defer t.Stop()
		for {
			select {
			case <-inboxStop:
				return
			case <-t.C:
				n, err := db.PurgeOldInbox(store.InboxRetentionPeriod)
				if err != nil {
					log.Printf("shingocore: purge old inbox: %v", err)
				} else if n > 0 {
					log.Printf("shingocore: purged %d inbox record(s) older than %s", n, store.InboxRetentionPeriod)
				}
				// Rides this ticker: daily housekeeping over a handful of rows.
				// A report's latest-wins update cannot clear a row nothing will
				// update again, which a decommissioned or renamed station
				// leaves behind.
				ln, err := db.PurgeStaleLinesideReports(store.LinesideReportRetentionPeriod)
				if err != nil {
					log.Printf("shingocore: purge stale lineside reports: %v", err)
				} else if ln > 0 {
					log.Printf("shingocore: purged %d lineside report(s) not updated in %s",
						ln, store.LinesideReportRetentionPeriod)
				}
			}
		}
	}()

	// ── Robot localization confidence ──────────────────────────────────
	// Collection rides the engine's robot poll (engine_robot_confidence.go).
	// Here is the housekeeping the write path depends on: today's partitions
	// exist before anything inserts, and the aggregates are computed while
	// the raw rows they read are still present.
	if cfg.RobotConfidence.Enabled {
		if err := db.EnsureRobotConfidencePartitions(time.Now().UTC()); err != nil {
			// Not fatal: a missing partition costs the day's confidence
			// samples, no reason to take Core down over a telemetry table.
			log.Printf("shingocore: robot confidence: ensure partitions: %v", err)
		}
		rcStop := make(chan struct{})
		defer close(rcStop)
		go func() {
			// Not a 24-hour ticker: the schedule is the database's state (a
			// completed day with samples and no aggregates), which a restart
			// cannot reset. The hourly tick decides how soon after UTC
			// midnight it is acted on; the boot pass covers the rest.
			// PIN: TestCatchUp_RollsUpADayNoTickerWouldHaveReached
			const rcInterval = time.Hour
			t := time.NewTicker(rcInterval)
			defer t.Stop()

			pass := func() {
				now := time.Now().UTC()
				if err := db.EnsureRobotConfidencePartitions(now); err != nil {
					log.Printf("shingocore: robot confidence: ensure partitions: %v", err)
				}

				// Roll up before dropping: the aggregates are permanent, and
				// a day whose raw partition is gone cannot be recomputed.
				results, err := db.CatchUpRobotConfidence(now,
					cfg.RobotConfidence.RawRetentionDays, robotconfidence.RollUpConfig{
						SnapTolerance: cfg.RobotConfidence.SnapToleranceMetres,
						BaselineDays:  cfg.RobotConfidence.BaselineDays,
						Coverage:      robotconfidence.DefaultCoverage,
						// Resolves which geometry each lane had when a reading
						// was taken, so an edit part-way through a day splits
						// it into one row per geometry instead of averaging
						// across the change.
						Versions: store.LaneVersionResolver{},
						// Labels each zone row with the class of zone it describes.
						// Optional: a plant whose map sync has not run yet still
						// gets correct zone statistics, just unlabelled.
						AreaClasses: store.AreaClassLookup{},
					})
				if err != nil {
					log.Printf("shingocore: robot confidence: roll-up: %v", err)
				}
				for _, res := range results {
					log.Printf("shingocore: robot confidence roll-up %s", res)
				}

				if n, err := db.DropOldRobotConfidencePartitions(
					cfg.RobotConfidence.RawRetentionDays, now); err != nil {
					log.Printf("shingocore: robot confidence: drop raw partitions: %v", err)
				} else if n > 0 {
					log.Printf("shingocore: dropped %d robot confidence partition(s) older than %d days",
						n, cfg.RobotConfidence.RawRetentionDays)
				}
				if n, err := db.DropOldRobotConfidenceLowPartitions(
					cfg.RobotConfidence.LowConfidenceRetentionDays, now); err != nil {
					log.Printf("shingocore: robot confidence: drop low partitions: %v", err)
				} else if n > 0 {
					log.Printf("shingocore: dropped %d low-confidence partition(s) older than %d days",
						n, cfg.RobotConfidence.LowConfidenceRetentionDays)
				}
			}

			// The boot pass makes this restart-proof, and is cheap with
			// nothing to do (robotconfidence.PendingDays).
			pass()
			for {
				select {
				case <-rcStop:
					return
				case <-t.C:
					pass()
				}
			}
		}()
	}

	// ── Web server ─────────────────────────────────────────────────────
	handler, stopWeb, err := www.NewRouter(eng, doors, dbg)
	if err != nil {
		log.Fatalf("shingocore: build router: %v", err)
	}
	addr := fmt.Sprintf("%s:%d", cfg.Web.Host, cfg.Web.Port)
	srv := startHTTPServer(addr, handler)

	// ── Ready — wait for shutdown signal ────────────────────────────────
	log.Printf("shingocore: ready")

	signalledAt = awaitShutdown(srv, stopWeb)
}
