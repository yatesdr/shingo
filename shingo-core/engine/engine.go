// Package engine is Core's orchestrator: the Engine (engine.go: New, dbg and
// the robot status cache getters) holds the dispatcher, the fleet, the
// messaging client and the event bus, and runs their loops. By concern:
//
//	engine_lifecycle.go   Start, Stop, loadActiveOrders
//	engine_accessors.go   one-liner subsystem getters
//	engine_messaging.go   SendDataToEdge, RunFulfillmentScan
//	engine_connection.go  checkConnectionStatus, connectionHealthLoop
//	engine_reconfigure.go ReconfigureFleet/Messaging/Notifications
//	engine_scene_sync.go  SyncScenePoints, SyncFleetNodes, UpdateNodeZones, SceneSync
//	engine_background.go  robotRefreshLoop, laneLivenessFloorLoop, claimSweepLoop
//
// The fulfillment scanner is shingocore/fulfillment's *fulfillment.Scanner;
// the engine calls its Trigger (wiring.go, bin_move.go) and RunOnce
// (RunFulfillmentScan).
package engine

import (
	"log"
	"sync"
	"sync/atomic"
	"time"

	"shingo/protocol"
	"shingo/protocol/lockcheck"
	"shingo/protocol/types"
	"shingo/shared/planttime"
	"shingocore/cms/poster"
	"shingocore/config"
	"shingocore/dispatch"
	"shingocore/dispatch/eta"
	"shingocore/fleet"
	"shingocore/fulfillment"
	"shingocore/internal/lockorder"
	"shingocore/messaging"
	"shingocore/notify"
	"shingocore/scenesync"
	"shingocore/service"
	"shingocore/store"
	"shingocore/store/orders"
)

type LogFunc = types.DebugLogFunc

type Config struct {
	AppConfig  *config.Config
	ConfigPath string
	DB         *store.DB
	Fleet      fleet.Backend
	MsgClient  *messaging.Client
	LogFunc    LogFunc
	DebugLog   types.DebugLogFunc
}

