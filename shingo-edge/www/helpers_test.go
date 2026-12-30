package www

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"shingoedge/store/counters"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"shingo/protocol"
	"shingo/protocol/auth"
	"shingo/protocol/testutil"
	"shingoedge/config"
	"shingoedge/domain"
	"shingoedge/engine"
	"shingoedge/engine/changeover"
	"shingoedge/internal/testdb"
	"shingoedge/logship"
	"shingoedge/orders"
	ordertestutil "shingoedge/orders/testutil"
	"shingoedge/plc"
	"shingoedge/release"
	"shingoedge/service"
	"shingoedge/store"
	storeorders "shingoedge/store/orders"
	"shingoedge/store/processes"
	"shingoedge/store/stations"
)

// --- Stub engine ---

// stubEngine implements both ServiceAccess and EngineOrchestration, and
// newTestHandlers assigns one to both of *Handlers' fields, so any handler
// reaches what it needs. A test proving a handler never reaches orchestration
// can leave h.orchestration nil: an orchestration call then panics. orderMgr
// is a real *orders.Manager over the stub's db, so the handlers_api_orders.go
// handlers run the full create and transition flow against the test's
// SQLite; a test that touches no order endpoint ignores it.
type stubEngine struct {
	// sourcingStale makes SourcingStateForProcess report the feed's copy as
	// not current.
	sourcingStale bool
	db            *store.DB
	cfg           *config.Config
	cfgPath       string
	core          map[string]protocol.NodeInfo
	groups        map[string][]string    // group membership the stub's StationService is wired with
	plantWide     bool                   // core is Core's plant-wide list (NodeListResponse.PlantWide)
	loaders       service.LoaderResolver // nil: unwired, so no node is a shared loader window
	// sceneGeometry is the geometry cache the stub's StationService reads;
	// nil: nothing held.
	sceneGeometry *domain.SceneGeometry
	orderMgr      *orders.Manager
	// plcMgr is what PLCManager returns: nil unless a test puts a manager
	// (with a seeded tag cache) here.
	plcMgr *plc.Manager
	// nodeBins is what LocalNodeBins answers: nothing held and a Core without
	// the feed unless a test sets it.
	nodeBins engine.NodeBinsState
	// stationName is what StationName answers: the name from Core's last
	// ack, "" (none yet) unless a test sets it.
	stationName string

	// Spy fields — populated by stub methods so handler tests can assert on
	// the values that flowed through. Add new fields here as needed; keep
	// them named after the method that writes to them so the assertion
	// site is easy to find.
	lastReleaseOrderDisposition *engine.ReleaseDisposition
	// lastReleaseNodeWithRemainingUOPActor is who the Material page's
	// RELEASE with a count named, as the handler decoded it.
	lastReleaseNodeWithRemainingUOPActor string
	// lastUpdateStationCounter is UpdateStationCounter's arguments, as the
	// handler decoded them: [label, tag, second tag or "<nil>"].
	lastUpdateStationCounter []string
	// lastSendEnvelope is the envelope SendEnvelope was last handed.
	lastSendEnvelope *protocol.Envelope
	// heartbeat is what HeartbeatBody answers: the heartbeater's body as a
	// test sets it, or (nil) one naming the station and quoting no digest.
	heartbeat *protocol.EdgeHeartbeat
	// sentToCore is each subject and id SentToCore was told, in order, with
	// whether SendEnvelope had the envelope yet.
	sentToCore []string

	// ChangeoverGateStatus canned response — the gate-status endpoint is a
	// pure read, so the stub just replays whatever the test set.

	// clearLoaderHomeCalls counts the clear-loader-home door's calls through;
	// clearLoaderHomeErr is what they answer.
	clearLoaderHomeCalls int
	clearLoaderHomeErr   error
	// lastClearBinLayers and lastClearBinUnload are what the clear-bin door
	// passed on.
	lastClearBinLayers *int
	lastClearBinUnload bool

	// requestProduceSwapErr, when set, is returned by RequestProduceSwap so a
	// handler test can drive the armed-changeover exit path.
	requestProduceSwapErr error
	// requestNodeMaterialErr, when set, is returned by RequestNodeMaterial.
	requestNodeMaterialErr error
	// requestEmptyBinErr, requestFullBinErr and cancelRequestErr, when set, are
	// returned by RequestEmptyBin, RequestFullBin and CancelRequest.
	requestEmptyBinErr error
	requestFullBinErr  error
	// apiRetrieveErr, when set, is returned by CreateRetrieveForAPI.
	apiRetrieveErr   error
	cancelRequestErr error
	// pushBinErr, when set, is returned by PushBin.
	pushBinErr error

	// /status fields. The outbox counts deliberately go through the real db so
	// a test can seed rows and exercise the actual queries; the Kafka ones are
	// canned, since the client is not wired in these tests.
	statusKafkaConnected   bool
	statusSubscribersWired bool
	statusLastPublishOK    bool
	statusLastPublishAt    time.Time
	statusLastPublishEver  bool
	statusFrozen           []string
	statusStationLog       *logship.Status
	statusTickPending      int64
	statusTickOldestMS     int64
	// statusCoreLink is what the Core-link reads answer (core_link_status_test.go).
	statusCoreLink stubCoreLink

	gateCanComplete bool
	gateBlockers    []domain.Blocker
	gateErr         error
	// switchStationErr is what SwitchOperatorStationToTarget answers.
	switchStationErr error

	lastReleaseStagedOrdersDisposition *engine.ReleaseDisposition
	lastChangeoverReleaseDisposition   *engine.ReleaseDisposition
	lastChangeoverReleaseNodeID        int64
	lastChangeoverReleasePurpose       release.Purpose
	lastChangeoverReleaseProcessID     int64
	changeoverReleaseResult            engine.ReleaseChangeoverWaitResult
	changeoverReleaseErr               error

	// previewPlan is what PreviewChangeoverPlan replays — the preview handler
	// is a pure mapping of it, so a test sets the plan and reads the JSON.
	previewPlan changeover.Plan

	// The flow composer's canned answers and spies. The handlers are status
	// mappings over the engine's named refusals; the engine's own behaviour
	// is tested in engine/flow_compose_test.go.
	flowPreview        *engine.FlowPreview
	flowPreviewErr     error
	flowPreviewCalls   []engine.FlowPreviewRequest
	flowSaveResult     *engine.FlowSaveResult
	flowSaveErr        error
	flowSaveCalls      []engine.FlowSaveRequest
	mintResult         *engine.MintResult
	mintErr            error
	mintCalls          []engine.MintRequest
	flowFingerprint    string
	flowFingerprintErr error
	startCalls         int
	startConfirm       *engine.ChangeoverConfirm // an unconfirmed START's answer, when set
	cancelConfirm      *engine.ChangeoverConfirm // an unconfirmed CANCEL's answer, when set
	cancelCalls        []bool                    // each CANCEL's confirmed
	cancelErr          error                     // a confirmed CANCEL's answer, when set
	clearFlagCalls     int
	pinSavedCalls      int

	// The containment feed as the containment page reads it: the held copy
	// (nil = nothing held). speaksFeeds is CoreSpeaksFeeds, which the station
	// catalog stamp reads (catalogFeedClock).
	containment *engine.ContainmentState
	speaksFeeds bool
}

