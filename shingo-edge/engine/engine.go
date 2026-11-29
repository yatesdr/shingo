// engine.go — ShinGo Edge engine: struct, lifecycle, and subsystem wiring.
//
// Layout:
//   Types / Engine struct       – dependencies and internal state
//   New / Start / Stop          – lifecycle (Start creates managers, wires
//                                 event handlers, restores changeover state,
//                                 starts PLC polling)
//   Accessors                   – one-liner getters for subsystems
//   Core node sync              – SetCoreNodes, CoreNodes
//   Func injection              – SetNodeSyncFunc, SetCatalogSyncFunc,
//                                 SetHeartbeatBodyFunc, SetPlantClaimsFunc,
//                                 SetSendFunc, SetKafkaReconnectFunc
//   Payload catalog             – HandlePayloadCatalog
//   Outbound messaging          – SendEnvelope, ReconnectKafka
//   WarLink                     – ApplyWarLinkConfig

package engine

import (
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/debuglog"
	"shingo/protocol/gogroup"
	"shingo/protocol/liveness"
	"shingo/protocol/lockcheck"
	"shingo/protocol/types"
	"shingoedge/config"
	"shingoedge/domain"
	"shingoedge/internal/lockorder"
	"shingoedge/orders"
	"shingoedge/plc"
	"shingoedge/service"
	"shingoedge/store"
	"shingoedge/store/catalog"
	"shingoedge/uop"
)

// ── Types & struct ──────────────────────────────────────────────────

// LogFunc is the logging callback signature.
type LogFunc = types.DebugLogFunc

// DebugLogFunc is a nil-safe debug logging function.
type DebugLogFunc = types.DebugLogFunc

// InventoryDeltaSink is the engine's view of the UOP mutator
// (shingoedge/uop.Mutator). Now aliased to uop.Sink which composes
// the segregated sub-interfaces (Ticker, SlotWriter, Capturer, Piles,
// Pickup, Boundary) plus Flush.
//
// Engine functions that only consume one slice (e.g., the PLC tick
// path) can take a uop.Ticker parameter directly rather than the
// full Sink. Test fakes can satisfy a single sub-interface when they
// only exercise one concern.
//
// nil-safe: callers in the PLC tick path and the release path guard
// every verb call with a nil check on the sink Engine.deltaSink returns,
// so tests / off-modes can leave it unset.
type InventoryDeltaSink = uop.Sink