type Engine struct {
	cfg        *config.Config
	configPath string
	db         *store.DB
	fleet      fleet.Backend
	msgClient  *messaging.Client
	dispatcher *dispatch.Dispatcher
	tracker    fleet.OrderTracker
	Events     *EventBus
	logFn      LogFunc
	debugLog   types.DebugLogFunc
	// plantZone is the zone a sentence for a person writes its time in: the one
	// Core's screens use (www's plantLocation), resolved the same way.
	plantZone *time.Location
	// strandedNotes is the last anomaly note LOGGED per bin, so the two-second
	// sweep re-marks every stranded bin (which it must — the note carries the
	// robot's latest position) without re-printing an identical line forever.
	// See strandedAnomaly. Bounded by the bins that have been stranded and
	// pruned on placement.
	strandedNotes   map[int64]string
	strandedNotesMu lockcheck.Mutex[lockorder.StrandedNotes]
	// dropObs is the first at-rest, empty-deck sample per carried bin, the one
	// reading that describes where the bin was set down (stranded_drop.go).
	// deckSeenLoaded records when this process last watched the deck loaded:
	// an empty deck with no record is a Core that restarted after the unload,
	// one with a record older than deckWitnessRecency a Core that heard nothing
	// in between (freezeDrop). A sample may wait for its place
	// (fillBlankDrops). Both are pruned against the watched bins on
	// every sweep and not persisted: they describe what this process witnessed.
	dropObs        map[int64]dropObservation
	deckSeenLoaded map[int64]time.Time
	// returnAttempted is the cancel-return policy's one-attempt-per-episode
	// record: bin → the carrier order whose return was attempted or declined
	// (cancel_return.go). Beside the drop maps, under dropObsMu, pruned with
	// them, because both hosts of the watch write it.
	returnAttempted map[int64]int64
	// deckReads is each robot's last deck reading, and handLifts the bins in the
	// air a person lifted with a robot, by robot (hand_move.go). Under dropObsMu.
	deckReads map[string]deckReading
	handLifts map[string]handLift
	// setDownHeld is the set-down bins this process has said are held
	// (holdSetDownBin), by setDownReturnRef, so each is said once while the
	// sweep goes on asking for its home. Not pruned: one entry per held bin.
	setDownHeld sync.Map
	// onDeckMu serializes the on-deck door (orderCarriedBinDown) across the
	// button and both hosts of the watch, so one caller's chosen slot is
	// reserved before the next caller chooses. See the door.
	onDeckMu             lockcheck.Mutex[lockorder.OnDeck]
	dropObsMu            lockcheck.Mutex[lockorder.DropObs]
	reconciliation       *ReconciliationService
	recovery             *RecoveryService
	fulfillment          *fulfillment.Scanner
	binManifest          *service.BinManifestService
	binService           *service.BinService
	orderService         *service.OrderService
	nodeService          *service.NodeService
	auditService         *service.AuditService
	demandEpisodeService *service.DemandEpisodeService
	loaderService        *service.LoaderService
	calculatorService    *service.ThresholdCalculatorService
	payloadService       *service.PayloadService
	missionService       *service.MissionService
	testCmdService       *service.TestCommandService
	cmsTxnService        *service.CMSTransactionService
	cmsPostingService    *service.CMSPostingService
	inventoryService     *service.InventoryService
	adminService         *service.AdminService
	healthService        *service.HealthService
	dashboardService     *service.DashboardService
	footprintService     *service.FootprintService
	deviceConfigService  *service.DeviceConfigService
	globalParamsService  *service.GlobalParamsService
	heartbeatService     *service.HeartbeatService
	thresholdMonitor     *ThresholdMonitor
	sourceabilityMonitor *SourceabilityMonitor
	// cmsPoster is nil unless cms.base_url is configured; the subscriber that
	// would feed it checks for nil. Written once, in New, before any reader
	// exists, so the event subscriber and the HTTP handlers read it with no
	// lock; Start only launches its loop.
	cmsPoster *poster.Poster
	// edgeFeedFlags reads the messaging layer's per-station feed flags for the
	// Edges page (SetEdgeFeedFlagsFunc). Atomic because the composition root
	// sets it after Start, while HTTP handlers may already be reading.
	edgeFeedFlags atomic.Pointer[func(station string) []string]
	// containmentChanged pushes the containment feed after a known write
	// (SetContainmentChangedFunc). Atomic for the same reason as edgeFeedFlags.
	containmentChanged atomic.Pointer[func()]
	// binChanged pushes the bins feed after a station door's CLEAR
	// (SetBinChangedFunc). Atomic for the same reason as edgeFeedFlags.
	binChanged atomic.Pointer[func(binID int64)]
	// actsCaughtUp starts the presses that waited while Core read what waited
	// for it (SetActsCaughtUpFunc).
	actsCaughtUp atomic.Pointer[func()]
	// feedDoors are the change doors of the engine's own writers of the node
	// list and the scene: the scene sync and the robot carrier nodes
	// (SetFeedsChangedFunc).
	feedDoors service.FeedDoors
	// cmsBuildFailures counts movements whose CMS rows could not be built.
	//
	// A COUNTER rather than only a log line, because the loss is otherwise
	// invisible: a build failure produces no cms_transactions row, so it
	// produces no posting either, and every query over those tables reports a
	// plant that simply did not move anything. Absence of data rendering as
	// absence of a problem is exactly what this counts against.
	//
	// In-memory, so a restart resets it. That is honest — it counts what THIS
	// process dropped, and a process that just started has dropped nothing.
	cmsBuildFailures atomic.Int64
	keeper           *KanbanKeeper
	etaCache         *eta.Cache
	notifier         *notify.Notifier
	stopChan         chan struct{}
	stopOnce         sync.Once
	// stopWait bounds each join of Stop; 0 is fulfillment.StopJoinLimit. A test
	// shortens it.
	stopWait time.Duration
	// after runs what a synchronous subscriber must not do on the emitter's
	// goroutine: acquire an order, or create one that is then acquired
	// (after.go). Built in New; its goroutine starts in Start.
	after *afterQueue
	// bootScanned closes when Start's scan of the orders queued before a
	// restart has finished. Nothing in production waits on it; a test that
	// creates an order after Start waits on it first, or that scan can ask
	// the order on its own schedule.
	bootScanned chan struct{}
	// stage2 serializes the two-stage pull per pair and tracks its trigger
	// goroutines (window_pulls.go).
	stage2 stage2Puller
	// loops tracks the engine's own loops and hand-offs, so Stop waits for them
	// up to its deadline: one still running after Stop would read a closed
	// database. The untracked goroutines in engine and dispatch (the e-mail
	// sends, the fault e-mail's timer) are listed, each with why, in
	// shared/scripts/repolint/bare-goroutines.txt, and the repolint fails a new
	// one until it is listed. Outside them: the simulator's driver lives as long
	// as the process, and other packages' subscribers (www's EventHub,
	// messaging's bins feed) start work Stop does not know of.
	// PIN: TestEngineStop_WaitsForItsGoroutines
	loops goGroup[lockorder.EngineLoops]
	// carrierNodesMu says a carrier node may be about to be ridden: a park reads
	// it from before the node is made until its bin is on it (rideCarrier), and
	// the retire of empty carrier nodes writes it, or waits for the next sweep.
	carrierNodesMu lockcheck.RWMutex[lockorder.CarrierNodes]
	// carriersClear is true when the last carrier-node sweep left no
	// `_ROBOT:` node at all, so the 2 s robot tick has nothing to retire or
	// walk. False at start (a restart cannot know what the table holds), set
	// false again whenever a carrier node is made, and re-decided by every
	// sweep that runs. See sweepCarriedBins.
	carriersClear  atomic.Bool
	sceneSyncing   atomic.Bool
	fleetConnected atomic.Bool
	msgConnected   atomic.Bool
	dbConnected    atomic.Bool
	robotsMu       lockcheck.RWMutex[lockorder.Robots]
	robotsCache    map[string]fleet.RobotStatus

	// preDisconnectAvailability is each robot's Available state when a fleet
	// disconnect is detected; autoResumeAfterFleetReconnect consumes it on the
	// next reconnect to resume only robots last seen running (operator-paused
	// robots stay paused), and it is nil between cycles. Single writer: only
	// checkConnectionStatus, on connectionHealthLoop's goroutine, touches it;
	// the auto-resume goroutine gets a copy, so no lock is needed.
	preDisconnectAvailability map[string]bool

	// confidence carries the localization-confidence write rule's memory of
	// the last sample STORED per robot. Single-writer: created and used only
	// by sampleRobotConfidence, which runs from robotRefreshLoop's goroutine.
	// Deliberately not persisted — losing it on restart is correct, and costs
	// one extra row per robot to re-establish.
	confidence *robotConfidenceSampler

	// robotHours carries the hourly robot record's running totals
	// (robot_hours.go). Single-writer like confidence: created and used only
	// by tapRobotHours, from robotRefreshLoop's goroutine.
	robotHours *robotHoursTap

	// latestPoll is the robots of the most recent successful poll and when it
	// landed. robotsCache is never pruned, so a robot RDS stopped listing stays
	// in it forever; the loops that act on "the fleet now" (the hourly record,
	// lidar hours) and the maintenance call-over read this instead. Guarded by
	// robotsMu, written only by robotRefreshLoop.
	latestPoll   []fleet.RobotStatus
	latestPollAt time.Time

	// pointIndex names the fleet's route point ids from the stored scene, for
	// every poll (resolveRobotPaths). Swapped whole by rebuildPointIndex, at
	// boot and after each scene sync; pointIndexMu serialises the rebuilds so
	// a slower one cannot store an older read over a newer one.
	pointIndex   atomic.Pointer[scenesync.PointIndex]
	pointIndexMu lockcheck.Mutex[lockorder.PointIndex]
	// rowScale is the stored scene's median row length, metres, as
	// math.Float64bits: the jitter a robot's move is judged against
	// (robot_motion.go). Stored by rebuildPointIndex from the same read; 0
	// until the first.
	rowScale atomic.Uint64
	// motion is each robot's last polled place and move (robot_motion.go).
	// Single-writer like confidence: only markRobotMotion, from
	// robotRefreshLoop's goroutine.
	motion robotMotion

	// robotWatches is every Edge's live robot.watch, and robotPositionsPub
	// the direct publish the poll answers them on (robot_watch.go). The
	// publisher is atomic because the composition root sets it after Start,
	// while the poll may already be reading it.
	robotWatches      robotWatches
	robotPositionsPub atomic.Pointer[func(*protocol.Envelope) error]
	// robotWatchAsked wakes robotRefreshLoop to answer a watch that is new or
	// changed from the latest poll (HandleRobotWatch); buffered one, never
	// blocks the ephemeral reader. Nil in an Engine built without New: then
	// nothing is woken and the next poll answers.
	robotWatchAsked chan struct{}

	// lastSceneSync is when the previous scene observation landed, so a diff
	// row records the window an edit happened in, not only when it was
	// noticed; nil until the first sync, whose diff claims no window. Guarded
	// by sceneGateMu, not by e.sceneSyncing: SceneSync reads the gate before
	// scenesync.Sync's CompareAndSwap, and SyncScenePoints reaches sceneGate
	// from an HTTP handler without it, so three goroutines can arrive together
	// (handleNodeSyncFleet, handleSceneSync, the reconnect in
	// checkConnectionStatus).
	// PIN: TestRace_SceneGate_EveryCallerGetsADistinctPredecessor
	sceneGateMu   lockcheck.Mutex[lockorder.SceneGate]
	lastSceneSync *time.Time
	// lastSceneHash is the RDS scene hash the most recent sync was taken
	// against, so the gate can tell an EDIT from a tick. Deliberately not
	// persisted: on restart it is empty, the first pass syncs once, and an
	// unchanged scene rolls its whole transaction back and writes nothing —
	// so the cost of forgetting is one no-op sync per boot. Persisting it
	// would trade that for a stored fact that can disagree with the database
	// it describes.
	lastSceneHash string
	// mapSyncFailKey/N throttle repeat reporting of a PERSISTENT map-sync
	// failure. Guarded by sceneGateMu, which already covers the gate state
	// these sit beside. See noteMapSyncFailure.
	mapSyncFailKey string
	mapSyncFailN   int
	// sceneSyncFailKey/N are the same throttle for the SCENE half. Separate
	// counters because the two syncs fail independently — different transport,
	// different gate hash — and a shared counter would let one failure's
	// backoff hide the other's first occurrence.
	sceneSyncFailKey string
	sceneSyncFailN   int
}

