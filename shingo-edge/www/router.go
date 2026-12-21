// Package www is the Edge's web server: its pages, the operator station, the
// shop-floor and setup JSON doors, and the server-sent event streams.
// NewRouter builds the whole surface and names the auth boundary.
package www

import (
	"html/template"
	"log"
	"net/http"
	"net/url"
	"sort"
	"sync"
	"time"

	"shingo/protocol/debuglog"
	"shingo/shared"
	"shingoedge/backup"
	"shingoedge/engine"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"shingo/protocol/lockcheck"
	"shingoedge/internal/lockorder"
)

// buildVer is the process's start time, a value stable for one run,
// registered as the templates' buildVer func (templateFuncs). No template
// calls it.
var buildVer = time.Now().Format("20060102150405")

// Handlers holds the HTTP handlers' dependencies. The engine is reached
// through two fields of different interface types, so the compiler limits
// where an orchestration verb can be called:
//
//   - h.engine (ServiceAccess), the narrow surface: CRUD handlers use it, and
//     an orchestration verb called through it does not compile.
//   - h.orchestration (EngineOrchestration), the wide surface: material flow,
//     changeover, lifecycle and WarLink handlers; it embeds ServiceAccess.
//
// In production both point at the same *engine.Engine. A service-only test
// fixture may leave orchestration nil, so an orchestration call panics.
type Handlers struct {
	engine        ServiceAccess
	orchestration EngineOrchestration
	backup        *backup.Service
	sessions      *sessionStore
	tmpl          *template.Template
	eventHub      *EventHub
	debugLog      *debuglog.Logger

	// boot is the restart-only config fields as read at process start (Plant
	// timezone), for the Configuration page's restart notice. Taken once in
	// NewRouter. Nil in handler tests that build &Handlers{} directly: no
	// snapshot, no notice.
	boot *configBoot

	// stationViews coalesces concurrent builds of the same operator-station
	// view (stationViewGroup): a view is expensive and every DB read
	// serialises on one connection, so N clients asking for one board share
	// one build.
	stationViews *stationViewGroup

	// specChangePending is the set of process ids whose plant-claims report
	// must be re-published, specChangeAll the request to re-publish every
	// process, and specChangeCh the single-slot doorbell that wakes
	// specChangeLoop. A set, not a slot: a burst of edits across two processes
	// must publish two reports, and a one-slot channel carries one id. The
	// loop drains the set under the mutex, so a request that lands during a
	// publish is picked up on the next wake, not dropped.
	specChangeMu      lockcheck.Mutex[lockorder.SpecChange]
	specChangePending map[int64]struct{}
	specChangeAll     bool
	specChangeCh      chan struct{}
	specChangeStop    chan struct{}
	// specChangeOnce guards the close of specChangeStop in the cleanup
	// closure NewRouter returns, for the same reason EventHub.Stop carries
	// one: an unguarded close panics if the cleanup ever runs twice.
	specChangeOnce sync.Once
	// specChangeWindow is how long specChangeLoop absorbs further doorbells
	// before it publishes. A field, not a package var: the loop reads it from
	// its own goroutine, so a parallel test shrinking a shared var would race
	// it. A test that wants a short window sets this on its own Handlers
	// before the loop starts, or passes WithCoalescingWindows to NewRouter.
	specChangeWindow time.Duration

	// onPlantSpecChange is the plant-claims publisher's per-process hook and
	// onPlantSpecChangeAll its whole-plant hook. Set by main after
	// constructing the publisher; fired from specChangeLoop so a process
	// re-publishes once per BATCH of edits rather than once per edit.
	// Optional; nil when the publisher is not wired (e.g. tests), in which
	// case the loop drains the set and does nothing.
	onPlantSpecChange    func(processID int64)
	onPlantSpecChangeAll func()

	// buildVersion and buildCommit are the running binary's stamp (main's
	// Version and Commit), for the Logs page. Empty in tests that build
	// Handlers directly.
	buildVersion, buildCommit string
}

// RouterOption changes the router NewRouter builds. The shipped Edge passes
// WithBuild.
type RouterOption func(*Handlers)

// WithBuild records the running build, shown on the Logs page.
func WithBuild(version, commit string) RouterOption {
	return func(h *Handlers) { h.buildVersion, h.buildCommit = version, commit }
}

// WithCoalescingWindows sets the router's two coalescing windows: how long the
// boards' nudge waits for the rest of its burst (EventHub.nudgeWindow, shipped
// as sseNudgeWindow; the robot stream's recompute waits the same) and how long
// a plant-claims publish does (specChangeWindow, shipped as
// defaultSpecChangeWindow). NewRouter applies it before any loop starts. A
// test that walks the real router's doors sets both short, so it waits a
// multiple of them per door rather than a multiple of the shipped windows.
// PIN: TestNewRouter_WithCoalescingWindowsSetsEach
func WithCoalescingWindows(nudge, specChange time.Duration) RouterOption {
	return func(h *Handlers) {
		h.eventHub.nudgeWindow = nudge
		h.specChangeWindow = specChange
	}
}