// Engine centralizes all business logic and orchestrates subsystems.
type Engine struct {
	// countMu serialises every path that moves a seat's count in the
	// database, and records the same change in the delta accumulator where
	// there is one (a PLC tick's drain, hold-and-replay and record; a
	// release's capture and count; a produce bin's finalize, from its read of
	// the count through the ingest to the clear; a pickup's leave; a
	// landing's bind; an
	// operator's fenced count; a pile Clear, strand, node retire or process
	// delete), against the lineside report's snapshot, which reads the
	// database and the accumulator's unflushed counts and sent pile levels
	// as one instant. A tick reads its runtime rows before it takes the
	// lock, so its count write names the seat it read and refuses one that
	// changed (applyHoldAndReplay). It guards no data of its own and is held
	// for local statements only, never across a network call. Order: countMu
	// before the accumulator's flush lock, everywhere.
	countMu lockcheck.Mutex[lockorder.Count]
	// unheldTickLogged is the once-per-episode memory for a tick that is
	// neither charged nor held because the seat holds another part's ticks
	// (applyHoldAndReplay, DECISIONS D12): node -> "held|tick" parts already
	// logged. Guarded by countMu; created on first use.
	unheldTickLogged map[int64]string
	// carrierNoteLogged is the same memory for an unbound produce seat's
	// carrier question (carrierComing): node -> the last answer logged
	// (holdNoteNoCarrier, holdNoteUnreadable), so each is logged once per
	// episode. Guarded by countMu; created on first use.
	carrierNoteLogged map[int64]string
	// noBinStrokes is each unbound produce seat's open no-bin episode: the
	// strokes logged and not held because no live order was placing a carrier
	// (dropPileAndLogTick), one row per part, sent to Core as hold_dropped
	// (no_bin) when the episode ends (endNoBinEpisode's callers). In memory:
	// an Edge restart mid-episode loses the count. Guarded by countMu; created
	// on first use.
	noBinStrokes map[int64][]protocol.HoldDropped

	// feeds is what this Edge holds of each Core feed and what the last
	// heartbeat ack said about Core (feeds.go).
	feeds feedBook
	// robotWatch is the live robot feed: the orders each operator station is
	// showing, the topic Core names, and the latest position per order
	// (robot_watch.go).
	robotWatch robotWatch
	// asks is the asks sent and not yet answered, and the kinds Core answers
	// (ask.go); askAppliers is what each kind's answer applies beyond its rows.
	asks        askBook
	askAppliers map[string]askApplier
	// containment is the held copy of Core's containment feed, for readers
	// (LocalContainment); nil until one is received or loaded at boot.
	containment atomic.Pointer[protocol.ContainmentSnapshot]
	// nodeBins is the held copy of Core's node-bins feed for this Edge's
	// watched nodes (node_bins.go); nil until a snapshot is applied. Memory
	// only: after a restart nothing is held and Core sends it again.
	nodeBins atomic.Pointer[nodeBinsCopy]
	// stationName is this station's name for people as Core last sent it on
	// a heartbeat ack (StationName, takeStationName); nil until one carries
	// it. Memory only (owner ruling): the Edge runs on its uid and the name is
	// for people, so after a restart the screens show the uid alone until
	// Core's first ack.
	stationName atomic.Pointer[string]
	// binWatchSource is the bins watch list built from the plant: the names
	// this Edge's operator stations draw, every process node and the places
	// the claims name (StationService.WatchedBinNodes). Nil is an empty list.
	binWatchSource func() []string
	// binWatchAsked is the names a save to a running style asked Core's bins
	// about that binWatchSource did not hold (watchAlso), listed beside it
	// (binWatchNames). Memory only, and never shrunk: a name stays watched
	// until the Edge restarts.
	binWatchAsked struct {
		mu sync.Mutex
		// names is sorted, each once, and replaced on a write, never
		// written in place: a reader keeps the slice it read.
		names []string
	}

	cfg         *config.Config
	configPath  string
	db          *store.DB
	logFn       LogFunc
	debugFn     DebugLogFunc
	debugLogger *debuglog.Logger

	plcMgr   *plc.Manager
	orderMgr *orders.Manager
	// catidMon tracks each press's live WarLink CATID_01 (part identity),
	// debounced. guardCatidMismatch reads it to block outgoing-style relief
	// when the live part diverges from the active style's expected_catid (A5,
	// a plant, 2026-07-23). Nil until Start() (and in test fixtures that
	// build Engine directly) — the guard nil-checks and stays inert.
	catidMon *catidMonitor
	// tickMonitor is catidMon for the poll's tick attribution, which runs on
	// the poll goroutine from before the monitor starts: an atomic, so the
	// poll reads nil until startCatidMonitor stores it.
	tickMonitor atomic.Pointer[catidMonitor]
	// catchUps holds each re-pointed point waiting for its new identity's
	// first read (by the point's PLC and tag, a *catchUp:
	// repoint_catch_up.go): the poll asks catchUpHeld, with no lock.
	catchUps sync.Map
	// cutoverMu is the changeover door's mutex (completeCutover): the
	// operator's CUTOVER, the monitor's fire, the admin switch and the restore
	// complete one at a time.
	cutoverMu lockcheck.Mutex[lockorder.Cutover]
	// cutoverPokes carries pokeCutover's process ids to the CATID monitor,
	// which re-decides on its next tick. Made here, before any goroutine runs;
	// a full buffer or no monitor drops the poke.
	cutoverPokes chan int64

	// bothLitLogged marks the A/B pairs whose both-lit tick has been logged
	// (process|pair → struct{}), so the walk says it once.
	bothLitLogged sync.Map
	// unevenShareLogged marks the (process, part) pairs whose produce spots
	// have been given a step that does not divide (process|part → struct{}),
	// so the walk says it once (walkTick, produceShares).
	unevenShareLogged sync.Map

	// stationHealth is the station counters' health account (station_health.go),
	// fed by the counting events.
	stationHealth stationHealthTracker
	// warlinkClient is the injected WarLink client (sim fake) carried from
	// Config.Warlink to the NewManager call in Start(). Nil → real HTTP client.
	warlinkClient plc.WarlinkClient
	// reconcileClock is Config.DemandReconcileClock: what the demand
	// reconciler's loop takes its ticker from (reconcilerClock).
	reconcileClock clock.Clock
	// pollClock and strandedClock are Config.PollClock and
	// Config.StrandedClock: what the PLC poll loop (plc.Manager.SetPollClock)
	// and the parked-ticks monitor's loop (strandedMonitorClock) take their
	// tickers from.
	pollClock     clock.Clock
	strandedClock clock.Clock
	// slotWatchClock is Config.SlotWatchClock: what the slot watch takes its
	// ticker from, and only that (runSlotWatch).
	slotWatchClock clock.Clock
	// catidStableWindow is Config.CatidStableWindow, read where a tracker is
	// made (catidState.stableWindow).
	catidStableWindow time.Duration

	hourlyTracker  *HourlyTracker
	reconciliation *ReconciliationService
	coreSync       *CoreSyncService

	// Service layer (canonical caller surface for handlers + engine
	// business logic). Phase 6.1 introduced the cross-aggregate
	// coordinators (stationService, changeoverService); Phase 6.2′
	// completed the per-domain extraction, deleting
	// engine_db_methods.go and dropping EngineAccess to ~30 methods;
	// Phase 6.5 split that into ServiceAccess + EngineOrchestration
	// (embeds ServiceAccess). Measured 2026-08-19: 19 and 71, the latter
	// adding 52 verbs of its own — the parenthetical here read "16" and
	// "35 verbs" from the split until then. www's width test is the
	// authority on both numbers; this comment is not.
	stationService    *service.StationService
	changeoverService *service.ChangeoverService
	preflightChecker  *service.PreflightChecker
	adminService      *service.AdminService
	processService    *service.ProcessService
	styleService      *service.StyleService
	shiftService      *service.ShiftService
	counterService    *service.CounterService
	catalogService    *service.CatalogService
	orderService      *service.OrderService

	coreNodes   map[string]protocol.NodeInfo
	coreNodesMu lockcheck.RWMutex[lockorder.CoreNodes]
	// coreNodeGroups is NGRP name → bare member names, retained from the
	// "Group.Child" form Core qualifies group children with before
	// SetCoreNodes strips it (see there). Rebuilt on every sync; read by the
	// cell picture's dock strip. Guarded by coreNodesMu.
	coreNodeGroups map[string][]string
	// coreNodesPlantWide is whether coreNodes is Core's plant-wide list
	// (protocol.NodeListResponse.PlantWide), set with it. Guarded by coreNodesMu.
	coreNodesPlantWide bool
	// coreNodeKinds is the list reduced to the sets a refusal and rule 6 read
	// (domain.CoreNodeKindsOf), derived once per list by SetCoreNodes and
	// handed out as it is (CoreNodeKinds). Its maps are never written after
	// that, so every reader may share them. Guarded by coreNodesMu.
	coreNodeKinds domain.CoreNodeKinds
	// coreNodeNames is every name coreNodes is keyed by and each one's bare
	// child name, derived with coreNodeKinds and as read-only: the set REQUEST
	// checks a vacant position against (occupancyKnownNodesOnly). Guarded by
	// coreNodesMu.
	coreNodeNames   map[string]bool
	payloadBinTypes []protocol.PayloadBinTypeInfo
	// payloadBinTypesHeld is whether Core's catalog has arrived at all (an
	// empty catalog included): the press-index changeover's gate.
	payloadBinTypesHeld bool
	// binTypeFamilies is Core's carrier family per bin type; see setBinTypeFamilies.
	binTypeFamilies   map[string]string
	payloadBinTypesMu lockcheck.RWMutex[lockorder.PayloadBinTypes]
	// The vendor map's own universe — see scene_graph.go. In-memory only and
	// re-delivered on every node-list sync, like the catalog above.
	scenePoints  []protocol.ScenePointInfo
	sceneGraphMu lockcheck.RWMutex[lockorder.SceneGraph]
	// The map's geometry — see scene_geometry.go. Replaced only by a complete
	// response, unlike the point slice above; its own lock because the two
	// caches change on different responses.
	sceneGeometry   *domain.SceneGeometry
	sceneGeometryMu lockcheck.RWMutex[lockorder.SceneGeometry]
	// plantGeneration changes whenever a node-list response replaces the scene
	// geometry or the NGRP membership. Read on every station poll to build the
	// cell picture's version; see scene_geometry.go's PlantGeneration.
	plantGeneration atomic.Uint64
	// loaderGeneration moves each time SetCoreLoaders replaces the loader
	// cache, so a station board knows its bin list (buffer spots, outbound
	// groups) may have moved. In memory: the list is rebuilt after a restart.
	loaderGeneration atomic.Uint64
	// The hooks main.go sets after Start (docket D31): each is set on main or
	// on the kafka-connect-retry goroutine while a web handler, the
	// heartbeater or one of the engine's own loops may read it, so each is an
	// atomic.Pointer, set with Store and read through loaded. PIN:
	// TestEngine_HooksAreSetAndReadOnTwoGoroutines. The two syncs are the Sync
	// buttons' asks, and each says whether its ask was sent (docket R72).
	nodeSyncFn    atomic.Pointer[func() error]
	catalogSyncFn atomic.Pointer[func() error]
	sendFn        atomic.Pointer[func(*protocol.Envelope) error]
	kafkaReconnFn atomic.Pointer[func() error]
	// heartbeatBodyFn builds the heartbeat as this Edge's heartbeater sends it
	// (SetHeartbeatBodyFunc). main.go wires it on the kafka-connect-retry
	// goroutine after the heartbeater's boot burst, while the web server that
	// serves the debug page reading it (HeartbeatBody) may already be up.
	heartbeatBodyFn atomic.Pointer[func() *protocol.EdgeHeartbeat]
	// plantClaimsFn publishes one process's plant.claims report so Core's
	// mirror follows an active-style flip within one message instead of
	// waiting for the snapshot. Wired at the composition root; nil in
	// tests that don't assert the publish (call sites nil-guard).
	plantClaimsFn atomic.Pointer[func(processID int64)]
	// claimsSource reads and sends this Edge's plant claims for the claims
	// family of the owned map (owned.go, SetClaimsSource), and cellCatalogFn
	// reads its cell catalog for the cells family (SetCellCatalogFunc). Both
	// under the feed book's lock; nil leaves the family off the heartbeat.
	claimsSource  ClaimsSource
	cellCatalogFn func() ([]protocol.CellCatalogEntry, error)

	// inventoryDelta is the Phase 1 delta sink. Set by the composition
	// root via SetInventoryDeltaSink after Start (main.go), while the
	// goroutines Start began may read it, so it is stored as the hooks
	// above are, and every read goes through deltaSink (D31). PIN:
	// TestEngine_TheDeltaSinkIsStoredAsTheHooksAre. Nil in test contexts
	// that don't care about delta emission; every call site nil-guards.
	inventoryDelta atomic.Pointer[InventoryDeltaSink]

	// watch is the freeze alarm (protocol/liveness): the PLC poll marks its
	// passes, and a pass past 30 s logs one entry with the goroutine dump and
	// shows on /status and Diagnostics. Alarm only.
	watch *liveness.Watch

	Events   *EventBus
	stopChan chan struct{}
	stopOnce sync.Once
	// loops tracks the goroutines Start launches and the engine's hand-offs,
	// and an inbound handler in flight (Inbound), so Stop waits for them up to
	// its deadline: one still running after Stop writes to a database its
	// caller is about to close (TestEngineStop_WaitsForTheLoopsStartLaunched).
	// It does not track these, and each says why:
	//   - the PLC manager's goroutines: plcMgr.Stop joins them, inside Stop's
	//     deadline, before the no-cart stretches are written (stopAndWait).
	//   - the goroutine stopBounded waits on: it is Stop's own.
	//   - the simulator operator's (sim_operator.go): a sim build only.
	//   - main's: the messaging client's consumer, the heartbeater, the
	//     shippers, the web server's handlers, and the push sweeps a
	//     registration ack starts (cmd/shingoedge goSafe). Main starts them;
	//     the sweeps write orders, so a stop can still cut one.
	loops goGroup[lockorder.EngineLoops]

	startedAt        time.Time
	subscribersWired atomic.Bool
	// sweepingUnloaders / sweepingLoaders guard the startup push sweeps
	// against stacking: registration-ack spawns them as goroutines and a
	// re-register storm can fire overlapping sweeps that double-create through
	// the list-then-create dedup gap. One sweep of each kind at a time.
	sweepingUnloaders atomic.Bool
	sweepingLoaders   atomic.Bool
	// keepStagedNotes holds the keep-staged keeper's sentence per line (core
	// node name -> string): paused, or why it cannot keep its spot. Recomputed
	// on every keeper pass, so a restart loses nothing the next sweep does not
	// say again.
	keepStagedNotes sync.Map
	// keptSpotLines is every line the keep-staged keeper has run for since
	// start, by spot (keptSpotLine -> struct{}): a change of the spot's row in
	// the bins copy runs it again (keepSpotsOnBinsChange). Memory only; the
	// first sweep runs every kept line.
	keptSpotLines sync.Map
	// lineStops is what the idle rule remembers of each line between passes
	// (process id -> lineStop): its last part and whether it was stopped, so
	// the first part after a stop ends an older Core's off there
	// (idle_cancel.go). Memory only; the first pass after a start learns every
	// line afresh.
	lineStops sync.Map
	// idleOffs is when the idle rule looks for its own offs to end, per line
	// (process id -> idleOffWatch). It decides only whether a pass spends the
	// statement; what ends an off is read from the database, so a restart the
	// Edge was down for still ends it. Absent after a start: every line is
	// looked at once.
	idleOffs sync.Map
	// unloaderAsks holds the U1 asks out with Core and not answered
	// (unloaderAskKey -> struct{}): the board's pending note per unloader
	// window (UnloaderAskNote). Memory only, as the ask's waiter is: a restart
	// drops the note, and Core's answer still lands, its orders as projections.
	unloaderAsks sync.Map

	// primeResv serializes the count->decide->create sequence for the
	// press-index partial-empty prime, so two concurrent requests on one cell
	// cannot both read "nothing inbound" and both fire a bin at the same bare
	// paired position. Keyed by the claim's CORE node name, not
	// its process_node id: a shared core node carries many process_node rows
	// for one physical cell, and the in-flight count that the lock protects is
	// itself scoped by delivery node. map[coreNodeName]*sync.Mutex.
	primeResv sync.Map

	// loaderStore is the consumer-defined resolver for loaders, backed by the
	// Core-owned aggregate (the synced core_loaders cache), refreshed on each
	// node-list sync.
	loaderStore LoaderStore

	// The park-and-replay machinery that used to live here closed a startup race:
	// a below-threshold signal arriving before the first node-list sync could not
	// resolve a loader, so it was held and replayed once the cache warmed. It is
	// gone with the signal — Core decides replenishment now and reads its own
	// tables, which are never cold in the way the Edge's cache was. That burst
	// shape appeared in the 2026-07-31 over-ordering incident; deleting it is the
	// durable fix, not a tidy-up.

	// kafkaConnFn and the two below are hooks main.go sets after Start, atomic
	// as the ones above are (D31).
	kafkaConnFn atomic.Pointer[func() bool]
	// kafkaLastPublishFn reports the outcome of the most recent publish
	// attempt. Injected like kafkaConnFn so the engine keeps no hard
	// dependency on the messaging package.
	kafkaLastPublishFn atomic.Pointer[func() (bool, time.Time, bool)]
	// productionTickLagFn reports the production tick shipper's backlog for
	// /status. Injected for the same reason.
	productionTickLagFn atomic.Pointer[func() (pending, oldestAgeMS int64, err error)]

	// The pending market-pullback intent is NOT here: it lives on the order
	// row (orders.pending_intent, order_intent.go) so an Edge restart between
	// arming and firing does not lose it.

	// intents is the release intent worker's queue, and relLocks the one lock
	// per node the click doors and the worker share (release_act.go).
	intents  intentQueue
	relLocks nodeLocks
	// keeper is the keep-staged passes a held cell lock turned away, and the
	// keeper's worker's wake (keep_staged_keeper.go).
	keeper keeperQueue
	// points is where the act reads Core's release points; nil reads them
	// from the Core client (releasePointSource).
	points releasePointSource
}