func (s *stubEngine) AppConfig() *config.Config           { return s.cfg }
func (s *stubEngine) ConfigPath() string                  { return s.cfgPath }
func (s *stubEngine) LocalNodeBins() engine.NodeBinsState { return s.nodeBins }
func (s *stubEngine) StationName() string                 { return s.stationName }
func (s *stubEngine) PLCManager() *plc.Manager            { return s.plcMgr }
func (s *stubEngine) OrderManager() *orders.Manager       { return s.orderMgr }

// Reconciliation is a real service over the stub's db, so apiReplayOutbox and
// the other handlers that reach it run their queries.
func (s *stubEngine) Reconciliation() *engine.ReconciliationService {
	return engine.NewReconciliationService(s.db)
}
func (s *stubEngine) CoreSync() *engine.CoreSyncService { return nil }
func (s *stubEngine) ApplyWarLinkConfig()               {}
func (s *stubEngine) ReconnectKafka() error             { return nil }
func (s *stubEngine) SendEnvelope(env *protocol.Envelope) error {
	s.lastSendEnvelope = env
	return nil
}
func (s *stubEngine) CoreNodes() map[string]protocol.NodeInfo { return s.core }

// SchemaVersion is the stub database's, read as the engine's is
// (engine.Engine.SchemaVersion).
func (s *stubEngine) SchemaVersion() int { return s.db.AppliedSchemaVersion() }

// HeartbeatBody stands in for the heartbeater's (engine.Engine.HeartbeatBody).
func (s *stubEngine) HeartbeatBody() *protocol.EdgeHeartbeat {
	if s.heartbeat != nil {
		return s.heartbeat
	}
	return &protocol.EdgeHeartbeat{Feeds: map[string]string{}, Owned: map[string]string{}}
}