// NewRouter registers all HTTP endpoints for shingo-edge.
//
// To find a handler: grep for the URL path → handler func name → handlers_*.go.
//
// Route layout:
//
//	/events                — SSE stream (shop floor live updates)
//	/                      — Public pages (production, orders, changeover, operator HMI)
//	/login, /logout        — Authentication
//	/config, /processes, …  — Admin-only pages (adminMiddleware)
//	/api/* (public)        — Shop floor actions (confirm, request, release, changeover, orders)
//	/api/* (admin)         — Setup mutations (PLCs, processes, styles, stations, config, backups)
//
// Auth boundary: h.adminMiddleware. Public = shop floor operator access (no login).
// Handlers live in handlers_*.go files grouped by domain.
func NewRouter(eng *engine.Engine, dbg *debuglog.Logger, backupSvc *backup.Service, opts ...RouterOption) (*Handlers, http.Handler, func()) {
	h := &Handlers{
		engine:         eng, // ServiceAccess — narrow surface for CRUD handlers
		orchestration:  eng, // EngineOrchestration — wide surface for flow handlers
		backup:         backupSvc,
		sessions:       newSessionStore(eng.AppConfig().Web.SessionSecret),
		eventHub:       NewEventHub(),
		debugLog:       dbg,
		boot:           newConfigBoot(eng.AppConfig()),
		stationViews:   newStationViewGroup(),
		specChangeCh:   make(chan struct{}, 1),
		specChangeStop: make(chan struct{}),

		specChangeWindow: defaultSpecChangeWindow,
	}
	for _, opt := range opts {
		opt(h)
	}
	go h.specChangeLoop()

	// Resolve the plant timezone before templates parse — formatTime and
	// header.html's PLANT_TZ inline both read plantLocation.
	plantZone.Store(resolvePlantLocation(eng.AppConfig()))

	funcMap := templateFuncs()
	h.tmpl = template.Must(template.New("").Funcs(funcMap).ParseFS(templatesFS, "templates/*.html", "templates/partials/*.html"))

	// A station's screen is online while its stream is: touched on connect
	// and on every heartbeat (EventHub.HandleSSE), not by view requests, which
	// an idle board does not make.
	h.eventHub.SetStationToucher(func(id int64) { _ = eng.StationService().Touch(id, "online") })
	h.eventHub.Start()
	// The SSE listeners take the *engine.Engine parameter: Handlers keeps no
	// field of that concrete type.
	h.eventHub.SetupEngineListeners(eng)
	// The robot panel's stream (robot_stream.go): the hub tells it of every
	// robot-pos client, and it drives the engine's robot watch. Its burst
	// window is the nudge's: both wait out one burst of order writes.
	robots := newRobotStream(eng, eng.StationService().RobotWatchOrders,
		h.eventHub.Broadcast, h.eventHub.nudgeWindow, h.eventHub.stopChan)
	h.eventHub.robotPos = robots
	robots.start(eng.Events)

	// Wire debug log entries to SSE broadcast
	dbg.SetOnEntry(func(e debuglog.Entry) {
		h.eventHub.Broadcast(SSEEvent{Type: "debug-log", Data: e})
	})

	r := chi.NewRouter()
	r.Use(middleware.Recoverer)

	// SSE — must be outside compression middleware. Compression buffers
	// defeat streaming flushes, fill the per-client send queue, and cause
	// stale connection buildup when navigating between pages.
	r.Get("/events", h.eventHub.HandleSSE)

	// Static files (no auth) — also outside compression: the handler sends
	// the gzip it built at start-up, so Compress would only spend CPU per
	// request on what is already done. static_assets.go.
	h.registerStatic(r)

	// Everything else gets compressed
	r.Group(func(r chi.Router) {
		r.Use(middleware.Compress(5))

		// ── On-call diagnostic surface ──────────────────────────
		// Public so curl from a monitoring host doesn't need auth.
		// kafka_connected and subscribers_wired are LOAD-BEARING —
		// they surface the deaf-but-running mode the Kafka
		// reconnect path makes possible.
		r.Get("/status", h.apiStatus)

		// ── Public pages (shop floor — no auth) ─────────────────
		r.Get("/", h.handleProduction)
		// Permanent redirect from the /material era.
		r.Get("/material", func(w http.ResponseWriter, req *http.Request) {
			target := "/production"
			if q := req.URL.RawQuery; q != "" {
				target += "?" + q
			}
			http.Redirect(w, req, target, http.StatusMovedPermanently)
		})
		r.Get("/material/partial", func(w http.ResponseWriter, req *http.Request) {
			target := "/production/partial"
			if q := req.URL.RawQuery; q != "" {
				target += "?" + q
			}
			http.Redirect(w, req, target, http.StatusMovedPermanently)
		})
		r.Get("/orders", h.handleOrders)
		r.Get("/production", h.handleProduction)
		r.Get("/changeover", h.handleChangeover)
		r.Get("/changeover/partial", h.handleChangeoverPartial)
		r.Get("/orders/partial", h.handleOrdersPartial)
		r.Get("/production/partial", h.handleProductionPartial)
		// Quality containment's kiosk page — public, like the operator
		// station displays: a shop-floor screen with no login.
		r.Get("/containment", h.handleContainmentPage)

		// Operator station HMI views are public (shop floor monitors)
		r.Get("/operator/station/{id}", h.handleOperatorStationDisplay)

		// The operator board's Instructions reader: the repo's
		// wiki/Instructions folder, read-only, rendered — public like the
		// station displays it serves. The index is the section menu's JSON;
		// a page is the rendered fragment the pop-up shows.
        r.Get("/instructions", h.handleInstructionsIndex)
        r.Get("/instructions/*", h.handleInstructionsPage)
        r.Get("/instructions-media/*", h.handleInstructionsMedia)

		// ── Login/logout ────────────────────────────────────────
		r.Get("/login", h.handleLoginPage)
		r.Post("/login", h.handleLogin)
		// GET logout backs the header's plain anchor. The handler only
		// clears the session cookie, so a cross-site GET is a nuisance at
		// worst (forced logout), not a privilege change.
		r.Get("/logout", h.handleLogout)
		r.Post("/logout", h.handleLogout)

		// ── Admin pages (auth required) ─────────────────────────
		r.Group(func(r chi.Router) {
			r.Use(h.adminMiddleware)
			r.Get("/config", h.handleConfig)
			r.Get("/processes", h.handleProcesses)
			r.Get("/manual-order", h.handleManualOrder)
			r.Get("/manual-message", h.handleManualMessage)
			r.Get("/diagnostics", h.handleDiagnostics)
		})

		// ── API routes ──────────────────────────────────────────
		r.Route("/api", func(r chi.Router) {
			// Every write below, public or admin, today's and any added
			// later, nudges the boards when it answers 2xx.
			r.Use(h.nudgeAfterWrite)

			// ── Public API (shop floor actions, no auth) ────────

			// Dev sim control (live speed toggle + data seeders). Sim
			// builds only — a no-op stub in production
			// (sim_routes_stub.go).
			h.registerSimRoutes(r)

			// Delivery confirmation
			r.Post("/confirm-delivery/{orderID}", h.apiConfirmDelivery)

			// Operator station views
			r.Get("/operator-stations/{id}/view", h.apiGetOperatorStationView)
			// The composer's own read, fetched when the composer opens
			// rather than riding every poll of the view above. Shop floor,
			// beside the view and the two flow routes, because the station
			// has no login; station-shaped, because the admin read carries
			// the plant map and every style's policy block.
			r.Get("/operator-stations/{id}/composer", h.apiStationComposer)
			// The cell picture, fetched when the version on the view stops
			// matching the one the page holds. See apiStationCellPicture.
			r.Get("/operator-stations/{id}/cell", h.apiStationCellPicture)
			// The line's auto-reorder switch from the board, where Processes
			// shows it there (handlers_auto_reorder.go). Shop floor: no login.
			r.Post("/operator-stations/{id}/auto-reorder", h.apiStationFlipAutoReorder)
			// The robot panel's map, fetched once when the panel is first
			// shown, 304 while the scene is unchanged. See apiStationScene.
			r.Get("/operator-stations/{id}/scene", h.apiStationScene)

			// Process node operations (material request, release, produce, bin ops)
			r.Post("/process-nodes/{id}/request", h.apiRequestNodeMaterial)
			r.Post("/process-nodes/{id}/release-empty", h.apiReleaseNodeEmpty)
			r.Post("/process-nodes/{id}/release-partial", h.apiReleaseNodePartial)
			r.Post("/process-nodes/{id}/release-staged", h.apiReleaseNodeStagedOrders)
			r.Post("/process-nodes/{id}/keep-staged/resume", h.apiResumeKeepStaged)
			r.Post("/process-nodes/{id}/send-back", h.apiSendBack)
			r.Post("/process-nodes/{id}/send-back/cancel", h.apiCancelSendBack)
			r.Post("/process-nodes/{id}/finalize", h.apiRequestProduceSwap)
			r.Get("/held-partials", h.apiHeldPartials)
			r.Post("/process-nodes/{id}/load-bin", h.apiLoadBin)
			r.Post("/process-nodes/{id}/clear-bin", h.apiClearBin)
			// The operator count door: COUNT on a held partial's panel (see
			// apiRecordCount).
			r.Post("/process-nodes/{id}/record-count", h.apiRecordCount)
			r.Post("/process-nodes/{id}/clear-loader-home", h.apiClearLoaderHome)
			r.Get("/process-nodes/{id}/market-bins", h.apiGetMarketBins)
			r.Post("/process-nodes/{id}/pull-from-market", h.apiPullFromMarket)
			r.Post("/process-nodes/{id}/push-empty", h.apiPushEmptyOut)
			// The bin hold's release: PUSH on a held cart's panel
			// (apiPushBin).
			r.Post("/process-nodes/{id}/push-bin", h.apiPushBin)
			r.Post("/process-nodes/{id}/request-empty", h.apiRequestEmptyBin)
			r.Post("/process-nodes/{id}/supply-refusal", h.apiRefuseSupply)
			r.Delete("/process-nodes/{id}/supply-refusal", h.apiUndoSupplyRefusal)
			r.Post("/process-nodes/{id}/supply-refusal/ack", h.apiAckSupplyRefusal)
			r.Post("/process-nodes/{id}/request-full", h.apiRequestFullBin)
			r.Post("/process-nodes/{id}/clear-orders", h.apiClearNodeOrders)

			// Quality containment: the containment screen lives at the
			// ROOT (/containment, public kiosk); the state read + verbs ride
			// this /api subtree. Hold is process-node-scoped like every
			// station action; release/recall are containment-scoped.
			r.Get("/containment/state", h.apiGetContainmentState)
			r.Post("/process-nodes/{id}/quality-hold", h.apiQualityHoldNode)
			r.Post("/containment/release", h.apiContainmentRelease)
			r.Post("/containment/recall", h.apiContainmentRecall)
			// The stray's way out: clear a hold marker nothing else reaches.
			r.Post("/containment/unhold", h.apiContainmentUnhold)

			// Changeover lifecycle
			// Read-only gate status: GET, no mutation, safe to poll. Its
			// one caller is the desktop Processes page (processes-desktop.js);
			// it sits with the shop-floor changeover routes, outside admin
			// auth.
			r.Get("/processes/{id}/changeover/gate-status", h.apiChangeoverGateStatus)
			// The part-identity health items: read-only, computed on each call;
			// the Processes list reads the summary, a process's Settings tab
			// its items.
			r.Get("/processes/{id}/catid-health", h.apiCatidHealth)
			r.Get("/catid-health", h.apiCatidHealthSummary)
			r.Post("/processes/{id}/changeover/preview", h.apiPreviewProcessChangeover)
			r.Post("/processes/{id}/changeover/start", h.apiStartProcessChangeover)
			// The flow composer's preview: read-only, allowed with the gate
			// off. Shop floor: the station's composer previews (preflight)
			// before it mints. Saving a flow is the desktop's, behind login
			// (the admin group below).
			r.Post("/processes/{id}/flow/preview", h.apiPreviewFlow)
			// The mint: a style from (recipe, parts), resolved or minted — the
			// floor's one write.
			r.Post("/processes/{id}/flow/mint", h.apiMintFlow)
			// A part Core does not have, asked of Core from the station's
			// part list and gated as the mint is (apiCreatePart): the
			// picker then mints with it.
			r.Post("/processes/{id}/parts", h.apiCreatePart)
			r.Post("/processes/{id}/changeover/cutover", h.apiCompleteProcessProductionCutover)
			r.Post("/processes/{id}/changeover/cancel", h.apiCancelProcessChangeover)
			r.Get("/processes/{id}/post-cutover-flag", h.apiGetPostCutoverFlag)
			r.Post("/processes/{id}/post-cutover-flag/confirm", h.apiConfirmPostCutoverFlag)
			r.Post("/processes/{id}/post-cutover-flag/dismiss", h.apiDismissPostCutoverFlag)
			r.Post("/processes/{id}/changeover/switch-station/{stationID}", h.apiSwitchOperatorStationToTarget)
			r.Post("/processes/{id}/changeover/switch-node/{nodeID}", h.apiSwitchNodeToTarget)
			// A changeover node's Retry: START's plan for that one node.
			r.Post("/processes/{id}/changeover/replan-node/{nodeID}", h.apiReplanChangeoverNode)
			r.Post("/processes/{id}/changeover/abandon-node/{nodeID}", h.apiAbandonChangeoverNode)
			// The changeover-wide release: the operator marking the setup
			// finished, one click that moves every leg of the press in.
			r.Post("/processes/{id}/changeover/release", h.apiReleaseChangeoverProcess)

			// Orders — RELEASE ONLY here, of the lifecycle. The operator station,
			// a shop-floor monitor with no login, posts it (operator-modal.js,
			// a staged order's RELEASE), and so does the Orders page. Submit and
			// cancel have one caller, the Orders page (orders.js), and sit
			// behind admin auth below with order creation.
			// PIN: TestApiOrders_CreationSubmitAbortNeedLogin_ReleaseDoesNot
			r.Post("/orders/{orderID}/release", h.apiReleaseOrder)
			r.Get("/orders/active", h.apiGetActiveOrders)

			// Lookups
			r.Get("/payload/{code}/manifest", h.apiPayloadManifest)
			r.Get("/hourly-counts", h.apiGetHourlyCounts)
			r.Get("/core-nodes", h.apiGetCoreNodes)
			r.Get("/payload-catalog", h.apiListPayloadCatalog)

			// Lineside buckets (public — embedded on Production page)
			r.Post("/lineside/buckets/{id}/clear", h.apiAdminClearLinesideBucket)

			// ── Admin API (auth required) ───────────────────────
			r.Group(func(r chi.Router) {
				r.Use(h.adminMiddleware)

				// Order creation makes robot work from a POST body, so it
				// needs a login. Its callers are the admin-gated /manual-order
				// page and the Production page's Manual Order card
				// (production.js), which works only when signed in. Release
				// stays public (above).
				r.Post("/orders/retrieve", h.apiCreateRetrieveOrder)
				r.Post("/orders/move", h.apiCreateMoveOrder)
				r.Post("/orders/complex", h.apiCreateComplexOrder)
				r.Post("/orders/ingest", h.apiCreateIngestOrder)

				// Submit and cancel: the Orders page (orders.js) is their one
				// caller; the station posts neither. Cancel writes a person's
				// pause on its position's auto-reorder (CancelOrderByPerson),
				// so a person is signed in. /abort is cancel's old route, kept
				// one release for a page open across the upgrade.
				r.Post("/orders/{orderID}/submit", h.apiSubmitOrder)
				r.Post("/orders/{orderID}/cancel", h.apiCancelOrder)
				r.Post("/orders/{orderID}/abort", h.apiCancelOrder)

				// PLCs / WarLink
				r.Get("/plcs", h.apiListPLCs)
				r.Get("/plcs/tags/{name}", h.apiPLCTags)
				r.Get("/plcs/all-tags/{name}", h.apiPLCAllTags)
				r.Post("/plcs/read-tag", h.apiReadTag)
				r.Get("/warlink/status", h.apiWarLinkStatus)

				// Processes
				r.Get("/processes", h.apiListProcesses)
				r.Post("/processes", h.apiCreateProcess)
				r.Put("/processes/{id}", h.apiUpdateProcess)
				// The strip's one click on a slot the PLC counts on: the counter edit
				// to that tag, everything else kept.
				r.Post("/processes/{id}/counter", h.apiRepointProcessCounter)
				r.Delete("/processes/{id}", h.apiDeleteProcess)
				r.Put("/processes/{id}/active-style", h.apiSetActiveStyle)
				r.Get("/processes/{id}/styles", h.apiListProcessStyles)
				// The flow-composer gate is its own PATCH: it is flipped from its
				// own control after a review, never alongside a name edit.
				r.Patch("/processes/{id}", h.apiPatchProcess)
				// Quality containment's settings write: the toggle stamps or
				// clears the containment destination on the process's produce
				// claims (the claims stay the storage; the divert reads them).
				r.Post("/processes/{id}/containment-setting", h.apiProcessContainmentSetting)
				// The line's auto-reorder switch: the read, the flip, and
				// whether the station shows it (handlers_auto_reorder.go).
				r.Get("/processes/{id}/auto-reorder", h.apiGetAutoReorderSwitch)
				r.Post("/processes/{id}/auto-reorder", h.apiFlipAutoReorder)
				r.Post("/processes/{id}/auto-reorder-station", h.apiSetAutoReorderSwitchHMI)

				// The desktop composer's one read.
				r.Get("/processes/{id}/composer", h.apiProcessComposer)
				// The Styles tab's poll: its two lists, not the picture or the
				// plant map it never reads.
				r.Get("/processes/{id}/composer/lists", h.apiProcessComposerLists)
				// Save a style's flow. Only the desktop's Processes page calls
				// it; the station previews and mints, and never saves. HMI
				// setup does not gate it: the gate refuses the station's
				// writes (engine gateRefusal), and this is a person's.
				r.Post("/processes/{id}/flow/save", h.apiSaveFlow)
				// Flow presets. Admin-gated: naming a flow is an engineer's
				// act on the desktop. There is no apply route: the desktop
				// applies through flow/preview + flow/save, so a preset never
				// changes a style without a preview on screen.
				r.Get("/processes/{id}/presets", h.apiListFlowPresets)
				r.Post("/processes/{id}/presets", h.apiCreateFlowPreset)
				r.Patch("/processes/{id}/presets/{presetID}", h.apiRenameFlowPreset)
				r.Post("/processes/{id}/presets/{presetID}/archive", h.apiArchiveFlowPreset)

				// Routing set: the nodes a process may route through that are
				// not its positions (handlers_routing_nodes.go).
				r.Get("/processes/{id}/routing-nodes", h.apiListRoutingNodes)
				r.Post("/processes/{id}/routing-nodes", h.apiUpsertRoutingNode)
				// The WHOLE list in one trip, for the sheet that writes a
				// routing set from scratch. The POST above stays: the Routing
				// tab adds one name at a time and wants one refusal about it.
				r.Put("/processes/{id}/routing-nodes", h.apiPutRoutingNodes)
				r.Patch("/processes/{id}/routing-nodes/{rowID}", h.apiPatchRoutingNode)
				r.Delete("/processes/{id}/routing-nodes/{rowID}", h.apiDeleteRoutingNode)

				// The process's PART SET — which payloads its flows may put on
				// a position. One list, one body; see handlers_process_payloads.go.
				r.Get("/processes/{id}/payloads", h.apiListProcessPayloads)
				r.Put("/processes/{id}/payloads", h.apiSetProcessPayloads)

				// Process groups (UI taxonomy for the Processes admin sidebar)
				r.Get("/process-groups", h.apiListProcessGroups)
				r.Post("/process-groups", h.apiCreateProcessGroup)
				r.Put("/process-groups/{id}", h.apiUpdateProcessGroup)
				r.Delete("/process-groups/{id}", h.apiDeleteProcessGroup)
				r.Get("/process-groups/{id}/member-count", h.apiCountProcessGroupMembers)
				r.Put("/processes/{id}/group", h.apiSetProcessGroup)

				// Styles & node claims
				r.Get("/styles", h.apiListStyles)
				r.Post("/styles", h.apiCreateStyle)
				r.Put("/styles/{id}", h.apiUpdateStyle)
				// The health strip's one-click: a CATID joins a style's set.
				r.Post("/processes/{id}/styles/{sid}/catid", h.apiAddStyleCATID)
				// The holds ledger: Charge (mode=preview asks first), Write off.
				r.Post("/catid-holds/{id}/charge", h.apiChargeCatidHold)
				r.Post("/catid-holds/{id}/write-off", h.apiWriteOffCatidHold)
				// The station counters, and the position a stroke is counted at.
				r.Get("/processes/{id}/station-counters", h.apiListStationCounters)
				r.Post("/processes/{id}/station-counters", h.apiCreateStationCounter)
				r.Put("/station-counters/{id}", h.apiUpdateStationCounter)
				r.Delete("/station-counters/{id}", h.apiDeleteStationCounter)
				r.Put("/processes/{id}/counted-at", h.apiSetCountedAt)
				r.Get("/processes/{id}/countable", h.apiStationCountables)
				// The Counting block's MES slots.
				r.Get("/processes/{id}/counting-slots", h.apiCountingSlots)
				r.Get("/styles/{id}/delete-impact", h.apiStyleDeleteImpact)
				r.Delete("/styles/{id}", h.apiDeleteStyle)
				r.Post("/styles/{id}/restore", h.apiRestoreStyle)
				r.Post("/styles/{id}/clone", h.apiCloneStyle)

				// Operator stations
				r.Get("/operator-stations", h.apiListOperatorStations)
				r.Post("/operator-stations", h.apiCreateOperatorStation)
				r.Put("/operator-stations/{id}", h.apiUpdateOperatorStation)
				r.Post("/operator-stations/{id}/move", h.apiMoveOperatorStation)
				r.Delete("/operator-stations/{id}", h.apiDeleteOperatorStation)
				r.Get("/operator-stations/{id}/claimed-nodes", h.apiGetStationClaimedNodes)
				r.Put("/operator-stations/{id}/claimed-nodes", h.apiSetStationClaimedNodes)
				r.Post("/operator-stations/{id}/claimed-nodes/impact", h.apiStationRemovalImpact)
				// The same write for the process's positions on NO screen: a
				// press set up before it has one (handlers_station_claims.go).
				r.Put("/processes/{id}/positions", h.apiSetProcessPositions)
				r.Post("/processes/{id}/positions/impact", h.apiProcessPositionsImpact)
				// A Core loader with no operator screen anywhere on this edge.
				r.Post("/loader-boards", h.apiCreateLoaderBoard)

				// Process nodes
				r.Get("/process-nodes", h.apiListConfiguredProcessNodes)
				r.Get("/process-nodes/station/{stationID}", h.apiListConfiguredProcessNodesByStation)
				r.Post("/process-nodes", h.apiCreateProcessNode)
				r.Put("/process-nodes/{id}", h.apiUpdateProcessNode)
				// The FG light-curtain interlock's settings for one node - the
				// toggle, the PLC/tag pointers and the release value
				// (handlers_process_nodes.go). The interlock itself lives in the
				// release verbs.
				r.Post("/process-nodes/{id}/curtain-setting", h.apiProcessNodeCurtainSetting)

				// Sync (core nodes, payload catalog)
				r.Post("/core-nodes/sync", h.apiSyncCoreNodes)
				r.Post("/payload-catalog/sync", h.apiSyncPayloadCatalog)

				// Shifts
				r.Get("/shifts", h.apiListShifts)
				r.Put("/shifts", h.apiSaveShifts)

				// Config & backups. PUT /config is the Configuration page's one
				// save door (handlers_config_save.go); shifts keep their own
				// door above.
				r.Put("/config", h.apiSaveConfig)
				r.Post("/config/kafka/test", h.apiTestKafka)
				r.Post("/config/password", h.apiChangePassword)
				r.Get("/backups", h.apiListBackups)
				r.Get("/backups/status", h.apiBackupStatus)
				r.Post("/backups/test", h.apiTestBackupConfig)
				r.Post("/backups/run", h.apiRunBackup)
				r.Post("/backups/restore", h.apiStageBackupRestore)

				// Diagnostics & manual tools
				r.Post("/manual-message", h.apiSendManualMessage)
				r.Post("/diagnostics/outbox/replay", h.apiReplayOutbox)
				r.Post("/diagnostics/orders/sync", h.apiRequestOrderStatusSync)
			})
		})
	})

	return h, r, func() {
		h.eventHub.Stop()
		h.specChangeOnce.Do(func() { close(h.specChangeStop) })
	}
}