// Config holds the parameters needed to create an Engine.
type Config struct {
	AppConfig   *config.Config
	ConfigPath  string
	DB          *store.DB
	LogFunc     LogFunc
	DebugLogger *debuglog.Logger
	// Warlink, when non-nil, is injected into the PLC manager in place of the
	// default HTTP client (D3). Sim mode sets this to the fake WarLink client
	// (T3.1); production leaves it nil so NewManager builds the real client.
	Warlink plc.WarlinkClient
	// DemandReconcileClock, when non-nil, is the clock the demand reconciler's
	// loop takes its ticker from. Production leaves it nil: the loop reads
	// clock.Default() when it starts, so a sim clock installed at boot paces it
	// (pinned by TestDemandReconciler_TheDefaultClock). A test sets one to fire
	// the level keeper's pass itself instead of waiting a period out.
	DemandReconcileClock clock.Clock
	// PollClock and StrandedClock are the same for the PLC poll loop and the
	// parked-ticks monitor's loop: nil reads clock.Default() when the loop
	// starts. A scenario that drives an Edge's passes itself gives that Edge
	// clocks of its own, so nothing it runs is process-wide.
	PollClock     clock.Clock
	StrandedClock clock.Clock
	// SlotWatchClock is the same for the MES slot watch's ticker, and for
	// nothing else: the time a pass records is the process clock's, so the
	// watch keeps one clock with the monitor beside it (runSlotWatch).
	SlotWatchClock clock.Clock
	// CatidStableWindow, when set, is the CATID monitor's stability window in
	// place of its 60 s. Production leaves it zero (pinned by
	// TestCatidWindow_SixtySecondsOnEveryTracker). A duration and not a clock:
	// the confirm is compared with the changeover's started_at, so both stay
	// on the process clock (forceHolds).
	CatidStableWindow time.Duration
}