// SentToCore stands in for the gate's record of an ask (engine.Engine.SentToCore).
func (s *stubEngine) SentToCore(subject, id string) {
	sent := s.lastSendEnvelope != nil && s.lastSendEnvelope.ID == id
	s.sentToCore = append(s.sentToCore, fmt.Sprintf("%s %s sent=%v", subject, id, sent))
}
func (s *stubEngine) CoreNodeKinds() domain.CoreNodeKinds {
	return domain.CoreNodeKindsOf(s.core, s.groups, s.plantWide)
}
func (s *stubEngine) PayloadBinTypes() []protocol.PayloadBinTypeInfo { return nil }
func (s *stubEngine) ScenePointNames() map[string]bool               { return nil }
func (s *stubEngine) RequestNodeSync() error                         { return nil }
func (s *stubEngine) RequestCatalogSync() error                      { return nil }
func (s *stubEngine) EditProcessCounter(processID int64, edit domain.ProcessCounterEdit) error {
	return s.db.SetProcessCounter(processID, edit.PLCName, edit.TagName, edit.Enabled, edit.IdentityTagName, edit.IdentityNone)
}
func (s *stubEngine) RequestNodeMaterial(int64, int64) (*engine.NodeOrderResult, error) {
	return nil, s.requestNodeMaterialErr
}
func (s *stubEngine) RefuseSupply(int64, string, string) error             { return nil }
func (s *stubEngine) UndoSupplyRefusal(int64, string) error                { return nil }
func (s *stubEngine) AckSupplyRefusal(int64, string, string, string) error { return nil }
func (s *stubEngine) ReleaseNodeWithRemainingUOP(_, _ int64, _ int, actor string) (*storeorders.Order, error) {
	s.lastReleaseNodeWithRemainingUOPActor = actor
	return nil, nil
}

// ReleaseOrderWithLineside stub forwards to orderMgr.ReleaseOrder so
// existing release-flow tests (TestApiOrders_ReleaseOrder_Success, etc.)
// still exercise the status-transition + lifecycle-error paths. The
// engine-side lineside capture + UOP reset is covered by
// engine/operator_release_test.go, not the www handler tests. Pass nil
// remainingUOP since the stub doesn't model the disposition/manifest
// late-binding (Core-side concern).
func (s *stubEngine) ReleaseOrderWithLineside(orderID int64, disp engine.ReleaseDisposition) error {
	d := disp
	s.lastReleaseOrderDisposition = &d
	return s.orderMgr.ReleaseOrder(orderID, nil, "", nil)
}
func (s *stubEngine) RestartKeeper(int64, domain.Keeper) error          { return nil }
func (s *stubEngine) FlipAutoReorder(int64, bool, string, string) error { return nil }
func (s *stubEngine) SendBack(int64, orders.SeenBin) (*engine.SendBackResult, error) {
	return &engine.SendBackResult{}, nil
}
func (s *stubEngine) CancelSendBack(int64) (int, error) { return 0, nil }
func (s *stubEngine) CancelRequest(int64) (int, error)  { return 0, s.cancelRequestErr }

func (s *stubEngine) ReleaseStagedOrders(_ int64, disp engine.ReleaseDisposition) error {
	d := disp
	s.lastReleaseStagedOrdersDisposition = &d
	return nil
}
func (s *stubEngine) ReleaseChangeoverWaitFor(processID, processNodeID int64, purpose release.Purpose, disp engine.ReleaseDisposition) (engine.ReleaseChangeoverWaitResult, error) {
	d := disp
	s.lastChangeoverReleaseDisposition = &d
	s.lastChangeoverReleaseProcessID = processID
	s.lastChangeoverReleaseNodeID = processNodeID
	s.lastChangeoverReleasePurpose = purpose
	return s.changeoverReleaseResult, s.changeoverReleaseErr
}
func (s *stubEngine) RequestProduceSwap(int64, int64) (*engine.NodeOrderResult, error) {
	return nil, s.requestProduceSwapErr
}
func (s *stubEngine) LoadBin(int64, orders.SeenBin, string, *int64, []protocol.IngestManifestItem) error {
	return nil
}
func (s *stubEngine) PushBin(int64, orders.SeenBin) error { return s.pushBinErr }
func (s *stubEngine) ClearBin(_ int64, _ orders.SeenBin, _ string, unload bool, layers *int) error {
	s.lastClearBinLayers, s.lastClearBinUnload = layers, unload
	return nil
}
func (s *stubEngine) RecordBinCount(int64, orders.SeenBin, int, string) error { return nil }
func (s *stubEngine) ClearLoaderHome(int64, orders.SeenBin) (string, error) {
	s.clearLoaderHomeCalls++
	return engine.HomeClearTrade, s.clearLoaderHomeErr
}
func (s *stubEngine) RequestEmptyBin(int64, string, []domain.TileSeen) (*storeorders.Order, error) {
	return nil, s.requestEmptyBinErr
}
func (s *stubEngine) RequestFullBin(int64, string, []domain.TileSeen) (*storeorders.Order, error) {
	return nil, s.requestFullBinErr
}

// Quality containment: the stub answers the happy shape with no order
// (nil, nil) and has no refusal path.
func (s *stubEngine) SendBinToQualityHold(int64, orders.SeenBin, string) (*storeorders.Order, error) {
	return nil, nil
}
func (s *stubEngine) ReleaseFromContainment(string, orders.SeenBin, string) (*storeorders.Order, error) {
	return nil, nil
}
func (s *stubEngine) RecallContainedPayload(string, string) (int, []string, error) {
	return 0, nil, nil
}