func New(c Config) *Engine {
	logFn := c.LogFunc
	if logFn == nil {
		logFn = log.Printf
	}
	e := &Engine{
		cfg:         c.AppConfig,
		configPath:  c.ConfigPath,
		db:          c.DB,
		fleet:       c.Fleet,
		msgClient:   c.MsgClient,
		Events:      NewEventBus(),
		logFn:       logFn,
		debugLog:    c.DebugLog,
		plantZone:   planttime.ResolveZone(c.AppConfig.Timezone).Loc,
		stopChan:    make(chan struct{}),
		after:       newAfterQueue(logFn),
		bootScanned: make(chan struct{}),
		robotsCache: make(map[string]fleet.RobotStatus),
		// Built here, before any goroutine or handler exists. Its LOOP starts
		// in Start(); see the field's comment.
		cmsPoster: newCMSPoster(c.AppConfig, c.DB, logFn),
	}
	e.robotWatchAsked = make(chan struct{}, 1)
	e.reconciliation = newReconciliationService(e.db, e.logFn)
	// confirmDelivered late-binds to e.dispatcher, which New leaves nil and
	// Start constructs before the reconciliation Loop starts. Routing through
	// ConfirmReceipt drives (Delivered → Confirmed), which fires fireCompleted
	// and EmitOrderCompleted, so the Edge sees the transition.
	e.reconciliation.confirmDelivered = func(order *orders.Order) error {
		_, err := e.dispatcher.Lifecycle().ConfirmReceipt(order, order.Requester(), "auto_confirm_timeout", 0)
		return err
	}
	// advanceCompound re-drives a compound (reshuffle) parent stranded in
	// `reshuffling` with all children terminal — the liveness backstop. Late-bound
	// (e.dispatcher is created in Start()); the closure reads it at call time.
	e.reconciliation.advanceCompound = func(parentID int64) error {
		return e.dispatcher.AdvanceCompoundOrder(parentID)
	}
	e.recovery = newRecoveryService(e)
	// Every write an order's station is told about queues its tell under this
	// topic and station, in the write's own transaction (store queueTellTx).
	e.db.SetStationTells(e.cfg.Messaging.DispatchTopic, e.cfg.Messaging.StationID)
	epochAnnounce := service.EpochAnnounce{
		Topic:       e.cfg.Messaging.DispatchTopic,
		CoreStation: e.cfg.Messaging.StationID,
	}
	e.binManifest = service.NewBinManifestService(e.db, epochAnnounce)
	e.binService = service.NewBinService(e.db, e.binManifest)
	// The burial shadow instrument's tally, read once per reconciliation sweep.
	// Bound here rather than at construction because BinService does not exist
	// when newReconciliationService runs — the same ordering every other
	// late-bound callback on that service works around.
	e.reconciliation.burialTally = e.binService.BurialShadowTally
	e.reconciliation.strandedBinSweep = e.sweepStrandedBins
	e.orderService = service.NewOrderService(e.db, e.fleet)
	e.nodeService = service.NewNodeService(e.db)

	e.auditService = service.NewAuditService(e.db)
	e.demandEpisodeService = service.NewDemandEpisodeService(e.db)
	e.payloadService = service.NewPayloadService(e.db)
	e.missionService = service.NewMissionService(e.db)
	e.testCmdService = service.NewTestCommandService(e.db)
	e.cmsTxnService = service.NewCMSTransactionService(e.db)
	e.cmsPostingService = service.NewCMSPostingService(e.db, e.cfg.CMS.HealthWindow)
	e.inventoryService = service.NewInventoryService(e.db)
	e.adminService = service.NewAdminService(e.db)
	e.healthService = service.NewHealthService(e.db)
	e.dashboardService = service.NewDashboardService(e.db)
	e.footprintService = service.NewFootprintService(e.db)
	e.deviceConfigService = service.NewDeviceConfigService(e.db)
	e.globalParamsService = service.NewGlobalParamsService(e.db)
	e.heartbeatService = service.NewHeartbeatService(e.db)
	e.thresholdMonitor = NewThresholdMonitor(e)
	e.sourceabilityMonitor = NewSourceabilityMonitor(e)
	e.keeper = NewKanbanKeeper(e, nil)
	e.notifier = notify.New(&c.AppConfig.Notifications)
	// Loader CRUD re-derives demand_registry + nudges the monitor on each edit.
	e.loaderService = service.NewLoaderService(e.db, e.thresholdMonitor)
	e.loaderService.SetHoldsReleasedFunc(e.emitHoldsReleased)
	e.calculatorService = service.NewThresholdCalculatorService(e.db)
	e.etaCache = eta.NewCache(e.db.DB)
	return e
}

