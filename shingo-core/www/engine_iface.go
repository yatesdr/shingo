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

// ServiceAccess is the narrow interface that service-shaped www handlers
// require from the engine: subsystem accessors + per-domain service
// accessors + read-only state queries. CRUD-only handlers (admin pages,
// listings, robot status views) take this as their dependency surface
// and cannot reach engine-level orchestration verbs.
//
// Phase 6.5 (2026-04-25) split this out of EngineAccess. The split
// captures the architectural role distinction: most handlers do pure
// CRUD through services and have no business reaching engine-level
// orchestration. ServiceAccess gives those handlers a 47-method surface;
// orchestration handlers take EngineOrchestration explicitly via
// h.orchestration.
//
// It said "25-method" from the split in 2026-04 until 2026-08-19, by which
// point the interface had doubled. Nothing measured it, so nothing noticed.
// The count above is now asserted by a test — change it there when you
// change it here, and read that test's comment before widening either
// interface.
//
// State queries (GetCachedRobotStatus, GetAllCachedRobots,
// GetNodeOccupancy) live here despite being engine-side because they
// are pure reads with no side effects — semantically equivalent to
// service queries from the handler's perspective.
//
// The boundary-creep guard — this split must stay at two interfaces, not
// drift into N-per-handler — is "Post-Phase 6 tripwires" in
// the implementation plan (docs/plans/implementation-plan.md at the
// GitHub root, OUTSIDE this repo — it was never committed in-tree).
//
// That document is why the widths above drifted unwatched: a ratchet
// written only in a file the repo cannot see is a ratchet nothing enforces.
// The enforced guard is engine_iface_width_test.go in this package.
type ServiceAccess interface {
	// ── Subsystem accessors ────────────────────────────────────────
	AppConfig() *config.Config
	ConfigPath() string
	Dispatcher() *dispatch.Dispatcher
	Fleet() fleet.Backend
	Tracker() fleet.OrderTracker
	MsgClient() *messaging.Client
	RequestEdgeReregister(station string) error // Q-034: ask edge(s) to re-send their catalog
	EventBus() *engine.EventBus
	Reconciliation() *engine.ReconciliationService
	Recovery() *engine.RecoveryService

	// ── Service accessors ──────────────────────────────────────────
	// Phase 3a: per-domain services. Handlers reach single-aggregate
	// CRUD via these instead of through named *Engine methods.
	BinManifest() *service.BinManifestService
	BinService() *service.BinService
	OrderService() *service.OrderService
	NodeService() *service.NodeService
	AuditService() *service.AuditService
	// DemandEpisodeService reads the demand grain (Phase 6): one open episode
	// per unmet need, with the orders it fathered. It is the only demand model
	// Core has — the production-quota CRUD that used to sit beside it under a
	// near-identical name went with its table at v106.
	DemandEpisodeService() *service.DemandEpisodeService
	LoaderService() *service.LoaderService
	CalculatorService() *service.ThresholdCalculatorService
	PayloadService() *service.PayloadService
	MissionService() *service.MissionService
	TestCommandService() *service.TestCommandService
	CMSTransactionService() *service.CMSTransactionService
	InventoryService() *service.InventoryService
	InventoryDeltaService() *service.InventoryDeltaService
	AdminService() *service.AdminService
	HealthService() *service.HealthService
	DashboardService() *service.DashboardService
	FootprintService() *service.FootprintService
	// DeviceConfigService is the Device Config tab's persistence door
	// (SYNTH-round1; owner-approved widening, 2026-11-19).
	DeviceConfigService() *service.DeviceConfigService
	// GlobalParamsService is the Global Parameter tab's persistence door,
	// the same widening class (owner-ordered: the globalparams project's
	// build order, Eric 2026-12-10 — verification round 1, slate-wolverine
	// F6, asked for the citation; this is it).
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
	// stations), shown on its row of the Edges page. A pure read.
	EdgeFeedFlags(station string) []string

	// Ledger-integrity exception list (Phase 4.6). Read-side only.
	OpenNegativeBins() ([]domain.OpenNegativeBin, error)
	NegativeLedgerPayloads() (map[string]int, error)
	NegativeLedgerExcursions(since time.Time, releaseWindow time.Duration, limit int) ([]domain.NegativeExcursion, error)
	// DeltaIntegrityByPayload is the mechanism panel beside the exception
	// list: how much count was dropped per payload, against that payload's
	// current ledger total. Also read-side only.
	DeltaIntegrityByPayload(since time.Time) ([]domain.DeltaIntegrity, error)
	// CarrierBindings is 5.11's ledger half: every carrier, the payload ShinGo
	// believes it holds, and when that belief last started. Unfiltered — the
	// candidate rule is a pure function in this package.
	CarrierBindings() ([]domain.CarrierBinding, error)

	// SourceabilityEvents is the persisted verdict-change history (Phase 5).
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
// composite-flow business operations spanning multiple subsystems
// (direct orders, scene sync, cross-edge messaging, live
// reconfiguration). Embeds ServiceAccess so orchestration
// handlers retain access to per-domain services.
//
// As services absorb orchestration logic over time, individual verbs
// migrate from this interface into ServiceAccess (via service
// accessors) and the surface here shrinks. The architectural terminus
// is EngineOrchestration becoming empty and being deleted, leaving
// ServiceAccess as the sole handler dependency.
type EngineOrchestration interface {
	ServiceAccess

	// ── CMS feed ───────────────────────────────────────────────────
	// Orchestration rather than a service accessor: two of its three inputs
	// are PROCESS state (is a cms: block configured, has the poster muted
	// itself) that no service reading the database can see.
	CMSFeedHealth() (*service.FeedHealth, error)
	// ClearForReuseAndBookDeparture is the TELEMETRY clear — Edge's door, the
	// unloader's. Orchestration rather than BinManifest().ClearForReuse because
	// it spans two aggregates in one transaction: the bin's manifest and the CMS
	// ledger rows the clear would otherwise destroy the inputs to.
	//
	// The UI's admin clear is NOT this. It goes to the service and stays silent,
	// because an operator repairing a wrong record is not material leaving a
	// storeroom.
	//
	// stamp is the two-stage cart stamp (domain.BareStamp), resolved inside the
	// same transaction; StampNone writes binTypeID as given. layers is the
	// height the CLEAR declared, nil when none: written after the clear and the
	// stamp, in the same transaction.
	ClearForReuseStampAndBookDeparture(binID, nodeID int64, binTypeID *int64, stamp domain.BareStamp, layers *int) (int64, error)
	// ReplaceAndBookDeparture is the LOAD that replaces a tote (expect
	// replace): the clear, the departure the old tote owes CMS, and the load of
	// the new count with a fresh FIFO date, in one transaction. Returns the
	// final epoch and the count written.
	ReplaceAndBookDeparture(binID, nodeID int64, manifestJSON, payloadCode string, declared *int64) (int64, int, error)
	// ClearLoaderHome is a dedicated loader home's clear, the Edge's one request
	// (engine/clear_home.go). Orchestration because it spans the scanner's lock,
	// the orders it authors and the carrier's zero in one transaction.
	ClearLoaderHome(station string, req protocol.ClearHomeRequest) engine.ClearHomeAnswer

	// ── Orders ─────────────────────────────────────────────────────
	CreateBinMove(req engine.BinMoveRequest) (*engine.BinMoveResult, error)
	TerminateOrder(orderID int64, actor string) error
	// HardReleaseOrder advances a dwelling order past its wait regardless of who
	// owns it — the escape hatch for a wait whose ordinary releaser is wedged.
	// Same privilege class as TerminateOrder; the audit row names the actor.
	HardReleaseOrder(orderID int64, actor string) error

	// ── Scene sync ─────────────────────────────────────────────────
	SceneSync() (int, int, int, error)
	SyncScenePoints(areas []fleet.SceneArea) (int, map[string]string)
	UpdateNodeZones(locMap map[string]string, overwrite bool)

	// ── Messaging ──────────────────────────────────────────────────
	SendDataToEdge(subject string, stationID string, payload any) error

	// ── Air-knife cleaning ─────────────────────────────────────────
	// CleanNow sends one robot through the saved cleaning points now: a pinned
	// vendor order, refused with engine.CleanNowRefusal's words (the same the
	// robot pop-up shows). SaveCleaningSetup validates the points against the
	// scene and the lanes and saves the one mission; a refusal is an
	// *engine.CleaningSetupRefusal keyed by field. Both write an audit row. The
	// opt-out is a one-row write with no fleet call and is NodeService's.
	CleanNow(vehicleID, actor string) error
	SaveCleaningSetup(in engine.CleaningSetupInput, actor string) error

	// ── Loaders ────────────────────────────────────────────────────
	// SaveLoader is the loader update and its drain at the save: the service's
	// save (LoaderService.Update), then, when a drain box is left on, the
	// drain at once under the loader's lock (dispatch.DrainLoader). The create
	// door does not use it: a new loader has no windows until its homes are
	// added, so it saves through the service and drains nothing.
	SaveLoader(u service.LoaderUpdate) error

	// ── Live reconfiguration ───────────────────────────────────────
	// The config page's save door applies the live config after the swap,
	// and an error lands in the answer's `failed` list. The database has no
	// verb: its settings apply after a restart (R27).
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