// CreateRetrieveForAPI mirrors the engine's NO-LOADER path, which is what the
// stub genuinely models: it has an order manager and no loader aggregate, so
// every destination is one no loader owns. The seam-routed half is exercised
// against the real engine in the engine package, where a loader exists to route
// to. Returning (nil, nil) here would make every handler test assert against a
// door that creates nothing.
func (s *stubEngine) CreateRetrieveForAPI(req engine.APIRetrieveRequest) ([]*storeorders.Order, error) {
	if s.apiRetrieveErr != nil {
		return nil, s.apiRetrieveErr
	}
	count := req.Count
	if count < 1 {
		count = 1
	}
	made := make([]*storeorders.Order, 0, count)
	for i := 0; i < count; i++ {
		o, err := s.orderMgr.CreateRetrieveOrder(orders.RetrieveSpec{Process: req.ProcessNodeID,
			Empty: req.RetrieveEmpty, Quantity: req.Quantity, Delivery: req.DeliveryNode,
			Source: req.SourceNode, Staging: req.StagingNode, Payload: req.PayloadCode,
			AutoConfirm: req.AutoConfirm, Origin: orders.NoDemand()})
		if err != nil {
			return made, err
		}
		made = append(made, o)
	}
	return made, nil
}
func (s *stubEngine) PreviewChangeoverPlan(int64, int64) (changeover.Plan, error) {
	return s.previewPlan, nil
}
func (s *stubEngine) StartChangeover(_, _ int64, _, _ string, confirmed bool) (*processes.Changeover, error) {
	s.startCalls++
	if !confirmed && s.startConfirm != nil {
		return nil, s.startConfirm
	}
	return nil, nil
}
func (s *stubEngine) PreviewFlow(_ context.Context, _ int64, req engine.FlowPreviewRequest) (*engine.FlowPreview, error) {
	s.flowPreviewCalls = append(s.flowPreviewCalls, req)
	return s.flowPreview, s.flowPreviewErr
}
func (s *stubEngine) SaveFlow(_ int64, req engine.FlowSaveRequest) (*engine.FlowSaveResult, error) {
	s.flowSaveCalls = append(s.flowSaveCalls, req)
	return s.flowSaveResult, s.flowSaveErr
}
func (s *stubEngine) MintStyle(_ int64, req engine.MintRequest) (*engine.MintResult, error) {
	s.mintCalls = append(s.mintCalls, req)
	return s.mintResult, s.mintErr
}
func (s *stubEngine) FlowFingerprint(int64, int64) (string, error) {
	return s.flowFingerprint, s.flowFingerprintErr
}
func (s *stubEngine) CompleteProcessProductionCutover(int64) error { return nil }

// The station counters: canned. Process 1 has station counter 7; any other
// process has no counter wired, which refuses a create. The rules are tested
// on the real engine (engine/station_counters_test.go).
func (s *stubEngine) ListStationCounters(processID int64) ([]engine.StationCounterCard, error) {
	if processID != 1 {
		return []engine.StationCounterCard{}, nil
	}
	return []engine.StationCounterCard{{LineCounter: counters.LineCounter{ID: 7, ProcessID: 1, Label: "load station",
		PLCName: "plc", TagName: "STATION_01"}, StrokesSinceClick: 25, Stopped: true}}, nil
}

// CountingSlots: process 1's counter struct has two slots read, the first
// counted and rising; any other process has none.
func (s *stubEngine) CountingSlots(processID int64) ([]engine.MESSlot, error) {
	slots := []engine.MESSlot{}
	if processID == 1 {
		slots = []engine.MESSlot{
			{Slot: 1, Tag: "MES_WELD_6.Prod_Counter_01", CATID: "1001", Part: true, Count: 53, Read: true, Rising: true,
				Counted: true, Label: "discovered"},
			{Slot: 2, Tag: "MES_WELD_6.Prod_Counter_02", CATID: "-1", Count: 0, Read: true, Label: "discovered"},
		}
	}
	return slots, nil
}
func (s *stubEngine) CreateStationCounter(processID int64, label, _, tagName, tagName2 string) (*counters.LineCounter, error) {
	if processID != 1 {
		return nil, &engine.StationCounterRefused{Sentence: "no production counter wired"}
	}
	return &counters.LineCounter{ID: 8, ProcessID: 1, Label: label, PLCName: "plc", TagName: tagName, TagName2: tagName2}, nil
}
func (s *stubEngine) UpdateStationCounter(_ int64, label, _, tagName string, tagName2 *string) error {
	second := "<nil>"
	if tagName2 != nil {
		second = *tagName2
	}
	s.lastUpdateStationCounter = []string{label, tagName, second}
	return nil
}
func (s *stubEngine) DeleteStationCounter(int64) error { return nil }

// SetCountedAtMany: only position 1 may be bound; any other refuses the lot.
func (s *stubEngine) SetCountedAtMany(_ int64, bindings []counters.NodeCounter) error {
	for _, b := range bindings {
		if b.NodeID != 1 {
			return &engine.StationCounterRefused{Sentence: "no live style consumes there"}
		}
	}
	return nil
}