// ── Lifecycle ───────────────────────────────────────────────────────

// New creates a new Engine. Call Start() to initialize and wire subsystems.
func New(c Config) *Engine {
	logFn := c.LogFunc
	if logFn == nil {
		logFn = func(string, ...any) {}
	}
	var debugFn DebugLogFunc
	if c.DebugLogger != nil {
		debugFn = DebugLogFunc(c.DebugLogger.Func("engine"))
	}
	if debugFn == nil {
		debugFn = func(string, ...any) {}
	}
	e := &Engine{
		cfg:               c.AppConfig,
		configPath:        c.ConfigPath,
		db:                c.DB,
		logFn:             logFn,
		debugFn:           debugFn,
		debugLogger:       c.DebugLogger,
		warlinkClient:     c.Warlink,
		reconcileClock:    c.DemandReconcileClock,
		pollClock:         c.PollClock,
		strandedClock:     c.StrandedClock,
		slotWatchClock:    c.SlotWatchClock,
		catidStableWindow: c.CatidStableWindow,
		Events:            NewEventBus(),
		stopChan:          make(chan struct{}),
		cutoverPokes:      make(chan int64, 64),
	}
	// SEEDED FROM THE CLOCK, not from zero: this counter lives in memory and a
	// browser outlives a restart of this process. Starting every run at a fresh
	// value keeps a version computed before a restart from ever matching one
	// computed after it. See PlantGeneration.
	e.plantGeneration.Store(uint64(clock.Now().UnixNano()))
	e.reconciliation = newReconciliationService(e.db)
	e.coreSync = newCoreSyncService(e)
	e.stationService = service.NewStationService(e.db)
	// Wire the operator view to the SAME loader resolver the runtime uses, so the
	// board and the engine never disagree about which loader a node belongs to.
	// Lazy via loaders(); the not-found sentinel is mapped to a clean miss for
	// the view.
	e.stationService.SetLoaderResolver(stationLoaderResolver{e})
	e.stationService.SetKeepStagedResolver(e.KeepStagedNote)
	e.stationService.SetUnloaderAskResolver(e.UnloaderAskNote)
	// A served row names its part's bin type, and an unloader tile its CLEAR
	// panels' carriers, both from the payload-to-bin-type catalog Core
	// delivers with every node-list sync.
	e.stationService.SetBinTypeResolver(e.BinTypeForPayload)
	e.stationService.SetCarrierCatalog(e.PayloadBinTypes)
	e.stationService.SetBinTypeFamilies(e.BinTypeFamilies)
	// The composer read draws the new-part door only where Core answers it.
	e.stationService.SetCoreAnswersResolver(e.CoreAnswers)
	// A station's node list is matched by core_node_name everywhere, so a name
	// Core does not have configures a row that resolves to nothing. Give the
	// service the live name set to check against.
	e.stationService.SetCoreNodeResolver(e.coreNodeNameSet)
	// The cell picture draws from the scene cache and lists dock members from
	// the group membership the node list carried — both engine state, both
	// handed to the view through resolvers so the service stays DB-only.
	e.stationService.SetSceneGeometryResolver(e.SceneGeometry)
	e.stationService.SetCoreNodeGroupResolver(e.CoreNodeGroups)
	e.stationService.SetPlantGenerationResolver(e.PlantGeneration)
	e.stationService.SetLoaderGenerationResolver(e.loaderGeneration.Load)
	// The bins watch list is the stations' bin lists together; a rebuild that
	// moves it publishes it at once (node_bins.go).
	e.binWatchSource = e.stationService.WatchedBinNodes
	e.stationService.SetBinNodesChangedFunc(e.binWatchChanged)
	// What each ask kind's answer applies beyond its rows, waiter or none
	// (ask.go).
	e.askAppliers = askAppliersByKind()
	e.stationService.SetNodeRetirer(e.RetireNode)
	e.changeoverService = service.NewChangeoverService(e.db)
	e.adminService = service.NewAdminService(e.db)
	e.processService = service.NewProcessService(e.db)
	e.processService.SetCoreNodeKindsResolver(e.CoreNodeKinds)
	e.styleService = service.NewStyleService(e.db)
	e.styleService.OnKeepStagedSpotsCleared(e.spotsCleared)
	e.shiftService = service.NewShiftService(e.db)
	e.counterService = service.NewCounterService(e.db, ReportingLocation(e.cfg.Timezone))
	e.catalogService = service.NewCatalogService(e.db)
	e.orderService = service.NewOrderService(e.db)
	e.preflightChecker = service.NewPreflightChecker(preflightAsker{e})
	e.loaderStore = newLoaderStore(e)
	return e
}

// SetInventoryDeltaSink installs the Phase 1 delta reporter. Called by
// the composition root (cmd/shingoedge/main.go) after both the engine
// and the reporter exist. Idempotent; the latest sink wins. Nil
// disables delta emission — useful in tests that don't care about
// Phase 1 plumbing.
func (e *Engine) SetInventoryDeltaSink(s InventoryDeltaSink) {
	e.inventoryDelta.Store(&s)
}

// deltaSink is the sink SetInventoryDeltaSink stored, or nil: every read of
// inventoryDelta goes through here (D31).
func (e *Engine) deltaSink() InventoryDeltaSink {
	return loaded(&e.inventoryDelta)
}