// SetPlantSpecChangeHook wires the plant-claims publisher's callbacks so the
// coalesced spec-change signal (specChangeLoop) re-publishes the edited
// process's report on every style/claim edit, and the whole plant when a
// caller could not name the process. Optional; main calls it after
// constructing the publisher. Both hooks fire inside fireSpecChangeHook's
// per-call recover, so a panic in the publisher is logged and the loop goes
// on.
func (h *Handlers) SetPlantSpecChangeHook(process func(processID int64), all func()) {
	h.onPlantSpecChange = process
	h.onPlantSpecChangeAll = all
}

// specChangeLoop owns plant-claims re-publishing. Concurrent admin
// style/claim edits accumulate in the pending set; this loop drains the set
// on each doorbell and publishes one process at a time, so no two publishes
// write the database at once. A whole-plant request subsumes the per-process
// ones pending beside it: PublishAll carries every process, so publishing
// them again afterwards would only add outbox rows.
//
// A panic in a publish is recovered per call (fireSpecChangeHook), so the
// loop keeps running; any other panic is logged and ends the loop.
func (h *Handlers) specChangeLoop() {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("PANIC www-specChangeLoop: %v (claim sync coalescer exiting)", r)
		}
	}()
	for {
		select {
		case <-h.specChangeStop:
			return
		case <-h.specChangeCh:
			// The coalescing window turns a burst of sequential edits (a
			// preset applied to 40 parts is 40 saves) into one publish; the
			// set alone absorbs only edits that overlap. It delays a single
			// edit by the window: the consumer is Core's claims mirror, not
			// a control loop.
			if !h.waitOutSpecChangeBurst() {
				return
			}
			all, ids := h.takeSpecChangePending()
			if all {
				h.fireSpecChangeHook(func() {
					if h.onPlantSpecChangeAll != nil {
						h.onPlantSpecChangeAll()
					}
				})
				continue
			}
			for _, id := range ids {
				h.fireSpecChangeHook(func() {
					if h.onPlantSpecChange != nil {
						h.onPlantSpecChange(id)
					}
				})
			}
		}
	}
}