// StationCountables: process 1 has positions 1 (countable) and 2 (refused).
func (s *stubEngine) StationCountables(processID int64) (map[int64]error, error) {
	if processID != 1 {
		return map[int64]error{}, nil
	}
	return map[int64]error{1: nil, 2: &engine.StationCounterRefused{Sentence: "no live style consumes there"}}, nil
}
func (s *stubEngine) CancelChangeover(_ int64, confirmed bool) error {
	s.cancelCalls = append(s.cancelCalls, confirmed)
	if !confirmed && s.cancelConfirm != nil {
		return s.cancelConfirm
	}
	return s.cancelErr
}
func (s *stubEngine) PostCutoverFlag(int64) (*engine.PostCutoverFlag, bool) { return nil, false }
func (s *stubEngine) ConfirmPostCutoverFlag(int64) error {
	s.clearFlagCalls++
	return nil
}
func (s *stubEngine) DismissPostCutoverFlag(int64) error {
	s.clearFlagCalls++
	return nil
}

// CatidHealth canned: process 1 has one red wrong-part item; others none.
func (s *stubEngine) CatidHealth(processID int64) ([]engine.CatidHealthItem, error) {
	if processID != 1 {
		return nil, nil
	}
	return []engine.CatidHealthItem{{Kind: "wrong_part", Severity: engine.CatidHealthRed, Headline: "Wrong part"}}, nil
}

func (s *stubEngine) CatidHealthSummary() ([]engine.CatidHealthSummary, error) {
	return []engine.CatidHealthSummary{{ProcessID: 1, Name: "P1", Worst: engine.CatidHealthRed, Count: 1, Headline: "Wrong part"}}, nil
}

// CheckStyleCATIDPin and AddStyleCATID: the stub accepts every pin; the rules
// are tested on the real engine (engine/catid_pin_verbs_test.go).
func (s *stubEngine) CheckStyleCATIDPin(int64, int64, string) error { return nil }
func (s *stubEngine) AddStyleCATID(_, styleID int64, catid, _, _ string) error {
	return s.db.SetStyleExpectedCATID(styleID, catid)
}
func (s *stubEngine) StyleCATIDPinSaved(int64) { s.pinSavedCalls++ }

func (s *stubEngine) ChangeoverGateStatus(int64) (bool, []domain.Blocker, error) {
	return s.gateCanComplete, s.gateBlockers, s.gateErr
}
func (s *stubEngine) HeldForPartner(*domain.Changeover, *domain.NodeTask) string { return "" }
func (s *stubEngine) SwitchNodeToTarget(int64, int64) error                      { return nil }
func (s *stubEngine) ReplanChangeoverNode(int64, int64) error                    { return nil }
func (s *stubEngine) SwitchOperatorStationToTarget(int64, int64) error {
	return s.switchStationErr
}

func (s *stubEngine) AdminClearLinesideBucket(int64) error { return nil }

// SetProcessActiveStyle mirrors the engine verb's store half: the style is set
// and, on a real flip, the process's piles are stranded. The stub has no
// accumulator, so no level goes out; the levels are tested on the real
// engine in engine/lineside_bucket_pins_test.go.
func (s *stubEngine) SetProcessActiveStyle(processID int64, styleID *int64) error {
	p, err := s.db.GetProcess(processID)
	if err != nil {
		return err
	}
	if err := s.db.SetActiveStyle(processID, styleID); err != nil {
		return err
	}
	if (p.ActiveStyleID == nil) != (styleID == nil) || (styleID != nil && *p.ActiveStyleID != *styleID) {
		_, err = s.db.StrandLinesidePiles(processID, nil)
	}
	return err
}

// ── Service accessors ─────────────────────────────────────────────
// Each accessor returns a real *service.X over the test DB, so handler tests
// run the full service → *store.DB → SQLite path in production's call shape.

func (s *stubEngine) StationService() *service.StationService {
	svc := service.NewStationService(s.db)
	if s.groups != nil {
		groups := s.groups
		svc.SetCoreNodeGroupResolver(func() map[string][]string { return groups })
	}
	if s.loaders != nil {
		svc.SetLoaderResolver(s.loaders)
	}
	if g := s.sceneGeometry; g != nil {
		svc.SetSceneGeometryResolver(func() *domain.SceneGeometry { return g })
	}
	return svc
}
func (s *stubEngine) ChangeoverService() *service.ChangeoverService {
	return service.NewChangeoverService(s.db)
}
func (s *stubEngine) AdminService() *service.AdminService {
	return service.NewAdminService(s.db)
}
func (s *stubEngine) ProcessService() *service.ProcessService {
	return service.NewProcessService(s.db)
}
func (s *stubEngine) StyleService() *service.StyleService {
	return service.NewStyleService(s.db)
}
func (s *stubEngine) ShiftService() *service.ShiftService {
	return service.NewShiftService(s.db)
}
func (s *stubEngine) CounterService() *service.CounterService {
	return service.NewCounterService(s.db, time.UTC)
}
func (s *stubEngine) CatalogService() *service.CatalogService {
	return service.NewCatalogService(s.db)
}
func (s *stubEngine) OrderService() *service.OrderService {
	return service.NewOrderService(s.db)
}