// ThresholdMonitor returns the UOP-threshold monitor for wiring into
// the messaging layer's CoreDataService. Public so cmd/shingocore can
// thread the dependency without engine internals leaking elsewhere.
func (e *Engine) ThresholdMonitor() *ThresholdMonitor {
	return e.thresholdMonitor
}

// SourceabilityMonitor returns the plant-wide sourceability monitor so the
// outbound feed and the Core sourcing page (later work) can read its state.
func (e *Engine) SourceabilityMonitor() *SourceabilityMonitor {
	return e.sourceabilityMonitor
}

func (e *Engine) dbg(format string, args ...any) {
	if fn := e.debugLog; fn != nil {
		fn(format, args...)
	}
}

// GetCachedRobotStatus returns the last known status of a robot from the in-memory cache.
// The cache is refreshed every 2 seconds by robotRefreshLoop.
func (e *Engine) GetCachedRobotStatus(vehicleID string) (fleet.RobotStatus, bool) {
	e.robotsMu.RLock()
	defer e.robotsMu.RUnlock()
	r, ok := e.robotsCache[vehicleID]
	return r, ok
}

// latestPolledRobots returns the robots of the most recent successful poll
// and when it landed; nil and the zero time before the first. The slice is the
// poll's own and is never written after it is stored, so callers may range it
// without the lock but must not modify it.
func (e *Engine) latestPolledRobots() ([]fleet.RobotStatus, time.Time) {
	e.robotsMu.RLock()
	defer e.robotsMu.RUnlock()
	return e.latestPoll, e.latestPollAt
}

// GetAllCachedRobots returns a snapshot of all cached robot statuses.
func (e *Engine) GetAllCachedRobots() []fleet.RobotStatus {
	e.robotsMu.RLock()
	defer e.robotsMu.RUnlock()
	robots := make([]fleet.RobotStatus, 0, len(e.robotsCache))
	for _, r := range e.robotsCache {
		robots = append(robots, r)
	}
	return robots
}
