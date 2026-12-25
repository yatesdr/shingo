package www

import (
	"time"

	"shingo/protocol"
	"shingocore/config"
	"shingocore/dispatch"
	"shingocore/domain"
	"shingocore/engine"
	"shingocore/fleet"
	"shingocore/messaging"
	"shingocore/service"
)

// ServiceAccess is the narrow interface service-shaped www handlers require
// from the engine: subsystem accessors, per-domain service accessors and
// read-only state queries. CRUD-only handlers (admin pages, listings, robot
// status views) take it, and so cannot reach an orchestration verb; those are
// on EngineOrchestration, through h.orchestration. It has 44 methods.
// PIN: TestServiceAccessWidth
//
// The state queries (GetCachedRobotStatus, GetAllCachedRobots,
// GetNodeOccupancy) live here because they are pure reads: to a handler they
// are service queries. The split stays at two interfaces, not one per handler.
type ServiceAccess interface {
	// ── Subsystem accessors ────────────────────────────────────────
	AppConfig() *config.Config
	ConfigPath() string
	Dispatcher() *dispatch.Dispatcher
	Fleet() fleet.Backend
	Tracker() fleet.OrderTracker
	MsgClient() *messaging.Client
	RequestEdgeReregister(station string) error // ask Edges to re-send their catalog
	EventBus() *engine.EventBus
	Reconciliation() *engine.ReconciliationService
	Recovery() *engine.RecoveryService

	// ── Service accessors ──────────────────────────────────────────
	// Per-domain services. Handlers reach single-aggregate
	// CRUD via these instead of through named *Engine methods.
	BinManifest() *service.BinManifestService
	BinService() *service.BinService
	OrderService() *service.OrderService
	NodeService() *service.NodeService
	AuditService() *service.AuditService
	// DemandEpisodeService reads the demand grain: one open episode per unmet
	// need, with the orders it fathered. It is the only demand model Core has.
	DemandEpisodeService() *service.DemandEpisodeService
	LoaderService() *service.LoaderService
	CalculatorService() *service.ThresholdCalculatorService
	PayloadService() *service.PayloadService
	MissionService() *service.MissionService
	TestCommandService() *service.TestCommandService
	CMSTransactionService() *service.CMSTransactionService
	InventoryService() *service.InventoryService
	AdminService() *service.AdminService
	HealthService() *service.HealthService
	DashboardService() *service.DashboardService
	FootprintService() *service.FootprintService
	// DeviceConfigService is the Device Config tab's persistence door.
	DeviceConfigService() *service.DeviceConfigService
	// GlobalParamsService is the Global Parameter tab's persistence door,
	// the same widening class as DeviceConfigService.
	GlobalParamsService() *service.GlobalParamsService
	HeartbeatService() *service.HeartbeatService

	// ── Read-only state queries ────────────────────────────────────
	// These look like orchestration verbs but are pure reads with no
	// engine-side side effects. Robot status views and node-occupancy
	// listings need them; those are CRUD-shaped handlers, not
	// orchestration handlers.
	GetCachedRobotStatus(vehicleID string) (fleet.RobotStatus, bool)
	GetAllCachedRobots() []fleet.RobotStatus
	GetNodeOccupancy() ([]engine.OccupancyEntry, error)
	RobotGroups() ([]fleet.RobotGroup, error)
	// SourceabilityPage returns the read model for the Core sourcing page — the
	// gated per-(process, style) verdicts plus claim/pool drill-in context and
	// the replenishment queue. A pure read of the monitor snapshot.
	SourceabilityPage() (engine.SourceabilityPageView, error)
	// KanbanLineStates is the keeper's last tick, one line per (group, bin
	// type): the declared level and the three populations it subtracted to reach
	// its gap.
	//
	// A SNAPSHOT OF A COMPLETED TICK, not a fresh computation. The page shows what
	// the keeper actually decided, so an operator reading a surprising gap is
	// reading the arithmetic that produced the asks in front of them rather than a
	// second opinion computed at render time. Empty until the first tick, and
	// empty forever on a plant with no kanban.
	KanbanLineStates() []engine.KanbanLineState
	// KanbanFamilyStates is the same tick by carrier family: where each kanban's carts are.
	KanbanFamilyStates() []engine.KanbanFamilyState
	// EdgeFeedFlags lists the plain-text feed conditions flagged for one
	// station (a feed resent without converging, a process reported by two
	// stations, a node another station names too, a node Core refused it),
	// shown on its row of the Edges page. A pure read.
	EdgeFeedFlags(station string) []string

	// CarrierBindings is the material-flags page's ledger half: every carrier,
	// the payload ShinGo believes it holds, and when that belief last started.
	// Unfiltered: the candidate rule is BuildBindingRows, a pure function here.
	CarrierBindings() ([]domain.CarrierBinding, error)

	// SourceabilityEvents is the persisted verdict-change history.
	SourceabilityEvents(since time.Time, processID, payload string, limit int) ([]domain.SourceabilityEvent, error)
	// ValidateAdvancedLoadSequence checks a payload's configured load-sequence
	// task names against the RDS binTask keys of its assigned node locations. A
	// pure read (no side effects): a missing key at a real location returns an
	// error (reject the save); an un-checkable case (no RDS, no nodes) returns a
	// check with warnings and err=nil (save allowed, flagged unverified).
	ValidateAdvancedLoadSequence(payloadID int64, seqName string) (*engine.LoadSequenceCheck, error)
	GetActiveOrdersWithRobotLocation() ([]engine.BoardOrder, error)
	GetActiveOrdersWithRobotLocationFiltered(stations []string) ([]engine.BoardOrder, error)
	GetActiveOrderWithRobotLocation(orderID int64) (*engine.BoardOrder, error)
}