// DeleteProcess mirrors the engine verb's SHAPE, not its demand-episode half:
// the stub has no engine and therefore no close writer, so what a www test can
// check here is the handler's own contract — the route and the row being
// gone. The close itself is tested on the real engine in
// engine/process_delete_test.go.
func (s *stubEngine) DeleteProcess(processID int64) error {
	return service.NewProcessService(s.db).Delete(processID)
}

func (s *stubEngine) SourcingStateForProcess(process string) ([]protocol.SourcingState, bool) {
	states, _ := s.db.ListSourcingStateForProcess(process)
	return states, !s.sourcingStale
}

// newTestHandlers builds *Handlers backed by a database of the test's own (a
// copy of the migrated template, testdb.Open), returning it along with a
// fresh chi.Router. dbOf(h) is that database.
func newTestHandlers(t *testing.T) (*Handlers, *chi.Mux) {
	t.Helper()
	db := testdb.Open(t)

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	cfg := config.Defaults()

	eng := &stubEngine{
		db:       db,
		cfg:      cfg,
		cfgPath:  cfgPath,
		orderMgr: orders.NewManager(db, ordertestutil.NoOpOrderEmitter{}, "test.station"),
	}

	h := &Handlers{
		engine:        eng, // ServiceAccess
		orchestration: eng, // EngineOrchestration
		sessions:      newSessionStore(""),
		eventHub:      NewEventHub(),
		// Mirror NewRouter: the station-view handler coalesces through this, so
		// a Handlers built without it panics on the first view request.
		stationViews: newStationViewGroup(),
	}

	r := chi.NewRouter()
	return h, r
}

// dbOf is the database the engine behind h runs on: the stub's own
// (newTestHandlers), or a real engine's. Through DB() so a rig that wraps the
// stub (pinSpyEngine embeds it) answers the same.
func dbOf(h *Handlers) *store.DB {
	return h.engine.(interface{ DB() *store.DB }).DB()
}

// DB is the stub's database, as engine.Engine.DB is the real one's.
func (s *stubEngine) DB() *store.DB { return s.db }

// newAdminRouter creates a test handler + chi.Router with config API routes
// registered under /api (matching the production layout).
func newAdminRouter(t *testing.T) (*Handlers, *chi.Mux) {
	t.Helper()
	h, r := newTestHandlers(t)

	r.Route("/api", func(r chi.Router) {
		// Public lookups
		r.Get("/core-nodes", h.apiGetCoreNodes)
		r.Get("/payload-catalog", h.apiListPayloadCatalog)

		// Admin-only routes
		r.Group(func(r chi.Router) {
			r.Use(h.adminMiddleware)

			r.Get("/plcs", h.apiListPLCs)
			r.Get("/warlink/status", h.apiWarLinkStatus)
			// The Configuration page's one save door.
			r.Put("/config", h.apiSaveConfig)

			r.Get("/processes", h.apiListProcesses)
			r.Post("/processes", h.apiCreateProcess)
			r.Put("/processes/{id}", h.apiUpdateProcess)
			r.Delete("/processes/{id}", h.apiDeleteProcess)
			r.Put("/processes/{id}/active-style", h.apiSetActiveStyle)
			r.Get("/processes/{id}/styles", h.apiListProcessStyles)
			r.Patch("/processes/{id}", h.apiPatchProcess)
			// The desktop's composer read, admin-gated as in router.go.
			r.Get("/processes/{id}/composer", h.apiProcessComposer)
			// The flow doors the Presets tab applies through, so the
			// write-path suite can post what the apply modal posts. The engine
			// is a stub here, so these exercise the handler's own rules (the
			// author from the session, the provenance pair); the write is
			// tested on the real engine in engine/flow_compose_test.go.
			r.Post("/processes/{id}/flow/preview", h.apiPreviewFlow)
			r.Post("/processes/{id}/flow/save", h.apiSaveFlow)
			// The mint: a style from (recipe, parts), resolved or minted — the
			// floor's one write. Shop floor, beside save.
			r.Post("/processes/{id}/flow/mint", h.apiMintFlow)

			r.Get("/processes/{id}/presets", h.apiListFlowPresets)
			r.Post("/processes/{id}/presets", h.apiCreateFlowPreset)
			r.Post("/processes/{id}/presets/{presetID}/archive", h.apiArchiveFlowPreset)

			r.Get("/processes/{id}/routing-nodes", h.apiListRoutingNodes)
			r.Post("/processes/{id}/routing-nodes", h.apiUpsertRoutingNode)
			r.Put("/processes/{id}/routing-nodes", h.apiPutRoutingNodes)
			r.Patch("/processes/{id}/routing-nodes/{rowID}", h.apiPatchRoutingNode)
			r.Delete("/processes/{id}/routing-nodes/{rowID}", h.apiDeleteRoutingNode)
			r.Get("/processes/{id}/payloads", h.apiListProcessPayloads)
			r.Put("/processes/{id}/payloads", h.apiSetProcessPayloads)

			r.Get("/styles", h.apiListStyles)
			r.Post("/styles", h.apiCreateStyle)
			// The Processes page's Add group.
			r.Get("/process-groups", h.apiListProcessGroups)
			r.Post("/process-groups", h.apiCreateProcessGroup)
			r.Put("/styles/{id}", h.apiUpdateStyle)
			r.Delete("/styles/{id}", h.apiDeleteStyle)
			r.Post("/styles/{id}/clone", h.apiCloneStyle)
			// The Quality Hold settings write (the toggle's stamp/clear).
			r.Post("/processes/{id}/containment-setting", h.apiProcessContainmentSetting)
			// The FG light-curtain interlock's per-node settings write.
			r.Post("/process-nodes/{id}/curtain-setting", h.apiProcessNodeCurtainSetting)

			// Operator stations: the desktop's screen sheet writes these.
			r.Get("/operator-stations", h.apiListOperatorStations)
			r.Post("/operator-stations", h.apiCreateOperatorStation)
			r.Put("/operator-stations/{id}", h.apiUpdateOperatorStation)
			r.Delete("/operator-stations/{id}", h.apiDeleteOperatorStation)
			// The positions a screen claims (its process_nodes rows).
			r.Get("/operator-stations/{id}/claimed-nodes", h.apiGetStationClaimedNodes)
			r.Put("/operator-stations/{id}/claimed-nodes", h.apiSetStationClaimedNodes)

			// Sync (core nodes, payload catalog)
			r.Post("/core-nodes/sync", h.apiSyncCoreNodes)
			r.Post("/payload-catalog/sync", h.apiSyncPayloadCatalog)

			r.Post("/config/kafka/test", h.apiTestKafka)
			r.Post("/config/password", h.apiChangePassword)
		})
	})

	return h, r
}