// Start creates all managers, wires event handlers, and starts subsystems.
func (e *Engine) Start() {
	// Create subsystem emitter adapters
	plcEmit := &plcEmitter{bus: e.Events, eng: e}
	orderEmit := &orderEmitter{bus: e.Events}

	// Create managers
	e.plcMgr = plc.NewManager(e.db, e.cfg.WarLink, e.cfg.PollRate, e.cfg.Counter.JumpThreshold, plcEmit, e.warlinkClient)
	e.plcMgr.SetPollClock(e.pollClock)
	e.plcMgr.SetPointHold(e.catchUpHeld)
	e.orderMgr = orders.NewManager(e.db, orderEmit, e.cfg.StationID())

	// Wire debug logging to subsystems
	if e.debugLogger != nil {
		e.plcMgr.DebugLog = plc.DebugLogFunc(e.debugLogger.Func("plc"))
		e.orderMgr.DebugLog = orders.DebugLogFunc(e.debugLogger.Func("orders"))
	}
	e.hourlyTracker = NewHourlyTracker(e.db)

	// The map the station draws from, as of the last full sync. Before the
	// event chain so nothing that fires during wiring sees a blank picture.
	e.loadSceneGeometry()
	// What this Edge holds of each Core feed, as of the last run.
	e.loadFeedCopies()
	e.loadContainmentCopy()

	// Wire the event chain
	e.wireEventHandlers()

	// Reconcile any in-progress changeover against order statuses
	e.restoreChangeoverState()

	// Core's loaders as this Edge holds them, and the take run once without a
	// send: the positions they hold marked as loader windows (the rows from
	// before v56 among them, since Core's next send changes nothing while its
	// digest is the one held), and the windows a running order kept on a
	// screen taken off if it has ended.
	if facts, ok := e.cachedLoaderFacts(); ok {
		e.takeLoaders("start", facts, facts, true)
	}

	// A sequential Order A released at the line while this Edge then stopped,
	// before its Order B was created: create it now.
	e.recoverSequentialBackfills()

	// Note: pre-side-cycle this had a NOTE about StartupSweepManualSwap.
	// That sweep, along with HandleDemandSignal and tryAutoRequest, was
	// removed once the side-cycle (line REQUEST -> loader L1 -> L2) became
	// the canonical empty-in path. Loaders no longer need a startup-time
	// kick to begin pulling empties.

	// Start WarLink poller and counter polling
	if e.cfg.WarLinkSettings().Enabled {
		e.plcMgr.StartWarLinkPoller()
	}
	e.watch = liveness.New(e.logFn)
	e.plcMgr.Turnover = e.watch.Loop("the PLC poll")
	e.plcMgr.StartPolling()
	e.loops.spawn(func() { e.watch.Run(e.stopChan) })

	// Parked-ticks monitor (P2-C7): watches every consume node for
	// pending_uop_delta growing across consecutive flush intervals while
	// unbound, and raises a named stranding alarm; the consume arm never
	// binds or moves anything. Its produce arm drops an unbound produce seat's
	// hold with no carrier coming, except a hold between bins
	// (sweepProduceHold), once at start and then every scan; a pile past one
	// pack never reaches it, the tick throws that away (throwAwayPile). After
	// the order manager above, so a drop's row can be built.
	e.startStrandedMonitor()

	// Demand-episode reconciler: closes any open cell or changeover episode
	// whose precondition no longer holds, however it stopped holding. The six
	// notification close paths are the fast path; this is the floor under
	// them, because a claim can quietly stop existing and nothing fires when
	// it does. Edge's half of the split — Core sweeps threshold episodes.
	e.startDemandReconciler()

	// R1 shadow read-model: push per-consuming-node lineside on-hand to Core
	// every 60s so Core can shadow its replenishment ledger against Edge's
	// authoritative counts. Reporting only; Core decides off the ledger.
	e.startLinesideReporter()

	// PLC part-identity (CATID) monitor: tracks each counter-bound process's
	// live CATID_01 and feeds the A5 guard (guardCatidMismatch) + raises the
	// wrong-part alert. Independent of auto-cutover — runs for every process
	// with a counter binding. No-op when the plant publishes no CATID tag.
	e.startCatidMonitor()

	e.startIntentWorker()

	// The keep-staged keeper's worker: it runs, once the cell is free, a keeper
	// pass a held cell lock turned away and no changeover start or cancel
	// deciding the spot dropped (drainKeeperMarks).
	e.startKeeperWorker()

	// The live robot feed's sender: idle (no timer) until Core names the
	// ephemeral topic and an operator station shows an order.
	e.startRobotWatchLoop(protocol.RobotWatchInterval)

	// Every family this Edge owns, read once before the first heartbeat
	// quotes it (owned.go): the claims (the publisher is wired before Start),
	// the watch list (the loaders above are held) and the cell catalog.
	e.buildAllOwned()

	e.startedAt = time.Now()
	e.logFn("Engine started: station=%s", e.cfg.StationID())
}

// ── Accessors ───────────────────────────────────────────────────────

// Frozen names each loop the freeze alarm reports now; nil when none.
func (e *Engine) Frozen() []string {
	return liveness.Sentences(e.watch.Frozen())
}

// Uptime returns the number of seconds since the engine started.
func (e *Engine) Uptime() int64 {
	return int64(time.Since(e.startedAt).Seconds())
}

// StationName is this station's name for people as Core holds it, from the
// last heartbeat ack that carried one; "" when Core has sent none since boot
// or holds none, and then the screens show the uid alone. Core owns the name
// (its Stations page); nothing on the Edge sets it.
func (e *Engine) StationName() string {
	if p := e.stationName.Load(); p != nil {
		return *p
	}
	return ""
}

// takeStationName holds the name an ack carries
// (protocol.EdgeHeartbeatAck.DisplayName): nil is no answer and keeps the one
// held, "" is Core holding none, anything else is the name. Memory only: no
// statement and no write, and an ack repeating the held name stores nothing.
func (e *Engine) takeStationName(name *string) {
	if name == nil || *name == e.StationName() {
		return
	}
	held := *name
	e.stationName.Store(&held)
}

// StartedAt returns the engine's startup wall-clock time. Used by
// /status for process_start_time.
func (e *Engine) StartedAt() time.Time {
	return e.startedAt
}

// SubscribersWired returns true once setupKafkaSubscribers has run to its
// end, whether or not its Subscribe succeeded: a failed Subscribe is logged
// and the wiring goes on (cmd/shingoedge main.go), so true says the wiring
// ran, not that inbound Kafka messages (orders, demand, stale notifications)
// arrive. Pre-wire (Connect has not succeeded) it returns false; /status
// surfaces this so operators can see the deaf-but-running mode.
func (e *Engine) SubscribersWired() bool {
	return e.subscribersWired.Load()
}

// MarkSubscribersWired is called by setupKafkaSubscribers at its end, after
// its Subscribe whether that succeeded or not.
func (e *Engine) MarkSubscribersWired() {
	e.subscribersWired.Store(true)
}

// KafkaConnected returns true if the messaging client is currently
// connected to Kafka. Returns false if the client is nil (test
// fixtures) or if the connection has not been established.
func (e *Engine) KafkaConnected() bool {
	fn := loaded(&e.kafkaConnFn)
	if fn == nil {
		return false
	}
	return fn()
}

// SetKafkaConnFunc injects the messaging client's IsConnected
// closure so the engine can report it via /status without taking
// a hard dependency on the messaging package.
func (e *Engine) SetKafkaConnFunc(fn func() bool) {
	e.kafkaConnFn.Store(&fn)
}

// SetKafkaLastPublishFunc injects the messaging client's LastPublish
// closure. Same indirection as SetKafkaConnFunc.
func (e *Engine) SetKafkaLastPublishFunc(fn func() (bool, time.Time, bool)) {
	e.kafkaLastPublishFn.Store(&fn)
}

// SetProductionTickNotifier wires the PLC poll pass to the production tick
// shipper: the pass rings fn when it wrote a shippable counter_snapshots row.
// Call after Start (the PLC manager exists from then on).
func (e *Engine) SetProductionTickNotifier(fn func()) {
	if e.plcMgr != nil {
		e.plcMgr.SetProductionTickNotifier(fn)
	}
}

// SetProductionTickLagFunc injects the production tick shipper's Lag, for
// /status.
func (e *Engine) SetProductionTickLagFunc(fn func() (pending, oldestAgeMS int64, err error)) {
	e.productionTickLagFn.Store(&fn)
}

// errNoTickShipper is what /status shows before the shipper is wired.
var errNoTickShipper = errors.New("production tick shipper not running")

// ProductionTickLag reports the shipper's shippable rows past its cursor and
// the age in ms of the oldest of them. A shipper that stalls says so nowhere
// else.
func (e *Engine) ProductionTickLag() (pending, oldestAgeMS int64, err error) {
	fn := loaded(&e.productionTickLagFn)
	if fn == nil {
		return 0, 0, errNoTickShipper
	}
	return fn()
}