// defaultSpecChangeWindow is the shipped coalescing window. Handlers copies it
// into specChangeWindow at construction; see that field for why it is not a
// package var tests reach into.
const defaultSpecChangeWindow = 250 * time.Millisecond

// waitOutSpecChangeBurst absorbs doorbells for the coalescing window. It
// reports false when the loop was asked to stop.
func (h *Handlers) waitOutSpecChangeBurst() bool {
	timer := time.NewTimer(h.specChangeWindow)
	defer timer.Stop()
	for {
		select {
		case <-h.specChangeStop:
			return false
		case <-h.specChangeCh:
			// Another edit landed inside the window. The pending set already
			// has it; keep waiting so the burst lands as one publish.
		case <-timer.C:
			return true
		}
	}
}

// takeSpecChangePending empties the pending set under the mutex and returns
// what it held: the whole-plant flag, otherwise the process ids in sorted
// order so a burst publishes deterministically.
func (h *Handlers) takeSpecChangePending() (all bool, ids []int64) {
	h.specChangeMu.Lock()
	defer h.specChangeMu.Unlock()
	all = h.specChangeAll
	h.specChangeAll = false
	if !all {
		ids = make([]int64, 0, len(h.specChangePending))
		for id := range h.specChangePending {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	}
	clear(h.specChangePending)
	return all, ids
}

// fireSpecChangeHook runs one publish inside the per-call recover, so a panic
// in the publisher is logged and the loop moves on to the next process.
func (h *Handlers) fireSpecChangeHook(fn func()) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("PANIC onPlantSpecChange: %v", r)
		}
	}()
	fn()
}