// doRequest is a test helper that executes an HTTP request against a router
// and returns the response. Caller supplies method, path, optional JSON body,
// and optional cookie.
func doRequest(t *testing.T, router *chi.Mux, method, path string, body any, cookie *http.Cookie) *http.Response {
	t.Helper()
	var bodyReader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		testutil.MustNoErr(t, err, "marshal body")
		bodyReader = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, bodyReader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w.Result()
}

// testHashes memoizes bcrypt hashes by plaintext: bcrypt at DefaultCost costs
// tens of milliseconds, and the package asks for the same few hashes at
// dozens of call sites. Same password, same hash, one salt; the login round
// trips still run CheckPassword on the verify side, the side production runs
// per request.
var testHashes sync.Map // string password → string hash

// testHash returns the bcrypt hash for a password, computed once per process.
func testHash(t *testing.T, password string) string {
	t.Helper()
	if v, ok := testHashes.Load(password); ok {
		return v.(string)
	}
	hash, err := auth.HashPassword(password)
	if err != nil {
		t.Fatalf("hash %q: %v", password, err)
	}
	testHashes.Store(password, hash)
	return hash
}

// authCookie creates an admin user and returns a valid session cookie.
func authCookie(t *testing.T, h *Handlers) *http.Cookie {
	t.Helper()
	db := dbOf(h)
	db.Exec("DELETE FROM admin_users WHERE username = 'testadmin'")
	db.Exec("INSERT INTO admin_users (username, password_hash) VALUES ('testadmin', ?)", testHash(t, "password"))

	req := httptest.NewRequest("POST", "/api/login-dummy", nil)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.sessions.setUser(w, req, "testadmin")

	result := w.Result()
	cookies := result.Cookies()
	if len(cookies) == 0 {
		t.Fatal("expected session cookie after setUser")
	}
	return cookies[0]
}

// decodeJSON decodes the response body into v.
func decodeJSON(t *testing.T, resp *http.Response, v any) {
	t.Helper()
	defer resp.Body.Close()
	testutil.MustNoErr(t, json.NewDecoder(resp.Body).Decode(v), "decode response body")
}

// assertStatus asserts the HTTP status code.
func assertStatus(t *testing.T, resp *http.Response, want int) {
	t.Helper()
	if resp.StatusCode != want {
		t.Errorf("status: got %d, want %d", resp.StatusCode, want)
	}
}

// assertJSONPath asserts that a value exists at the given dot-separated path
// in the JSON response body. Example: assertJSONPath(t, resp, "status", "ok")
func assertJSONPath(t *testing.T, resp *http.Response, path string, want any) {
	t.Helper()
	defer resp.Body.Close()
	var raw map[string]any
	testutil.MustNoErr(t, json.NewDecoder(resp.Body).Decode(&raw), "decode json for path assertion")
	// For single-level paths only (all our handlers use flat JSON)
	got, ok := raw[path]
	if !ok {
		t.Errorf("json path %q: key not found in response", path)
		return
	}
	if got != want {
		t.Errorf("json path %q: got %v (%T), want %v (%T)", path, got, got, want, want)
	}
}