// KafkaLastPublish reports the outcome of the most recent publish attempt:
// whether it succeeded, when it was, and whether one has happened at all.
//
// This is the field that answers "is Kafka reachable". KafkaConnected reports
// only that a writer object exists — on Edge that is true from the first
// Connect until shutdown, because Connect performs no I/O. During a
// plant's outage of 2026-08-21 KafkaConnected read true throughout.
func (e *Engine) KafkaLastPublish() (bool, time.Time, bool) {
	fn := loaded(&e.kafkaLastPublishFn)
	if fn == nil {
		return false, time.Time{}, false
	}
	return fn()
}

// StationID returns the station identifier from config.
func (e *Engine) StationID() string {
	return e.cfg.StationID()
}

// CountPendingOutbox returns the count of un-sent outbox messages.
// Surfaced via /status — a steadily growing depth is the
// operational signal that Kafka or Core is unreachable.
func (e *Engine) CountPendingOutbox() (int, error) {
	return e.db.CountPendingOutbox()
}

// CountDeadLetterOutbox returns the count of un-sent outbox messages that have
// exhausted their retries and will never be sent. Surfaced via /status beside
// the pending depth, which cannot be read safely on its own: pending counts
// only rows still under the retry cap, so a depth falling to zero during an
// outage can mean recovery or can mean the backlog died.
func (e *Engine) CountDeadLetterOutbox() (int, error) {
	return e.db.CountDeadLetterOutbox()
}

// engineStopLimit is the one deadline over every wait in Stop. A safety net,
// as Core's engineStopDrainLimit is: each loop returns on stopChan and each
// hand-off or inbound handler is one pass, so a wait this long means one is
// wedged, and returning is better than holding the shutdown.
//
// It has to fit inside the installer's stop. install-edge.sh stops the unit
// (systemctl stop) and gives up when it is still active 45 s on; the web
// server's shutdown spends up to 10 s first (cmd/shingoedge awaitShutdown),
// which leaves 35 s; the accumulator's last flush, the outbox drainer, the
// Kafka client and the database close after the engine and outside this
// limit, and 20 s leaves them 15. The unit (shingo-edge/deploy/
// shingo-edge.service) sets no TimeoutStopSec, so systemd's own limit is its
// default, 90 s unless the host changes it. Pinned by
// TestEngineStop_OneDeadlineOverEveryWait.
const engineStopLimit = 20 * time.Second

// Stop ends the engine: it takes no new work, what is running finishes, and it
// returns once every goroutine it tracks has left (Engine.loops), or by
// engineStopLimit whatever is still running. A second call returns when the
// first has.
func (e *Engine) Stop() { e.stopBounded(engineStopLimit) }

// stopBounded is Stop with its limit given.
func (e *Engine) stopBounded(limit time.Duration) {
	e.stopOnce.Do(func() {
		select {
		case <-e.stopChan:
		default:
			close(e.stopChan)
		}
		drained := make(chan struct{})
		go func() {
			defer close(drained)
			e.stopAndWait()
		}()
		deadline := time.NewTimer(limit)
		defer deadline.Stop()
		select {
		case <-drained:
		case <-deadline.C:
			e.logFn("Engine stop: work was still running after %s; not waiting longer", limit)
		}
		e.logFn("Engine stopped")
	})
}

// stopAndWait stops each part and waits for what it had running, in the order
// the shutdown rests on: the PLC poll joins first, and a tick is handled
// inside its pass, so the counts are quiet after it; the open no-cart
// stretches are written then, so no stroke joins one afterwards
// (TestShutdown_TheStretchIsWrittenAfterThePollJoins); last the loops, the
// hand-offs and an inbound handler in flight leave (Engine.loops). No wait
// here has a limit of its own: stopBounded's covers them all.
func (e *Engine) stopAndWait() {
	if e.plcMgr != nil {
		e.plcMgr.Stop()
	}
	e.sendNoCartStretches()
	e.loops.stop()
}

// goGroup tracks the engine's goroutines so Stop can wait for them. It is
// protocol/gogroup's Group, Core's engine's too, under the names the docs
// generator reads (shared/scripts/docgen loops.go takes a spawn on a goGroup
// for a go statement). The zero value is ready; R ranks its lock
// (internal/lockorder), a leaf.
type goGroup[R lockcheck.Ranked] struct{ g gogroup.Group[R] }

// spawn runs fn on a tracked goroutine, or not at all once stopped.
func (p *goGroup[R]) spawn(fn func()) { p.g.Spawn(fn) }

// run runs fn on the caller's goroutine inside the group; false, having run
// nothing, once stopped.
func (p *goGroup[R]) run(fn func()) bool { return p.g.Run(fn) }

// stop refuses new goroutines and waits for the running ones.
func (p *goGroup[R]) stop() { p.g.Stop() }

// Inbound runs fn, the handling of one message the Edge took off its dispatch
// topic, inside the engine's stop wait: a Stop begun while fn runs waits for
// it (within engineStopLimit), so the handler that writes most is not cut
// between two writes by what closes after Stop. A message taken once Stop has
// begun is still handled, outside the wait, as before: the Kafka client goes
// on reading until main closes it, after the engine, and commits each offset
// as it reads (messaging.Client.readLoop), so a message refused here would be
// lost. Pinned by TestEngineStop_WaitsForAnInboundHandler.
func (e *Engine) Inbound(fn func()) {
	if !e.loops.run(fn) {
		fn()
	}
}

// sendNoCartStretches writes every open no-cart stretch as its one no_bin row
// at Stop (sendNoBinEpisode, actor edge:shutdown), after the PLC poll has
// stopped, so no stroke joins it afterwards (D6). A stretch lives in memory
// until a write ends it; a restart used to lose it whole (two deploys at a
// plant lost 1,262 and 970 strokes so). The row goes to the outbox, which drains after
// the restart. Best effort: a node that cannot be read or a write that fails
// is logged. Pinned by TestShutdown_AnOpenNoCartStretchIsWritten.
func (e *Engine) sendNoCartStretches() {
	e.countMu.Lock()
	defer e.countMu.Unlock()
	for nodeID := range e.noBinStrokes {
		node, err := e.db.GetProcessNode(nodeID)
		if err != nil || node == nil {
			log.Printf("produce hold: shutdown: node %d's no-cart stretch not sent: %v", nodeID, err)
			continue
		}
		e.sendNoBinEpisode(node, holdDropByShutdown)
	}
}

// ── WarLink (PLC connectivity) ──────────────────────────────────────

// ApplyWarLinkConfig stops and restarts the WarLink poller/SSE to match the current config.
// Always stops first to handle mode switches (poll→sse or sse→poll) cleanly.
// Rebuilds the WarLink HTTP client in case host/port changed.
//
// The settings are read ONCE, by value, and handed to the manager. The poll
// loop reads that value and never this config: a save writes here under the
// config's lock, and the loop holds no lock, so a lock-free read of these
// leaves was a race (config save vs. a running poll loop).
func (e *Engine) ApplyWarLinkConfig() {
	// In sim mode the PLC manager holds an injected fake WarLink client; a
	// single visit to the HMI PLC-settings page would otherwise swap it for a
	// real HTTP client and silently kill the production sim (bug F2). Ignore.
	if e.cfg.Sim.Enabled {
		e.logFn("[sim] ignoring WarLink config apply — keeping the injected sim client")
		return
	}
	link := e.cfg.WarLinkSettings()
	e.plcMgr.ApplyWarLink(link)
	e.plcMgr.StopWarLinkPoller()
	e.plcMgr.ReplaceClient(plc.NewWarlinkClient(
		fmt.Sprintf("http://%s:%d/api", link.Host, link.Port),
	))
	if link.Enabled {
		e.plcMgr.StartWarLinkPoller()
	}
}