// requestSpecChangePublish records that processID's plant-claims report must
// be re-published and rings the doorbell. Non-blocking: a second request for
// the same process while one is pending is absorbed by the set, and the
// pending publish sees the updated state when it runs, so coalescing is
// information-preserving. The map is created on first use because test
// fixtures build Handlers without NewRouter.
func (h *Handlers) requestSpecChangePublish(processID int64) {
	h.specChangeMu.Lock()
	if h.specChangePending == nil {
		h.specChangePending = map[int64]struct{}{}
	}
	h.specChangePending[processID] = struct{}{}
	h.specChangeMu.Unlock()
	h.ringSpecChangeDoorbell()
}

// requestSpecChangePublishAll asks for every process's report. It is for the
// caller that genuinely cannot name a process — a lookup that failed after
// the write already landed — and it is NOT the default: a handler that knows
// its process calls requestSpecChangePublish, because a whole-plant publish
// is the O(styles)-per-process cost this coalescer exists to avoid.
func (h *Handlers) requestSpecChangePublishAll() {
	h.specChangeMu.Lock()
	h.specChangeAll = true
	h.specChangeMu.Unlock()
	h.ringSpecChangeDoorbell()
}

func (h *Handlers) ringSpecChangeDoorbell() {
	select {
	case h.specChangeCh <- struct{}{}:
	default:
		// Already rung; the loop will drain the set when it wakes.
	}
}