// seedProcess creates a process and returns its ID.
func seedProcess(t *testing.T, db *store.DB, name string) int64 {
	t.Helper()
	id, err := db.CreateProcess(name, "test process", "", "", false)
	if err != nil {
		t.Fatalf("seed process %q: %v", name, err)
	}
	return id
}

// seedStyle creates a style under the given process and returns its ID.
func seedStyle(t *testing.T, db *store.DB, name string, processID int64) int64 {
	t.Helper()
	id, err := db.CreateStyle(name, "test style", processID)
	if err != nil {
		t.Fatalf("seed style %q: %v", name, err)
	}
	return id
}

// seedOperatorStation creates a bare operator station attached to the given
// process and returns its ID. Codes are unique within a process.
func seedOperatorStation(t *testing.T, db *store.DB, processID int64, code, name string) int64 {
	t.Helper()
	id, err := db.CreateOperatorStation(stations.Input{
		ProcessID: processID,
		Code:      code,
		Name:      name,
		Enabled:   true,
	})
	if err != nil {
		t.Fatalf("seed operator station %q: %v", code, err)
	}
	return id
}

// seedProcessNode creates a process node under the given station (optional)
// and returns its ID. Pass stationID=0 to leave OperatorStationID nil.
func seedProcessNode(t *testing.T, db *store.DB, processID, stationID int64, coreNodeName string) int64 {
	t.Helper()
	in := processes.NodeInput{
		ProcessID:    processID,
		CoreNodeName: coreNodeName,
		Name:         coreNodeName,
		Enabled:      true,
	}
	if stationID > 0 {
		sid := stationID
		in.OperatorStationID = &sid
	}
	id, err := db.CreateProcessNode(in)
	if err != nil {
		t.Fatalf("seed process node %q: %v", coreNodeName, err)
	}
	return id
}

// orderUUIDCounter generates unique UUID-like strings for seeded test orders:
// orders.uuid is UNIQUE, and a test may seed several.
var orderUUIDCounter int64

// seedOrder inserts an order row directly via store.CreateOrder and (if status
// differs from the schema default of "pending") flips its status with
// UpdateOrderStatus. Returns the new order ID. Used by handlers_api_orders
// tests that need an existing order in a specific lifecycle state.
func seedOrder(t *testing.T, db *store.DB, orderType protocol.OrderType, status protocol.Status) int64 {
	t.Helper()
	n := atomic.AddInt64(&orderUUIDCounter, 1)
	uuid := fmt.Sprintf("test-uuid-%s-%d", string(orderType), n)
	id, err := db.CreateOrder(uuid, orderType, nil, false, 10, "DELIVERY", "", "", protocol.Height{}, false, "", "", "")
	testutil.MustNoErr(t, err, "seed order")
	if status != "" && status != protocol.StatusPending {
		if err := db.UpdateOrderStatus(id, string(status)); err != nil {
			t.Fatalf("update seeded order status to %q: %v", status, err)
		}
	}
	return id
}

// ── /status stub methods ────────────────────────────────────────────────
//
// statusEngine (handler_status.go) is type-asserted off h.orchestration, so
// without these apiStatus answers 503 and every assertion about its body is
// vacuous.

func (s *stubEngine) Uptime() int64 { return 42 }

func (s *stubEngine) StationID() string { return "test.station" }

// Frozen is the freeze alarm's read (frozenReporter).
func (s *stubEngine) Frozen() []string { return s.statusFrozen }

// StationLogStatus is the log shipper's read (stationLogReporter): none
// unless a test sets one.
func (s *stubEngine) StationLogStatus() (logship.Status, bool) {
	if s.statusStationLog == nil {
		return logship.Status{}, false
	}
	return *s.statusStationLog, true
}

func (s *stubEngine) StartedAt() time.Time {
	return time.Date(2026, 8, 22, 12, 0, 0, 0, time.UTC)
}

func (s *stubEngine) KafkaConnected() bool { return s.statusKafkaConnected }

func (s *stubEngine) SubscribersWired() bool { return s.statusSubscribersWired }

func (s *stubEngine) CountPendingOutbox() (int, error) { return s.db.CountPendingOutbox() }

func (s *stubEngine) CountDeadLetterOutbox() (int, error) { return s.db.CountDeadLetterOutbox() }

func (s *stubEngine) KafkaLastPublish() (bool, time.Time, bool) {
	return s.statusLastPublishOK, s.statusLastPublishAt, s.statusLastPublishEver
}

func (s *stubEngine) ProductionTickLag() (int64, int64, error) {
	return s.statusTickPending, s.statusTickOldestMS, nil
}

// ptr is a pointer to a literal, for the fields whose zero value and absence
// mean different things — FlowPreview.OrderCount, where nil is "not planned"
// and 0 is "planned and fires nothing".
func ptr[T any](v T) *T { return &v }