// DB returns the database handle.
func (e *Engine) DB() *store.DB { return e.db }

// SchemaVersion is the version the boot migration left this Edge's database
// at, -1 when it cannot be read: the read (store.DB.AppliedSchemaVersion) the
// heartbeater's register stamps (SchemaVersionFn, wired in main.go). The debug
// page's register sends it too, so a register sent by hand states what the
// heartbeater's does: Core keeps the last register's version, and a v0.19.0
// Core sends a station below v20 a Bound in place of a landing.
func (e *Engine) SchemaVersion() int { return e.db.AppliedSchemaVersion() }

// Config returns the app config.
func (e *Engine) AppConfig() *config.Config { return e.cfg }

// ConfigPath returns the config file path.
func (e *Engine) ConfigPath() string { return e.configPath }

// PLCManager returns the PLC manager.
func (e *Engine) PLCManager() *plc.Manager { return e.plcMgr }

// WarlinkClient returns the injected Warlink client (real or sim fake).
func (e *Engine) WarlinkClient() plc.WarlinkClient { return e.warlinkClient }

// OrderManager returns the order manager.
func (e *Engine) OrderManager() *orders.Manager          { return e.orderMgr }
func (e *Engine) Reconciliation() *ReconciliationService { return e.reconciliation }
func (e *Engine) CoreSync() *CoreSyncService             { return e.coreSync }

// Service-layer accessors. Phase 6.1 introduced the cross-aggregate
// coordinators (StationService, ChangeoverService); Phase 6.2′ added
// the remaining per-domain services and deleted engine_db_methods.go.
// All handler call sites reach the persistence layer through these
// services; engine internals can call them or the underlying
// *store.DB depending on whether they need orchestration semantics.
func (e *Engine) StationService() *service.StationService       { return e.stationService }
func (e *Engine) ChangeoverService() *service.ChangeoverService { return e.changeoverService }
func (e *Engine) AdminService() *service.AdminService           { return e.adminService }
func (e *Engine) ProcessService() *service.ProcessService       { return e.processService }
func (e *Engine) StyleService() *service.StyleService           { return e.styleService }
func (e *Engine) ShiftService() *service.ShiftService           { return e.shiftService }
func (e *Engine) CounterService() *service.CounterService       { return e.counterService }
func (e *Engine) CatalogService() *service.CatalogService       { return e.catalogService }
func (e *Engine) OrderService() *service.OrderService           { return e.orderService }

// ── Core node sync ──────────────────────────────────────────────────

// SetCoreNodes updates the core node set and emits EventCoreNodesUpdated.
//
// Core qualifies a group-child node's name as "Group.Child" when it builds the
// node list (core_data_service.go), purely for display uniqueness in the edge
// pickers. The runtime, however, keys on the BARE child name everywhere that
// matters — loader windows (BuildLoaderInfos → node.Name), the orders a claim
// emits (consume_plan: SimpleDest = claim.CoreNodeName), and Core's own node
// resolution. So a node picked under its qualified name matches no loader window
// and emits an order Core can't resolve (the unloader-board-blank bug). Trim to
// the bare name here, at the single ingestion point, so every picker downstream
// stores the identity the runtime matches. Collision-safe: if two qualified
// names reduce to the same bare name, the later keeps its qualified form so no
// node is silently dropped.
//
// The qualified form is not thrown away, though: the prefix IS the group
// membership Core knows and nothing else on this Edge carries — the dock
// strip of the cell picture lists a group's members from it. It is kept in
// coreNodeGroups, rebuilt on every sync so a child that left its group leaves
// the list, and the node map itself is unchanged.
func (e *Engine) SetCoreNodes(nodes []protocol.NodeInfo, plantWide bool) {
	e.coreNodesMu.Lock()
	e.coreNodesPlantWide = plantWide
	e.coreNodes = make(map[string]protocol.NodeInfo, len(nodes))
	e.coreNodeGroups = make(map[string][]string)
	normalized := make([]protocol.NodeInfo, 0, len(nodes))
	for _, n := range nodes {
		if i := strings.LastIndex(n.Name, "."); i >= 0 {
			e.coreNodeGroups[n.Name[:i]] = append(e.coreNodeGroups[n.Name[:i]], n.Name[i+1:])
		}
		if bare := bareNodeName(n.Name); bare != n.Name {
			if _, taken := e.coreNodes[bare]; !taken {
				n.Name = bare
			}
		}
		e.coreNodes[n.Name] = n
		normalized = append(normalized, n)
	}
	e.coreNodeKinds = domain.CoreNodeKindsOf(e.coreNodes, e.coreNodeGroups, plantWide)
	e.coreNodeNames = make(map[string]bool, len(e.coreNodes))
	for name := range e.coreNodes {
		e.coreNodeNames[name], e.coreNodeNames[bareNodeName(name)] = true, true
	}
	e.coreNodesMu.Unlock()
	// The group map above is one of the cell picture's two plant-side inputs,
	// and a station poll must be able to see it move without deep-copying it.
	e.bumpPlantGeneration()

	e.Events.Emit(Event{
		Type:      EventCoreNodesUpdated,
		Timestamp: clock.Now(),
		Payload:   CoreNodesUpdatedEvent{Nodes: normalized},
	})
}

// bareNodeName strips Core's display-only "Group." prefix from a group-child
// node name, returning the bare child name the runtime keys on. Node names carry
// no dot themselves, so the segment after the last dot is the child name.
func bareNodeName(name string) string {
	if i := strings.LastIndex(name, "."); i >= 0 {
		return name[i+1:]
	}
	return name
}

// coreNodeNameSet is the bare Core node names this edge currently knows, as a
// set — the cheap form of CoreNodes for callers that only need membership.
//
// An empty result is meaningful to its caller rather than merely empty: before
// the first node list lands there is nothing to validate against, and
// StationService.unknownCoreNodes reads that as "accept everything".
func (e *Engine) coreNodeNameSet() map[string]bool {
	e.coreNodesMu.RLock()
	defer e.coreNodesMu.RUnlock()
	out := make(map[string]bool, len(e.coreNodes))
	for name := range e.coreNodes {
		out[name] = true
	}
	return out
}

// CoreNodeGroups returns a copy of the group membership retained from the
// last node list: NGRP name → bare member names. Empty before the first sync.
func (e *Engine) CoreNodeGroups() map[string][]string {
	e.coreNodesMu.RLock()
	defer e.coreNodesMu.RUnlock()
	cp := make(map[string][]string, len(e.coreNodeGroups))
	for k, v := range e.coreNodeGroups {
		cp[k] = append([]string(nil), v...)
	}
	return cp
}

// CoreNodeKinds is Core's node list reduced to what a leg's refusal and rule 6
// read (domain.CoreNodeKindsOf): its lanes, kanbans, group members and names.
// It is derived once, when the list arrives (SetCoreNodes), and handed out as
// it is: no copy of the list per call (TestCoreNodeKinds_DerivedOncePerList).
// The maps are shared by every caller and must not be written.
func (e *Engine) CoreNodeKinds() domain.CoreNodeKinds {
	e.coreNodesMu.RLock()
	defer e.coreNodesMu.RUnlock()
	return e.coreNodeKinds
}