// nudgeAfterWrite sends the boards one nudge (EventHub.Nudge, coalesced per
// burst) after a write that answered 2xx. The station board does not poll: an
// input of its view that changed with no event would stay stale on the glass
// until something else happened to move it. This is the door for every /api
// write at once, rather than a broadcast each handler must remember. A
// refused or failed write changed nothing to draw. The nudge is sent after
// the handler returned, so after its write. Hot paths keep their scoped
// events; a board that already refetched on one answers the nudge with a 304.
func (h *Handlers) nudgeAfterWrite(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			next.ServeHTTP(w, r)
			return
		}
		ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
		next.ServeHTTP(ww, r)
		// 0: the handler wrote nothing, which net/http answers 200.
		if s := ww.Status(); s == 0 || (s >= 200 && s < 300) {
			h.eventHub.Nudge()
		}
	})
}

func (h *Handlers) adminMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		username, ok := h.sessions.getUser(r)
		if !ok || username == "" {
			// Preserve target URL so post-login lands the operator
			// back on the page they were trying to reach instead of
			// dumping them on /config. GETs only — POSTs would lose
			// the body, and re-driving a form submission across the
			// auth bounce is a separate concern.
			loginURL := "/login"
			if r.Method == http.MethodGet {
				if target := shared.SafeNextPath(r.URL.RequestURI()); target != "" {
					loginURL = "/login?next=" + url.QueryEscape(target)
				}
			}
			if r.Header.Get("HX-Request") == "true" {
				w.Header().Set("HX-Redirect", loginURL)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			http.Redirect(w, r, loginURL, http.StatusSeeOther)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (h *Handlers) renderTemplate(w http.ResponseWriter, r *http.Request, name string, data any) {
	if m, ok := data.(map[string]any); ok {
		_, isAuth := h.sessions.getUser(r)
		m["Authenticated"] = isAuth
		m["StationUID"], m["StationName"] = h.stationIdentity()
	}
	// Before the first write: the compression middleware reads Content-Type at
	// WriteHeader and skips compression when it is empty. See shared.SetHTMLContentType.
	shared.SetHTMLContentType(w)
	if err := h.tmpl.ExecuteTemplate(w, name, data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// stationIdentity is who this Edge is, for the page header and the
// Configuration page: its uid, and its name for people as Core last sent it
// on a heartbeat ack (engine.Engine.StationName), "" when Core has sent none
// since boot or holds none, and then the pages show the uid alone. Memory
// reads only: a page render asks the database nothing for it.
func (h *Handlers) stationIdentity() (uid, name string) {
	if h.engine != nil {
		if cfg := h.engine.AppConfig(); cfg != nil {
			uid = cfg.StationID()
		}
	}
	if n, ok := h.orchestration.(interface{ StationName() string }); ok {
		name = n.StationName()
	}
	return uid, name
}