// EngineOrchestration is the wide interface for handlers that drive
// operations spanning several subsystems (direct orders, scene sync,
// cross-edge messaging, live reconfiguration). It embeds ServiceAccess; a verb
// moves to ServiceAccess when a service absorbs it.
// PIN: TestEngineOrchestrationWidth
type EngineOrchestration interface {
	ServiceAccess

	// ── CMS feed ───────────────────────────────────────────────────
	// Orchestration rather than a service accessor: two of its three inputs
	// are PROCESS state (is a cms: block configured, has the poster muted
	// itself) that no service reading the database can see.
	CMSFeedHealth() (*service.FeedHealth, error)
	// ClearAtWindow is the telemetry clear, Edge's door (the unloader's).
	// Orchestration rather than BinManifest's own clear because it spans
	// three aggregates in one transaction: the bin's manifest, the CMS ledger
	// rows the clear would otherwise destroy the inputs to, and the order that
	// takes the emptied bin out. stamp is the two-stage cart stamp (domain.BareStamp), resolved
	// in the same transaction; StampNone writes binTypeID as given. layers is
	// the height the clear declared, nil when none. Returns the epoch and the
	// bin's trip out.
	ClearAtWindow(tap engine.WindowTap, binTypeID *int64, stamp domain.BareStamp, layers *int) (int64, dispatch.Trip, error)
	// LoadAtWindow is the LOAD, ClearAtWindow's twin, with the window's hold;
	// replace is the one that replaces a tote (expect replace): the clear, the
	// departure the old tote owes CMS, and the load of the new count with a
	// fresh FIFO date. Returns the final epoch, the count written and the
	// bin's trip out.
	LoadAtWindow(tap engine.WindowTap, manifestJSON, payloadCode string, declared *int64, replace bool) (int64, int, dispatch.Trip, error)
	// PushAtWindow is PUSH: the window's hold off the bin, and its trip out.
	PushAtWindow(tap engine.WindowTap) (dispatch.Trip, error)
	// ClearOnPage is the bins page's Clear. It books nothing, since repairing a
	// record is not material leaving a storeroom; orchestration because it ends
	// the bin's waiting trip out of a loader's window in its transaction.
	ClearOnPage(b *domain.Bin) error
	// ClearLoaderHome is a dedicated loader home's clear, the Edge's one request
	// (engine/clear_home.go). Orchestration because it spans the scanner's lock,
	// the orders it authors and the carrier's zero in one transaction.
	ClearLoaderHome(station string, req protocol.ClearHomeRequest) engine.ClearHomeAnswer

	// ── Orders ─────────────────────────────────────────────────────
	CreateBinMove(req engine.BinMoveRequest) (*engine.BinMoveResult, error)
	CancelOrder(orderID int64, actor string) error
	// HardReleaseOrder asks the releaser of a wait Core owns to run now and
	// reports its answer; it forces nothing past a hold. Same privilege class as
	// CancelOrder; the audit row names the actor and the releaser's answer.
	HardReleaseOrder(orderID int64, actor string) error

	// ── Node groups ────────────────────────────────────────────────
	// WriteGroupLayout is the group pop-up's layout save. Orchestration because
	// it runs under the scanner's lock and the group's lane gate lock, which no
	// service holds (engine/group_layout.go).
	WriteGroupLayout(w service.GroupLayoutWrite, force bool) (*service.LayoutSaved, error)

	// ── Scene sync ─────────────────────────────────────────────────
	SceneSync() (int, int, int, error)
	SyncScenePoints(areas []fleet.SceneArea) (int, map[string]string)
	UpdateNodeZones(locMap map[string]string, overwrite bool)

	// ── Messaging ──────────────────────────────────────────────────
	SendDataToEdge(subject string, stationID string, payload any) error

	// ── Maintenance call-over ──────────────────────────────────────
	// CallOver sends one robot to a saved move point and takes it out of
	// service until released: a pinned vendor order, the call recorded with
	// who called, then the fleet's out-of-service flag. Refused with
	// engine.CallRefusal's words (the same the Maintenance tab shows).
	// ReleaseMaintenance lifts the flag and closes the call.
	// SaveMaintenanceSetup validates the points against the scene and the
	// lanes and saves the pick list; a refusal is an
	// *engine.MaintenanceSetupRefusal keyed by field. All three write an
	// audit row.
	CallOver(vehicleID, point, actor string) error
	ReleaseMaintenance(vehicleID, actor string) error
	SaveMaintenanceSetup(in engine.MaintenanceSetupInput, actor string) error

	// ── Loaders ────────────────────────────────────────────────────
	// SaveLoader is the loader update and its drain at the save: the service's
	// save (LoaderService.Update), then, when a drain box is left on, the
	// drain at once under the loader's lock (dispatch.DrainLoader). The create
	// door does not use it: a new loader has no windows until its homes are
	// added, so it saves through the service and drains nothing.
	// PIN: TestLoaderDoors_ReachNoDispatcher
	SaveLoader(u service.LoaderUpdate) error

	// ── Live reconfiguration ───────────────────────────────────────
	// The config page's save door applies the live config after the swap,
	// and an error lands in the answer's `failed` list. The database has no
	// verb: its settings apply after a restart.
	ReconfigureFleet() error
	ReconfigureMessaging() error
	ReconfigureNotifications() error
}

// Compile-time assertions: *engine.Engine must satisfy both interfaces.
// EngineOrchestration embeds ServiceAccess, so the second assertion
// implies the first; both kept here for explicit boundary documentation.
var (
	_ ServiceAccess       = (*engine.Engine)(nil)
	_ EngineOrchestration = (*engine.Engine)(nil)
)