// knownCoreNames is the names Core's list is keyed by, with each one's bare
// child name (coreNodeNames, shared and never written), and how many nodes the
// list holds: no copy of the list.
func (e *Engine) knownCoreNames() (map[string]bool, int) {
	e.coreNodesMu.RLock()
	defer e.coreNodesMu.RUnlock()
	return e.coreNodeNames, len(e.coreNodes)
}

// CoreNodes returns a copy of the core node set.
func (e *Engine) CoreNodes() map[string]protocol.NodeInfo {
	e.coreNodesMu.RLock()
	defer e.coreNodesMu.RUnlock()
	cp := make(map[string]protocol.NodeInfo, len(e.coreNodes))
	for k, v := range e.coreNodes {
		cp[k] = v
	}
	return cp
}

// ── Func injection (wired by main.go) ───────────────────────────────

// loaded is the hook a Store left in p: nil when none was stored, or when nil
// was. Every read of a hook main.go sets goes through here (D31).
func loaded[F any](p *atomic.Pointer[F]) F {
	if fn := p.Load(); fn != nil {
		return *fn
	}
	var none F
	return none
}

// SetNodeSyncFunc sets the ask a node Sync press makes: one send, and nil only
// when it was sent (main.go wires messaging Heartbeater.RequestNodeSyncOnce).
func (e *Engine) SetNodeSyncFunc(fn func() error) {
	e.nodeSyncFn.Store(&fn)
}

// errSyncNotWired is what RequestNodeSync and RequestCatalogSync return while
// main.go has not wired the heartbeater's syncs (setupKafkaSubscribers, once
// messaging connects): nothing was asked. The Sync doors answer it 503 with
// its words and what was not sent (www handlers_catalog.go writeSyncNotSent).
var errSyncNotWired = errors.New("the heartbeater is not running (messaging not connected yet)")

// RequestNodeSync hands a node list request to the heartbeater and returns
// whether it was sent: errSyncNotWired when none is wired, else the hook's
// answer, given after its one send (docket R72). PIN:
// messaging TestHeartbeater_ASyncPressSendsOnceAndAnswersWhetherKafkaTookIt.
func (e *Engine) RequestNodeSync() error {
	fn := loaded(&e.nodeSyncFn)
	if fn == nil {
		return errSyncNotWired
	}
	return fn()
}

// SetCatalogSyncFunc sets the ask a catalog Sync press makes, as
// SetNodeSyncFunc does the node list's (Heartbeater.RequestCatalogSyncOnce).
func (e *Engine) SetCatalogSyncFunc(fn func() error) {
	e.catalogSyncFn.Store(&fn)
}

// SetPlantClaimsFunc injects the plant-claims publisher's changed-process
// publish, so a flip verb (lineside_strand.go) can tell Core about the new
// running style without the engine taking a dependency on the messaging
// package — the same indirection as SetSendFunc below.
func (e *Engine) SetPlantClaimsFunc(fn func(processID int64)) {
	e.plantClaimsFn.Store(&fn)
}

// RequestCatalogSync hands a payload catalog request to the heartbeater and
// returns whether it was sent, as RequestNodeSync does a node list request.
func (e *Engine) RequestCatalogSync() error {
	fn := loaded(&e.catalogSyncFn)
	if fn == nil {
		return errSyncNotWired
	}
	return fn()
}

// SetHeartbeatBodyFunc sets the builder of this Edge's heartbeat: the
// heartbeater's own (messaging Heartbeater.HeartbeatBody), wired by main.go
// beside the two syncs.
func (e *Engine) SetHeartbeatBodyFunc(fn func() *protocol.EdgeHeartbeat) {
	e.heartbeatBodyFn.Store(&fn)
}

// HeartbeatBody is the heartbeat this Edge's heartbeater would send now, as
// the heartbeater builds it; nil while none is wired (main.go wires it after
// the heartbeater's boot burst, cmd/shingoedge setupKafkaSubscribers). The
// debug page sends it as its edge.heartbeat: Core's ack goes
// to this Edge whoever sent the heartbeat, and the Edge takes the ack's ask
// kinds, feed confirmations and owned answers as the answer to its own
// digests (OnCoreAck), so the heartbeat must quote them.
func (e *Engine) HeartbeatBody() *protocol.EdgeHeartbeat {
	if fn := loaded(&e.heartbeatBodyFn); fn != nil {
		return fn()
	}
	return nil
}

// ── Payload catalog ─────────────────────────────────────────────────

// HandlePayloadCatalog upserts payload catalog entries received from core and
// prunes any local entries that no longer exist in core's response — all in
// ONE transaction (the sync fires every 2 minutes; 57 separate implicit
// txns per sync held the edge's single SQLite connection ~41,000 times/day
// to write back rows that almost never change). The upsert itself is
// conditional on a real change, so an unchanged catalog writes nothing.
//
// It returns the sync's error, so the caller records the catalog's digest only
// when the rows landed.
func (e *Engine) HandlePayloadCatalog(entries []protocol.CatalogPayloadInfo) error {
	rows := make([]*catalog.CatalogEntry, 0, len(entries))
	for _, b := range entries {
		rows = append(rows, catalogEntryOf(b))
	}
	if err := e.db.SyncPayloadCatalog(rows); err != nil {
		log.Printf("engine: sync payload catalog: %v", err)
		return err
	}
	// NOTHING CLEARS expected_catid ANY MORE. A sync used to run
	// ClearRedundantExpectedCATIDs here, deleting every pin that agreed with the
	// value derived from the payload — "drift with a scheduler", and the reason
	// the honest home for a human's answer kept emptying itself. A pin is
	// permanent human intent: it IS the style's set when present, it always
	// wins, and only a person removes it.
	e.logFn("engine: updated payload catalog (%d entries)", len(entries))
	// A claim's UOP capacity is read from this catalog by the station view,
	// and nothing else says it moved (the door walk found it:
	// cmd/shingoedge door_walk_test.go).
	e.nudgeBoards()
	return nil
}

// catalogEntryOf is one catalog row as the Edge stores it, from the row Core
// sends: the catalog feed's and a new part's answer (applyPartCreate) map it
// the same way, so the feed after a new part rewrites nothing.
func catalogEntryOf(b protocol.CatalogPayloadInfo) *catalog.CatalogEntry {
	return &catalog.CatalogEntry{
		ID: b.ID, Name: b.Name, Code: b.Code,
		Description: b.Description,
		UOPCapacity: b.UOPCapacity,
		CATID:       b.CATID,
		Manifest:    b.Manifest,
	}
}

// ── Outbound messaging ──────────────────────────────────────────────

// SetSendFunc sets the function used to publish protocol envelopes.
func (e *Engine) SetSendFunc(fn func(*protocol.Envelope) error) {
	e.sendFn.Store(&fn)
}

// SetKafkaReconnectFunc sets the function to reconnect the Kafka client
// after broker configuration changes at runtime.
func (e *Engine) SetKafkaReconnectFunc(fn func() error) {
	e.kafkaReconnFn.Store(&fn)
}

// ReconnectKafka triggers a Kafka client reconnection using the current config.
func (e *Engine) ReconnectKafka() error {
	fn := loaded(&e.kafkaReconnFn)
	if fn == nil {
		return fmt.Errorf("kafka reconnect not configured")
	}
	return fn()
}

// SendEnvelope publishes a protocol envelope via the configured send function.
func (e *Engine) SendEnvelope(env *protocol.Envelope) error {
	send := loaded(&e.sendFn)
	if send == nil {
		return fmt.Errorf("send function not configured (messaging not connected)")
	}
	return send(env)
}
